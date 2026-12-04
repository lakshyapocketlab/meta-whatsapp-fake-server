package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// newControlMux builds the runtime control/observability API: adjusting fault injection
// without a restart, reading accumulated stats, resetting them, and firing webhook blasts. See
// main.go's package doc for the full route summary.
func newControlMux(s *State) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /_control/stats", s.handleStats)
	mux.HandleFunc("POST /_control/reset", s.handleReset)
	mux.HandleFunc("GET /_control/config", s.handleGetConfig)
	mux.HandleFunc("POST /_control/config", s.handlePatchConfig)
	mux.HandleFunc("POST /_control/webhooks/blast", s.handleWebhooksBlast)
	return mux
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"status": "ok"})
}

func (s *State) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.stats.snapshot())
}

func (s *State) handleReset(w http.ResponseWriter, _ *http.Request) {
	s.stats.reset()
	writeJSON(w, map[string]bool{"reset": true})
}

func (s *State) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, s.FaultConfig())
}

// handlePatchConfig merges a JSON body onto the live fault config (see State.PatchFault for the
// merge semantics: omitted fields and unmentioned map keys are left as they were) and returns
// the resulting config.
func (s *State) handlePatchConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeControlError(w, http.StatusBadRequest, "failed to read request body: "+err.Error())
		return
	}
	cfg, err := s.PatchFault(body)
	if err != nil {
		writeControlError(w, http.StatusBadRequest, "invalid fault config JSON: "+err.Error())
		return
	}
	writeJSON(w, cfg)
}

// writeControlError writes a plain {"error": "..."} body -- the control API is meta-whatsapp-fake-server's own
// tooling surface, not a Graph API stand-in, so it doesn't need Meta's error envelope.
func writeControlError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func (s *State) handleWebhooksBlast(w http.ResponseWriter, r *http.Request) {
	var req BlastRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeControlError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	result, err := s.webhook.Blast(req)
	if err != nil {
		if errors.Is(err, ErrEmitterNotConfigured) || errors.Is(err, ErrBlastTooLarge) {
			writeControlError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeControlError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, result)
}
