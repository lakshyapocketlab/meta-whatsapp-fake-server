package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// verifyHubSignature checks X-Hub-Signature-256 the way Meta's docs tell receivers to:
// HMAC-SHA256 of the raw body keyed by the app secret, hex-encoded, prefixed "sha256=".
// It is written independently of sign() so the test doesn't just compare sign() to itself.
func verifyHubSignature(secret string, body []byte, header string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(header))
}

// newRealHMACServer stands up a receiver that rejects any body whose signature doesn't
// verify, and records every body that did.
func newRealHMACServer(t *testing.T, secret string) (*httptest.Server, *sync.Mutex, *[][]byte) {
	t.Helper()
	var mu sync.Mutex
	var received [][]byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !verifyHubSignature(secret, body, r.Header.Get("X-Hub-Signature-256")) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		received = append(received, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"received"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &mu, &received
}

func TestWebhookEmitter_SignatureAcceptedByRealHMACMiddleware(t *testing.T) {
	srv, mu, received := newRealHMACServer(t, "shh-secret")
	emitter := NewWebhookEmitter(srv.URL+"/webhook", "shh-secret", StatusCallbackConfig{})

	body := []byte(`{"object":"whatsapp_business_account","entry":[]}`)
	status, _, err := emitter.post(body, false)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a standard Meta signature check should accept it)", status)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*received) != 1 || string((*received)[0]) != string(body) {
		t.Fatalf("received = %v, want exactly the body we sent", *received)
	}
}

func TestWebhookEmitter_InvalidSignatureRejectedByRealHMACMiddleware(t *testing.T) {
	srv, _, _ := newRealHMACServer(t, "shh-secret")
	emitter := NewWebhookEmitter(srv.URL+"/webhook", "shh-secret", StatusCallbackConfig{})

	status, _, err := emitter.post([]byte(`{"object":"whatsapp_business_account"}`), true)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for a bad signature", status)
	}
}

func TestWebhookEmitter_WrongAppSecretRejected(t *testing.T) {
	srv, _, _ := newRealHMACServer(t, "real-secret")
	emitter := NewWebhookEmitter(srv.URL+"/webhook", "wrong-secret", StatusCallbackConfig{})

	status, _, err := emitter.post([]byte(`{"object":"whatsapp_business_account"}`), false)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 when the emitter signs with the wrong secret", status)
	}
}

func TestMaybeEmitStatusSequence_FiresSentDeliveredRead(t *testing.T) {
	srv, mu, received := newRealHMACServer(t, "secret")
	emitter := NewWebhookEmitter(srv.URL+"/webhook", "secret", StatusCallbackConfig{
		Enabled:        true,
		SentDelay:      0,
		DeliveredDelay: 10 * time.Millisecond,
		ReadDelay:      20 * time.Millisecond,
	})

	emitter.MaybeEmitStatusSequence("1234567890", "wamid.abc", "+15551234567")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*received)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*received) != 3 {
		t.Fatalf("received %d webhook posts, want 3 (sent, delivered, read)", len(*received))
	}
	gotStatuses := map[string]bool{}
	for _, body := range *received {
		var payload struct {
			Entry []struct {
				Changes []struct {
					Value struct {
						Metadata struct {
							PhoneNumberID string `json:"phone_number_id"`
						} `json:"metadata"`
						Statuses []struct {
							ID     string `json:"id"`
							Status string `json:"status"`
						} `json:"statuses"`
					} `json:"value"`
				} `json:"changes"`
			} `json:"entry"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("unmarshal webhook body: %v", err)
		}
		if len(payload.Entry) != 1 || len(payload.Entry[0].Changes) != 1 || len(payload.Entry[0].Changes[0].Value.Statuses) != 1 {
			t.Fatalf("unexpected payload shape: %s", body)
		}
		status := payload.Entry[0].Changes[0].Value.Statuses[0]
		if status.ID != "wamid.abc" {
			t.Errorf("status.ID = %q, want wamid.abc", status.ID)
		}
		if got := payload.Entry[0].Changes[0].Value.Metadata.PhoneNumberID; got != "1234567890" {
			t.Errorf("metadata.phone_number_id = %q, want 1234567890", got)
		}
		gotStatuses[status.Status] = true
	}
	for _, want := range []string{"sent", "delivered", "read"} {
		if !gotStatuses[want] {
			t.Errorf("missing status %q among received callbacks: %v", want, gotStatuses)
		}
	}
}

func TestMaybeEmitStatusSequence_NilReceiverAndDisabledAreNoops(t *testing.T) {
	var nilEmitter *WebhookEmitter
	nilEmitter.MaybeEmitStatusSequence("p", "wamid.x", "+1") // must not panic

	disabled := NewWebhookEmitter("http://unused.invalid", "secret", StatusCallbackConfig{Enabled: false})
	disabled.MaybeEmitStatusSequence("p", "wamid.x", "+1") // must not panic or attempt a POST
}

func TestBlast_SendsCountRequestsAndReportsOutcomes(t *testing.T) {
	srv, mu, received := newRealHMACServer(t, "secret")
	emitter := NewWebhookEmitter(srv.URL+"/webhook", "secret", StatusCallbackConfig{})

	result, err := emitter.Blast(BlastRequest{Count: 10, Concurrency: 4, Kind: "status", PhoneNumberID: "p1", BatchSize: 2})
	if err != nil {
		t.Fatalf("Blast: %v", err)
	}
	if result.Sent != 10 {
		t.Fatalf("Sent = %d, want 10", result.Sent)
	}
	if result.CountsByHTTP["200"] != 10 {
		t.Fatalf("CountsByHTTP = %+v, want all 10 as 200", result.CountsByHTTP)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*received) != 10 {
		t.Fatalf("server received %d webhook posts, want 10", len(*received))
	}
}

func TestBlast_InvalidSignaturePctProducesSomeRejections(t *testing.T) {
	srv, _, _ := newRealHMACServer(t, "secret")
	emitter := NewWebhookEmitter(srv.URL+"/webhook", "secret", StatusCallbackConfig{})

	result, err := emitter.Blast(BlastRequest{Count: 50, Concurrency: 8, Kind: "status", InvalidSignaturePct: 100})
	if err != nil {
		t.Fatalf("Blast: %v", err)
	}
	if result.CountsByHTTP["401"] != 50 {
		t.Fatalf("CountsByHTTP = %+v, want all 50 rejected as 401 with invalid_signature_pct=100", result.CountsByHTTP)
	}
}

func TestBlast_DuplicatePctSendsExtraRequests(t *testing.T) {
	srv, _, _ := newRealHMACServer(t, "secret")
	emitter := NewWebhookEmitter(srv.URL+"/webhook", "secret", StatusCallbackConfig{})

	result, err := emitter.Blast(BlastRequest{Count: 10, Concurrency: 4, Kind: "message", DuplicatePct: 100})
	if err != nil {
		t.Fatalf("Blast: %v", err)
	}
	if result.Sent != 20 {
		t.Fatalf("Sent = %d, want 20 (10 originals + 10 duplicates at duplicate_pct=100)", result.Sent)
	}
}

func TestBlast_NilEmitterReturnsConfigError(t *testing.T) {
	var emitter *WebhookEmitter
	_, err := emitter.Blast(BlastRequest{Count: 1})
	if !errors.Is(err, ErrEmitterNotConfigured) {
		t.Fatalf("err = %v, want ErrEmitterNotConfigured", err)
	}
}

func TestBlastRejectsOversizedRequests(t *testing.T) {
	e := NewWebhookEmitter("http://127.0.0.1:1/", "secret", StatusCallbackConfig{})
	for _, req := range []BlastRequest{
		{Count: maxBlastCount + 1},
		{Count: 1, Concurrency: maxBlastConcurrency + 1},
		{Count: 1, BatchSize: maxBlastBatchSize + 1},
	} {
		if _, err := e.Blast(req); !errors.Is(err, ErrBlastTooLarge) {
			t.Errorf("Blast(%+v) err = %v, want ErrBlastTooLarge", req, err)
		}
	}
}
