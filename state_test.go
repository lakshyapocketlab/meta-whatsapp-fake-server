package main

import "testing"

func TestParseErrorRatesJSON(t *testing.T) {
	rates, err := parseErrorRatesJSON(`{"130429":1.5,"190":0.1}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rates["130429"] != 1.5 || rates["190"] != 0.1 {
		t.Fatalf("got %v", rates)
	}

	if _, err := parseErrorRatesJSON("not json"); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
}

func TestState_PatchFault_MergesRatherThanReplaces(t *testing.T) {
	s := NewState(FaultConfig{
		Latency:             LatencyConfig{FixedMS: 10},
		ThroughputPerSecond: 80,
		ErrorRatesPct:       map[string]float64{"190": 1},
	})

	// A patch that only mentions throughput must leave latency and the existing error rate
	// untouched (encoding/json's "keep existing map entries not mentioned" merge semantics).
	got, err := s.PatchFault([]byte(`{"throughput_per_second": 40}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ThroughputPerSecond != 40 {
		t.Fatalf("ThroughputPerSecond = %d, want 40", got.ThroughputPerSecond)
	}
	if got.Latency.FixedMS != 10 {
		t.Fatalf("Latency.FixedMS = %d, want 10 (should be untouched)", got.Latency.FixedMS)
	}
	if got.ErrorRatesPct["190"] != 1 {
		t.Fatalf("ErrorRatesPct[190] = %v, want 1 (should be untouched)", got.ErrorRatesPct["190"])
	}

	// Adding a new error-rate key must not clear the existing one.
	got, err = s.PatchFault([]byte(`{"error_rates_pct": {"130429": 5}}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ErrorRatesPct["130429"] != 5 || got.ErrorRatesPct["190"] != 1 {
		t.Fatalf("ErrorRatesPct = %v, want both 130429=5 and 190=1", got.ErrorRatesPct)
	}

	if _, err := s.PatchFault([]byte(`not json`)); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
	// A failed patch must not have mutated the live config.
	if got := s.FaultConfig(); got.ThroughputPerSecond != 40 {
		t.Fatalf("ThroughputPerSecond changed after a failed patch: %d", got.ThroughputPerSecond)
	}
}

func TestDigitsOnly(t *testing.T) {
	cases := map[string]string{
		"+1 555-0100": "15550100",
		"15550009999": "15550009999",
		"":            "",
		"abc":         "",
	}
	for in, want := range cases {
		if got := digitsOnly(in); got != want {
			t.Errorf("digitsOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRandomHex_LengthAndUniqueness(t *testing.T) {
	a := randomHex(16)
	b := randomHex(16)
	if len(a) != 32 || len(b) != 32 {
		t.Fatalf("randomHex(16) lengths = %d, %d, want 32 each", len(a), len(b))
	}
	if a == b {
		t.Fatalf("two calls to randomHex produced the same value: %q", a)
	}
}
