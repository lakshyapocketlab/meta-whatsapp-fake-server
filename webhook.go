package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"
)

// StatusCallbackConfig controls the automatic sent->delivered->read status webhooks fired after
// each successful send. Every delay is measured from the send itself (not chained one after
// another), so e.g. ReadDelay=4s means the "read" callback fires 4s after the send regardless
// of when "sent"/"delivered" fired.
type StatusCallbackConfig struct {
	Enabled        bool
	SentDelay      time.Duration
	DeliveredDelay time.Duration
	ReadDelay      time.Duration
}

// WebhookEmitter POSTs Meta-shaped, HMAC-signed webhook payloads at the webhook
// endpoint of the application under test, signed the way Meta signs them: the signature is
// hex(HMAC-SHA256(rawBody, appSecret)), sent as "X-Hub-Signature-256: sha256=<hex>".
type WebhookEmitter struct {
	url        string
	appSecret  string
	httpClient *http.Client
	statusCfg  StatusCallbackConfig

	// wabaID is the synthetic entry.id every payload carries. It doesn't need to match a real
	// WABA; receivers typically route on value.metadata.phone_number_id instead.
	wabaID string
	// displayPhoneNumber is the synthetic metadata.display_phone_number carried on every
	// payload; Meta always sends both fields.
	displayPhoneNumber string
}

// NewWebhookEmitter builds an emitter targeting webhookURL, signing with appSecret.
func NewWebhookEmitter(webhookURL, appSecret string, statusCfg StatusCallbackConfig) *WebhookEmitter {
	return &WebhookEmitter{
		url:                webhookURL,
		appSecret:          appSecret,
		httpClient:         &http.Client{Timeout: 10 * time.Second},
		statusCfg:          statusCfg,
		wabaID:             "meta-whatsapp-fake-server-waba",
		displayPhoneNumber: "15550001000",
	}
}

// sign returns "sha256=<hex hmac>" over body, as Meta's X-Hub-Signature-256 header.
func (e *WebhookEmitter) sign(body []byte) string {
	mac := hmac.New(sha256.New, []byte(e.appSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// post sends one webhook payload and returns the HTTP status and latency observed. When
// invalidSignature is true, the header is replaced with a random-but-correctly-shaped
// signature, so the receiver's signature check is expected to reject it with 401 -- used to test that
// path deliberately (see the blast endpoint's invalid_signature_pct).
func (e *WebhookEmitter) post(body []byte, invalidSignature bool) (status int, latency time.Duration, err error) {
	req, err := http.NewRequest(http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	sig := e.sign(body)
	if invalidSignature {
		sig = "sha256=" + randomHex(32)
	}
	req.Header.Set("X-Hub-Signature-256", sig)

	start := time.Now()
	resp, err := e.httpClient.Do(req)
	latency = time.Since(start)
	if err != nil {
		return 0, latency, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, latency, nil
}

// buildStatusPayload wraps one or more statuses (all for the same phone_number_id) into a full
// webhook envelope, matching entry[].changes[].value.statuses[] with metadata.phone_number_id, as Meta sends status updates.
func (e *WebhookEmitter) buildStatusPayload(phoneNumberID string, statuses []WebhookStatus) []byte {
	payload := WebhookPayload{
		Object: "whatsapp_business_account",
		Entry: []WebhookEntry{{
			ID:   e.wabaID,
			Time: time.Now().Unix(),
			Changes: []WebhookChange{{
				Field: "messages",
				Value: WebhookValue{
					MessagingProduct: "whatsapp",
					Metadata:         WebhookMetadata{DisplayPhoneNumber: e.displayPhoneNumber, PhoneNumberID: phoneNumberID},
					Statuses:         statuses,
				},
			}},
		}},
	}
	b, _ := json.Marshal(payload)
	return b
}

// oneStatus builds a single WebhookStatus for wamid/to/status.
func (e *WebhookEmitter) oneStatus(wamid, to, status string) WebhookStatus {
	return WebhookStatus{
		ID:          wamid,
		Status:      status,
		Timestamp:   strconv.FormatInt(time.Now().Unix(), 10),
		RecipientID: digitsOnly(to),
	}
}

// buildMessagePayload builds a webhook envelope for one inbound customer text message, as a
// load test's "message" blast kind simulates.
func (e *WebhookEmitter) buildMessagePayload(phoneNumberID, from string) []byte {
	waID := digitsOnly(from)
	payload := WebhookPayload{
		Object: "whatsapp_business_account",
		Entry: []WebhookEntry{{
			ID:   e.wabaID,
			Time: time.Now().Unix(),
			Changes: []WebhookChange{{
				Field: "messages",
				Value: WebhookValue{
					MessagingProduct: "whatsapp",
					Metadata:         WebhookMetadata{DisplayPhoneNumber: e.displayPhoneNumber, PhoneNumberID: phoneNumberID},
					Contacts:         []WebhookContact{{Profile: WebhookProfile{Name: "Test Customer"}, WaID: waID}},
					Messages: []WebhookMessage{{
						From:      waID,
						ID:        "wamid." + randomHex(16),
						Timestamp: strconv.FormatInt(time.Now().Unix(), 10),
						Type:      "text",
						Text:      &WebhookText{Body: "Load test inbound message " + randomHex(4)},
					}},
				},
			}},
		}},
	}
	b, _ := json.Marshal(payload)
	return b
}

// MaybeEmitStatusSequence fires the configured sent/delivered/read status callbacks for a
// just-sent message, each on its own timer (see StatusCallbackConfig's doc comment). A nil
// receiver or disabled config is a silent no-op, so callers don't need to check e != nil AND
// e.statusCfg.Enabled separately.
func (e *WebhookEmitter) MaybeEmitStatusSequence(phoneNumberID, wamid, to string) {
	if e == nil || !e.statusCfg.Enabled {
		return
	}
	fire := func(status string, delay time.Duration) {
		go func() {
			if delay > 0 {
				time.Sleep(delay)
			}
			body := e.buildStatusPayload(phoneNumberID, []WebhookStatus{e.oneStatus(wamid, to, status)})
			_, _, _ = e.post(body, false)
		}()
	}
	fire("sent", e.statusCfg.SentDelay)
	fire("delivered", e.statusCfg.DeliveredDelay)
	fire("read", e.statusCfg.ReadDelay)
}

// BlastRequest is the body of POST /_control/webhooks/blast.
type BlastRequest struct {
	Count               int      `json:"count"`
	Concurrency         int      `json:"concurrency"`
	Kind                string   `json:"kind"` // "status" | "message" | "mixed"
	PhoneNumberID       string   `json:"phone_number_id"`
	Wamids              []string `json:"wamids,omitempty"`
	InvalidSignaturePct float64  `json:"invalid_signature_pct"`
	DuplicatePct        float64  `json:"duplicate_pct"`
	BatchSize           int      `json:"batch_size"`
}

// BlastResult is the response of POST /_control/webhooks/blast: how many webhook POSTs were
// sent (including duplicates fired by duplicate_pct) and their outcome.
type BlastResult struct {
	Sent          int            `json:"sent"`
	CountsByHTTP  map[string]int `json:"counts_by_http_status"` // e.g. "200":950, "401":50; "transport_error" for a failed Do()
	LatencyMillis LatencyStats   `json:"latency"`
}

// statusRotation is the set of statuses cycled through when a blast batch asks for more than
// one status per payload.
var statusRotation = []string{"sent", "delivered", "read"}

// Blast fires req.Count webhook payloads (req.Concurrency at a time) and reports outcomes.
// ErrEmitterNotConfigured is returned when no -webhook-url was given at startup.
func (e *WebhookEmitter) Blast(req BlastRequest) (BlastResult, error) {
	if e == nil {
		return BlastResult{}, ErrEmitterNotConfigured
	}
	if req.Count > maxBlastCount || req.Concurrency > maxBlastConcurrency || req.BatchSize > maxBlastBatchSize {
		return BlastResult{}, ErrBlastTooLarge
	}
	if req.Count <= 0 {
		req.Count = 1
	}
	if req.Concurrency <= 0 {
		req.Concurrency = 1
	}
	if req.BatchSize <= 0 {
		req.BatchSize = 1
	}
	if req.PhoneNumberID == "" {
		req.PhoneNumberID = "15550001000"
	}

	var (
		mu        sync.Mutex
		counts    = map[string]int{}
		latencies []float64
		wg        sync.WaitGroup
	)
	sem := make(chan struct{}, req.Concurrency)

	record := func(status int, latency time.Duration, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			counts["transport_error"]++
		} else {
			counts[strconv.Itoa(status)]++
		}
		latencies = append(latencies, float64(latency.Microseconds())/1000.0)
	}

	send := func(i int) {
		kind := req.Kind
		if kind == "mixed" {
			if rand.Intn(2) == 0 { //nolint:gosec // load-test traffic shaping
				kind = "status"
			} else {
				kind = "message"
			}
		}

		var body []byte
		switch kind {
		case "message":
			body = e.buildMessagePayload(req.PhoneNumberID, syntheticRecipient(i))
		default:
			wamid := pickWamid(req.Wamids, i)
			statuses := make([]WebhookStatus, 0, req.BatchSize)
			for b := 0; b < req.BatchSize; b++ {
				statuses = append(statuses, e.oneStatus(wamid, syntheticRecipient(i), statusRotation[b%len(statusRotation)]))
			}
			body = e.buildStatusPayload(req.PhoneNumberID, statuses)
		}

		invalidSig := req.InvalidSignaturePct > 0 && rand.Float64()*100 < req.InvalidSignaturePct //nolint:gosec // load-test fault injection
		status, latency, err := e.post(body, invalidSig)
		record(status, latency, err)

		if req.DuplicatePct > 0 && rand.Float64()*100 < req.DuplicatePct { //nolint:gosec // load-test fault injection
			status2, latency2, err2 := e.post(body, invalidSig)
			record(status2, latency2, err2)
		}
	}

	for i := 0; i < req.Count; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			send(i)
		}(i)
	}
	wg.Wait()

	sort.Float64s(latencies)
	pick := func(pct float64) float64 {
		if len(latencies) == 0 {
			return 0
		}
		idx := int(pct * float64(len(latencies)-1))
		return latencies[idx]
	}
	return BlastResult{
		Sent:          len(latencies),
		CountsByHTTP:  counts,
		LatencyMillis: LatencyStats{P50: pick(0.50), P95: pick(0.95), P99: pick(0.99)},
	}, nil
}

// ErrEmitterNotConfigured is returned by Blast (and surfaced as a 400 by control.go) when the
// server was started without -webhook-url, so there is nowhere to send webhooks.
// Blast limits, so one control request cannot tie up the server or flood the receiver
// indefinitely.
const (
	maxBlastCount       = 1000000
	maxBlastConcurrency = 1000
	maxBlastBatchSize   = 1000
)

// ErrBlastTooLarge is returned by Blast (a 400 from control.go) when a limit is exceeded.
var ErrBlastTooLarge = fmt.Errorf("blast too large: count <= %d, concurrency <= %d, batch_size <= %d", maxBlastCount, maxBlastConcurrency, maxBlastBatchSize)

var ErrEmitterNotConfigured = errors.New("meta-whatsapp-fake-server: webhook emitter not configured; start with -webhook-url")

// pickWamid returns wamids[i % len(wamids)] when wamids is non-empty, otherwise a fresh
// synthetic one -- letting a blast either target specific in-flight messages or just generate
// plausible traffic.
func pickWamid(wamids []string, i int) string {
	if len(wamids) == 0 {
		return "wamid." + randomHex(16)
	}
	return wamids[i%len(wamids)]
}

// syntheticRecipient returns a plausible, distinct E.164-ish number for blast traffic that
// doesn't target a specific real recipient.
func syntheticRecipient(i int) string {
	return "+1555" + padLeft(strconv.Itoa(1000000+i%9000000), 7)
}

func padLeft(s string, n int) string {
	for len(s) < n {
		s = "0" + s
	}
	return s
}
