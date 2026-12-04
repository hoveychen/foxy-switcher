package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hoveychen/foxy-switcher/server/selector"
	"github.com/hoveychen/foxy-switcher/server/sessionprobe"
	"github.com/hoveychen/foxy-switcher/server/store"
	"github.com/hoveychen/foxy-switcher/server/vault"
)

// remoteLeaseTTL matches Codex's agent lease TTL: renewed every reconcile
// tick (5s), so a crashed agent frees its account within a minute.
const remoteLeaseTTL = time.Minute

// conversationActivityExt is the file agy appends to on every turn: each
// conversation is a SQLite db under ~/.gemini/antigravity-cli/conversations
// in WAL mode, so the -wal file's mtime moves with real use.
const conversationActivityExt = ".db-wal"

var errIdleParked = errors.New("agy: idle, lease parked")

// RemoteManager is the agent-mode counterpart to Manager: the vault owns the
// pool (selection, refresh, persistence) and hands this device a lease; the
// manager writes the leased account into agy's keyring entry, keeps it there,
// renews the lease, and restores the user's own login on exit.
//
// Token refresh stays on the vault (refresh.Scheduler.refreshAgy), exactly
// like Codex: the agent never calls Google. A running agy refreshes its own
// in-memory token and writes it back to the keyring; Reconcile reverse-syncs
// such a fresher token to the vault and then re-asserts the leased account
// (which matters when agy wrote back a *different* account it was started
// with). Because Google does not rotate agy refresh tokens, a refresh on
// either side never invalidates the other's copy.
type RemoteManager struct {
	svc        vault.Service
	storage    Storage
	backupPath string
	deviceID   string
	logger     *log.Logger

	// activityDir is agy's conversations dir; empty disables the idle probe
	// (idleFor reports active, so this device never yields its slot).
	activityDir   string
	idleThreshold time.Duration
	activityProbe func() time.Duration // test seam

	mu               sync.Mutex
	currentAccountID atomic.Int64
	currentLeaseID   string
	selectedAt       time.Time
	restoreOnQuit    bool
	autoSwitchSource func(context.Context) (vault.AutoSwitch, error)
	stop             chan struct{}
	done             chan struct{}
	lastErr          string // only touched by the Start goroutine
}

func NewRemoteManager(svc vault.Service, storage Storage, dataDir, deviceID string, logger *log.Logger) *RemoteManager {
	if logger == nil {
		logger = log.Default()
	}
	return &RemoteManager{
		svc: svc, storage: storage, backupPath: filepath.Join(dataDir, BackupFileName),
		deviceID: deviceID, logger: logger,
		idleThreshold: vault.DefaultIdleReclaimThreshold,
		restoreOnQuit: true, stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// DefaultConversationsDir is where agy keeps per-conversation databases.
func DefaultConversationsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "conversations"), nil
}

// SetActivityDir enables the idle probe. Call before Start.
func (m *RemoteManager) SetActivityDir(dir string) {
	if m != nil {
		m.activityDir = dir
	}
}

func (m *RemoteManager) SetRestoreOnQuit(v bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.restoreOnQuit = v
}

func (m *RemoteManager) SetAutoSwitchSource(src func(context.Context) (vault.AutoSwitch, error)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.autoSwitchSource = src
}

func (m *RemoteManager) Start(ctx context.Context) {
	go func() {
		defer close(m.done)
		m.reconcileLogged(ctx)
		t := time.NewTicker(reconcileInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				m.shutdownLogged()
				return
			case <-m.stop:
				m.shutdownLogged()
				return
			case <-t.C:
				m.reconcileLogged(ctx)
			}
		}
	}()
}

func (m *RemoteManager) Stop() {
	select {
	case <-m.stop:
	default:
		close(m.stop)
	}
	<-m.done
}

// reconcileLogged logs a reconcile error only when it differs from the last
// one: on a host without a usable keyring (headless Linux) the same failure
// would otherwise repeat every 5 seconds forever.
func (m *RemoteManager) reconcileLogged(ctx context.Context) {
	err := m.Reconcile(ctx)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg != m.lastErr {
		if err != nil {
			m.logger.Printf("[agy-agent] reconcile: %v", err)
		} else {
			m.logger.Printf("[agy-agent] reconcile recovered")
		}
		m.lastErr = msg
	}
}

func (m *RemoteManager) shutdownLogged() {
	if err := m.shutdown(); err != nil {
		m.logger.Printf("[agy-agent] shutdown: %v", err)
	}
}

// NoteExplicitSelect marks the device active after the vault accepted a
// "use now" on an agy account, then reconciles immediately. Other providers
// are ignored.
func (m *RemoteManager) NoteExplicitSelect(ctx context.Context, accountID int64) error {
	if m == nil {
		return nil
	}
	accounts, err := m.svc.ListAccounts(ctx)
	if err != nil {
		return err
	}
	for i := range accounts {
		if accounts[i].ID == accountID {
			if accounts[i].Provider != store.ProviderAgy {
				return nil
			}
			m.mu.Lock()
			m.selectedAt = time.Now()
			m.mu.Unlock()
			return m.Reconcile(ctx)
		}
	}
	return nil
}

func (m *RemoteManager) Reconcile(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, existed, err := m.storage.Load()
	if err != nil {
		return fmt.Errorf("load agy keyring: %w", err)
	}
	var current *Credential
	if existed {
		current, _ = ParseCredential(raw)
	}
	if current != nil {
		if err := m.reverseSync(ctx, current); err != nil {
			m.logger.Printf("[agy-agent] reverse sync skipped: %v", err)
		}
	}

	idleFor := m.idleFor()
	if idleFor >= m.idleThreshold && m.currentLeaseID == "" {
		return nil
	}

	accounts, err := m.svc.ListAccounts(ctx)
	if err != nil {
		return err
	}
	auto := vault.AutoSwitch{Enabled: true, Policy: "lru"}
	if m.autoSwitchSource != nil {
		if v, e := m.autoSwitchSource(ctx); e == nil {
			auto = v
		}
	} else if v, e := m.svc.GetAutoSwitch(ctx); e == nil {
		auto = v
	}
	now := time.Now()
	selected, err := chooseSticky(accounts, m.currentAccountID.Load(), m.deviceID, auto.Enabled, now)
	if err == nil && selected == nil {
		selected, err = m.svc.PickProviderForDevice(ctx, now, m.deviceID, store.ProviderAgy)
	}
	if err != nil {
		if errors.Is(err, selector.ErrNoAvailable) {
			return m.restoreLocked(ctx)
		}
		return err
	}
	want, err := ParseCredential([]byte(selected.CredentialJSON))
	if err != nil {
		return fmt.Errorf("agy account %d credential: %w", selected.ID, err)
	}
	lease, err := m.ensureLease(ctx, selected.ID, idleFor)
	if err != nil {
		if errors.Is(err, errIdleParked) {
			return nil
		}
		if errors.Is(err, selector.ErrNoAvailable) {
			return m.restoreLocked(ctx)
		}
		return err
	}
	if current != nil && current.Matches(selected) && current.Token.AccessToken == want.Token.AccessToken {
		m.currentAccountID.Store(selected.ID)
		m.currentLeaseID = lease.ID
		return nil
	}
	if err := ensureBackupAt(m.backupPath, raw, existed); err != nil {
		return err
	}
	out, err := want.Marshal()
	if err != nil {
		return err
	}
	if err := m.storage.Save(out); err != nil {
		return fmt.Errorf("write agy keyring: %w", err)
	}
	prev := m.currentAccountID.Load()
	m.currentAccountID.Store(selected.ID)
	m.currentLeaseID = lease.ID
	if prev != selected.ID {
		m.logger.Printf("[agy-agent] injected account %d (new agy sessions only)", selected.ID)
	}
	return m.svc.MarkUsed(ctx, selected.ID)
}

// ensureLease mirrors openai.RemoteManager.ensureLease: renew the held lease
// (reporting idleFor), park when an idle device lost it, otherwise acquire.
func (m *RemoteManager) ensureLease(ctx context.Context, accountID int64, idleFor time.Duration) (vault.Lease, error) {
	active := idleFor < m.idleThreshold
	if m.currentLeaseID != "" && m.currentAccountID.Load() == accountID {
		lease, err := m.svc.RenewLease(ctx, m.currentLeaseID, remoteLeaseTTL, idleFor)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, vault.ErrLeaseNotFound) {
			return vault.Lease{}, err
		}
		if !active {
			m.currentLeaseID = ""
			return vault.Lease{}, errIdleParked
		}
	}
	oldLease := m.currentLeaseID
	lease, err := m.svc.AcquireLease(ctx, accountID, m.deviceID, remoteLeaseTTL)
	if err != nil {
		if errors.Is(err, vault.ErrLeaseLocked) {
			m.currentLeaseID = ""
			m.currentAccountID.Store(0)
		}
		return vault.Lease{}, err
	}
	if oldLease != "" && oldLease != lease.ID {
		if err := m.svc.ReleaseLease(ctx, oldLease); err != nil {
			m.logger.Printf("[agy-agent] release previous lease %s: %v", oldLease, err)
		}
	}
	return lease, nil
}

// reverseSync pushes a token agy refreshed itself up to the vault, but only
// when it is strictly fresher than the vault's copy so an old session can't
// roll the pool back.
func (m *RemoteManager) reverseSync(ctx context.Context, cur *Credential) error {
	exp := cur.ExpiresAt()
	if exp.IsZero() {
		return nil
	}
	accounts, err := m.svc.ListAccounts(ctx)
	if err != nil {
		return err
	}
	for i := range accounts {
		a := &accounts[i]
		if !cur.Matches(a) {
			continue
		}
		if cur.Token.AccessToken == a.AccessToken || exp.UnixMilli() <= a.ExpiresAt {
			return nil
		}
		raw, err := cur.Marshal()
		if err != nil {
			return err
		}
		return m.svc.UpdateProviderCredential(ctx, a.ID, cur.Token.AccessToken, cur.Token.RefreshToken, exp.UnixMilli(), string(raw))
	}
	return nil
}

func (m *RemoteManager) idleFor() time.Duration {
	var idle time.Duration
	if m.activityProbe != nil {
		idle = m.activityProbe()
	} else {
		idle = sessionprobe.IdleFor(m.activityDir, conversationActivityExt, time.Now())
	}
	if !m.selectedAt.IsZero() {
		if since := time.Since(m.selectedAt); since < idle {
			idle = since
		}
	}
	return idle
}

// ManagedAccountID is the pooled account this device currently injects
// (lock-free, for /api/cred/status and the accounts in-use badge).
func (m *RemoteManager) ManagedAccountID() int64 {
	if m == nil {
		return 0
	}
	return m.currentAccountID.Load()
}

func (m *RemoteManager) Restore() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restoreLocked(context.Background())
}

func (m *RemoteManager) shutdown() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.restoreOnQuit {
		return m.restoreLocked(context.Background())
	}
	return m.releaseLeaseLocked(context.Background())
}

func (m *RemoteManager) restoreLocked(ctx context.Context) error {
	if err := restoreBackupAt(m.backupPath, m.storage); err != nil {
		return err
	}
	return m.releaseLeaseLocked(ctx)
}

func (m *RemoteManager) releaseLeaseLocked(ctx context.Context) error {
	if m.currentLeaseID != "" {
		if err := m.svc.ReleaseLease(ctx, m.currentLeaseID); err != nil {
			return err
		}
	}
	m.currentAccountID.Store(0)
	m.currentLeaseID = ""
	return nil
}

// ensureBackupAt / restoreBackupAt use Manager's backup file format: the
// first write records the pre-Foxy keyring value; restore puts it back
// verbatim (or deletes the entry) and removes the backup. (Manager keeps its
// own copies to stay untouched by this change; agent and combined mode never
// run both managers in one process.)
func ensureBackupAt(path string, current []byte, existed bool) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.Marshal(backupFile{Existed: existed, Data: current})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func restoreBackupAt(path string, storage Storage) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var b backupFile
	if err := json.Unmarshal(raw, &b); err != nil {
		return fmt.Errorf("parse agy keyring backup: %w", err)
	}
	if b.Existed {
		if err := storage.Save(b.Data); err != nil {
			return err
		}
	} else if err := storage.Delete(); err != nil {
		return err
	}
	return os.Remove(path)
}
