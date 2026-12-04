package main

import (
	"fmt"
	"testing"
	"time"
)

func TestStats_RecordRequestSuccessError_Totals(t *testing.T) {
	s := newStats()
	s.recordRequest("p1")
	s.recordRequest("p1")
	s.recordSuccess("p1", 5*time.Millisecond, "+15551234567")
	s.recordError("p1", "190", 3*time.Millisecond)

	snap := s.snapshot()
	if snap.Global.TotalRequests != 2 {
		t.Fatalf("Global.TotalRequests = %d, want 2", snap.Global.TotalRequests)
	}
	if snap.Global.Successes != 1 {
		t.Fatalf("Global.Successes = %d, want 1", snap.Global.Successes)
	}
	if snap.Global.ErrorsByCode["190"] != 1 {
		t.Fatalf("Global.ErrorsByCode[190] = %d, want 1", snap.Global.ErrorsByCode["190"])
	}

	p1 := snap.PhoneNumbers["p1"]
	if p1.TotalRequests != 2 || p1.Successes != 1 || p1.ErrorsByCode["190"] != 1 {
		t.Fatalf("p1 stats = %+v", p1)
	}
	if p1.DistinctRecipients != 1 {
		t.Fatalf("DistinctRecipients = %d, want 1", p1.DistinctRecipients)
	}
}

func TestStats_Reset_ClearsCountersOnly(t *testing.T) {
	s := newStats()
	s.recordRequest("p1")
	s.recordSuccess("p1", time.Millisecond, "+1")
	s.reset()

	snap := s.snapshot()
	if snap.Global.TotalRequests != 0 || snap.Global.Successes != 0 {
		t.Fatalf("expected zeroed global stats after reset, got %+v", snap.Global)
	}
	if len(snap.PhoneNumbers) != 0 {
		t.Fatalf("expected no phone numbers after reset, got %+v", snap.PhoneNumbers)
	}
}

func TestStats_RecipientAllowedToday_DisabledAlwaysAllows(t *testing.T) {
	s := newStats()
	cfg := FaultConfig{DailyCapEnabled: false}
	for i := 0; i < 10; i++ {
		if !s.recipientAllowedToday("p1", "recipient", cfg) {
			t.Fatal("disabled cap must always allow")
		}
	}
}

func TestStats_RecipientAllowedToday_EnforcesCapOnNewRecipientsOnly(t *testing.T) {
	s := newStats()
	cfg := FaultConfig{DailyCapEnabled: true, DailyCap: 2}

	if !s.recipientAllowedToday("p1", "a", cfg) {
		t.Fatal("1st unique recipient should be allowed under cap 2")
	}
	if !s.recipientAllowedToday("p1", "b", cfg) {
		t.Fatal("2nd unique recipient should be allowed under cap 2")
	}
	if s.recipientAllowedToday("p1", "c", cfg) {
		t.Fatal("3rd unique recipient should be rejected once the cap of 2 is reached")
	}
	// A recipient already counted today is always allowed again (not a *new* unique recipient).
	if !s.recipientAllowedToday("p1", "a", cfg) {
		t.Fatal("a recipient already seen today must remain allowed even once the cap is hit")
	}

	snap := s.snapshot()
	if got := snap.PhoneNumbers["p1"].DistinctRecipientsByDay; len(got) != 1 {
		t.Fatalf("DistinctRecipientsByDay = %v, want exactly one day", got)
	}
}

func TestStats_CheckDuplicate_SameToAndBodyWithinWindow(t *testing.T) {
	s := newStats()
	body := []byte(`{"to":"+1","type":"text","text":{"body":"hi"}}`)

	if s.checkDuplicate("p1", "+1", body) {
		t.Fatal("first occurrence must not be flagged as a duplicate")
	}
	if !s.checkDuplicate("p1", "+1", body) {
		t.Fatal("an immediate repeat of the same to+body must be flagged as a duplicate")
	}
	if s.checkDuplicate("p1", "+1", []byte(`{"different":"body"}`)) {
		t.Fatal("a different body must not be flagged as a duplicate")
	}

	snap := s.snapshot()
	if snap.PhoneNumbers["p1"].DuplicateRetries != 1 {
		t.Fatalf("DuplicateRetries = %d, want 1", snap.PhoneNumbers["p1"].DuplicateRetries)
	}
}

func TestPhoneStats_TimelineAndMaxObserved(t *testing.T) {
	p := newPhoneStats()
	now := time.Now()
	p.bump(now)
	p.bump(now)
	p.bump(now)
	p.bump(now.Add(time.Second))

	if p.maxObservedPS != 3 {
		t.Fatalf("maxObservedPS = %d, want 3", p.maxObservedPS)
	}
	tl := p.timeline()
	if len(tl) != 2 {
		t.Fatalf("timeline length = %d, want 2 distinct seconds", len(tl))
	}
	if tl[0].Count != 3 || tl[1].Count != 1 {
		t.Fatalf("timeline = %+v, want [count=3, count=1] oldest first", tl)
	}
}

func TestPhoneStats_Percentiles(t *testing.T) {
	p := newPhoneStats()
	for i := 1; i <= 100; i++ {
		p.recordLatency(float64(i))
	}
	p50, p95, p99 := p.percentiles()
	if p50 < 45 || p50 > 55 {
		t.Errorf("p50 = %v, want ~50", p50)
	}
	if p95 < 90 || p95 > 100 {
		t.Errorf("p95 = %v, want ~95", p95)
	}
	if p99 < 95 || p99 > 100 {
		t.Errorf("p99 = %v, want ~99", p99)
	}
}

func TestStatsCapsTrackedPhones(t *testing.T) {
	s := newStats()
	s.mu.Lock()
	for i := 0; i < maxTrackedPhones+5; i++ {
		s.phone(fmt.Sprintf("p%d", i))
	}
	n := len(s.perPhone)
	s.mu.Unlock()
	if n != maxTrackedPhones+1 { // tracked ids plus the overflow bucket
		t.Fatalf("tracked %d phones, want %d", n, maxTrackedPhones+1)
	}
}
