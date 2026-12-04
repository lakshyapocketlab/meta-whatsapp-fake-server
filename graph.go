package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- Meta-shaped error responses -----------------------------------------------------------

// writeMetaError writes Meta's real error envelope: {"error":{"message","type","code",
// "error_subcode","fbtrace_id"}} (error_subcode omitted when 0). errType defaults to
// "OAuthException", which is what Meta uses for the large majority of Graph API errors
// (including plenty that have nothing to do with OAuth).
func writeMetaError(w http.ResponseWriter, status, code, subcode int, message string) {
	body := map[string]interface{}{
		"message":    message,
		"type":       "OAuthException",
		"code":       code,
		"fbtrace_id": newTraceID(),
	}
	if subcode != 0 {
		body["error_subcode"] = subcode
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": body})
}

// resetConnection hijacks the connection and closes it with SO_LINGER=0, which makes the
// kernel send a TCP RST instead of a normal FIN -- simulating a hard connection reset rather
// than a clean close or an HTTP error response.
func resetConnection(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetLinger(0)
	}
	_ = conn.Close()
}

// writeJSON is the canned-response helper for the non-fault-injectable, always-succeed
// endpoints (onboarding, media, templates, ...).
func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// injectFaultResponse writes the response for one rolled error kind (see errorKindOrder) and
// records it in stats. elapsed is the latency already spent before the fault was rolled, so
// stats' latency percentiles include injected-latency time even on a faulted call.
func injectFaultResponse(w http.ResponseWriter, r *http.Request, stats *Stats, kind, phoneNumberID string, elapsed time.Duration) {
	switch kind {
	case "hang":
		// Accept the connection, never respond: hold until the client gives up (its own
		// timeout cancels the request context) or the server shuts down.
		stats.recordError(phoneNumberID, "hang", elapsed)
		<-r.Context().Done()
	case "reset":
		stats.recordError(phoneNumberID, "reset", elapsed)
		resetConnection(w)
	case "500":
		writeMetaError(w, http.StatusInternalServerError, 2, 0, "An unknown error occurred")
		stats.recordError(phoneNumberID, "500", elapsed)
	case "503":
		w.Header().Set("Retry-After", "1")
		writeMetaError(w, http.StatusServiceUnavailable, 2, 0, "Service temporarily unavailable, please try again later")
		stats.recordError(phoneNumberID, "503", elapsed)
	case "190":
		writeMetaError(w, http.StatusUnauthorized, 190, 0, "Error validating access token: Session has expired")
		stats.recordError(phoneNumberID, "190", elapsed)
	case "100":
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) Invalid parameter")
		stats.recordError(phoneNumberID, "100", elapsed)
	case "130429":
		writeMetaError(w, http.StatusBadRequest, 130429, 0, "(#130429) Rate limit hit: message throughput exceeded")
		stats.recordError(phoneNumberID, "130429", elapsed)
	case "131048":
		writeMetaError(w, http.StatusBadRequest, 131048, 2494055, "(#131048) Spam rate limit hit")
		stats.recordError(phoneNumberID, "131048", elapsed)
	case "131056":
		writeMetaError(w, http.StatusBadRequest, 131056, 2494056, "(#131056) (Business Account, Consumer Account) pair rate limit hit")
		stats.recordError(phoneNumberID, "131056", elapsed)
	case "131026":
		writeMetaError(w, http.StatusBadRequest, 131026, 0, "(#131026) Message undeliverable")
		stats.recordError(phoneNumberID, "131026", elapsed)
	}
}

// sleepOrDone waits for d, returning false early (without having slept the full duration) if
// the request is cancelled first -- so injected latency never holds a connection open past the
// client's own timeout/disconnect.
func sleepOrDone(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

// ---- Templates ------------------------------------------------------------------------------

// templateRecord is one stored message template, keyed by the synthetic id CreateMessageTemplate
// returns.
type templateRecord struct {
	id       string
	wabaID   string
	name     string
	category string
	raw      json.RawMessage // the full object as GET .../{template_id} would return it
}

// templateStore is an in-memory WABA template catalog backing POST/GET/DELETE
// .../message_templates and GET .../{template_id}, good enough to exercise the real API's
// template sync/create/delete flows without a real WABA.
type templateStore struct {
	mu     sync.Mutex
	seq    int
	byID   map[string]*templateRecord
	byWaba map[string][]string // wabaID -> template ids, insertion order (oldest first)
}

func newTemplateStore() *templateStore {
	return &templateStore{byID: make(map[string]*templateRecord), byWaba: make(map[string][]string)}
}

// create stores a new template from a CreateMessageTemplate-shaped body and returns Meta's
// {id, status, category} response.
func (t *templateStore) create(wabaID string, body []byte) ([]byte, error) {
	var req struct {
		Name       string          `json:"name"`
		Language   string          `json:"language"`
		Category   string          `json:"category"`
		Components json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}

	t.mu.Lock()
	t.seq++
	id := fmt.Sprintf("mocktpl_%d", t.seq)
	t.mu.Unlock()

	raw, _ := json.Marshal(map[string]interface{}{
		"id":         id,
		"name":       req.Name,
		"language":   req.Language,
		"status":     "PENDING",
		"category":   req.Category,
		"components": json.RawMessage(nonEmptyOr(req.Components, []byte("[]"))),
	})

	rec := &templateRecord{id: id, wabaID: wabaID, name: req.Name, category: req.Category, raw: raw}
	t.mu.Lock()
	t.byID[id] = rec
	t.byWaba[wabaID] = append(t.byWaba[wabaID], id)
	t.evictLocked()
	t.mu.Unlock()

	resp, _ := json.Marshal(map[string]string{"id": id, "status": "PENDING", "category": req.Category})
	return resp, nil
}

func nonEmptyOr(v json.RawMessage, def []byte) []byte {
	if len(v) == 0 {
		return def
	}
	return v
}

// get returns the stored raw template object for id, if any.
// evictLocked drops the oldest template once more than maxStoredRecords exist, so a client
// creating templates in a loop cannot grow memory without bound. Caller holds t.mu.
func (t *templateStore) evictLocked() {
	if len(t.byID) <= maxStoredRecords {
		return
	}
	old := fmt.Sprintf("mocktpl_%d", t.seq-maxStoredRecords)
	rec, ok := t.byID[old]
	if !ok {
		return
	}
	delete(t.byID, old)
	ids := t.byWaba[rec.wabaID]
	for i, id := range ids {
		if id == old {
			t.byWaba[rec.wabaID] = append(ids[:i:i], ids[i+1:]...)
			break
		}
	}
	if len(t.byWaba[rec.wabaID]) == 0 {
		delete(t.byWaba, rec.wabaID)
	}
}

func (t *templateStore) get(id string) (json.RawMessage, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.byID[id]
	if !ok {
		return nil, false
	}
	return rec.raw, true
}

// list returns up to limit templates of wabaID starting after the cursor after (an index into
// insertion order, as a decimal string; "" means from the start), and the cursor to pass as
// after for the next page ("" when this was the last page).
func (t *templateStore) list(wabaID string, limit int, after string) ([]json.RawMessage, string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	ids := t.byWaba[wabaID]
	start := 0
	if after != "" {
		if n, err := strconv.Atoi(after); err == nil && n >= 0 {
			start = n
		}
	}
	if start > len(ids) {
		start = len(ids)
	}
	end := start + limit
	if end > len(ids) {
		end = len(ids)
	}

	page := make([]json.RawMessage, 0, end-start)
	for _, id := range ids[start:end] {
		if rec, ok := t.byID[id]; ok {
			page = append(page, rec.raw)
		}
	}
	next := ""
	if end < len(ids) {
		next = strconv.Itoa(end)
	}
	return page, next
}

// deleteByName removes every template of wabaID named name; if hsmID is non-empty, only the
// one whose id matches hsmID is removed.
func (t *templateStore) deleteByName(wabaID, name, hsmID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	ids := t.byWaba[wabaID]
	kept := ids[:0]
	deleted := false
	for _, id := range ids {
		rec, ok := t.byID[id]
		if ok && rec.name == name && (hsmID == "" || rec.id == hsmID) {
			delete(t.byID, id)
			deleted = true
			continue
		}
		kept = append(kept, id)
	}
	t.byWaba[wabaID] = kept
	return deleted
}

// editByID merges patch's top-level fields onto a stored template's raw object (e.g. status)
// and reports whether id was found. It round-trips through the raw JSON so unrelated fields
// are preserved.
func (t *templateStore) editByID(id string, patch []byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.byID[id]
	if !ok {
		return false
	}
	var current map[string]interface{}
	_ = json.Unmarshal(rec.raw, &current)
	var edits map[string]interface{}
	if err := json.Unmarshal(patch, &edits); err == nil {
		for k, v := range edits {
			current[k] = v
		}
	}
	rec.raw, _ = json.Marshal(current)
	return true
}

// ---- Media ----------------------------------------------------------------------------------

type mediaRecord struct {
	id       string
	mimeType string
	sizeSHA  string
	fileSize int
}

// mediaStore backs POST .../media (regular upload) and the resumable-upload pair, plus GET
// .../{media_id}, which the real API calls via ForwardToMetaGraph to resolve a media URL.
type mediaStore struct {
	mu   sync.Mutex
	seq  int
	byID map[string]*mediaRecord
}

func newMediaStore() *mediaStore {
	return &mediaStore{byID: make(map[string]*mediaRecord)}
}

func (m *mediaStore) create(mimeType string, size int) *mediaRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	rec := &mediaRecord{id: fmt.Sprintf("mockmedia_%d", m.seq), mimeType: mimeType, fileSize: size, sizeSHA: randomHex(32)}
	m.byID[rec.id] = rec
	delete(m.byID, fmt.Sprintf("mockmedia_%d", m.seq-maxStoredRecords))
	return rec
}

func (m *mediaStore) get(id string) (*mediaRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byID[id]
	return rec, ok
}

// uploadSessionStore backs the two-step Resumable Upload API (UploadMediaResumable): step 1
// opens a session (id like "upload:123"), step 2 posts the file to that session id and gets
// back a header_handle.
type uploadSessionStore struct {
	mu   sync.Mutex
	seq  int
	open map[string]bool
}

func newUploadSessionStore() *uploadSessionStore {
	return &uploadSessionStore{open: make(map[string]bool)}
}

func (u *uploadSessionStore) open2(_ string, _ int, _ string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.seq++
	id := fmt.Sprintf("upload:%d", u.seq)
	u.open[id] = true
	delete(u.open, fmt.Sprintf("upload:%d", u.seq-maxStoredRecords))
	return id
}

func (u *uploadSessionStore) isOpen(id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.open[id]
}

// ---- Graph mux --------------------------------------------------------------------------------

// newGraphMux builds the Graph-API-shaped surface: every path is "/{version}/..." for any
// version string, so any API version a client is pinned to works.
func newGraphMux(s *State) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{version}/oauth/access_token", s.handleOAuthToken)
	mux.HandleFunc("POST /{version}/{id}/subscribed_apps", s.handleSubscribedApps)
	mux.HandleFunc("POST /{version}/{id}/register", s.handleRegister)
	mux.HandleFunc("POST /{version}/{id}/deregister", s.handleDeregister)
	mux.HandleFunc("POST /{version}/{id}/smb_app_data", s.handleSmbAppData)
	mux.HandleFunc("POST /{version}/{id}/media", s.handleMediaUpload)
	mux.HandleFunc("POST /{version}/{id}/uploads", s.handleResumableStart)
	mux.HandleFunc("POST /{version}/{id}/messages", s.handleSendMessage)
	mux.HandleFunc("POST /{version}/{id}/message_templates", s.handleCreateTemplate)
	mux.HandleFunc("GET /{version}/{id}/message_templates", s.handleListTemplates)
	mux.HandleFunc("DELETE /{version}/{id}/message_templates", s.handleDeleteTemplate)
	mux.HandleFunc("POST /{version}/{id}/request_code", s.handleAllowlistedProxyOK)
	mux.HandleFunc("POST /{version}/{id}/verify_code", s.handleAllowlistedProxyOK)
	mux.HandleFunc("POST /{version}/{id}", s.handlePostByID) // resumable upload step 2, or template edit
	mux.HandleFunc("GET /{version}/{id}", s.handleGetByID)   // generic node fetch (WABA/phone/template/media)

	// Catch-all: a pattern of exactly "/" matches any path that no more specific pattern
	// matched (per net/http's ServeMux docs, a pattern ending in "/" matches everything with
	// it as a prefix), taking lowest priority under every pattern above. Unknown routes get a
	// Meta-style 404 error and are counted in stats.
	mux.HandleFunc("/", s.handleUnknownRoute)

	return mux
}

// handleUnknownRoute answers any request that matched no other registered pattern.
func (s *State) handleUnknownRoute(w http.ResponseWriter, r *http.Request) {
	s.stats.recordError("unknown", "404", 0)
	writeMetaError(w, http.StatusNotFound, 100, 0, fmt.Sprintf("Unsupported %s request. Path %q does not exist.", r.Method, r.URL.Path))
}

// ---- Handlers ---------------------------------------------------------------------------------

func (s *State) handleOAuthToken(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]interface{}{
		"access_token": "MOCK_TOKEN_" + randomHex(16),
		"token_type":   "bearer",
		"expires_in":   5183944,
	})
}

func (s *State) handleSubscribedApps(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]bool{"success": true})
}

func (s *State) handleRegister(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]bool{"success": true})
}

func (s *State) handleDeregister(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]bool{"success": true})
}

func (s *State) handleSmbAppData(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]interface{}{
		"messaging_product": "whatsapp",
		"request_id":        randomHex(12),
	})
}

func (s *State) handleAllowlistedProxyOK(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]bool{"success": true})
}

// maxMediaUploadBytes bounds a single POST .../media request body, matching the real API's own
// MEDIA_UPLOAD_MAX_BYTES-style backstop -- a mock server for load testing has no reason to
// accept an unbounded body any more than the real one does.
const maxMediaUploadBytes = 100 << 20 // 100 MiB

// maxStoredRecords caps each in-memory store (templates, media, upload sessions); the oldest
// record is evicted beyond it. POST /_control/reset clears everything.
const maxStoredRecords = 10000

// maxBodyBytes caps every request body except media uploads, which use maxMediaUploadBytes.
const maxBodyBytes = 1 << 20 // 1 MiB

// limitBodies bounds request bodies so a single huge POST cannot exhaust memory. Media
// uploads ("POST /{v}/{id}/media") and resumable-upload data ("POST /{v}/{upload_id}") get
// the larger media limit.
func limitBodies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(maxBodyBytes)
		segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method == http.MethodPost && (len(segs) == 2 || (len(segs) == 3 && segs[2] == "media")) {
			limit = maxMediaUploadBytes
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

func (s *State) handleMediaUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMediaUploadBytes)
	if err := r.ParseMultipartForm(32 << 20); err != nil { //nolint:gosec // r.Body is bounded by MaxBytesReader above; gosec's G120 doesn't see that mitigation
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) Invalid multipart body")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) Missing file field")
		return
	}
	defer file.Close()
	data, _ := io.ReadAll(file)
	mimeType := header.Header.Get("Content-Type")
	rec := s.media.create(mimeType, len(data))
	writeJSON(w, map[string]string{"id": rec.id})
}

func (s *State) handleResumableStart(w http.ResponseWriter, r *http.Request) {
	fileLength, _ := strconv.Atoi(r.URL.Query().Get("file_length"))
	fileType := r.URL.Query().Get("file_type")
	id := s.uploads.open2(r.URL.Query().Get("file_name"), fileLength, fileType)
	writeJSON(w, map[string]string{"id": id})
}

// handlePostByID resolves a bare "POST /{version}/{id}" to whichever real endpoint it matches:
// the resumable-upload session id from handleResumableStart, or otherwise a template edit.
func (s *State) handlePostByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.uploads.isOpen(id) {
		body, _ := io.ReadAll(r.Body)
		writeJSON(w, map[string]string{"h": "HANDLE_" + randomHex(16) + "_" + strconv.Itoa(len(body))})
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) Invalid request body")
		return
	}
	if s.templates.editByID(id, body) {
		writeJSON(w, map[string]bool{"success": true})
		return
	}
	writeMetaError(w, http.StatusBadRequest, 100, 33, fmt.Sprintf("Unsupported post request. Object with ID '%s' does not exist, cannot be loaded due to missing permissions, or does not support this operation.", id))
}

func (s *State) handleCreateTemplate(w http.ResponseWriter, r *http.Request) {
	wabaID := r.PathValue("id")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) Invalid request body")
		return
	}
	resp, err := s.templates.create(wabaID, body)
	if err != nil {
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) Invalid template body: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

func (s *State) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	wabaID := r.PathValue("id")
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 25
	}
	after := r.URL.Query().Get("after")

	page, next := s.templates.list(wabaID, limit, after)
	paging := map[string]interface{}{"cursors": map[string]string{"before": after, "after": strconv.Itoa(len(page))}}
	if next != "" {
		version := r.PathValue("version")
		q := r.URL.Query()
		q.Set("after", next)
		paging["next"] = fmt.Sprintf("http://%s/%s/%s/message_templates?%s", r.Host, version, wabaID, q.Encode())
	}
	writeJSON(w, map[string]interface{}{"data": page, "paging": paging})
}

func (s *State) handleDeleteTemplate(w http.ResponseWriter, r *http.Request) {
	wabaID := r.PathValue("id")
	name := r.URL.Query().Get("name")
	hsmID := r.URL.Query().Get("hsm_id")
	if name == "" {
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) name is required")
		return
	}
	if !s.templates.deleteByName(wabaID, name, hsmID) {
		writeMetaError(w, http.StatusBadRequest, 100, 33, fmt.Sprintf("Unsupported delete request. Template %q does not exist.", name))
		return
	}
	writeJSON(w, map[string]bool{"success": true})
}

// handleGetByID answers the generic Graph "GET /{id}?fields=..." shape, which clients
// use for several different node types. Since a bare id doesn't say what kind of node it is,
// this dispatches on the requested fields first (clients usually ask for a
// type-distinguishing field set), then falls back to whichever store recognizes the id.
func (s *State) handleGetByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	fields := r.URL.Query().Get("fields")

	switch {
	case fields == "is_on_biz_app,platform_type":
		writeJSON(w, map[string]interface{}{"id": id, "is_on_biz_app": false, "platform_type": "CLOUD_API"})
		return
	case strings.Contains(fields, "phone_numbers{"):
		writeJSON(w, cannedWABAInfo(id))
		return
	case strings.Contains(fields, "rejected_reason") || strings.Contains(fields, "quality_score"):
		if raw, ok := s.templates.get(id); ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
			return
		}
		writeMetaError(w, http.StatusBadRequest, 100, 33, fmt.Sprintf("Unsupported get request. Object with ID '%s' does not exist, cannot be loaded due to missing permissions, or does not support this operation.", id))
		return
	}

	if raw, ok := s.templates.get(id); ok {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
		return
	}
	if rec, ok := s.media.get(id); ok {
		writeJSON(w, map[string]interface{}{
			"url":       fmt.Sprintf("http://%s/mockmedia/%s", r.Host, rec.id),
			"mime_type": rec.mimeType,
			"sha256":    rec.sizeSHA,
			"file_size": rec.fileSize,
			"id":        rec.id,
		})
		return
	}
	// Unknown id with no distinguishing fields: default to a plausible WABA object rather than
	// 404ing, since GetWABAInfo is the most common caller of this shape without a recognizable
	// fields set (it always sets one, but callers occasionally trim it in tests).
	writeJSON(w, cannedWABAInfo(id))
}

func cannedWABAInfo(id string) map[string]interface{} {
	return map[string]interface{}{
		"id":                           id,
		"name":                         "Mock Business Account",
		"account_review_status":        "APPROVED",
		"business_verification_status": "verified",
		"country":                      "US",
		"ownership_type":               "AA_SELF_MANAGED",
	}
}

// handleSendMessage is the main Graph endpoint under load test: POST /{v}/{phone_number_id}/messages.
func (s *State) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	phoneNumberID := r.PathValue("id")
	s.stats.recordRequest(phoneNumberID)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeMetaError(w, http.StatusBadRequest, 100, 0, "(#100) Invalid request body")
		s.stats.recordError(phoneNumberID, "100", time.Since(start))
		return
	}

	var parsed struct {
		MessagingProduct string `json:"messaging_product"`
		To               string `json:"to"`
		Type             string `json:"type"`
	}
	_ = json.Unmarshal(body, &parsed)

	cfg := s.FaultConfig()

	if !sleepOrDone(r, latencyFor(cfg, phoneNumberID)) {
		return // client gave up mid-delay
	}

	if !s.throughput.allow(phoneNumberID, cfg.ThroughputPerSecond) {
		writeMetaError(w, http.StatusBadRequest, 130429, 0, "(#130429) Rate limit hit: message throughput exceeded")
		s.stats.recordError(phoneNumberID, "130429", time.Since(start))
		return
	}

	if !s.stats.recipientAllowedToday(phoneNumberID, parsed.To, cfg) {
		writeMetaError(w, http.StatusBadRequest, 131049, 0, "(#131049) Message failed to send because more than the allowed number of unique recipients were messaged in a 24 hour period for this phone number's current messaging limit")
		s.stats.recordError(phoneNumberID, "131049", time.Since(start))
		return
	}

	if kind := rollInjectedError(cfg); kind != "" {
		injectFaultResponse(w, r, s.stats, kind, phoneNumberID, time.Since(start))
		return
	}

	// Recorded as a side effect (bumps the duplicate-retry counter in stats); the response to
	// a duplicate "retry" is a normal success, same as Meta would give a client that didn't
	// send an Idempotency-Key -- it has no way to know the two sends were meant to be one.
	s.stats.checkDuplicate(phoneNumberID, parsed.To, body)

	wamid := "wamid." + randomHex(16)
	resp := map[string]interface{}{
		"messaging_product": "whatsapp",
		"contacts":          []map[string]string{{"input": parsed.To, "wa_id": digitsOnly(parsed.To)}},
		"messages":          []map[string]string{{"id": wamid}},
	}
	writeJSON(w, resp)
	s.stats.recordSuccess(phoneNumberID, time.Since(start), parsed.To)

	if s.webhook != nil {
		s.webhook.MaybeEmitStatusSequence(phoneNumberID, wamid, parsed.To)
	}
}
