package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Flag parsing itself (parseFlags, which calls flag.Parse on the global flag.CommandLine) isn't
// exercised here: calling it from a test would re-parse the go test binary's own arguments
// (-test.run, -test.v, ...) and panic on a second call from redefining the same flags. The
// env-fallback helpers it's built from are tested directly instead.

func TestGetenv_FallsBackToDefaultWhenUnset(t *testing.T) {
	t.Setenv("FAKE_META_TEST_STR", "")
	if got := getenv("FAKE_META_TEST_STR", "default"); got != "default" {
		t.Fatalf("getenv = %q, want %q", got, "default")
	}
	t.Setenv("FAKE_META_TEST_STR", "custom")
	if got := getenv("FAKE_META_TEST_STR", "default"); got != "custom" {
		t.Fatalf("getenv = %q, want %q", got, "custom")
	}
}

func TestGetenvInt_FallsBackOnUnsetOrInvalid(t *testing.T) {
	t.Setenv("FAKE_META_TEST_INT", "")
	if got := getenvInt("FAKE_META_TEST_INT", 42); got != 42 {
		t.Fatalf("getenvInt(unset) = %d, want 42", got)
	}
	t.Setenv("FAKE_META_TEST_INT", "not-a-number")
	if got := getenvInt("FAKE_META_TEST_INT", 42); got != 42 {
		t.Fatalf("getenvInt(invalid) = %d, want 42 (fallback)", got)
	}
	t.Setenv("FAKE_META_TEST_INT", "7")
	if got := getenvInt("FAKE_META_TEST_INT", 42); got != 7 {
		t.Fatalf("getenvInt(valid) = %d, want 7", got)
	}
}

func TestGetenvBool_FallsBackOnUnsetOrInvalid(t *testing.T) {
	t.Setenv("FAKE_META_TEST_BOOL", "")
	if got := getenvBool("FAKE_META_TEST_BOOL", true); got != true {
		t.Fatalf("getenvBool(unset) = %v, want true", got)
	}
	t.Setenv("FAKE_META_TEST_BOOL", "nonsense")
	if got := getenvBool("FAKE_META_TEST_BOOL", true); got != true {
		t.Fatalf("getenvBool(invalid) = %v, want true (fallback)", got)
	}
	t.Setenv("FAKE_META_TEST_BOOL", "false")
	if got := getenvBool("FAKE_META_TEST_BOOL", true); got != false {
		t.Fatalf("getenvBool(valid) = %v, want false", got)
	}
}

func TestRootHandlerServesControlAndGraph(t *testing.T) {
	h := newRootHandler(NewState(FaultConfig{}), false, true)
	for path, want := range map[string]int{"/healthz": 200, "/_control/stats": 200, "/v21.0/123/nope/x/y": 404} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
	}
}

func TestRequireAuth(t *testing.T) {
	h := newRootHandler(NewState(FaultConfig{}), true, true)
	body := `{"messaging_product":"whatsapp","to":"15550001111","type":"text","text":{"body":"hi"}}`

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v21.0/123/messages", strings.NewReader(body)))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":190`) {
		t.Fatalf("no token: got %d %s, want 401 with code 190", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/v21.0/123/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer anything")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("with token: got %d %s, want 200", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz must not need auth, got %d", rec.Code)
	}
}

func TestPortAddr(t *testing.T) {
	t.Setenv("PORT", "")
	if got := portAddr(":9090"); got != ":9090" {
		t.Errorf("portAddr = %q, want :9090", got)
	}
	t.Setenv("PORT", "8000")
	if got := portAddr(":9090"); got != ":8000" {
		t.Errorf("portAddr = %q, want :8000", got)
	}
}

func TestControlOnGraphOff(t *testing.T) {
	h := newRootHandler(NewState(FaultConfig{}), false, false)
	for path, want := range map[string]int{"/healthz": 200, "/_control/stats": 404} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
	}
}

func TestBodyLimit(t *testing.T) {
	h := newRootHandler(NewState(FaultConfig{}), false, true)
	big := strings.Repeat("x", maxBodyBytes+1)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v21.0/123/messages", strings.NewReader(big)))
	if rec.Code == http.StatusOK {
		t.Fatalf("oversized /messages body was accepted")
	}
}
