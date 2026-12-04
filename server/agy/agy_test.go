package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/store"
	keyring "github.com/zalando/go-keyring"
)

func credJSON(email, at, rt string, exp time.Time) []byte {
	return []byte(fmt.Sprintf(`{"token":{"access_token":%q,"token_type":"Bearer","refresh_token":%q,"expiry":%q,"expires_in":3599},"auth_method":"consumer","id_token_email":%q}`,
		at, rt, exp.Format(time.RFC3339Nano), email))
}

type fakeKeyring struct {
	vals   map[string]string
	writes int
}

func newFakeKeyring() *fakeKeyring { return &fakeKeyring{vals: map[string]string{}} }
func (f *fakeKeyring) Get(s, u string) (string, error) {
	v, ok := f.vals[s+"/"+u]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}
func (f *fakeKeyring) Set(s, u, p string) error { f.writes++; f.vals[s+"/"+u] = p; return nil }
func (f *fakeKeyring) Delete(s, u string) error {
	if _, ok := f.vals[s+"/"+u]; !ok {
		return keyring.ErrNotFound
	}
	delete(f.vals, s+"/"+u)
	return nil
}

func TestParseMarshalRoundTripPreservesUnknownFields(t *testing.T) {
	exp := time.Date(2026, 12, 4, 20, 17, 28, 477844000, time.FixedZone("CST", 8*3600))
	in := []byte(`{"token":{"access_token":"a1","token_type":"Bearer","refresh_token":"r1","expiry":"` +
		exp.Format(time.RFC3339Nano) + `","expires_in":3599,"future_tok":{"x":1}},"auth_method":"consumer","id_token_email":"Alice@Example.com","project":"p-9"}`)
	c, err := ParseCredential(in)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token.AccessToken != "a1" || c.Token.RefreshToken != "r1" || c.AuthMethod != "consumer" {
		t.Fatalf("parsed %+v", c)
	}
	if !c.ExpiresAt().Equal(exp) {
		t.Fatalf("expiry %v want %v", c.ExpiresAt(), exp)
	}
	if c.Identity() != "alice@example.com" {
		t.Fatalf("identity %q", c.Identity())
	}
	c.Token.AccessToken = "a2"
	out, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	tok := got["token"].(map[string]any)
	if tok["access_token"] != "a2" || tok["refresh_token"] != "r1" || tok["expires_in"].(float64) != 3599 {
		t.Fatalf("token = %v", tok)
	}
	if got["project"] != "p-9" || tok["future_tok"] == nil {
		t.Fatalf("unknown fields dropped: %s", out)
	}
	// The re-marshalled doc must parse back identically.
	c2, err := ParseCredential(out)
	if err != nil || c2.Token != c.Token || c2.IDTokenEmail != c.IDTokenEmail {
		t.Fatalf("re-parse: %+v %v", c2, err)
	}
}

func TestParseRejectsNonOAuth(t *testing.T) {
	for _, in := range []string{`{}`, `{"token":{"access_token":"a"}}`, `not json`} {
		if _, err := ParseCredential([]byte(in)); err == nil {
			t.Fatalf("%s: expected error", in)
		}
	}
	c, _ := ParseCredential([]byte(`{"token":{"access_token":"a","refresh_token":"r"}}`))
	if _, err := c.Account(); !errors.Is(err, ErrNotOAuthLogin) {
		t.Fatalf("missing email should fail Account(): %v", err)
	}
}

func TestRefresh(t *testing.T) {
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotForm, _ = url.ParseQuery(string(b))
		if gotForm.Get("refresh_token") == "dead" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"new-at","expires_in":3599,"scope":"x","token_type":"Bearer","id_token":"j"}`))
	}))
	defer srv.Close()
	old := TokenURL
	TokenURL = srv.URL
	defer func() { TokenURL = old }()

	c, _ := ParseCredential(credJSON("a@x.com", "old-at", "rt-1", time.Now().Add(-time.Hour)))
	now := time.Now()
	if err := refreshAt(context.Background(), c, now); err != nil {
		t.Fatal(err)
	}
	if gotForm.Get("grant_type") != "refresh_token" || gotForm.Get("client_id") != oauthClientID || gotForm.Get("client_secret") != oauthClientSecret {
		t.Fatalf("form %v", gotForm)
	}
	if c.Token.AccessToken != "new-at" || c.Token.RefreshToken != "rt-1" {
		t.Fatalf("token after refresh %+v (refresh token must be kept: Google does not rotate it)", c.Token)
	}
	if d := c.ExpiresAt().Sub(now); d < 3598*time.Second || d > 3600*time.Second {
		t.Fatalf("expiry delta %v", d)
	}

	dead, _ := ParseCredential(credJSON("a@x.com", "x", "dead", time.Now()))
	if err := Refresh(context.Background(), dead); !IsPermanentRefreshError(err) {
		t.Fatalf("invalid_grant should be permanent, got %v", err)
	}
}

func openStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, dir
}

func importInto(t *testing.T, st *store.Store, raw []byte) *store.Account {
	t.Helper()
	c, err := ParseCredential(raw)
	if err != nil {
		t.Fatal(err)
	}
	a, err := c.Account()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestImportDedupByEmail(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)
	a1 := importInto(t, st, credJSON("Alice@x.com", "at1", "rt1", exp))
	a2 := importInto(t, st, credJSON("alice@x.com", "at2", "rt1", exp.Add(time.Minute)))
	b := importInto(t, st, credJSON("bob@x.com", "at3", "rt3", exp))
	if a1.ID != a2.ID {
		t.Fatalf("same email (case-insensitive) imported twice: %d vs %d", a1.ID, a2.ID)
	}
	if b.ID == a1.ID {
		t.Fatal("different emails collapsed")
	}
	rows, _ := st.ListProvider(ctx, store.ProviderAgy)
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	got, _ := st.Get(ctx, a1.ID)
	if got.AccessToken != "at2" || got.ProviderUserID != "alice@x.com" || got.Provider != store.ProviderAgy {
		t.Fatalf("re-import did not update row: %+v", got)
	}
	// agy rows must not leak into the Claude/Codex pools.
	if claude, _ := st.ListProvider(ctx, store.ProviderClaude); len(claude) != 0 {
		t.Fatal("agy rows listed as Claude")
	}
}

func newTestManager(t *testing.T, st *store.Store, dir string, kr *fakeKeyring) *Manager {
	m := NewManager(st, &KeyringStorage{Keyring: kr}, dir, nil)
	m.refresh = func(ctx context.Context, c *Credential) error {
		c.Token.AccessToken += "-refreshed"
		c.Token.Expiry = time.Now().Add(time.Hour).Format(time.RFC3339Nano)
		return nil
	}
	return m
}

func keyringCred(t *testing.T, kr *fakeKeyring) *Credential {
	t.Helper()
	v, ok := kr.vals[KeyringService+"/"+KeyringAccount]
	if !ok {
		t.Fatal("keyring entry missing")
	}
	c, err := ParseCredential([]byte(v))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestManagerSwitchAndRestoreByteExact(t *testing.T) {
	st, dir := openStore(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)
	native := credJSON("alice@x.com", "at-a", "rt-a", exp)
	kr := newFakeKeyring()
	kr.vals[KeyringService+"/"+KeyringAccount] = string(native)

	a := importInto(t, st, native)
	b := importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", exp))
	m := newTestManager(t, st, dir, kr)

	// Keyring already holds a pooled account: nothing to write, no backup.
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if kr.writes != 0 {
		t.Fatalf("unexpected keyring writes: %d", kr.writes)
	}
	if m.ManagedAccountID(ctx) != a.ID {
		t.Fatal("managed id should be alice")
	}

	// Manual "use now" on bob.
	if err := st.MarkForNextPick(ctx, b.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := keyringCred(t, kr); got.Identity() != "bob@x.com" || got.Token.AccessToken != "at-b" {
		t.Fatalf("keyring after switch: %s / %s", got.Identity(), got.Token.AccessToken)
	}
	if m.ManagedAccountID(ctx) != b.ID {
		t.Fatal("managed id should be bob")
	}
	if _, err := os.Stat(filepath.Join(dir, BackupFileName)); err != nil {
		t.Fatalf("backup not written: %v", err)
	}
	// Stable: another tick does not rewrite.
	w := kr.writes
	_ = m.Reconcile(ctx)
	if kr.writes != w {
		t.Fatal("steady-state reconcile rewrote the keyring")
	}

	if err := m.Restore(); err != nil {
		t.Fatal(err)
	}
	if kr.vals[KeyringService+"/"+KeyringAccount] != string(native) {
		t.Fatal("restore is not byte-exact")
	}
	if _, err := os.Stat(filepath.Join(dir, BackupFileName)); !os.IsNotExist(err) {
		t.Fatal("backup should be removed after restore")
	}
}

func TestManagerRestoreDeletesWhenNoNativeLogin(t *testing.T) {
	st, dir := openStore(t)
	ctx := context.Background()
	kr := newFakeKeyring()
	importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", time.Now().Add(time.Hour)))
	m := newTestManager(t, st, dir, kr)
	if err := m.Reconcile(ctx); err != nil { // auto-switch default picks bob
		t.Fatal(err)
	}
	if keyringCred(t, kr).Identity() != "bob@x.com" {
		t.Fatal("bob not injected")
	}
	if err := m.Restore(); err != nil {
		t.Fatal(err)
	}
	if _, ok := kr.vals[KeyringService+"/"+KeyringAccount]; ok {
		t.Fatal("entry should be deleted: there was no native login")
	}
}

// A running agy refreshes its own (old) account and writes it back over our
// swap. Reconcile must keep the fresher token for that account and put the
// assigned account back.
func TestManagerReassertsAfterRunningAgyWriteBack(t *testing.T) {
	st, dir := openStore(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)
	kr := newFakeKeyring()
	kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("alice@x.com", "at-a", "rt-a", exp))
	a := importInto(t, st, credJSON("alice@x.com", "at-a", "rt-a", exp))
	b := importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", exp))
	m := newTestManager(t, st, dir, kr)
	_ = st.MarkForNextPick(ctx, b.ID, "")
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// Old agy session (alice) refreshes in the background and writes back.
	kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("alice@x.com", "at-a2", "rt-a", exp.Add(30*time.Minute)))
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := keyringCred(t, kr); got.Identity() != "bob@x.com" {
		t.Fatalf("write-back was accepted as a switch; keyring holds %s", got.Identity())
	}
	if got, _ := st.Get(ctx, a.ID); got.AccessToken != "at-a2" {
		t.Fatalf("fresher alice token not reverse-synced: %q", got.AccessToken)
	}

	// A *staler* write-back must not roll the stored copy back.
	kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("alice@x.com", "at-a-old", "rt-a", exp.Add(-30*time.Minute)))
	_ = m.Reconcile(ctx)
	if got, _ := st.Get(ctx, a.ID); got.AccessToken != "at-a2" {
		t.Fatalf("stale keyring token rolled the store back: %q", got.AccessToken)
	}
}

func TestManagerRefreshesNearExpiryBeforeSwap(t *testing.T) {
	st, dir := openStore(t)
	ctx := context.Background()
	kr := newFakeKeyring()
	b := importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", time.Now().Add(time.Minute)))
	m := newTestManager(t, st, dir, kr)
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := keyringCred(t, kr).Token.AccessToken; got != "at-b-refreshed" {
		t.Fatalf("keyring token %q, want refreshed", got)
	}
	if got, _ := st.Get(ctx, b.ID); !strings.HasSuffix(got.AccessToken, "-refreshed") || !strings.Contains(got.CredentialJSON, "at-b-refreshed") {
		t.Fatal("refreshed token not persisted")
	}
}

func TestManagerLeavesNativeLoginAloneWhenAutoOff(t *testing.T) {
	st, dir := openStore(t)
	ctx := context.Background()
	kr := newFakeKeyring()
	native := string(credJSON("carol@x.com", "at-c", "rt-c", time.Now().Add(time.Hour)))
	kr.vals[KeyringService+"/"+KeyringAccount] = native
	importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", time.Now().Add(time.Hour)))
	auto, _ := st.GetAutoSwitch(ctx)
	auto.Enabled = false
	if err := st.SetAutoSwitch(ctx, auto); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, st, dir, kr)
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if kr.vals[KeyringService+"/"+KeyringAccount] != native || kr.writes != 0 {
		t.Fatal("manual mode without a pin must not touch the native login")
	}
}
