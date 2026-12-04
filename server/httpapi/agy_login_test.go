package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/agy"
	"github.com/hoveychen/foxy-switcher/server/store"
)

// mockGoogle serves the token endpoint (issuing tokens for the email in
// *email) and a quota endpoint that fails, so no test touches the network.
func mockGoogle(t *testing.T, email *string, exchanges *int32) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			atomic.AddInt32(exchanges, 1)
			_ = r.ParseForm()
			if r.PostForm.Get("code") == "bad-code" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
			claims, _ := json.Marshal(map[string]string{"email": *email})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "at-" + r.PostForm.Get("code"), "refresh_token": "rt-" + r.PostForm.Get("code"),
				"expires_in": 3599, "token_type": "Bearer",
				"id_token": "h." + base64.RawURLEncoding.EncodeToString(claims) + ".s",
			})
		default:
			http.Error(w, "nope", http.StatusForbidden)
		}
	}))
	oldT, oldQ := agy.TokenURL, agy.QuotaSummaryURL
	agy.TokenURL, agy.QuotaSummaryURL = srv.URL+"/token", srv.URL+"/quota"
	t.Cleanup(func() { agy.TokenURL, agy.QuotaSummaryURL = oldT, oldQ; srv.Close() })
}

func agyLoginStart(t *testing.T, h http.Handler) string {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/accounts/agy-login", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	var start struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
	}
	_ = json.NewDecoder(w.Body).Decode(&start)
	u, err := url.Parse(start.AuthorizeURL)
	if err != nil || start.State == "" || u.Query().Get("state") != start.State ||
		u.Query().Get("redirect_uri") != agy.RedirectURI || u.Query().Get("code_challenge") == "" {
		t.Fatalf("start payload: %+v", start)
	}
	return start.State
}

func agyLoginFinish(h http.Handler, state, pasted string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"state": state, "pasted": pasted})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/accounts/agy-login/callback", bytes.NewReader(body)))
	return w
}

func TestAgyLoginVaultModeStoresAndDedups(t *testing.T) {
	email := "Person@Example.com"
	var exchanges int32
	mockGoogle(t, &email, &exchanges)
	st, _ := newTestStore(t)
	srv := New(st, nil, nil, "")
	srv.Mode = "vault" // import-agy is refused here; web login must work
	h := srv.Handler()

	if w := agyLoginFinish(h, agyLoginStart(t, h), "4/first"); w.Code != http.StatusOK {
		t.Fatalf("first login: %d %s", w.Code, w.Body.String())
	}
	// Same email (different case) again → update, not a second row.
	email = "person@example.com"
	state := agyLoginStart(t, h)
	if w := agyLoginFinish(h, state, agy.RedirectURI+"?state="+url.QueryEscape(state)+"&code=4%2Fsecond"); w.Code != http.StatusOK {
		t.Fatalf("second login: %d %s", w.Code, w.Body.String())
	}
	accs, err := st.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var agys []store.Account
	for _, a := range accs {
		if a.Provider == store.ProviderAgy {
			agys = append(agys, a)
		}
	}
	if len(agys) != 1 {
		t.Fatalf("want 1 agy row, got %d", len(agys))
	}
	a := agys[0]
	if a.RefreshToken != "rt-4/second" || a.ProviderUserID != "person@example.com" {
		t.Fatalf("row not updated: rt=%q uid=%q", a.RefreshToken, a.ProviderUserID)
	}
	cred, err := agy.ParseCredential([]byte(a.CredentialJSON))
	if err != nil || cred.AuthMethod != "consumer" || cred.Token.AccessToken != "at-4/second" {
		t.Fatalf("stored credential: %+v %v", cred, err)
	}
}

func TestAgyLoginRejectsBadCallbacks(t *testing.T) {
	email := "a@b.com"
	var exchanges int32
	mockGoogle(t, &email, &exchanges)
	st, _ := newTestStore(t)
	srv := New(st, nil, nil, "")
	h := srv.Handler()

	// Unknown state.
	if w := agyLoginFinish(h, "nope", "4/x"); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown state: %d", w.Code)
	}
	// Expired state.
	srv.agyLogins.start("old", "ver", time.Now().Add(-codexLoginTTL-time.Minute))
	if w := agyLoginFinish(h, "old", "4/x"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "expired") {
		t.Fatalf("expired state: %d %s", w.Code, w.Body.String())
	}
	// Google error redirect.
	state := agyLoginStart(t, h)
	if w := agyLoginFinish(h, state, agy.RedirectURI+"?error=access_denied&state="+state); w.Code != http.StatusBadRequest {
		t.Fatalf("error callback: %d %s", w.Code, w.Body.String())
	}
	// State is single-use: the failed attempt above consumed it.
	if w := agyLoginFinish(h, state, "4/x"); w.Code != http.StatusBadRequest {
		t.Fatalf("reused state: %d", w.Code)
	}
	// Mismatched state in pasted URL.
	state = agyLoginStart(t, h)
	if w := agyLoginFinish(h, state, agy.RedirectURI+"?state=other&code=4%2Fx"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "mismatch") {
		t.Fatalf("state mismatch: %d %s", w.Code, w.Body.String())
	}
	// Code rejected by Google.
	state = agyLoginStart(t, h)
	if w := agyLoginFinish(h, state, "bad-code"); w.Code != http.StatusBadGateway {
		t.Fatalf("bad code: %d %s", w.Code, w.Body.String())
	}
	if n := atomic.LoadInt32(&exchanges); n != 1 {
		t.Fatalf("token endpoint hit %d times, want 1 (only the bad-code attempt)", n)
	}
	accs, _ := st.List(context.Background())
	if len(accs) != 0 {
		t.Fatalf("rows stored on failures: %d", len(accs))
	}
}
