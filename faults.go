package main

import (
	"math/rand"
	"sync"
	"time"
)

// errorKindOrder fixes the evaluation order of FaultConfig.ErrorRatesPct's percentages, so a
// single random draw against them behaves as a partition of the outcome space (cumulative
// thresholds: kind 1 owns [0,p1), kind 2 owns [p1,p1+p2), ...) rather than ten independent coin
// flips that could all fire on the same request. Supported kinds:
//   - 130429: Cloud API message throughput rate limit
//   - 131048: spam rate limit
//   - 131056: (business, consumer) pair rate limit
//   - 131026: message undeliverable
//   - 190:    invalid/expired OAuth token (HTTP 401)
//   - 100:    invalid parameter
//   - 500:    generic Meta-side error (HTTP 500)
//   - 503:    Meta temporarily unavailable (HTTP 503, with Retry-After)
//   - hang:   accept the connection but never respond, until the client gives up
//   - reset:  TCP RST instead of an HTTP response
var errorKindOrder = []string{
	"130429", "131048", "131056", "131026", "190", "100", "500", "503", "hang", "reset",
}

// rollInjectedError draws one random outcome against cfg.ErrorRatesPct and returns the matching
// kind (one of errorKindOrder), or "" when no fault kind was hit (the common case when
// ErrorRatesPct is empty or the roll lands past every configured percentage).
func rollInjectedError(cfg FaultConfig) string {
	if len(cfg.ErrorRatesPct) == 0 {
		return ""
	}
	roll := rand.Float64() * 100 //nolint:gosec // load-test fault injection, not security-sensitive
	var cumulative float64
	for _, kind := range errorKindOrder {
		pct := cfg.ErrorRatesPct[kind]
		if pct <= 0 {
			continue
		}
		cumulative += pct
		if roll < cumulative {
			return kind
		}
	}
	return ""
}

// latencyFor returns how long to delay a call to phoneNumberID: cfg.PerNumberLatency[id] when
// present, otherwise cfg.Latency, plus a uniform-random jitter in [0, JitterMS].
func latencyFor(cfg FaultConfig, phoneNumberID string) time.Duration {
	lc := cfg.Latency
	if per, ok := cfg.PerNumberLatency[phoneNumberID]; ok {
		lc = per
	}
	d := time.Duration(lc.FixedMS) * time.Millisecond
	if lc.JitterMS > 0 {
		d += time.Duration(rand.Intn(lc.JitterMS+1)) * time.Millisecond //nolint:gosec // load-test jitter
	}
	return d
}

// throughputLimiter enforces a sliding-1-second-window cap on requests per key (phone_number_id
// in practice). It is the deterministic counterpart to the probabilistic 130429 in
// ErrorRatesPct: this one fires exactly when the configured rate is actually exceeded.
type throughputLimiter struct {
	mu      sync.Mutex
	windows map[string][]time.Time
}

func newThroughputLimiter() *throughputLimiter {
	return &throughputLimiter{windows: make(map[string][]time.Time)}
}

// allow reports whether a send for key is permitted under limit messages/second (sliding 1s
// window ending now). limit<=0 means unlimited (always allowed, and the window isn't tracked,
// so re-enabling a limit later starts counting from that point rather than replaying history).
// A permitted call is recorded in the window as a side effect.
func (t *throughputLimiter) allow(key string, limit int) bool {
	if limit <= 0 {
		return true
	}
	now := time.Now()
	cutoff := now.Add(-time.Second)

	t.mu.Lock()
	defer t.mu.Unlock()

	win := t.windows[key]
	kept := win[:0]
	for _, ts := range win {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= limit {
		t.windows[key] = kept
		return false
	}
	t.windows[key] = append(kept, now)
	return true
}
