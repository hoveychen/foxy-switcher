package refresh

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/agy"
	"github.com/hoveychen/foxy-switcher/server/store"
)

func TestRefreshOneRoutesAgyToGoogle(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") == "dead" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"google-new","expires_in":3599,"token_type":"Bearer"}`))
	}))
	defer srv.Close()
	old := agy.TokenURL
	agy.TokenURL = srv.URL
	defer func() { agy.TokenURL = old }()

	mk := func(email, rt string) *store.Account {
		raw := fmt.Sprintf(`{"token":{"access_token":"old","refresh_token":%q,"expiry":%q},"auth_method":"consumer","id_token_email":%q}`,
			rt, time.Now().Add(-time.Minute).Format(time.RFC3339), email)
		c, err := agy.ParseCredential([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		a, _ := c.Account()
		if err := st.Upsert(ctx, a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	live := mk("live@x.com", "rt-live")
	dead := mk("dead@x.com", "dead")

	s := New(st, nil)
	if err := s.RefreshOne(ctx, live.ID); err != nil {
		t.Fatalf("RefreshOne: %v", err)
	}
	got, _ := st.Get(ctx, live.ID)
	c, err := agy.ParseCredential([]byte(got.CredentialJSON))
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "google-new" || c.Token.AccessToken != "google-new" || got.RefreshToken != "rt-live" {
		t.Fatalf("row after refresh: at=%q json-at=%q rt=%q", got.AccessToken, c.Token.AccessToken, got.RefreshToken)
	}
	if got.ExpiresAt < time.Now().Add(50*time.Minute).UnixMilli() || got.Status != store.StatusActive {
		t.Fatalf("expires_at/status not updated: %+v", got)
	}

	if err := s.RefreshOne(ctx, dead.ID); err == nil {
		t.Fatal("dead refresh token should fail")
	}
	if got, _ := st.Get(ctx, dead.ID); got.Status != store.StatusNeedsReauth {
		t.Fatalf("dead account status = %q", got.Status)
	}
}
