package main

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"sync"
	"time"
)

// timelineSeconds is how many trailing per-second buckets each phone number's request timeline
// keeps (600s = 10 minutes).
const timelineSeconds = 600

// duplicateWindow is how long a repeat of the same (phone_number_id, to, body) counts as a
// "duplicate wamid-less retry" -- a client that resent a message because it never got the
// wamid back from a timed-out first attempt, rather than an intentional new send.
const duplicateWindow = 60 * time.Second

// maxLatencySamples caps how many latency observations a phone number's percentile calculation
// keeps, so a very long-running load test doesn't grow this without bound. Oldest samples are
// evicted first (simple ring buffer); losing precision on ancient samples is an acceptable
// trade-off for a live load-testing tool -- percentiles are meant to describe *recent*
// behaviour, not the entire run.
const maxLatencySamples = 20000

// phoneStats is every counter/observation tracked for one phone_number_id. All fields are
// guarded by the owning Stats' mutex (see Stats' doc comment for why one coarse lock is used
// instead of one per phoneStats).
type phoneStats struct {
	totalRequests int64
	successes     int64
	errorsByCode  map[string]int64

	// secBuckets[i] covers unix second secBucketAt[i]; a bucket whose stored second no longer
	// matches the current second (mod timelineSeconds) is stale and reads as 0 -- this is what
	// lets a fixed-size ring buffer represent "the last 600 seconds" without a background
	// sweeper clearing old entries.
	secBuckets    [timelineSeconds]int64
	secBucketAt   [timelineSeconds]int64
	maxObservedPS int64

	latencies    [maxLatencySamples]float64 // milliseconds; ring buffer
	latencyCount int64                      // total ever recorded (may exceed len(latencies))

	recipientsAll   map[string]struct{}
	recipientsByDay map[string]map[string]struct{} // "2006-01-02" (UTC) -> recipients seen that day

	lastSeen         map[string]time.Time // key: to+"|"+sha256(body) -> last time seen
	duplicateRetries int64
}

func newPhoneStats() *phoneStats {
	return &phoneStats{
		errorsByCode:    make(map[string]int64),
		recipientsAll:   make(map[string]struct{}),
		recipientsByDay: make(map[string]map[string]struct{}),
		lastSeen:        make(map[string]time.Time),
	}
}

// bump records one request landing in the current second's bucket and updates the max observed
// rate for this phone number.
func (p *phoneStats) bump(now time.Time) {
	sec := now.Unix()
	idx := sec % timelineSeconds
	if p.secBucketAt[idx] == sec {
		p.secBuckets[idx]++
	} else {
		p.secBucketAt[idx] = sec
		p.secBuckets[idx] = 1
	}
	if p.secBuckets[idx] > p.maxObservedPS {
		p.maxObservedPS = p.secBuckets[idx]
	}
}

// recordLatency appends a latency sample (milliseconds) to the ring buffer.
func (p *phoneStats) recordLatency(ms float64) {
	p.latencies[p.latencyCount%maxLatencySamples] = ms
	p.latencyCount++
}

// percentiles returns p50/p95/p99 (milliseconds) of the retained latency samples, or all zeros
// if none have been recorded yet.
func (p *phoneStats) percentiles() (p50, p95, p99 float64) {
	n := p.latencyCount
	if n == 0 {
		return 0, 0, 0
	}
	if n > maxLatencySamples {
		n = maxLatencySamples
	}
	samples := make([]float64, n)
	copy(samples, p.latencies[:n])
	sort.Float64s(samples)
	pick := func(pct float64) float64 {
		idx := int(pct * float64(len(samples)-1))
		return samples[idx]
	}
	return pick(0.50), pick(0.95), pick(0.99)
}

// timeline returns the non-stale buckets from the last timelineSeconds, oldest first.
func (p *phoneStats) timeline() []TimelinePoint {
	type point struct {
		sec   int64
		count int64
	}
	var pts []point
	for i := 0; i < timelineSeconds; i++ {
		if p.secBucketAt[i] != 0 {
			pts = append(pts, point{sec: p.secBucketAt[i], count: p.secBuckets[i]})
		}
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].sec < pts[j].sec })
	out := make([]TimelinePoint, len(pts))
	for i, pt := range pts {
		out[i] = TimelinePoint{UnixSecond: pt.sec, Count: pt.count}
	}
	return out
}

// TimelinePoint is one second's request count in a phone number's timeline.
type TimelinePoint struct {
	UnixSecond int64 `json:"unix_sec"`
	Count      int64 `json:"count"`
}

// LatencyStats is p50/p95/p99 in milliseconds.
type LatencyStats struct {
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
	P99 float64 `json:"p99_ms"`
}

// PhoneStatsSnapshot is one phone_number_id's stats, as reported by GET /_control/stats.
type PhoneStatsSnapshot struct {
	TotalRequests            int64            `json:"total_requests"`
	Successes                int64            `json:"successes"`
	ErrorsByCode             map[string]int64 `json:"errors_by_code"`
	MaxObservedMsgsPerSecond int64            `json:"max_observed_msgs_per_second"`
	TimelineLast600s         []TimelinePoint  `json:"timeline_last_600s"`
	DistinctRecipients       int              `json:"distinct_recipients"`
	DistinctRecipientsByDay  map[string]int   `json:"distinct_recipients_by_day"`
	DuplicateRetries         int64            `json:"duplicate_wamidless_retries"`
	Latency                  LatencyStats     `json:"latency"`
}

// GlobalStatsSnapshot is the cross-phone-number totals.
type GlobalStatsSnapshot struct {
	TotalRequests int64            `json:"total_requests"`
	Successes     int64            `json:"successes"`
	ErrorsByCode  map[string]int64 `json:"errors_by_code"`
}

// StatsSnapshot is the full GET /_control/stats response.
type StatsSnapshot struct {
	Global       GlobalStatsSnapshot           `json:"global"`
	PhoneNumbers map[string]PhoneStatsSnapshot `json:"phone_numbers"`
}

// Stats accumulates the server's counters: per-phone_number_id totals,
// errors-by-code, throughput timeline, distinct recipients (overall and per UTC day),
// duplicate-retry detection, and latency percentiles, plus global totals.
//
// A single mutex guards all of it rather than one per phone_number_id. For a local
// load-testing tool this is the right trade-off: it keeps every method trivially race-free and
// the accounting exactly consistent (e.g. bumping a phone's counters and the matching global
// counters can't interleave), at the cost of serializing stats updates across phone numbers
// under very high concurrency. If that ever shows up as the bottleneck in a real load test,
// sharding phoneStats by phone_number_id (already keyed that way) is the natural next step.
type Stats struct {
	mu sync.Mutex

	perPhone map[string]*phoneStats

	globalTotal    int64
	globalSuccess  int64
	globalErrorsBy map[string]int64
}

func newStats() *Stats {
	return &Stats{
		perPhone:       make(map[string]*phoneStats),
		globalErrorsBy: make(map[string]int64),
	}
}

// phone returns (creating if needed) the phoneStats for id. Caller must hold s.mu.
// maxTrackedPhones caps distinct phone_number_ids with their own stats; further ids share the
// overflowPhoneID bucket so random ids cannot grow memory without bound.
const maxTrackedPhones = 10000

// overflowPhoneID collects stats for phone_number_ids beyond maxTrackedPhones.
const overflowPhoneID = "_overflow"

// maxTrackedRecipients caps each phone's distinct-recipient and duplicate-detection sets.
// Past it, distinct_recipients stops growing and stale duplicate keys are pruned.
const maxTrackedRecipients = 1000000

func (s *Stats) phone(id string) *phoneStats {
	if _, ok := s.perPhone[id]; !ok && len(s.perPhone) >= maxTrackedPhones {
		id = overflowPhoneID
	}
	p, ok := s.perPhone[id]
	if !ok {
		p = newPhoneStats()
		s.perPhone[id] = p
	}
	return p
}

// recordRequest counts one inbound /messages call for phoneNumberID, regardless of outcome, and
// updates its throughput timeline.
func (s *Stats) recordRequest(phoneNumberID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalTotal++
	p := s.phone(phoneNumberID)
	p.totalRequests++
	p.bump(time.Now())
}

// recordSuccess records a successful send: latency and (if to is non-empty) recipient
// bookkeeping.
func (s *Stats) recordSuccess(phoneNumberID string, latency time.Duration, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalSuccess++
	p := s.phone(phoneNumberID)
	p.successes++
	p.recordLatency(float64(latency.Microseconds()) / 1000.0)
	if to != "" && len(p.recipientsAll) < maxTrackedRecipients {
		p.recipientsAll[to] = struct{}{}
	}
}

// recordError records a failed send under the given Meta error code (or fault kind, e.g.
// "hang"/"reset" for the non-HTTP-body faults).
func (s *Stats) recordError(phoneNumberID, code string, latency time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.globalErrorsBy[code]++
	p := s.phone(phoneNumberID)
	p.errorsByCode[code]++
	p.recordLatency(float64(latency.Microseconds()) / 1000.0)
}

// recipientAllowedToday enforces cfg's daily unique-recipient cap for phoneNumberID: a
// recipient already seen today is always allowed (it's not a *new* unique recipient); a new
// one is allowed only while under cfg.DailyCap, and recording it counts toward both the cap and
// the distinct-recipients-by-day stat in one step. Returns true when the cap is disabled.
func (s *Stats) recipientAllowedToday(phoneNumberID, to string, cfg FaultConfig) bool {
	if !cfg.DailyCapEnabled || cfg.DailyCap <= 0 || to == "" {
		return true
	}
	day := time.Now().UTC().Format("2006-01-02")

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.phone(phoneNumberID)
	set, ok := p.recipientsByDay[day]
	if !ok {
		for d := range p.recipientsByDay { // only today's set matters for the cap
			delete(p.recipientsByDay, d)
		}
		set = make(map[string]struct{})
		p.recipientsByDay[day] = set
	}
	if _, seen := set[to]; seen {
		return true
	}
	if len(set) >= cfg.DailyCap {
		return false
	}
	set[to] = struct{}{}
	return true
}

// checkDuplicate reports whether (phoneNumberID, to, body) was already seen within
// duplicateWindow, incrementing the duplicate counter if so, and always refreshes the
// last-seen timestamp.
func (s *Stats) checkDuplicate(phoneNumberID, to string, body []byte) bool {
	sum := sha256.Sum256(body)
	key := to + "|" + hex.EncodeToString(sum[:])
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.phone(phoneNumberID)
	last, seen := p.lastSeen[key]
	if !seen && len(p.lastSeen) >= maxTrackedRecipients {
		for k, t := range p.lastSeen {
			if now.Sub(t) >= duplicateWindow {
				delete(p.lastSeen, k)
			}
		}
		if len(p.lastSeen) >= maxTrackedRecipients {
			return false // still full of fresh keys: skip tracking this one
		}
	}
	p.lastSeen[key] = now
	if seen && now.Sub(last) < duplicateWindow {
		p.duplicateRetries++
		return true
	}
	return false
}

// reset clears every counter back to a fresh Stats (used by POST /_control/reset). Fault
// config is untouched -- reset is about counters, not configuration.
func (s *Stats) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.perPhone = make(map[string]*phoneStats)
	s.globalTotal = 0
	s.globalSuccess = 0
	s.globalErrorsBy = make(map[string]int64)
}

// snapshot builds the full GET /_control/stats response.
func (s *Stats) snapshot() StatsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := StatsSnapshot{
		Global: GlobalStatsSnapshot{
			TotalRequests: s.globalTotal,
			Successes:     s.globalSuccess,
			ErrorsByCode:  copyIntMap(s.globalErrorsBy),
		},
		PhoneNumbers: make(map[string]PhoneStatsSnapshot, len(s.perPhone)),
	}
	for id, p := range s.perPhone {
		byDay := make(map[string]int, len(p.recipientsByDay))
		for day, set := range p.recipientsByDay {
			byDay[day] = len(set)
		}
		p50, p95, p99 := p.percentiles()
		out.PhoneNumbers[id] = PhoneStatsSnapshot{
			TotalRequests:            p.totalRequests,
			Successes:                p.successes,
			ErrorsByCode:             copyIntMap(p.errorsByCode),
			MaxObservedMsgsPerSecond: p.maxObservedPS,
			TimelineLast600s:         p.timeline(),
			DistinctRecipients:       len(p.recipientsAll),
			DistinctRecipientsByDay:  byDay,
			DuplicateRetries:         p.duplicateRetries,
			Latency:                  LatencyStats{P50: p50, P95: p95, P99: p99},
		}
	}
	return out
}

func copyIntMap(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
