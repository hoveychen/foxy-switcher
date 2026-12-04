package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/store"
)

// TestRealKeyringSwapAndRestore drives the Manager against the REAL agy
// keyring entry and the real `agy` binary. It is skipped unless
// FOXY_AGY_REAL=1, because it rewrites the user's live agy login (and
// restores it at the end). Back the entry up first:
//
//	security find-generic-password -s gemini -a antigravity -w > backup
//
// Flow: import the current login → swap in a fake second account (a new
// agy process must fail auth: proves it reads the swap) → switch back to the
// real account with a freshly refreshed token (agy must authenticate) →
// Restore → keyring value must equal the original.
func TestRealKeyringSwapAndRestore(t *testing.T) {
	if os.Getenv("FOXY_AGY_REAL") != "1" {
		t.Skip("set FOXY_AGY_REAL=1 to run against the real agy keyring")
	}
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	storage := DefaultStorage()
	orig, found, err := storage.Load()
	if err != nil || !found {
		t.Fatalf("load real keyring: found=%v err=%v", found, err)
	}

	// 1. Import the current login.
	cred, err := ImportCurrent(storage)
	if err != nil {
		t.Fatal(err)
	}
	real, err := cred.Account()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(ctx, real); err != nil {
		t.Fatal(err)
	}
	// Re-import must dedup.
	again, _ := cred.Account()
	_ = st.Upsert(ctx, again)
	if rows, _ := st.ListProvider(ctx, ProviderAgyForTest()); len(rows) != 1 {
		t.Fatalf("re-import created %d rows", len(rows))
	}

	m := NewManager(st, storage, dir, nil)
	defer func() {
		if err := m.Restore(); err != nil {
			t.Errorf("restore: %v", err)
		}
		after, _, _ := storage.Load()
		if !bytes.Equal(after, orig) {
			t.Errorf("keyring after restore differs from original (len %d vs %d)", len(after), len(orig))
		} else {
			t.Logf("restore: keyring value byte-identical to original (%d bytes)", len(orig))
		}
	}()
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if m.ManagedAccountID(ctx) != real.ID {
		t.Fatal("imported account is not reported as in use")
	}

	// 2. Swap to a fake account; a fresh agy must now be unauthenticated.
	fake, _ := ParseCredential([]byte(`{"token":{"access_token":"ya29.foxy-fake","token_type":"Bearer","refresh_token":"1//foxy-fake","expiry":"` +
		time.Now().Add(time.Hour).Format(time.RFC3339Nano) + `","expires_in":3599},"auth_method":"consumer","id_token_email":"foxy-fake@example.invalid"}`))
	fa, _ := fake.Account()
	if err := st.Upsert(ctx, fa); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkForNextPick(ctx, fa.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if m.ManagedAccountID(ctx) != fa.ID {
		t.Fatal("swap to fake account not reflected")
	}
	if ok, status := agyUsage(t); ok {
		t.Fatalf("agy authenticated with the fake account swapped in (status %s) — swap not honoured", status)
	} else {
		t.Logf("fake account swapped in: new agy process fails as expected (status %s)", status)
	}

	// 3. Switch back to the real account, with a refreshed token so the
	//    swap is a real rewrite of a different access token.
	if err := Refresh(ctx, cred); err != nil {
		t.Fatalf("refresh real account: %v", err)
	}
	if err := m.persist(ctx, real.ID, cred); err != nil {
		t.Fatal(err)
	}
	_ = st.Delete(ctx, fa.ID)
	if err := st.MarkForNextPick(ctx, real.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	cur, _, _ := storage.Load()
	got, err := ParseCredential(cur)
	if err != nil || got.Token.AccessToken != cred.Token.AccessToken {
		t.Fatal("keyring does not hold the refreshed real token after switching back")
	}
	if ok, status := agyUsage(t); !ok {
		t.Fatalf("agy failed to authenticate after foxy wrote the real account (status %s)", status)
	}
	t.Log("real account swapped back: agy -p /usage SUCCESS")
}

func ProviderAgyForTest() string { return store.ProviderAgy }

func agyUsage(t *testing.T) (bool, string) {
	t.Helper()
	out, _ := exec.Command("agy", "-p", "/usage", "--output-format", "json").Output()
	var r struct {
		Status  string          `json:"status"`
		Command json.RawMessage `json:"command"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return false, "unparseable output"
	}
	// Signed-out /usage can still report SUCCESS; require quota groups.
	return r.Status == "SUCCESS" && bytes.Contains(r.Command, []byte(`"groups"`)), r.Status
}

// TestRealWebLoginCredentialRunsAgy checks that a keyring document built by
// the web-login path (loginCredential — no fields carried over from agy's own
// document) is accepted by the real agy. A browser login can't be automated,
// so it reuses the current login's refresh token to mint a fresh access token
// the way the code exchange would. Gated like the test above; the original
// keyring value is restored byte-for-byte and agy is re-checked afterwards.
func TestRealWebLoginCredentialRunsAgy(t *testing.T) {
	if os.Getenv("FOXY_AGY_REAL") != "1" {
		t.Skip("set FOXY_AGY_REAL=1 to run against the real agy keyring")
	}
	ctx := context.Background()
	storage := DefaultStorage()
	orig, found, err := storage.Load()
	if err != nil || !found {
		t.Fatalf("load real keyring: found=%v err=%v", found, err)
	}
	defer func() {
		if err := storage.Save(orig); err != nil {
			t.Fatalf("restore keyring: %v", err)
		}
		after, _, _ := storage.Load()
		if !bytes.Equal(after, orig) {
			t.Fatalf("keyring after restore differs from original (len %d vs %d)", len(after), len(orig))
		}
		t.Logf("restore: keyring value byte-identical to original (%d bytes)", len(orig))
		if ok, status := agyUsage(t); !ok {
			t.Errorf("agy failed after restoring the original login (status %s)", status)
		} else {
			t.Log("after restore: agy -p /usage SUCCESS")
		}
	}()

	cur, err := ParseCredential(orig)
	if err != nil {
		t.Fatal(err)
	}
	if cur.AuthMethod != AuthMethodConsumer {
		t.Fatalf("this login's auth_method is %q, web login writes %q", cur.AuthMethod, AuthMethodConsumer)
	}
	minted := &Credential{Token: Token{RefreshToken: cur.Token.RefreshToken}}
	if err := Refresh(ctx, minted); err != nil {
		t.Fatalf("mint access token: %v", err)
	}
	web := loginCredential(minted.Token.AccessToken, minted.Token.TokenType, cur.Token.RefreshToken,
		minted.Token.ExpiresIn, cur.IDTokenEmail, time.Now())
	doc, err := web.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	// Same top-level and token keys as agy's own document.
	keys := func(b []byte) (top, tok []string) {
		var m map[string]json.RawMessage
		_ = json.Unmarshal(b, &m)
		var tm map[string]json.RawMessage
		_ = json.Unmarshal(m["token"], &tm)
		for k := range m {
			top = append(top, k)
		}
		for k := range tm {
			tok = append(tok, k)
		}
		sort.Strings(top)
		sort.Strings(tok)
		return
	}
	ot, ok := keys(orig)
	wt, wk := keys(doc)
	if strings.Join(ot, ",") != strings.Join(wt, ",") || strings.Join(ok, ",") != strings.Join(wk, ",") {
		t.Fatalf("key shape differs: agy %v/%v vs web %v/%v", ot, ok, wt, wk)
	}
	if err := storage.Save(doc); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := storage.Load(); !bytes.Equal(got, doc) {
		t.Fatal("keyring was rewritten by someone else before agy ran")
	}
	if ok, status := agyUsage(t); !ok {
		t.Fatalf("agy failed with the web-login credential (status %s)", status)
	}
	if got, _, _ := storage.Load(); !bytes.Equal(got, doc) {
		t.Log("note: keyring changed while agy ran (agy/foxy rewrote it)")
	}
	t.Log("web-login-shaped credential: agy -p /usage SUCCESS")
}
