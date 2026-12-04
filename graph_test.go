package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestServer(fault FaultConfig) (*State, *httptest.Server) {
	s := NewState(fault)
	return s, httptest.NewServer(newGraphMux(s))
}

func postJSON(t *testing.T, srv *httptest.Server, path string, body interface{}) *http.Response {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

func decodeJSON(t *testing.T, resp *http.Response, v interface{}) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decode response: %v", err)
	}
}

// TestHandleSendMessage_SuccessShape covers the Meta-shaped 200: contacts[].input
// / wa_id and messages[].id ("wamid.<random>").
func TestHandleSendMessage_SuccessShape(t *testing.T) {
	_, srv := newTestServer(FaultConfig{})
	defer srv.Close()

	resp := postJSON(t, srv, "/v25.0/1234567890/messages", map[string]interface{}{
		"messaging_product": "whatsapp",
		"to":                "+15551234567",
		"type":              "text",
		"text":              map[string]string{"body": "hi"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out struct {
		MessagingProduct string `json:"messaging_product"`
		Contacts         []struct {
			Input string `json:"input"`
			WaID  string `json:"wa_id"`
		} `json:"contacts"`
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	decodeJSON(t, resp, &out)

	if out.MessagingProduct != "whatsapp" {
		t.Errorf("messaging_product = %q, want whatsapp", out.MessagingProduct)
	}
	if len(out.Contacts) != 1 || out.Contacts[0].Input != "+15551234567" || out.Contacts[0].WaID != "15551234567" {
		t.Errorf("contacts = %+v", out.Contacts)
	}
	if len(out.Messages) != 1 || !strings.HasPrefix(out.Messages[0].ID, "wamid.") {
		t.Errorf("messages = %+v, want one id with wamid. prefix", out.Messages)
	}
}

// TestHandleSendMessage_ThroughputEnforcement checks the deterministic (not probabilistic)
// 130429 once the configured msgs/sec cap is exceeded.
func TestHandleSendMessage_ThroughputEnforcement(t *testing.T) {
	_, srv := newTestServer(FaultConfig{ThroughputPerSecond: 2})
	defer srv.Close()

	send := func() int {
		resp := postJSON(t, srv, "/v25.0/1234567890/messages", map[string]interface{}{
			"to": "+1", "type": "text", "text": map[string]string{"body": "hi"},
		})
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if s := send(); s != http.StatusOK {
		t.Fatalf("send 1 status = %d, want 200", s)
	}
	if s := send(); s != http.StatusOK {
		t.Fatalf("send 2 status = %d, want 200", s)
	}
	resp := postJSON(t, srv, "/v25.0/1234567890/messages", map[string]interface{}{
		"to": "+1", "type": "text", "text": map[string]string{"body": "hi"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("send 3 (over the cap of 2/s) status = %d, want 400", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	decodeJSON(t, resp, &body)
	if body.Error.Code != 130429 {
		t.Fatalf("error.code = %d, want 130429", body.Error.Code)
	}
}

// TestHandleSendMessage_ErrorInjection covers a 100%-configured error kind firing deterministically.
func TestHandleSendMessage_ErrorInjection(t *testing.T) {
	cases := []struct {
		kind       string
		wantStatus int
		wantCode   int
	}{
		{"190", http.StatusUnauthorized, 190},
		{"131048", http.StatusBadRequest, 131048},
		{"131056", http.StatusBadRequest, 131056},
		{"131026", http.StatusBadRequest, 131026},
		{"100", http.StatusBadRequest, 100},
		{"500", http.StatusInternalServerError, 2},
		{"503", http.StatusServiceUnavailable, 2},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			_, srv := newTestServer(FaultConfig{ErrorRatesPct: map[string]float64{tc.kind: 100}})
			defer srv.Close()

			resp := postJSON(t, srv, "/v25.0/1234567890/messages", map[string]interface{}{
				"to": "+1", "type": "text", "text": map[string]string{"body": "hi"},
			})
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			var body struct {
				Error struct {
					Code      int    `json:"code"`
					Message   string `json:"message"`
					FBTraceID string `json:"fbtrace_id"`
				} `json:"error"`
			}
			decodeJSON(t, resp, &body)
			if body.Error.Code != tc.wantCode {
				t.Fatalf("error.code = %d, want %d", body.Error.Code, tc.wantCode)
			}
			if body.Error.FBTraceID == "" {
				t.Error("fbtrace_id must be set")
			}
		})
	}
}

// TestHandleSendMessage_DailyCapEnforcement covers the optional per-number unique-recipient tier cap.
func TestHandleSendMessage_DailyCapEnforcement(t *testing.T) {
	_, srv := newTestServer(FaultConfig{DailyCapEnabled: true, DailyCap: 1})
	defer srv.Close()

	send := func(to string) int {
		resp := postJSON(t, srv, "/v25.0/1234567890/messages", map[string]interface{}{
			"to": to, "type": "text", "text": map[string]string{"body": "hi"},
		})
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if s := send("+1"); s != http.StatusOK {
		t.Fatalf("1st recipient status = %d, want 200", s)
	}
	if s := send("+1"); s != http.StatusOK {
		t.Fatalf("repeat of the same recipient status = %d, want 200 (not a new unique recipient)", s)
	}
	if s := send("+2"); s != http.StatusBadRequest {
		t.Fatalf("2nd unique recipient over the cap of 1 status = %d, want 400", s)
	}
}

func TestUnknownRoute_Returns404MetaShapeAndCountsInStats(t *testing.T) {
	s, srv := newTestServer(FaultConfig{})
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v25.0/some/totally/unknown/path")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	decodeJSON(t, resp, &body)
	if body.Error.Code == 0 {
		t.Error("expected a Meta-shaped error body")
	}

	snap := s.stats.snapshot()
	if snap.Global.ErrorsByCode["404"] == 0 {
		t.Errorf("expected the unknown route to be counted in global stats, got %+v", snap.Global.ErrorsByCode)
	}
}

func TestTemplateLifecycle_CreateListGetDelete(t *testing.T) {
	_, srv := newTestServer(FaultConfig{})
	defer srv.Close()
	wabaID := "waba123"

	createResp := postJSON(t, srv, "/v25.0/"+wabaID+"/message_templates", map[string]interface{}{
		"name": "order_shipped", "language": "en", "category": "UTILITY",
		"components": []map[string]string{{"type": "BODY", "text": "Your order shipped"}},
	})
	var created struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Category string `json:"category"`
	}
	decodeJSON(t, createResp, &created)
	if created.ID == "" || created.Status != "PENDING" || created.Category != "UTILITY" {
		t.Fatalf("create response = %+v", created)
	}

	getResp, err := http.Get(srv.URL + "/v25.0/" + created.ID + "?fields=id,name,quality_score,rejected_reason")
	if err != nil {
		t.Fatalf("GET template: %v", err)
	}
	var fetched struct {
		Name string `json:"name"`
	}
	decodeJSON(t, getResp, &fetched)
	if fetched.Name != "order_shipped" {
		t.Fatalf("fetched template name = %q, want order_shipped", fetched.Name)
	}

	listResp, err := http.Get(srv.URL + "/v25.0/" + wabaID + "/message_templates?limit=25")
	if err != nil {
		t.Fatalf("GET list: %v", err)
	}
	var list struct {
		Data []json.RawMessage `json:"data"`
	}
	decodeJSON(t, listResp, &list)
	if len(list.Data) != 1 {
		t.Fatalf("list.Data length = %d, want 1", len(list.Data))
	}

	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v25.0/"+wabaID+"/message_templates?name=order_shipped", nil)
	delResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	var delBody struct {
		Success bool `json:"success"`
	}
	decodeJSON(t, delResp, &delBody)
	if !delBody.Success {
		t.Fatal("delete should report success")
	}

	// Deleting an unknown template name must fail.
	req2, _ := http.NewRequest(http.MethodDelete, srv.URL+"/v25.0/"+wabaID+"/message_templates?name=nope", nil)
	delResp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	if delResp2.StatusCode == http.StatusOK {
		t.Fatal("deleting a nonexistent template should not report success")
	}
}

func TestTemplateList_Paging(t *testing.T) {
	_, srv := newTestServer(FaultConfig{})
	defer srv.Close()
	wabaID := "waba-paging"

	for i := 0; i < 5; i++ {
		postJSON(t, srv, "/v25.0/"+wabaID+"/message_templates", map[string]interface{}{
			"name": "tpl", "language": "en", "category": "UTILITY",
		}).Body.Close()
	}

	page1, err := http.Get(srv.URL + "/v25.0/" + wabaID + "/message_templates?limit=2")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	var got struct {
		Data   []json.RawMessage `json:"data"`
		Paging struct {
			Next string `json:"next"`
		} `json:"paging"`
	}
	decodeJSON(t, page1, &got)
	if len(got.Data) != 2 {
		t.Fatalf("page 1 length = %d, want 2", len(got.Data))
	}
	if got.Paging.Next == "" {
		t.Fatal("expected a paging.next cursor for a partial page")
	}

	page2, err := http.Get(got.Paging.Next)
	if err != nil {
		t.Fatalf("GET next page: %v", err)
	}
	var got2 struct {
		Data []json.RawMessage `json:"data"`
	}
	decodeJSON(t, page2, &got2)
	if len(got2.Data) != 2 {
		t.Fatalf("page 2 length = %d, want 2", len(got2.Data))
	}
}

func TestHandleMediaUpload_AndGetByID(t *testing.T) {
	_, srv := newTestServer(FaultConfig{})
	defer srv.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "image.jpg")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = part.Write([]byte("mock-image-bytes"))
	_ = mw.WriteField("messaging_product", "whatsapp")
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v25.0/1234567890/media", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST media: %v", err)
	}
	var uploaded struct {
		ID string `json:"id"`
	}
	decodeJSON(t, resp, &uploaded)
	if uploaded.ID == "" {
		t.Fatal("expected a media id")
	}

	getResp, err := http.Get(srv.URL + "/v25.0/" + uploaded.ID)
	if err != nil {
		t.Fatalf("GET media: %v", err)
	}
	var info struct {
		ID       string `json:"id"`
		MimeType string `json:"mime_type"`
		FileSize int    `json:"file_size"`
	}
	decodeJSON(t, getResp, &info)
	if info.ID != uploaded.ID || info.FileSize != len("mock-image-bytes") {
		t.Fatalf("media info = %+v", info)
	}
}

func TestHandleSendMessage_HangHoldsUntilClientCancels(t *testing.T) {
	_, srv := newTestServer(FaultConfig{ErrorRatesPct: map[string]float64{"hang": 100}})
	defer srv.Close()

	client := &http.Client{Timeout: 200 * time.Millisecond}
	_, err := client.Post(srv.URL+"/v25.0/1234567890/messages", "application/json",
		bytes.NewReader([]byte(`{"to":"+1","type":"text","text":{"body":"hi"}}`)))
	if err == nil {
		t.Fatal("expected a client-side timeout while the server hangs")
	}
}

func TestOAuthTokenAndOnboardingCannedResponses(t *testing.T) {
	_, srv := newTestServer(FaultConfig{})
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v25.0/oauth/access_token?client_id=x&client_secret=y&code=z")
	if err != nil {
		t.Fatalf("GET oauth: %v", err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	decodeJSON(t, resp, &tok)
	if tok.AccessToken == "" || tok.TokenType != "bearer" {
		t.Fatalf("token response = %+v", tok)
	}

	regResp := postJSON(t, srv, "/v25.0/1234567890/register", map[string]string{"messaging_product": "whatsapp", "pin": "123456"})
	var reg struct {
		Success bool `json:"success"`
	}
	decodeJSON(t, regResp, &reg)
	if !reg.Success {
		t.Fatal("register should report success")
	}

	onboardResp, err := http.Get(srv.URL + "/v25.0/1234567890?fields=is_on_biz_app,platform_type")
	if err != nil {
		t.Fatalf("GET onboarding status: %v", err)
	}
	var status struct {
		PlatformType string `json:"platform_type"`
	}
	decodeJSON(t, onboardResp, &status)
	if status.PlatformType != "CLOUD_API" {
		t.Fatalf("platform_type = %q, want CLOUD_API", status.PlatformType)
	}
}

func TestHandleGetByID_WABAInfoShape(t *testing.T) {
	_, srv := newTestServer(FaultConfig{})
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v25.0/some-waba-id?fields=id,name,account_review_status,phone_numbers{id}")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	var waba struct {
		ID                  string `json:"id"`
		AccountReviewStatus string `json:"account_review_status"`
	}
	decodeJSON(t, resp, &waba)
	if waba.ID != "some-waba-id" || waba.AccountReviewStatus == "" {
		t.Fatalf("waba info = %+v", waba)
	}
}

func TestResumableUploadFlow(t *testing.T) {
	_, srv := newTestServer(FaultConfig{})
	defer srv.Close()

	startResp, err := http.Post(srv.URL+"/v25.0/appid123/uploads?file_name=x.jpg&file_length=10&file_type=image/jpeg", "application/json", nil)
	if err != nil {
		t.Fatalf("POST uploads: %v", err)
	}
	var session struct {
		ID string `json:"id"`
	}
	decodeJSON(t, startResp, &session)
	if session.ID == "" {
		t.Fatal("expected a session id")
	}

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v25.0/"+session.ID, io.NopCloser(bytes.NewReader([]byte("filedata"))))
	req.Header.Set("Authorization", "OAuth tok")
	req.Header.Set("file_offset", "0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST session: %v", err)
	}
	var handle struct {
		H string `json:"h"`
	}
	decodeJSON(t, resp, &handle)
	if handle.H == "" {
		t.Fatal("expected a non-empty handle")
	}
}
