package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sync"
)

// LatencyConfig is a fixed delay plus uniform jitter (0..JitterMS added on top), in
// milliseconds.
type LatencyConfig struct {
	FixedMS  int `json:"fixed_ms"`
	JitterMS int `json:"jitter_ms"`
}

// FaultConfig is every runtime-adjustable fault-injection knob, read/written whole via
// GET/POST /_control/config (see control.go). All fields have safe zero values (no latency, no
// throughput cap... except ThroughputPerSecond, whose *configured* default is 80, set by
// main.go's flag default, not by the zero value here).
type FaultConfig struct {
	// Latency applies to every phone_number_id unless overridden in PerNumberLatency.
	Latency LatencyConfig `json:"latency"`
	// PerNumberLatency overrides Latency for specific phone_number_ids.
	PerNumberLatency map[string]LatencyConfig `json:"per_number_latency,omitempty"`

	// ThroughputPerSecond is the sliding-1-second-window cap on messages/second per
	// phone_number_id. 0 means unlimited. Exceeding it returns Meta's 130429, deterministically
	// -- this is distinct from the probabilistic 130429 injection below, which fires at random
	// regardless of actual send rate.
	ThroughputPerSecond int `json:"throughput_per_second"`

	// ErrorRatesPct maps an error kind (see errorKindOrder in faults.go for the accepted keys)
	// to a percentage 0-100: the chance a given /messages call is failed with that error
	// instead of succeeding. Evaluated in errorKindOrder as a partition of the outcome space
	// (cumulative thresholds), so kinds should sum to <=100.
	ErrorRatesPct map[string]float64 `json:"error_rates_pct,omitempty"`

	// DailyCapEnabled/DailyCap enforce Meta's per-number daily unique-recipient messaging tier
	// (e.g. 250/day on a fresh number). Off by default -- most load tests care about
	// throughput, not this.
	DailyCapEnabled bool `json:"daily_recipient_cap_enabled"`
	DailyCap        int  `json:"daily_recipient_cap"`
}

// parseErrorRatesJSON decodes the -error-rates-json flag/env value.
func parseErrorRatesJSON(raw string) (map[string]float64, error) {
	var rates map[string]float64
	if err := json.Unmarshal([]byte(raw), &rates); err != nil {
		return nil, err
	}
	return rates, nil
}

// State is every piece of shared, mutable server state: the fault config, accumulated stats,
// the throughput limiter's sliding windows, and the in-memory Graph object stores (templates,
// media, resumable-upload sessions). One State is shared by the Graph mux, the control mux, and
// the webhook emitter.
type State struct {
	faultMu sync.RWMutex
	fault   FaultConfig

	stats      *Stats
	throughput *throughputLimiter

	templates *templateStore
	media     *mediaStore
	uploads   *uploadSessionStore

	// webhook is nil when -webhook-url was not set; callers must nil-check before use.
	webhook *WebhookEmitter
}

// NewState builds a State with the given starting fault config and fresh, empty stores.
func NewState(initial FaultConfig) *State {
	return &State{
		fault:      initial,
		stats:      newStats(),
		throughput: newThroughputLimiter(),
		templates:  newTemplateStore(),
		media:      newMediaStore(),
		uploads:    newUploadSessionStore(),
	}
}

// FaultConfig returns a snapshot of the current fault config. The returned value's map fields
// share backing storage with the live config -- callers must treat it as read-only (this is
// safe for the JSON-encoding and fault-evaluation read paths that use it; do not mutate it).
func (s *State) FaultConfig() FaultConfig {
	s.faultMu.RLock()
	defer s.faultMu.RUnlock()
	return s.fault
}

// PatchFault merges raw JSON onto the current fault config (encoding/json's map-merge
// semantics mean keys omitted from raw, and map entries not mentioned in raw, are left
// untouched -- see control.go's handleConfig for why that gives PATCH-like behaviour for POST
// /_control/config) and returns the resulting config.
func (s *State) PatchFault(raw []byte) (FaultConfig, error) {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	if err := json.Unmarshal(raw, &s.fault); err != nil {
		return FaultConfig{}, err
	}
	return s.fault, nil
}

// randomHex returns n random bytes hex-encoded (2n hex characters). Used for wamids, media ids,
// fbtrace ids, etc. -- none of these need to be cryptographically unpredictable, only
// collision-resistant within one test run, but crypto/rand is used anyway since it needs no
// seeding and package-level math/rand is already used for fault-injection dice rolls.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newTraceID returns a Meta-fbtrace_id-shaped opaque token.
func newTraceID() string {
	return "A" + randomHex(8)
}

// digitsOnly strips everything but ASCII digits, e.g. "+1 555-0100" -> "15550100" -- matching
// Meta's wa_id, which is the phone number with no "+" or formatting.
func digitsOnly(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			out = append(out, s[i])
		}
	}
	return string(out)
}
