package main

import (
	"testing"
	"time"
)

func TestRollInjectedError_EmptyConfigNeverFires(t *testing.T) {
	for i := 0; i < 1000; i++ {
		if kind := rollInjectedError(FaultConfig{}); kind != "" {
			t.Fatalf("rollInjectedError with no configured rates returned %q, want \"\"", kind)
		}
	}
}

func TestRollInjectedError_HundredPercentAlwaysFires(t *testing.T) {
	cfg := FaultConfig{ErrorRatesPct: map[string]float64{"190": 100}}
	for i := 0; i < 200; i++ {
		if kind := rollInjectedError(cfg); kind != "190" {
			t.Fatalf("rollInjectedError = %q, want \"190\" with a 100%% rate configured", kind)
		}
	}
}

func TestRollInjectedError_DistributionRoughlyMatchesConfiguredRates(t *testing.T) {
	cfg := FaultConfig{ErrorRatesPct: map[string]float64{"130429": 20, "190": 30}}
	const trials = 20000
	counts := map[string]int{}
	for i := 0; i < trials; i++ {
		counts[rollInjectedError(cfg)]++
	}

	assertNear := func(kind string, wantPct float64) {
		got := float64(counts[kind]) / float64(trials) * 100
		if got < wantPct-3 || got > wantPct+3 {
			t.Errorf("kind %q fired %.1f%% of the time, want ~%.1f%%", kind, got, wantPct)
		}
	}
	assertNear("130429", 20)
	assertNear("190", 30)
	assertNear("", 50)
}

func TestLatencyFor_GlobalAndPerNumberOverride(t *testing.T) {
	cfg := FaultConfig{
		Latency:          LatencyConfig{FixedMS: 10},
		PerNumberLatency: map[string]LatencyConfig{"special": {FixedMS: 500}},
	}
	if got := latencyFor(cfg, "any-number"); got != 10*time.Millisecond {
		t.Fatalf("latencyFor(default) = %v, want 10ms", got)
	}
	if got := latencyFor(cfg, "special"); got != 500*time.Millisecond {
		t.Fatalf("latencyFor(override) = %v, want 500ms", got)
	}
}

func TestLatencyFor_JitterStaysWithinBounds(t *testing.T) {
	cfg := FaultConfig{Latency: LatencyConfig{FixedMS: 10, JitterMS: 5}}
	for i := 0; i < 200; i++ {
		d := latencyFor(cfg, "x")
		if d < 10*time.Millisecond || d > 15*time.Millisecond {
			t.Fatalf("latencyFor with jitter = %v, want in [10ms,15ms]", d)
		}
	}
}

func TestThroughputLimiter_EnforcesSlidingWindow(t *testing.T) {
	lim := newThroughputLimiter()
	const limit = 3

	for i := 0; i < limit; i++ {
		if !lim.allow("phone1", limit) {
			t.Fatalf("call %d should be allowed (under the limit of %d)", i+1, limit)
		}
	}
	if lim.allow("phone1", limit) {
		t.Fatal("call over the limit should have been rejected")
	}
	// A different key has its own independent window.
	if !lim.allow("phone2", limit) {
		t.Fatal("a different phone number's window must be independent")
	}
}

func TestThroughputLimiter_ZeroOrNegativeMeansUnlimited(t *testing.T) {
	lim := newThroughputLimiter()
	for i := 0; i < 1000; i++ {
		if !lim.allow("phone1", 0) {
			t.Fatalf("call %d should be allowed with limit=0 (unlimited)", i)
		}
	}
}

func TestThroughputLimiter_WindowSlidesAfterOneSecond(t *testing.T) {
	lim := newThroughputLimiter()
	const limit = 1
	if !lim.allow("phone1", limit) {
		t.Fatal("first call should be allowed")
	}
	if lim.allow("phone1", limit) {
		t.Fatal("second immediate call should be rejected")
	}
	time.Sleep(1100 * time.Millisecond)
	if !lim.allow("phone1", limit) {
		t.Fatal("a call after the 1s window has elapsed should be allowed again")
	}
}
