package agy

import (
	"bytes"
	"context"
	"errors"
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

// remoteFixture is a real vault (SQLite → InProc → httpserver) reached by an
// agent through httpclient, exactly the agent-mode wire path.
type remoteFixture struct {
	t   *testing.T
	st  *store.Store
	url string
}

func newRemoteFixture(t *testing.T) *remoteFixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(httpserver.New(vault.NewInProc(st), st).Handler())
	t.Cleanup(srv.Close)
	return &remoteFixture{t: t, st: st, url: srv.URL}
}

func (f *remoteFixture) seedAgy(email, at string, exp time.Time) *store.Account {
	f.t.Helper()
	c, err := ParseCredential(credJSON(email, at, "rt-"+email, exp))
	if err != nil {
		f.t.Fatal(err)
	}
	acc, err := c.Account()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.Upsert(context.Background(), acc); err != nil {
		f.t.Fatal(err)
	}
	// Upsert seeds LastUsedAt=0, which agents read as the global "use now"
	// pin; give every seeded row a used-at so selection is plain LRU.
	if err := f.st.MarkUsed(context.Background(), acc.ID); err != nil {
		f.t.Fatal(err)
	}
	return acc
}

type agent struct {
	id      string
	kr      *fakeKeyring
	storage *KeyringStorage
	m       *RemoteManager
	dataDir string
}

// pairAgent inserts a paired device row and returns an agent wired to the
// vault over HTTP with its own fake keyring and data dir.
func (f *remoteFixture) pairAgent(name string, allowAgy bool) *agent {
	f.t.Helper()
	token := vaultauth.NewToken()
	id := vaultauth.NewID()
	if err := f.st.InsertDevice(context.Background(), store.Device{
		ID: id, Name: name, TokenHash: vaultauth.HashToken(token),
		AllowClaude: true, AllowAgy: allowAgy,
	}); err != nil {
		f.t.Fatal(err)
	}
	c := httpclient.New(f.url)
	c.SetToken(token)
	kr := newFakeKeyring()
	storage := &KeyringStorage{Keyring: kr}
	dataDir := f.t.TempDir()
	m := NewRemoteManager(c, storage, dataDir, id, nil)
	m.activityProbe = func() time.Duration { return 0 }
	return &agent{id: id, kr: kr, storage: storage, m: m, dataDir: dataDir}
}

func (a *agent) keyringEmail(t *testing.T) string {
	t.Helper()
	raw, found, err := a.storage.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return ""
	}
	c, err := ParseCredential(raw)
	if err != nil {
		t.Fatal(err)
	}
	return c.IDTokenEmail
}

func leaseFor(t *testing.T, st *store.Store, accountID int64) (store.LeaseWithDevice, bool) {
	t.Helper()
	ls, err := st.ListActiveLeases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.AccountID == accountID {
			return l, true
		}
	}
	return store.LeaseWithDevice{}, false
}

func TestRemoteManagerLeaseInjectRenewRestore(t *testing.T) {
	ctx := context.Background()
	f := newRemoteFixture(t)
	acc := f.seedAgy("pool@example.com", "at-pool", time.Now().Add(50*time.Minute))
	a := f.pairAgent("mac", true)
	native := credJSON("me@example.com", "at-me", "rt-me", time.Now().Add(time.Hour))
	a.kr.vals[KeyringService+"/"+KeyringAccount] = string(native)

	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := a.keyringEmail(t); got != "pool@example.com" {
		t.Fatalf("keyring holds %q, want pooled account", got)
	}
	l1, ok := leaseFor(t, f.st, acc.ID)
	if !ok || l1.DeviceID != a.id || a.m.ManagedAccountID() != acc.ID {
		t.Fatalf("lease=%+v ok=%v managed=%d", l1, ok, a.m.ManagedAccountID())
	}

	// Renew: same lease id, later expiry, no extra keyring write.
	writes := a.kr.writes
	time.Sleep(5 * time.Millisecond)
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatalf("renew Reconcile: %v", err)
	}
	l2, _ := leaseFor(t, f.st, acc.ID)
	if l2.ID != l1.ID || l2.ExpiresAt <= l1.ExpiresAt {
		t.Fatalf("lease not renewed in place: %+v -> %+v", l1, l2)
	}
	if a.kr.writes != writes {
		t.Fatalf("steady-state reconcile rewrote the keyring (%d -> %d)", writes, a.kr.writes)
	}

	if err := a.m.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := a.kr.vals[KeyringService+"/"+KeyringAccount]; !bytes.Equal([]byte(got), native) {
		t.Fatalf("native login not restored byte-for-byte")
	}
	if _, ok := leaseFor(t, f.st, acc.ID); ok || a.m.ManagedAccountID() != 0 {
		t.Fatal("lease not released on restore")
	}
	if _, err := os.Stat(filepath.Join(a.dataDir, BackupFileName)); !os.IsNotExist(err) {
		t.Fatalf("backup still present: %v", err)
	}
}

func TestRemoteManagerRestoreDeletesWhenNoNativeLogin(t *testing.T) {
	ctx := context.Background()
	f := newRemoteFixture(t)
	f.seedAgy("pool@example.com", "at-pool", time.Now().Add(50*time.Minute))
	a := f.pairAgent("mac", true)
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if a.keyringEmail(t) == "" {
		t.Fatal("nothing injected")
	}
	a.m.Start(ctx)
	a.m.Stop() // shutdown with restoreOnQuit=true (default)
	if _, ok := a.kr.vals[KeyringService+"/"+KeyringAccount]; ok {
		t.Fatal("keyring entry should be deleted: there was no login before Foxy")
	}
}

func TestRemoteManagerTwoDevicesAreExclusive(t *testing.T) {
	ctx := context.Background()
	f := newRemoteFixture(t)
	only := f.seedAgy("only@example.com", "at-only", time.Now().Add(50*time.Minute))
	a := f.pairAgent("a", true)
	b := f.pairAgent("b", true)

	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if a.keyringEmail(t) != "only@example.com" {
		t.Fatal("device a did not get the account")
	}
	if b.keyringEmail(t) != "" || b.m.ManagedAccountID() != 0 {
		t.Fatal("device b must not inject an account device a holds")
	}

	// A second account lets b in, and the two hold different accounts.
	second := f.seedAgy("second@example.com", "at-second", time.Now().Add(50*time.Minute))
	if err := b.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if b.keyringEmail(t) != "second@example.com" || b.m.ManagedAccountID() != second.ID {
		t.Fatalf("device b got %q", b.keyringEmail(t))
	}

	// a quits → its account frees up; b keeps its own (sticky).
	if err := a.m.Restore(); err != nil {
		t.Fatal(err)
	}
	if _, ok := leaseFor(t, f.st, only.ID); ok {
		t.Fatal("a's lease survived restore")
	}
	if err := b.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if b.m.ManagedAccountID() != second.ID {
		t.Fatal("b should stay on its account")
	}
}

func TestRemoteManagerReverseSyncsFresherTokenAndReassertsAccount(t *testing.T) {
	ctx := context.Background()
	f := newRemoteFixture(t)
	acc := f.seedAgy("pool@example.com", "at-pool", time.Now().Add(10*time.Minute))
	a := f.pairAgent("mac", true)
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// The running agy refreshed the pooled account and wrote it back.
	fresh := time.Now().Add(59 * time.Minute)
	a.kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("pool@example.com", "at-agy-refreshed", "rt-pool@example.com", fresh))
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := f.st.Get(ctx, acc.ID)
	if got.AccessToken != "at-agy-refreshed" || got.ExpiresAt != fresh.UnixMilli() {
		t.Fatalf("fresher token not synced to vault: at=%q", got.AccessToken)
	}

	// An older agy session writes back an *expired* token: vault copy wins,
	// and the keyring is put back to the vault's token.
	a.kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("pool@example.com", "at-stale", "rt-pool@example.com", time.Now().Add(-time.Minute)))
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = f.st.Get(ctx, acc.ID)
	if got.AccessToken != "at-agy-refreshed" {
		t.Fatal("stale local token rolled the vault back")
	}
	raw, _, _ := a.storage.Load()
	if c, _ := ParseCredential(raw); c.Token.AccessToken != "at-agy-refreshed" {
		t.Fatalf("keyring not re-asserted, holds %q", c.Token.AccessToken)
	}

	// agy started with the user's own login writes *that* back: re-assert.
	a.kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("me@example.com", "at-me", "rt-me", time.Now().Add(time.Hour)))
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if a.keyringEmail(t) != "pool@example.com" {
		t.Fatal("foreign write-back not overridden")
	}
}

func TestRemoteManagerDeviceWithoutAgyGrantLeavesKeyringAlone(t *testing.T) {
	ctx := context.Background()
	f := newRemoteFixture(t)
	acc := f.seedAgy("pool@example.com", "at-pool", time.Now().Add(50*time.Minute))
	a := f.pairAgent("claude-only", false)
	native := credJSON("me@example.com", "at-me", "rt-me", time.Now().Add(time.Hour))
	a.kr.vals[KeyringService+"/"+KeyringAccount] = string(native)
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if a.kr.writes != 0 || a.m.ManagedAccountID() != 0 {
		t.Fatal("ungranted device injected an agy account")
	}
	if _, ok := leaseFor(t, f.st, acc.ID); ok {
		t.Fatal("ungranted device took a lease")
	}

	// Admin grants agy → next tick injects; revoking it → restores.
	if err := f.st.SetDeviceProviders(ctx, a.id, true, false, false, false, true); err != nil {
		t.Fatal(err)
	}
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if a.keyringEmail(t) != "pool@example.com" {
		t.Fatal("granted device did not inject")
	}
	if err := f.st.SetDeviceProviders(ctx, a.id, true, false, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := a.kr.vals[KeyringService+"/"+KeyringAccount]; got != string(native) {
		t.Fatal("revoked device did not restore the native login")
	}
}

func TestRemoteManagerIdleDeviceDoesNotTakeASlot(t *testing.T) {
	ctx := context.Background()
	f := newRemoteFixture(t)
	acc := f.seedAgy("pool@example.com", "at-pool", time.Now().Add(50*time.Minute))
	a := f.pairAgent("idle", true)
	a.m.activityProbe = func() time.Duration { return time.Hour }
	if err := a.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := leaseFor(t, f.st, acc.ID); ok || a.kr.writes != 0 {
		t.Fatal("idle device grabbed an agy account")
	}
	// "Use now" counts as activity.
	if err := a.m.NoteExplicitSelect(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	if a.m.ManagedAccountID() != acc.ID {
		t.Fatal("explicit select did not inject")
	}
}

func TestRemoteManagerAcquireLockedDropsStickiness(t *testing.T) {
	// Direct InProc: another device steals the account between ticks (e.g.
	// idle-reclaim). The agent must report the lock and re-pick next tick.
	ctx := context.Background()
	f := newRemoteFixture(t)
	acc := f.seedAgy("pool@example.com", "at-pool", time.Now().Add(50*time.Minute))
	svc := vault.NewInProc(f.st)
	m := NewRemoteManager(svc, &KeyringStorage{Keyring: newFakeKeyring()}, t.TempDir(), "dev-a", nil)
	m.activityProbe = func() time.Duration { return 0 }
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	l, _ := leaseFor(t, f.st, acc.ID)
	if err := f.st.ReleaseLease(ctx, l.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcquireLease(ctx, acc.ID, "dev-b", time.Minute); err != nil {
		t.Fatal(err)
	}
	err := m.Reconcile(ctx)
	if !errors.Is(err, vault.ErrLeaseLocked) {
		t.Fatalf("Reconcile err = %v, want ErrLeaseLocked", err)
	}
	if m.ManagedAccountID() != 0 {
		t.Fatal("stickiness to a foreign-held account not dropped")
	}
}
