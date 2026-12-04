package agy

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/store"
	"github.com/hoveychen/foxy-switcher/server/vault"
	vaultauth "github.com/hoveychen/foxy-switcher/server/vault/auth"
	"github.com/hoveychen/foxy-switcher/server/vault/httpclient"
	"github.com/hoveychen/foxy-switcher/server/vault/httpserver"
)

// TestRealRemoteLeaseInjectRestore runs the agent-mode RemoteManager against
// an in-process vault served over HTTP and the REAL agy keyring + binary.
// Skipped unless FOXY_AGY_REAL=1 (it rewrites the live agy login and restores
// it). Flow: vault holds a fake account → agent leases + injects it → a new
// agy must fail auth (injection honoured) → fake marked needs_reauth → agent
// switches lease to the real account (freshly refreshed token) → agy
// authenticates → Restore → keyring byte-identical, lease released.
func TestRealRemoteLeaseInjectRestore(t *testing.T) {
	if os.Getenv("FOXY_AGY_REAL") != "1" {
		t.Skip("set FOXY_AGY_REAL=1 to run against the real agy keyring")
	}
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := httptest.NewServer(httpserver.New(vault.NewInProc(st), st).Handler())
	defer srv.Close()

	storage := DefaultStorage()
	orig, found, err := storage.Load()
	if err != nil || !found {
		t.Fatalf("load real keyring: found=%v err=%v", found, err)
	}
	cred, err := ParseCredential(orig)
	if err != nil {
		t.Fatal(err)
	}
	// Vault side: the real account with a token the vault refreshed itself
	// (so it differs from the keyring's), plus a fake account.
	if err := Refresh(ctx, cred); err != nil {
		t.Fatalf("vault refresh of real account: %v", err)
	}
	real, _ := cred.Account()
	if err := st.Upsert(ctx, real); err != nil {
		t.Fatal(err)
	}
	fake, _ := ParseCredential([]byte(`{"token":{"access_token":"ya29.foxy-fake","token_type":"Bearer","refresh_token":"1//foxy-fake","expiry":"` +
		time.Now().Add(time.Hour).Format(time.RFC3339Nano) + `","expires_in":3599},"auth_method":"consumer","id_token_email":"foxy-fake@example.invalid"}`))
	fa, _ := fake.Account()
	if err := st.Upsert(ctx, fa); err != nil {
		t.Fatal(err)
	}
	// Real account starts ineligible so the first pick must be the fake.
	if err := st.MarkNeedsReauth(ctx, real.ID); err != nil {
		t.Fatal(err)
	}
	_ = st.MarkUsed(ctx, fa.ID)
	_ = st.MarkUsed(ctx, real.ID)

	token := vaultauth.NewToken()
	devID := vaultauth.NewID()
	if err := st.InsertDevice(ctx, store.Device{ID: devID, Name: "real-mac", TokenHash: vaultauth.HashToken(token), AllowAgy: true}); err != nil {
		t.Fatal(err)
	}
	c := httpclient.New(srv.URL)
	c.SetToken(token)
	m := NewRemoteManager(c, storage, dir, devID, nil)
	m.activityProbe = func() time.Duration { return 0 }
	defer func() {
		if err := m.Restore(); err != nil {
			t.Errorf("restore: %v", err)
		}
		after, _, _ := storage.Load()
		if !bytes.Equal(after, orig) {
			t.Errorf("keyring after restore differs from original (len %d vs %d)", len(after), len(orig))
		} else {
			t.Logf("restore: keyring byte-identical to original (%d bytes)", len(orig))
		}
		if ls, _ := st.ListActiveLeases(ctx); len(ls) != 0 {
			t.Errorf("leases still live after restore: %d", len(ls))
		}
	}()

	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if l, ok := leaseFor(t, st, fa.ID); !ok || l.DeviceID != devID {
		t.Fatal("fake account not leased to the agent")
	}
	if ok, status := agyUsage(t); ok {
		t.Fatalf("agy authenticated with the fake account injected (status %s)", status)
	} else {
		t.Logf("leased fake account injected: new agy fails as expected (status %s)", status)
	}

	// Fake dies, real comes back: the agent must move its lease and inject.
	_ = st.MarkNeedsReauth(ctx, fa.ID)
	if err := st.SetStatus(ctx, real.ID, store.StatusActive); err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if l, ok := leaseFor(t, st, real.ID); !ok || l.DeviceID != devID {
		t.Fatal("real account not leased after switch")
	}
	if _, ok := leaseFor(t, st, fa.ID); ok {
		t.Fatal("old lease on the fake account was not released")
	}
	cur, _, _ := storage.Load()
	if got, err := ParseCredential(cur); err != nil || got.Token.AccessToken != cred.Token.AccessToken {
		t.Fatal("keyring does not hold the vault's refreshed real token")
	}
	if ok, status := agyUsage(t); !ok {
		t.Fatalf("agy failed with the leased real account injected (status %s)", status)
	}
	t.Log("leased real account injected: agy -p /usage SUCCESS")
	if err := m.Reconcile(ctx); err != nil { // renew tick
		t.Fatal(err)
	}
}
