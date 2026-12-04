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
	"time"

	"github.com/hoveychen/foxy-switcher/server/selector"
	"github.com/hoveychen/foxy-switcher/server/store"
)

const (
	reconcileInterval = 5 * time.Second
	// preWriteRefreshLead: refresh a stored token before swapping it in when
	// it expires within this window. agy refreshes (and writes back) at
	// start-up when the token is expired or close to it; handing it a fresh
	// token avoids that extra keyring write racing ours.
	preWriteRefreshLead = 5 * time.Minute
)

// BackupFileName holds the pre-Foxy keyring value inside the data dir.
const BackupFileName = "agy-keyring.foxy-backup"

type backupFile struct {
	Existed bool   `json:"existed"`
	Data    []byte `json:"data,omitempty"`
}

// Manager mirrors the selected agy account into agy's keyring entry and
// restores the user's pre-Foxy login when the pool empties or Foxy stops.
//
// Measured agy v1.5.12 behaviour that shapes this design:
//   - agy reads the keyring only at process start. A swap affects agy
//     processes launched afterwards; running sessions keep their account.
//   - A running agy refreshes its in-memory token in the background (~at
//     expiry) and writes it back to the keyring, overwriting our swap with
//     *its* account. Reconcile therefore runs every few seconds: it first
//     reverse-syncs that fresher token into the matching pooled row, then
//     writes the selected account back.
type Manager struct {
	st         *store.Store
	storage    Storage
	backupPath string
	deviceID   string
	// assigned is the account this Manager last wrote. It, not whatever the
	// keyring shows, is the sticky "current" account: a running agy writing
	// its own account back must not be mistaken for a user switch.
	assigned int64
	logger   *log.Logger
	now      func() time.Time
	refresh  func(context.Context, *Credential) error
	// restoreOnQuit gates the restore on Stop / context cancel (the
	// "restore native login on quit" setting, shared with Claude). Off leaves
	// the pooled account in agy's keyring and keeps the backup file, so a
	// later restore still returns the true pre-Foxy login. Emptying the pool
	// always restores regardless.
	restoreOnQuit bool

	mu   sync.Mutex
	stop chan struct{}
	done chan struct{}
}

func NewManager(st *store.Store, storage Storage, dataDir string, logger *log.Logger) *Manager {
	if logger == nil {
		logger = log.Default()
	}
	return &Manager{
		st: st, storage: storage, backupPath: filepath.Join(dataDir, BackupFileName),
		logger: logger, now: time.Now, refresh: Refresh, restoreOnQuit: true,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
}

func (m *Manager) SetDeviceID(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deviceID = id
}

// SetRestoreOnQuit toggles whether stopping the manager restores the
// pre-Foxy agy login. Defaults to true.
func (m *Manager) SetRestoreOnQuit(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.restoreOnQuit = v
}

func (m *Manager) Start(ctx context.Context) {
	go func() {
		defer close(m.done)
		m.reconcileLogged(ctx)
		t := time.NewTicker(reconcileInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				m.shutdown()
				return
			case <-m.stop:
				m.shutdown()
				return
			case <-t.C:
				m.reconcileLogged(ctx)
			}
		}
	}()
}

func (m *Manager) Stop() {
	select {
	case <-m.stop:
	default:
		close(m.stop)
	}
	<-m.done
}

func (m *Manager) reconcileLogged(ctx context.Context) {
	if err := m.Reconcile(ctx); err != nil {
		m.logger.Printf("[agy] reconcile: %v", err)
	}
}

// shutdown runs when the manager stops: restore the pre-Foxy login unless the
// user turned restore-on-quit off.
func (m *Manager) shutdown() {
	m.mu.Lock()
	restore := m.restoreOnQuit
	m.mu.Unlock()
	if !restore {
		m.logger.Print("[agy] shutdown: restore_native_on_quit=false, leaving pooled account in agy keyring")
		return
	}
	m.restoreLogged()
}

func (m *Manager) restoreLogged() {
	if err := m.Restore(); err != nil {
		m.logger.Printf("[agy] restore: %v", err)
	}
}

// Reconcile makes agy's keyring entry hold the selected pooled account.
func (m *Manager) Reconcile(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	accounts, err := m.st.ListProvider(ctx, store.ProviderAgy)
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		return m.restoreLocked()
	}
	raw, existed, err := m.storage.Load()
	if err != nil {
		return fmt.Errorf("load agy keyring: %w", err)
	}
	var current *Credential
	if existed {
		current, _ = ParseCredential(raw)
	}
	currentID := int64(0)
	if current != nil {
		for i := range accounts {
			if current.Matches(&accounts[i]) {
				currentID = accounts[i].ID
				if err := m.reverseSync(ctx, current, &accounts[i]); err != nil {
					m.logger.Printf("[agy] reverse sync account %d: %v", accounts[i].ID, err)
				}
				break
			}
		}
	}

	now := m.now()
	auto, autoErr := m.st.GetAutoSwitch(ctx)
	if autoErr != nil {
		auto = store.DefaultAutoSwitch
	}
	sticky := currentID
	if m.assigned != 0 {
		sticky = m.assigned
	}
	selected, err := chooseSticky(accounts, sticky, m.deviceID, auto.Enabled, now)
	if err == nil && selected == nil {
		selected, err = selector.PickProvider(ctx, m.st, store.ProviderAgy, now)
	}
	if err != nil {
		if errors.Is(err, selector.ErrNoAvailable) {
			return m.restoreLocked()
		}
		return err
	}
	want, err := ParseCredential([]byte(selected.CredentialJSON))
	if err != nil {
		return fmt.Errorf("agy account %d credential: %w", selected.ID, err)
	}
	if current != nil && selected.ID == currentID && current.Token.AccessToken == want.Token.AccessToken {
		m.assigned = selected.ID
		return nil
	}
	if exp := want.ExpiresAt(); exp.IsZero() || exp.Sub(now) < preWriteRefreshLead {
		if err := m.refresh(ctx, want); err != nil {
			if IsPermanentRefreshError(err) {
				_ = m.st.MarkNeedsReauth(ctx, selected.ID)
			}
			// A stale token is still worth writing: agy refreshes it itself.
			m.logger.Printf("[agy] pre-swap refresh of account %d: %v", selected.ID, err)
		} else if err := m.persist(ctx, selected.ID, want); err != nil {
			return err
		}
	}
	if err := m.ensureBackup(raw, existed); err != nil {
		return err
	}
	out, err := want.Marshal()
	if err != nil {
		return err
	}
	if err := m.storage.Save(out); err != nil {
		return fmt.Errorf("write agy keyring: %w", err)
	}
	m.assigned = selected.ID
	if currentID != 0 && currentID != selected.ID {
		m.logger.Printf("[agy] keyring held account %d; switched to account %d (new agy sessions only)", currentID, selected.ID)
	}
	return m.st.MarkUsed(ctx, selected.ID)
}

// reverseSync stores a keyring token that agy refreshed itself, but only
// when it is at least as fresh as ours — an old agy session must not roll
// the stored copy back.
func (m *Manager) reverseSync(ctx context.Context, cur *Credential, acc *store.Account) error {
	exp := cur.ExpiresAt()
	if cur.Token.AccessToken == acc.AccessToken || exp.IsZero() || exp.UnixMilli() <= acc.ExpiresAt {
		return nil
	}
	return m.persist(ctx, acc.ID, cur)
}

func (m *Manager) persist(ctx context.Context, id int64, c *Credential) error {
	raw, err := c.Marshal()
	if err != nil {
		return err
	}
	var exp int64
	if t := c.ExpiresAt(); !t.IsZero() {
		exp = t.UnixMilli()
	}
	return m.st.UpdateProviderCredential(ctx, id, c.Token.AccessToken, c.Token.RefreshToken, exp, string(raw))
}

// ManagedAccountID reports which pooled agy account the keyring currently
// holds; zero for a native/unknown login or none.
func (m *Manager) ManagedAccountID(ctx context.Context) int64 {
	raw, found, err := m.storage.Load()
	if err != nil || !found {
		return 0
	}
	cur, err := ParseCredential(raw)
	if err != nil {
		return 0
	}
	accounts, err := m.st.ListProvider(ctx, store.ProviderAgy)
	if err != nil {
		return 0
	}
	for i := range accounts {
		if cur.Matches(&accounts[i]) {
			return accounts[i].ID
		}
	}
	return 0
}

// Storage exposes the backing store (used by the import endpoint).
func (m *Manager) Storage() Storage { return m.storage }

func (m *Manager) ensureBackup(current []byte, existed bool) error {
	if _, err := os.Stat(m.backupPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.Marshal(backupFile{Existed: existed, Data: current})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.backupPath), 0o700); err != nil {
		return err
	}
	tmp := m.backupPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.backupPath)
}

// Restore puts the pre-Foxy keyring value back verbatim (or deletes the
// entry if there was none) and drops the backup. No-op without a backup.
// Running agy sessions keep their in-memory account and may write it back
// on their next token refresh — that cannot be prevented from outside.
func (m *Manager) Restore() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restoreLocked()
}

func (m *Manager) restoreLocked() error {
	raw, err := os.ReadFile(m.backupPath)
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
	m.assigned = 0
	if b.Existed {
		if err := m.storage.Save(b.Data); err != nil {
			return err
		}
	} else if err := m.storage.Delete(); err != nil {
		return err
	}
	return os.Remove(m.backupPath)
}

// chooseSticky mirrors Codex's policy: a device pin wins, else keep the
// account already in the keyring, else (auto on) ask the LRU picker by
// returning nil, nil. Gemini-quota awareness comes from selector.IsEligible:
// the usage poller projects the Gemini group into the five_hour / seven_day
// slots, so an exhausted current account stops being eligible and auto mode
// moves on; with auto off it falls through to ErrNoAvailable (restore native),
// exactly like Codex manual mode.
func chooseSticky(accounts []store.Account, currentID int64, deviceID string, autoEnabled bool, now time.Time) (*store.Account, error) {
	var current, pinned *store.Account
	for i := range accounts {
		a := accounts[i]
		if a.Provider != store.ProviderAgy || !selector.IsEligible(a, now) {
			continue
		}
		if a.ID == currentID {
			c := a
			current = &c
		}
		if pinnedForDevice(a, deviceID) && (pinned == nil || a.ID < pinned.ID) {
			c := a
			pinned = &c
		}
	}
	if pinned != nil && pinned.ID != currentID {
		return pinned, nil
	}
	if current != nil {
		return current, nil
	}
	if !autoEnabled {
		return nil, selector.ErrNoAvailable
	}
	return nil, nil
}

func pinnedForDevice(a store.Account, deviceID string) bool {
	if a.PinnedDeviceID != "" {
		return a.PinnedDeviceID == deviceID
	}
	return a.LastUsedAt == 0
}
