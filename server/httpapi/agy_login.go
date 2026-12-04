package httpapi

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/hoveychen/foxy-switcher/server/agy"
	openai "github.com/hoveychen/foxy-switcher/server/openai"
)

// handleAgyLoginStart begins an agy (Google Antigravity) web login. Unlike
// handleImportAgy, which reads the local agy keyring and is refused in vault
// mode, this needs no local agy, so the vault can add agy accounts. The PKCE
// verifier stays server-side keyed by state; the client opens authorize_url,
// signs in, and pastes back the code shown on the Antigravity callback page.
func (s *Server) handleAgyLoginStart(w http.ResponseWriter, _ *http.Request) {
	verifier, challenge, err := openai.NewPKCEPair()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	state, err := openai.NewState()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.agyLogins.start(state, verifier, time.Now())
	writeJSON(w, http.StatusOK, map[string]any{
		"authorize_url": agy.AuthorizeURL(challenge, state),
		"state":         state,
	})
}

type agyCallbackReq struct {
	State  string `json:"state"`  // the state returned from /agy-login
	Pasted string `json:"pasted"` // the code from the callback page, or the callback URL
}

// handleAgyLoginCallback finishes an agy web login: exchange the pasted code
// for tokens, build agy's keyring document, and upsert it. Logging in again
// with the same Google email updates the existing row.
func (s *Server) handleAgyLoginCallback(w http.ResponseWriter, r *http.Request) {
	var req agyCallbackReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	verifier, ok := s.agyLogins.consume(req.State, time.Now())
	if !ok {
		http.Error(w, "unknown or expired agy login session", http.StatusBadRequest)
		return
	}
	code, pastedState, err := agy.ParsePastedCode(req.Pasted)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if pastedState != "" && pastedState != req.State {
		http.Error(w, "state mismatch — paste corresponds to a different login attempt", http.StatusBadRequest)
		return
	}
	cred, err := agy.CompleteLogin(r.Context(), verifier, code)
	if err != nil {
		http.Error(w, "complete agy login: "+err.Error(), http.StatusBadGateway)
		return
	}
	a, err := cred.Account()
	if err != nil {
		http.Error(w, "complete agy login: "+err.Error(), http.StatusBadGateway)
		return
	}
	a, status, err := s.saveAgyAccount(r.Context(), a, "Added")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": toView(*a)})
}
