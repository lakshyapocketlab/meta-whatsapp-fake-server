package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newTestControlServer(t *testing.T, s *State) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newControlMux(s))
	t.Cleanup(srv.Close)
	return srv
}

func TestHandleHealthz(t *testing.T) {
	srv := newTestControlServer(t, NewState(FaultConfig{}))
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestHandleStatsAndReset(t *testing.T) {
	s := NewState(FaultConfig{})
	s.stats.recordRequest("p1")
	s.stats.recordSuccess("p1", 0, "+1")
	srv := newTestControlServer(t, s)

	resp, err := http.Get(srv.URL + "/_control/stats")
	if err != nil {
		t.Fatalf("GET /_control/stats: %v", err)
	}
	var snap StatsSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	resp.Body.Close()
	if snap.Global.TotalRequests != 1 || snap.Global.Successes != 1 {
		t.Fatalf("snapshot = %+v", snap.Global)
	}

	resetResp, err := http.Post(srv.URL+"/_control/reset", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /_control/reset: %v", err)
	}
	resetResp.Body.Close()

	resp2, err := http.Get(srv.URL + "/_control/stats")
	if err != nil {
		t.Fatalf("GET /_control/stats after reset: %v", err)
	}
	defer resp2.Body.Close()
	var snap2 StatsSnapshot
	_ = json.NewDecoder(resp2.Body).Decode(&snap2)
	if snap2.Global.TotalRequests != 0 {
		t.Fatalf("TotalRequests after reset = %d, want 0", snap2.Global.TotalRequests)
	}
}

func TestHandleConfig_GetAndPatch(t *testing.T) {
	s := NewState(FaultConfig{ThroughputPerSecond: 80})
	srv := newTestControlServer(t, s)

	getResp, err := http.Get(srv.URL + "/_control/config")
	if err != nil {
		t.Fatalf("GET /_control/config: %v", err)
	}
	var cfg FaultConfig
	_ = json.NewDecoder(getResp.Body).Decode(&cfg)
	getResp.Body.Close()
	if cfg.ThroughputPerSecond != 80 {
		t.Fatalf("ThroughputPerSecond = %d, want 80", cfg.ThroughputPerSecond)
	}

	patchResp, err := http.Post(srv.URL+"/_control/config", "application/json",
		bytes.NewReader([]byte(`{"throughput_per_second": 10, "daily_recipient_cap_enabled": true}`)))
	if err != nil {
		t.Fatalf("POST /_control/config: %v", err)
	}
	var patched FaultConfig
	_ = json.NewDecoder(patchResp.Body).Decode(&patched)
	patchResp.Body.Close()
	if patched.ThroughputPerSecond != 10 || !patched.DailyCapEnabled {
		t.Fatalf("patched config = %+v", patched)
	}

	badResp, err := http.Post(srv.URL+"/_control/config", "application/json", bytes.NewReader([]byte("not json")))
	if err != nil {
		t.Fatalf("POST invalid config: %v", err)
	}
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status for invalid JSON = %d, want 400", badResp.StatusCode)
	}
}

func TestHandleWebhooksBlast_WithoutWebhookConfiguredReturns400(t *testing.T) {
	s := NewState(FaultConfig{}) // s.webhook left nil: no -webhook-url
	srv := newTestControlServer(t, s)

	resp, err := http.Post(srv.URL+"/_control/webhooks/blast", "application/json",
		bytes.NewReader([]byte(`{"count":1}`)))
	if err != nil {
		t.Fatalf("POST blast: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 when no webhook emitter is configured", resp.StatusCode)
	}
}

func TestHandleWebhooksBlast_WithWebhookConfigured(t *testing.T) {
	echoTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer echoTarget.Close()

	s := NewState(FaultConfig{})
	s.webhook = NewWebhookEmitter(echoTarget.URL, "secret", StatusCallbackConfig{})
	srv := newTestControlServer(t, s)

	resp, err := http.Post(srv.URL+"/_control/webhooks/blast", "application/json",
		bytes.NewReader([]byte(`{"count":3,"concurrency":2,"kind":"status"}`)))
	if err != nil {
		t.Fatalf("POST blast: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var result BlastResult
	_ = json.NewDecoder(resp.Body).Decode(&result)
	if result.Sent != 3 {
		t.Fatalf("Sent = %d, want 3", result.Sent)
	}
}
