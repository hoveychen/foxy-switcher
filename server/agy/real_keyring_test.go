package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
