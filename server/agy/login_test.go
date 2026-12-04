package agy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAuthorizeURLParams(t *testing.T) {
	u, err := url.Parse(AuthorizeURL("chal", "st"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"client_id": oauthClientID, "redirect_uri": RedirectURI, "response_type": "code",
		"access_type": "offline", "prompt": "consent", "code_challenge": "chal",
		"code_challenge_method": "S256", "state": "st",
	} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	for _, s := range []string{"openid", "https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/cclog", "https://www.googleapis.com/auth/experimentsandconfigs"} {
		if !strings.Contains(" "+q.Get("scope")+" ", " "+s+" ") {
			t.Errorf("scope missing %s", s)
		}
	}
}

func TestParsePastedCode(t *testing.T) {
	cases := []struct {
		in, code, state string
		bad             bool
	}{
		{in: "  4/0AVGzR1A-xyz_123  ", code: "4/0AVGzR1A-xyz_123"},
		{in: RedirectURI + "?state=s1&code=4%2F0Aabc&scope=email", code: "4/0Aabc", state: "s1"},
		{in: "code=4/0Aabc&state=s2", code: "4/0Aabc", state: "s2"},
		{in: RedirectURI + "?error=access_denied&state=s1", bad: true},
		{in: RedirectURI, bad: true},
		{in: "", bad: true},
		{in: "two words", bad: true},
	}
	for _, c := range cases {
		code, state, err := ParsePastedCode(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("%q: want error, got code=%q", c.in, code)
			}
			continue
		}
		if err != nil || code != c.code || state != c.state {
			t.Errorf("%q: got (%q,%q,%v) want (%q,%q)", c.in, code, state, err, c.code, c.state)
		}
	}
}

func fakeIDToken(email string) string {
	b, _ := json.Marshal(map[string]any{"email": email, "email_verified": true})
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestCompleteLoginBuildsAgyCredential(t *testing.T) {
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at", "refresh_token": "rt", "expires_in": 3599,
			"token_type": "Bearer", "id_token": fakeIDToken("User@Example.com"),
		})
	}))
	defer srv.Close()
	old := TokenURL
	TokenURL = srv.URL
	defer func() { TokenURL = old }()

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	c, err := completeLoginAt(context.Background(), "ver", "4/code", now)
	if err != nil {
		t.Fatal(err)
	}
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "4/code" ||
		form.Get("code_verifier") != "ver" || form.Get("redirect_uri") != RedirectURI || form.Get("client_secret") == "" {
		t.Fatalf("exchange form = %v", form)
	}
	if c.AuthMethod != "consumer" || c.IDTokenEmail != "User@Example.com" || c.Token.RefreshToken != "rt" {
		t.Fatalf("cred = %+v", c)
	}
	if !c.ExpiresAt().Equal(now.Add(3599 * time.Second)) {
		t.Fatalf("expiry = %v", c.ExpiresAt())
	}
	// Round-trips through agy's keyring format.
	raw, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseCredential(raw)
	if err != nil || back.Identity() != "user@example.com" || back.AuthMethod != "consumer" {
		t.Fatalf("round trip: %+v %v (%s)", back, err, raw)
	}
	var doc map[string]map[string]any
	_ = json.Unmarshal(raw, &doc)
	for _, k := range []string{"access_token", "token_type", "refresh_token", "expiry", "expires_in"} {
		if _, ok := doc["token"][k]; !ok {
			t.Errorf("token.%s missing in %s", k, raw)
		}
	}
}

func TestCompleteLoginUserinfoFallbackAndErrors(t *testing.T) {
	mode := "ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]string{"email": "u@x.com"})
		case mode == "invalid":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": "Bad Request"})
		case mode == "nort":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3599})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "refresh_token": "rt", "expires_in": 3599})
		}
	}))
	defer srv.Close()
	oldT, oldU := TokenURL, UserinfoURL
	TokenURL, UserinfoURL = srv.URL+"/token", srv.URL+"/userinfo"
	defer func() { TokenURL, UserinfoURL = oldT, oldU }()

	c, err := CompleteLogin(context.Background(), "v", "c")
	if err != nil || c.IDTokenEmail != "u@x.com" {
		t.Fatalf("userinfo fallback: %+v %v", c, err)
	}
	mode = "invalid"
	if _, err := CompleteLogin(context.Background(), "v", "c"); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("invalid_grant: %v", err)
	}
	mode = "nort"
	if _, err := CompleteLogin(context.Background(), "v", "c"); err == nil || !strings.Contains(err.Error(), "refresh_token") {
		t.Fatalf("missing refresh token: %v", err)
	}
	if _, err := CompleteLogin(context.Background(), "", "c"); err == nil {
		t.Fatal("empty verifier accepted")
	}
}
