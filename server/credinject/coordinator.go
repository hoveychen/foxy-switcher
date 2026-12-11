package credinject

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hoveychen/foxy-switcher/server/activity"
	"github.com/hoveychen/foxy-switcher/server/selector"
	"github.com/hoveychen/foxy-switcher/server/store"
	"github.com/hoveychen/foxy-switcher/server/vault"
)

// Default cadences for the Coordinator. The reconcile interval matches the
// old HookCoordinator's 5-second beat (mutation routes also call Trigger()
// for sub-second response). The reverse-sync interval is slower because the
// only thing it catches is Claude Code refreshing tokens behind our back —
// 30s is plenty of slack between the rotation happening and us reflecting
// it back into the store.
const (
	DefaultReconcileInterval   = 5 * time.Second
	DefaultReverseSyncInterval = 30 * time.Second

	// DefaultLeaseTTL is comfortable headroom over reconcileInterval — the
	// reconcile loop renews on every tick, so even if the daemon misses one
	// (suspended laptop, blocked goroutine), the next tick still lands well
	// before the lease lapses.
	DefaultLeaseTTL = time.Minute

	// StartupGracePeriod is how long bootstrap suppresses the keychain
	// restore-on-no-available path. Sized to lease TTL + sweep cadence so a
	// stale lease left by another device (or our own previous process) has
	// time to expire and become Pickable before we conclude the pool is
	// empty and blank the user's keychain.
	StartupGracePeriod = 90 * time.Second
)

// errIdleParked is refreshLease's benign "I'm idle and hold no slot, so I did
// nothing" result. reconcile treats it like any other non-nil error (bail this
// tick without writing the keychain), but it carries no failure — it's the
// steady state of an idle, parked agent waiting for the user to return.
var errIdleParked = errors.New("credinject: idle, lease parked")

// Coordinator owns the credinjection state machine. One instance per daemon.
//
// Lifecycle:
//   - Construct via New.
//   - Wire mutation triggers: every account-state change should call
//     Trigger() on its way out (the existing Hook plumbing did this; we
//     reuse the same call sites).
//   - Run on its own goroutine until the parent ctx is done.
//   - On graceful shutdown, call RestoreOnShutdown to put the user's native
//     credentials back.
type Coordinator struct {
	svc     vault.Service
	logger  *log.Logger
	backend Backend
	dataDir string
	clock   func() time.Time

	// claudeConfigPath is the absolute path to ~/.claude.json. When non-empty,
	// reconcile syncs the injected account's oauthAccount + hasCompletedOnboarding
	// into it, and snapshot/restore preserve the user's original identity there.
	// Empty disables all claude.json profile writes — the default for tests and
	// the safe fallback if the wiring can't resolve a home dir. Set via
	// SetClaudeConfigPath from main.go / agent.go after construction.
	claudeConfigPath string

	// Bus is the optional activity hub the coordinator emits cred.injected /
	// cred.restored / cred.failed events to. Nil-safe — set via SetBus once
	// the bus is constructed in main; tests leave it nil.
	bus *activity.Bus

	reconcileInterval   time.Duration
	reverseSyncInterval time.Duration

	trigger chan struct{}

	// deviceID identifies this agent to the vault. Random per process; Step 4
	// will persist it so the same machine reuses an ID across restarts (so
	// the vault can recognise the same physical agent reattaching).
	deviceID string
	// leaseTTL is the lifetime requested on AcquireLease/RenewLease. The
	// reconcile loop renews on every tick.
	leaseTTL time.Duration

	// activityDir is ~/.claude/projects — the tree Claude Code writes session
	// transcripts into. idleFor() derives last-real-activity from the newest
	// transcript mtime there. Empty disables the probe (idleFor reports active),
	// which turns idle-reclaim off for this agent. Set via SetActivityDir.
	activityDir string
	// idleThreshold is how long without local activity before this agent stops
	// competing for a slot: at/above it, refreshLease won't acquire a new lease
	// (only renew a held one) and, once reclaimed, stays parked. Kept equal to
	// the vault's reclaim threshold so both sides agree on "idle".
	idleThreshold time.Duration
	// activityProbe, when non-nil, replaces the filesystem probe — a test seam
	// so unit tests can drive idleFor deterministically without touching disk.
	activityProbe func() time.Duration

	mu               sync.Mutex
	currentAccountID int64
	currentLeaseID   string
	lastAccessHash   string
	// restoreOnQuit gates the shutdown restore path. True (default) puts the
	// user's native blob back when the daemon exits cleanly; false leaves the
	// last-injected credential in the keychain — useful when a user wants
	// Claude Code to keep using the foxy account between sessions.
	restoreOnQuit bool

	// startupGraceUntil suppresses the "warn about no-available accounts"
	// path of handleNoAvailable while it is in the future. bootstrap sets
	// it to clock+StartupGracePeriod so the very first reconcile can't
	// noisily warn just because the vault briefly has no eligible account
	// (typical cause: another device on the same vault is still holding a
	// lease).
	startupGraceUntil time.Time

	// noAvailableEmitted is set when handleNoAvailable emits its warn and
	// cleared by reconcile when an eligible account is found again. Without
	// this latch a multi-minute rate-limit storm would post a warn into the
	// activity log every reconcile tick (12/min). Reset on the success path
	// regardless of whether the choose() result needed a keychain write —
	// "any eligible account" is the recovery signal, not "we wrote the
	// keychain again".
	noAvailableEmitted bool

	// autoSwitchSource, when non-nil, replaces svc.GetAutoSwitch as the
	// authority for "is auto-switch enabled?". Agent mode wires this to a
	// local store-backed lookup so the desktop's per-agent toggle (which
	// writes to agent-activity.db via /api/auto-switch) actually drives
	// credinject's choose() decision instead of being silently ignored.
	// Daemon/combined mode leaves it nil — the in-process svc already reads
	// the same store the frontend writes to.
	autoSwitchSource func(context.Context) (vault.AutoSwitch, error)
}

// SetAutoSwitchSource overrides where Coordinator reads auto-switch from.
// Agent mode passes a closure backed by its local store.GetAutoSwitch so
// the per-agent kv row drives behaviour. Pass nil to revert to svc.
func (c *Coordinator) SetAutoSwitchSource(fn func(context.Context) (vault.AutoSwitch, error)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Stub: store the function but choose() still asks svc until P2.
	c.autoSwitchSource = fn
}

// SetBus wires the activity bus after construction. Optional — when nil,
// emit calls below silently no-op (Bus methods are nil-safe). Tests that
// don't care about activity simply don't call SetBus.
func (c *Coordinator) SetBus(b *activity.Bus) {
	if c == nil {
		return
	}
	c.bus = b
}

// SetClaudeConfigPath wires the absolute path to ~/.claude.json so reconcile
// can keep the CLI's oauthAccount + hasCompletedOnboarding in sync with the
// injected token. Call once after New (main.go / agent.go) with
// DefaultClaudeConfigPath(); leave unset in tests that don't exercise the
// profile path. Safe on a nil receiver.
func (c *Coordinator) SetClaudeConfigPath(path string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claudeConfigPath = path
}

// New constructs a Coordinator. The dataDir is where injected.json /
// native-cred-backup.json live (typically ~/.foxy-switcher).
//
// deviceID identifies this agent to the vault for lease bookkeeping. Agent
// mode passes the pair-assigned cfg.DeviceID so the vault's devices/leases
// tables stay coherent across restarts. Pass "" to fall back to a per-dataDir
// persisted ID — daemon/combined mode and tests use that path.
//
// Why the persistence matters: the vault's leases table is keyed by
// (account_id, device_id). If a previous process exited without releasing
// (kill -9, OS reboot, Tauri crash) and the new process gets a fresh random
// device_id, AcquireLease returns ErrLeaseLocked until the stale row's TTL
// expires (≤60s). During that window the coordinator falls back to "no
// available account" and restores the user's native credentials, blanking
// the keychain for ~minutes — exactly the "agent doesn't auto-inject on
// startup" symptom we hit in production.
func New(svc vault.Service, backend Backend, dataDir string, logger *log.Logger, deviceID string) *Coordinator {
	if logger == nil {
		logger = log.Default()
	}
	if deviceID == "" {
		deviceID = loadOrGenDeviceID(dataDir, logger)
	}
	return &Coordinator{
		svc:                 svc,
		logger:              logger,
		backend:             backend,
		dataDir:             dataDir,
		clock:               time.Now,
		reconcileInterval:   DefaultReconcileInterval,
		reverseSyncInterval: DefaultReverseSyncInterval,
		trigger:             make(chan struct{}, 1),
		deviceID:            deviceID,
		leaseTTL:            DefaultLeaseTTL,
		idleThreshold:       vault.DefaultIdleReclaimThreshold,
		restoreOnQuit:       true,
	}
}

// SetActivityDir wires ~/.claude/projects so idleFor() can measure last-real-
// activity from Claude Code's session transcripts, enabling idle-lease-reclaim.
// main.go / agent.go pass DefaultClaudeProjectsDir(); leaving it unset (the
// default, and what tests do) disables the probe — idleFor then always reports
// active, so this agent never marks its lease reclaimable. Safe on a nil
// receiver.
func (c *Coordinator) SetActivityDir(dir string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activityDir = dir
}

// newDeviceID returns a random opaque identifier.
func newDeviceID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// Crypto/rand failure is fatal-grade — falling back to a degenerate
		// fixed ID would silently collapse multiple agents into one slot.
		panic("credinject: rand.Read failed: " + err.Error())
	}
	return hex.EncodeToString(buf[:])
}

// deviceIDFile is where loadOrGenDeviceID stashes the persisted ID for
// daemon/combined mode. Agent mode bypasses this entirely by passing the
// pair-assigned cfg.DeviceID into New.
const deviceIDFile = "device-id"

// loadOrGenDeviceID returns a deviceID that survives across process restarts
// for the same dataDir. On first call it generates a fresh ID and writes it;
// on subsequent calls it reads the file. Read errors and partial writes both
// fall back to a fresh in-memory ID so a corrupted file never wedges startup
// (the cost is one extra "stale lease 60s" cycle, not a crash).
func loadOrGenDeviceID(dataDir string, logger *log.Logger) string {
	path := filepath.Join(dataDir, deviceIDFile)
	if buf, err := os.ReadFile(path); err == nil {
		id := strings.TrimSpace(string(buf))
		if id != "" {
			return id
		}
	} else if !os.IsNotExist(err) {
		logger.Printf("[credinject] read %s: %v (regenerating)", path, err)
	}
	id := newDeviceID()
	if err := os.WriteFile(path, []byte(id), 0o600); err != nil {
		logger.Printf("[credinject] persist device-id: %v (will regenerate next start)", err)
	}
	return id
}

// SetRestoreOnQuit toggles whether RestoreOnShutdown actually restores the
// native credential blob. Called from PUT /api/settings so the user's
// preference takes effect without a daemon restart. Safe on a nil receiver.
func (c *Coordinator) SetRestoreOnQuit(v bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.restoreOnQuit = v
}

// Trigger schedules an immediate reconcile. Multiple triggers between two
// ticks collapse into one (non-blocking send into a 1-buffered channel).
// Safe on a nil receiver — that's the path tests take when constructing a
// bare Server without wiring credinject.
func (c *Coordinator) Trigger() {
	if c == nil {
		return
	}
	select {
	case c.trigger <- struct{}{}:
	default:
	}
}

// CurrentAccountID returns the ID of the account currently injected, or 0
// if nothing is. The vault uses LeaseStore.IsLeased to skip refresh on
// in-use accounts; this method exists for tests and for the /api/cred/
// status surface.
func (c *Coordinator) CurrentAccountID() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentAccountID
}

// Run executes the coordinator's main loop until ctx is cancelled. Restores
// state from disk on entry so a daemon restart resumes reverse-sync without
// having to figure out which account is currently in the keychain.
func (c *Coordinator) Run(ctx context.Context) {
	c.bootstrap(ctx)

	reconcileT := time.NewTicker(c.reconcileInterval)
	defer reconcileT.Stop()
	syncT := time.NewTicker(c.reverseSyncInterval)
	defer syncT.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-reconcileT.C:
			c.reconcile(ctx)
		case <-c.trigger:
			c.reconcile(ctx)
		case <-syncT.C:
			c.reverseSync(ctx)
		}
	}
}

// bootstrap is the cold-start sequence: load persistent state, sync the
// store with whatever the keychain currently holds, then reconcile.
//
// Why reverseSync runs first: choose() decides eligibility from
// store.expires_at. If the daemon was off while CC (or another tool, or
// another machine) rotated the keychain blob, the store still has the old
// expires_at — long past. IsEligible would then mark the previously-injected
// account "expired", choose() would fall back to LRU and pick a different
// account, and reconcile would write that account's blob into the keychain,
// clobbering the externally-rotated tokens. Pulling the rotation back into
// the store first keeps the previously-injected account eligible.
func (c *Coordinator) bootstrap(ctx context.Context) {
	c.mu.Lock()
	c.startupGraceUntil = c.clock().Add(StartupGracePeriod)
	c.mu.Unlock()
	c.loadState()
	c.reverseSync(ctx)
	idleFor := c.idleFor()
	// A cold start with no usable credential must establish one before
	// activity-based parking can take over. Claude Code cannot complete a
	// request and update its transcript with a missing or expired credential,
	// so the old transcript age would otherwise create a deadlock. Preserve the
	// normal parked behaviour when a usable native credential is already there.
	if c.bootstrapNeedsCredential(c.clock()) {
		idleFor = 0
	}
	c.reconcileWithIdle(ctx, idleFor)
}

// bootstrapNeedsCredential reports whether Claude Code lacks a credential it
// can use without Foxy. A managed API key wins over OAuth, matching Claude
// Code's own precedence. Backend read errors conservatively return false: an
// uncertain keychain state must not make an idle agent grab a pool lease.
func (c *Coordinator) bootstrapNeedsCredential(now time.Time) bool {
	return c.nativeCredential(now) != credUsable
}

// credentialUnusable reports whether a credentials blob is present but can't
// authenticate: empty tokens, an unparseable blob, or an expiry already past.
// Unlike bootstrapNeedsCredential, a MISSING blob doesn't count — an idle
// machine with no login at all (never logged in, deliberate logout) should
// stay parked. A present-but-dead blob is different: it's the shape Claude
// Code leaves after a failed refresh (it blanks both tokens and zeroes
// expiresAt), or a foxy injection whose lease was lost and whose refresh
// token the vault has since rotated away. Either way every `claude` call on
// this box fails until something writes a fresh token, and with
// `--no-session-persistence` callers there's no transcript activity to
// un-park the agent — the ai5090 storyboard outage of 2026-12-11.
func (c *Coordinator) credentialUnusable(now time.Time) bool {
	return c.nativeCredential(now) == credUnusable
}

type credState int

const (
	credUsable   credState = iota // usable, or unknown (read error)
	credMissing                   // no OAuth blob and no managed API key
	credUnusable                  // blob present but empty/expired/unparseable
)

// nativeCredential classifies what Claude Code would find if it ran now. A
// managed API key wins over OAuth, matching Claude Code's own precedence.
// Backend read errors conservatively report credUsable: an uncertain keychain
// state must not make an idle agent grab a pool lease or overwrite anything.
func (c *Coordinator) nativeCredential(now time.Time) credState {
	apiKey, hasAPIKey, err := c.backend.ReadManagedAPIKey()
	if err != nil {
		c.logger.Printf("[credinject] read managed api key: %v", err)
		return credUsable
	}
	if hasAPIKey && strings.TrimSpace(apiKey) != "" {
		return credUsable
	}

	blob, exists, err := c.backend.ReadOAuthBlob()
	if err != nil {
		c.logger.Printf("[credinject] read OAuth blob: %v", err)
		return credUsable
	}
	if !exists {
		return credMissing
	}
	accessToken, refreshToken, expiresAt, ok := extractRotation(blob)
	if !ok || accessToken == "" || refreshToken == "" || expiresAt <= now.UnixMilli() {
		return credUnusable
	}
	return credUsable
}

// loadState reads injected.json and warms the in-memory pointers. Missing
// state file is normal — fresh install or first run after the
// hook-coordinator era.
func (c *Coordinator) loadState() {
	st, ok, err := readState(c.dataDir)
	if err != nil {
		c.logger.Printf("[credinject] read state: %v", err)
		return
	}
	if !ok {
		return
	}
	c.mu.Lock()
	c.currentAccountID = st.AccountID
	c.lastAccessHash = st.AccessHash
	c.mu.Unlock()
}

// choose decides which account reconcile should target this tick. The policy
// is sticky-with-explicit-pin: keep the currently-injected account if it's
// still eligible (active, token live, under threshold) AND no other account
// is pinned for this tick. A pin is either device-scoped (MarkForNextPick
// recorded our deviceID — only we react) or the legacy global sentinel
// (last_used_at == 0, set by fresh-add and device-less /select callers —
// every device reacts). Pins for OTHER devices are ignored: reacting to them
// is exactly the stampede that let a foreign tick steal a user's manual
// switch. Otherwise fall back to the LRU selector.
//
// Why: without stickiness, every 5s reconcile re-runs LRU; MarkUsed bumps the
// just-injected account to "now", which makes the *other* eligible account
// look least-recently-used, so the next tick flips to it — and so on
// forever. The "In use" badge in the UI ping-pongs every refresh.
//
// Manual mode (auto_switch.enabled=false): never spontaneously rotate. Only
// switch when the user explicitly pinned (for this device, or globally) or
// when the current account becomes ineligible. Without an eligible target,
// return ErrNoAvailable so the caller restores the user's native creds.
func (c *Coordinator) choose(ctx context.Context) (*vault.Account, error) {
	c.mu.Lock()
	src := c.autoSwitchSource
	c.mu.Unlock()
	getAuto := func(ctx context.Context) (vault.AutoSwitch, error) {
		if src != nil {
			return src(ctx)
		}
		return c.svc.GetAutoSwitch(ctx)
	}
	auto, err := getAuto(ctx)
	if err != nil {
		c.logger.Printf("[credinject] read auto-switch: %v", err)
		auto = vault.AutoSwitch{Enabled: true, Policy: "lru"}
	}

	c.mu.Lock()
	currentID := c.currentAccountID
	c.mu.Unlock()

	if !auto.Enabled {
		return c.chooseManual(ctx, currentID)
	}

	if currentID == 0 {
		return c.svc.PickForDevice(ctx, c.clock(), c.deviceID)
	}
	accs, err := c.svc.ListAccounts(ctx)
	if err != nil {
		return c.svc.PickForDevice(ctx, c.clock(), c.deviceID)
	}
	now := c.clock()
	var cur *vault.Account
	var pinnedOther bool
	for i := range accs {
		a := accs[i]
		// The vault returns every provider in one account list. Pins are
		// provider-local: an OpenRouter/Codex row must never break Claude's
		// sticky choice or redirect its manual selection.
		if a.Provider != store.ProviderClaude {
			continue
		}
		// Reuse the selector's eligibility predicate so the sticky path
		// honours every disqualifier (paused, expired token, usage
		// threshold) — otherwise we'd happily re-inject a dead account
		// just because it was the previous "in use" one.
		if !selector.IsEligible(a, now) {
			continue
		}
		if a.ID == currentID {
			ac := a
			cur = &ac
			continue
		}
		if c.pinnedForMe(a) {
			pinnedOther = true
		}
	}
	if cur != nil && !pinnedOther {
		return cur, nil
	}
	return c.svc.PickForDevice(ctx, c.clock(), c.deviceID)
}

// pinnedForMe reports whether account `a` carries a pin this device must
// honour: a device-scoped pin naming us, or the legacy global sentinel
// (last_used_at == 0 with no owning device). Foreign devices' pins are
// invisible on purpose — see choose.
func (c *Coordinator) pinnedForMe(a vault.Account) bool {
	if a.PinnedDeviceID != "" {
		return a.PinnedDeviceID == c.deviceID
	}
	return a.LastUsedAt == 0
}

// pinnedToMe reports whether an eligible Claude account carries an explicit
// device-scoped pin naming this device. Unlike pinnedForMe it ignores the
// legacy global sentinel (last_used_at == 0): every never-used account looks
// like that, and it must not wake every idle agent in the fleet.
func (c *Coordinator) pinnedToMe(ctx context.Context) bool {
	accs, err := c.svc.ListAccounts(ctx)
	if err != nil {
		return false
	}
	now := c.clock()
	for _, a := range accs {
		if a.Provider == store.ProviderClaude && a.PinnedDeviceID == c.deviceID && selector.IsEligible(a, now) {
			return true
		}
	}
	return false
}

// chooseManual implements the auto-switch=off path. Order:
//  1. Honour an explicit pin for this device (or a legacy global pin) —
//     that's how the UI's "Use now" button reaches us, and a manual user
//     expects clicks to take effect.
//  2. Stick to the current account if it's still eligible.
//  3. Otherwise no rotation — return ErrNoAvailable so credinject restores
//     native creds rather than silently picking some other pool member.
func (c *Coordinator) chooseManual(ctx context.Context, currentID int64) (*vault.Account, error) {
	accs, err := c.svc.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	now := c.clock()
	var pinned, cur *vault.Account
	for i := range accs {
		a := accs[i]
		if a.Provider != store.ProviderClaude {
			continue
		}
		if !selector.IsEligible(a, now) {
			continue
		}
		if c.pinnedForMe(a) && (pinned == nil || a.ID < pinned.ID) {
			pp := a
			pinned = &pp
		}
		if a.ID == currentID {
			cc := a
			cur = &cc
		}
	}
	if pinned != nil {
		return pinned, nil
	}
	if cur != nil {
		return cur, nil
	}
	return nil, selector.ErrNoAvailable
}

func (c *Coordinator) reconcile(ctx context.Context) {
	// Measure local Claude Code activity once per tick. idleFor feeds two
	// decisions: the "am I active?" gate below, and the value reported on
	// RenewLease so the vault knows whether a held lease is idle-reclaimable.
	c.reconcileWithIdle(ctx, c.idleFor())
}

// reconcileWithIdle runs one reconciliation using the supplied activity age.
// bootstrap passes zero exactly once to break the credential-before-activity
// dependency; periodic and explicitly-triggered reconciles pass idleFor().
func (c *Coordinator) reconcileWithIdle(ctx context.Context, idleFor time.Duration) {
	active := idleFor < c.idleThreshold

	// Idle-and-not-holding: there's nothing to renew and we won't acquire a
	// slot we're not using, so skip the pick entirely. This also keeps an idle
	// agent from tripping the vault's under-pressure reclaim on a Pick it would
	// never act on. When real activity resumes, a later tick falls through and
	// acquires. (An idle agent that still HOLDS a lease proceeds — it must keep
	// renewing so the vault sees fresh idleFor, per the zero-churn design.)
	c.mu.Lock()
	haveLease := c.currentLeaseID != ""
	c.mu.Unlock()
	if !active && !haveLease {
		// Exception: an admin's "Use now" pin naming this device is an explicit
		// request to switch now, not to wait for the user's next Claude Code
		// turn — which may never come through foxy if a native login is still
		// working. Treat this tick as active; the pin is cleared once used
		// (MarkUsed), so later ticks fall back to the ordinary idle gate.
		//
		// Second exception: the credentials blob is present but dead (empty
		// tokens or already expired). The transcript-based probe can't see
		// callers that run `claude -p --no-session-persistence`, so "idle"
		// here may well be a box whose every call is failing auth. A dead
		// credential is useless to an idle user too, so acquiring is the only
		// way it ever recovers. Checked before the pin because it's a local
		// read, not a vault round-trip.
		if !c.credentialUnusable(c.clock()) && !c.pinnedToMe(ctx) {
			return
		}
		idleFor = 0
	}

	a, err := c.choose(ctx)
	if err != nil {
		if errors.Is(err, selector.ErrNoAvailable) {
			c.handleNoAvailable()
			return
		}
		c.logger.Printf("[credinject] selector.Pick: %v", err)
		return
	}

	// We have an eligible account. If a previous tick latched the
	// no-available warn, clear the latch now so the next storm gets a fresh
	// emit. Done before the keychain-write early-return so recovery from
	// "all unavailable → same account becomes eligible" still resets the
	// state even when no write is needed.
	c.mu.Lock()
	c.noAvailableEmitted = false
	c.mu.Unlock()

	// Lease bookkeeping. Run before the no-op early return so a non-switch
	// tick still renews the lease — otherwise the vault's refresh scheduler
	// would think this account is free and start rotating it parallel to CC.
	// If the vault rejects the lease (another device is already injecting
	// this account), bail out without writing the keychain. The next
	// reconcile will pick a different account because vault.Pick excludes
	// foreign-leased accounts. An idle-parked result (errIdleParked) is also a
	// benign bail — we hold no slot and won't grab one until active again.
	if err := c.refreshLease(ctx, a.ID, idleFor); err != nil {
		return
	}

	hash := hashToken(a.AccessToken)
	c.mu.Lock()
	unchanged := c.currentAccountID == a.ID && c.lastAccessHash == hash
	prev := c.currentAccountID
	c.mu.Unlock()

	// The account and its token are what we last injected — so there'd be
	// nothing to write, unless that injection has since vanished from disk or
	// been replaced by a dead credential (tokens blanked by a failed CC
	// refresh, or an expiry already past). The dead case is safe against the
	// reverseSync race credentialsVanished warns about: a CC rotation always
	// leaves a live, non-empty token, so this never fires on one; and a
	// rotation CC made earlier was already pulled into the store by
	// reverseSync, so the store's token is never older than the dead one.
	restoreReason := ""
	if unchanged {
		if c.credentialsVanished() {
			restoreReason = "credentials file had vanished"
		} else if c.credentialUnusable(c.clock()) {
			restoreReason = "credentials were empty or expired"
		}
	}
	restoring := restoreReason != ""
	if unchanged && !restoring {
		return
	}

	c.maybeSnapshotNative()

	blob, err := buildOAuthBlob(a)
	if err != nil {
		c.logger.Printf("[credinject] build blob for account %d: %v", a.ID, err)
		c.bus.EmitError(activity.TypeCredFailed, a.ID,
			fmt.Sprintf("Build OAuth blob failed: %v", err))
		return
	}
	blob, markerID, markerOK := injectFoxyMarker(blob)
	if err := c.backend.WriteOAuthBlob(blob); err != nil {
		c.logger.Printf("[credinject] write OAuth blob (account %d): %v", a.ID, err)
		c.bus.EmitError(activity.TypeCredFailed, a.ID,
			fmt.Sprintf("Write OAuth blob failed: %v", err))
		return
	}
	// Best-effort: flush the managed-API-key item so Claude Code can't pick
	// it ahead of our OAuth blob. Failure here doesn't undo the OAuth write.
	if err := c.backend.DeleteManagedAPIKey(); err != nil {
		c.logger.Printf("[credinject] delete managed api key: %v", err)
	}

	// Keep the CLI's stored identity in lockstep with the token: write the
	// switched account's oauthAccount + hasCompletedOnboarding into
	// ~/.claude.json (no-op when claudeConfigPath is unset). Best-effort under
	// the same no-throw policy as the managed-key flush — the token write
	// already landed, and a stale profile only skews the /status display and
	// the onboarding gate, not authentication itself.
	c.mu.Lock()
	cfgPath := c.claudeConfigPath
	c.mu.Unlock()
	if err := applyAccountProfile(cfgPath, a); err != nil {
		c.logger.Printf("[credinject] sync claude.json profile (account %d): %v", a.ID, err)
	}

	c.mu.Lock()
	c.currentAccountID = a.ID
	c.lastAccessHash = hash
	c.mu.Unlock()
	// Bump LRU only on a real switch — re-injecting the same account because
	// its token rotated isn't a fresh "use" from the pool's perspective.
	if prev != a.ID {
		if err := c.svc.MarkUsed(ctx, a.ID); err != nil {
			c.logger.Printf("[credinject] mark used (account %d): %v", a.ID, err)
		}
	}
	if err := writeState(c.dataDir, stateFile{
		AccountID:  a.ID,
		AccessHash: hash,
		InjectedAt: c.clock().UnixMilli(),
	}); err != nil {
		c.logger.Printf("[credinject] persist state: %v", err)
	}
	if markerOK {
		c.recordMarkerSidecar(a.ID, markerID)
		// Best-effort race tripwire: we just wrote, so the marker should
		// match its sidecar. Anything else means another writer (Claude
		// Code, IDE, hand edit) clobbered the file between WriteOAuthBlob
		// and Stat. Surface it in logs without failing the inject — the
		// reverse-sync loop will pick the rotated tokens up shortly.
		if state, vErr := c.VerifyMarker(); vErr != nil {
			c.logger.Printf("[credinject] verify marker post-inject (account %d): %v", a.ID, vErr)
		} else if state != MarkerStateIntact {
			c.logger.Printf("[credinject] verify marker post-inject (account %d): %s — external writer raced our inject", a.ID, state)
		}
	}

	if restoring {
		c.logger.Printf("[credinject] restored account %d (%s) — %s", a.ID, a.Name, restoreReason)
		// Warn, not info: the file disappearing or going dead is never
		// something foxy did, so the timeline should show who to go ask (a
		// wiped ~/.claude, a `claude` logout, a failed CC-side refresh).
		c.bus.EmitWarn(activity.TypeCredInjected, a.ID,
			fmt.Sprintf("Restored %s — %s", a.Name, restoreReason))
	} else if prev == a.ID {
		c.logger.Printf("[credinject] re-injected account %d (%s) — token rotated", a.ID, a.Name)
		// Emit so agent-mode debugging has a timeline to read against
		// reverseSync events: a fast string of "Re-injected" without an
		// intervening "rotated externally" is the signature of the
		// reconcile-vs-reverseSync race overwriting CC-rotated tokens.
		c.bus.EmitInfo(activity.TypeCredInjected, a.ID,
			fmt.Sprintf("Re-injected %s — token rotated", a.Name))
	} else if prev == 0 {
		c.logger.Printf("[credinject] injected account %d (%s)", a.ID, a.Name)
		c.bus.EmitInfo(activity.TypeCredInjected, a.ID,
			fmt.Sprintf("Injected %s", a.Name))
	} else {
		c.logger.Printf("[credinject] switched: account %d → %d (%s)", prev, a.ID, a.Name)
		c.bus.EmitInfo(activity.TypeCredInjected, a.ID,
			fmt.Sprintf("Switched to %s", a.Name))
	}
}

// refreshLease keeps the agent's claim on accountID alive at the vault. On
// account changes (or first-time pick) it acquires a fresh lease; on the
// stickiness path it just renews. A renew that fails because the lease
// has been reaped (vault GC, vault restart) falls through to acquire so
// the steady state always has a live lease.
//
// Returns vault.ErrLeaseLocked when another device is already injecting
// this account. The reconcile loop bails on that — injecting in parallel
// with another agent races the one-time-use refresh_token and is exactly
// what the lease was added to prevent.
func (c *Coordinator) refreshLease(ctx context.Context, accountID int64, idleFor time.Duration) error {
	c.mu.Lock()
	prevAccountID := c.currentAccountID
	leaseID := c.currentLeaseID
	c.mu.Unlock()

	active := idleFor < c.idleThreshold

	if leaseID != "" && prevAccountID == accountID {
		// Renew the held lease, reporting idleFor so the vault can tell a
		// live-but-idle lease apart from one in active use. Success is the
		// common steady-state path — including for an idle holder, which keeps
		// its slot (zero churn) until the vault actually reclaims it.
		if _, err := c.svc.RenewLease(ctx, leaseID, c.leaseTTL, idleFor); err == nil {
			return nil
		}
		// Renew failed: the lease expired (vault GC / restart) or the vault
		// reclaimed it under pool pressure because we've been idle.
		if !active {
			// Idle → park: drop the local lease and DON'T re-grab an account
			// we're not using. When activity resumes, a later tick re-acquires.
			c.mu.Lock()
			c.currentLeaseID = ""
			c.mu.Unlock()
			return errIdleParked
		}
		// Active → fall through and re-acquire our slot below.
	} else if !active {
		// We hold no lease for this account (fresh start, or a prior reclaim
		// cleared it) and we're idle — don't acquire a slot we won't use.
		return errIdleParked
	}

	lease, err := c.svc.AcquireLease(ctx, accountID, c.deviceID, c.leaseTTL)
	if err != nil {
		if errors.Is(err, vault.ErrLeaseLocked) {
			// The account is now held by another device — we lost it (reclaimed
			// while briefly idle, or a plain acquire race). Drop stickiness so
			// the next reconcile re-picks a free account via PickForDevice
			// instead of looping on this now-foreign account.
			c.mu.Lock()
			c.currentLeaseID = ""
			c.currentAccountID = 0
			c.mu.Unlock()
		}
		c.logger.Printf("[credinject] acquire lease for account %d: %v", accountID, err)
		return err
	}
	c.mu.Lock()
	oldLeaseID := c.currentLeaseID
	c.currentLeaseID = lease.ID
	c.mu.Unlock()
	// Release the previous account's lease only after the new acquire
	// succeeded — releasing first would let another device grab the old
	// account while our keychain still injects it. Without this release the
	// old lease lingered until TTL+sweep (~90s): the UI showed this device
	// on two account cards and other devices couldn't pick the old account.
	if oldLeaseID != "" && oldLeaseID != lease.ID {
		if err := c.svc.ReleaseLease(ctx, oldLeaseID); err != nil {
			c.logger.Printf("[credinject] release previous lease %s: %v", oldLeaseID, err)
		}
	}
	return nil
}

// releaseLease drops the agent's claim. Idempotent on the wire; clears local
// bookkeeping unconditionally so retries after a transient release error
// don't leave dangling state.
func (c *Coordinator) releaseLease(ctx context.Context) {
	c.mu.Lock()
	leaseID := c.currentLeaseID
	c.currentLeaseID = ""
	c.mu.Unlock()
	if leaseID == "" {
		return
	}
	if err := c.svc.ReleaseLease(ctx, leaseID); err != nil {
		c.logger.Printf("[credinject] release lease %s: %v", leaseID, err)
	}
}

// handleNoAvailable runs when selector.Pick returns ErrNoAvailable. Holds
// the current keychain in place and emits a single warn — the restore-to-
// native fallback that used to live here was creating a worse failure mode:
// running CC sessions on macOS cache OAuth tokens via lodash.memoize for the
// process lifetime; when the keychain got rewritten with the user's pre-foxy
// native blob, the next 401 retry re-read keychain, picked up stale native
// creds, and surfaced "Failed to authenticate. API Error: 401 Invalid
// authentication credentials" to the user. Holding the keychain lets the
// running session keep its current memoized token, and as soon as one
// account becomes eligible again (rate-limit window resets, status flips
// back to active) reconcile re-injects on the next 5s tick.
//
// During the bootstrap grace window we suppress even the warn: a transient
// ErrNoAvailable right after launch is usually a stale lease (own or
// another device's) that will clear within a minute. Reconcile retries
// every 5s, so once the lease lapses we converge without alerting.
func (c *Coordinator) handleNoAvailable() {
	c.mu.Lock()
	if c.currentAccountID == 0 {
		c.mu.Unlock()
		return
	}
	if c.clock().Before(c.startupGraceUntil) {
		c.mu.Unlock()
		c.logger.Print("[credinject] no available account during startup grace; keeping current keychain")
		return
	}
	if c.noAvailableEmitted {
		c.mu.Unlock()
		return
	}
	c.noAvailableEmitted = true
	currentID := c.currentAccountID
	c.mu.Unlock()

	c.logger.Printf("[credinject] all accounts unavailable — keeping current keychain (account %d); will re-inject when one becomes eligible", currentID)
	c.bus.EmitWarn(activity.TypeCredRestored, currentID,
		"All accounts unavailable — keeping current keychain (no fallback to native)")
}

// reverseSync pulls externally-rotated tokens back into the store. When
// Claude Code refreshes its access token it overwrites the keychain blob;
// without this loop the foxy store would still hold the old tokens, and
// `selector.Pick` would hand out a dead access_token on the next switch.
func (c *Coordinator) reverseSync(ctx context.Context) {
	c.mu.Lock()
	id := c.currentAccountID
	prevHash := c.lastAccessHash
	c.mu.Unlock()
	if id == 0 {
		return
	}
	blob, ok, err := c.backend.ReadOAuthBlob()
	if err != nil {
		c.logger.Printf("[credinject] reverse-sync read: %v", err)
		return
	}
	if !ok {
		// The blob disappeared. Treat it as "Claude Code logged out" — let
		// the next reconcile re-inject so things converge.
		return
	}
	at, rt, exp, ok := extractRotation(blob)
	if !ok || at == "" {
		return
	}
	hash := hashToken(at)
	if hash == prevHash {
		return
	}
	if err := c.svc.UpdateTokens(ctx, id, at, rt, exp); err != nil {
		c.logger.Printf("[credinject] reverse-sync update store (account %d): %v", id, err)
		return
	}
	c.mu.Lock()
	c.lastAccessHash = hash
	c.mu.Unlock()
	if err := writeState(c.dataDir, stateFile{
		AccountID:  id,
		AccessHash: hash,
		InjectedAt: c.clock().UnixMilli(),
	}); err != nil {
		c.logger.Printf("[credinject] reverse-sync persist state: %v", err)
	}
	c.logger.Printf("[credinject] reverse-sync: account %d rotated externally; new expiry in %s",
		id, time.Until(time.UnixMilli(exp)).Round(time.Second))
	// Emit so agent-mode debugging can correlate keychain-side rotations
	// (CC writing new tokens behind us) with reconcile re-inject events
	// — see the comment in reconcile's prev==a.ID branch.
	c.bus.EmitInfo(activity.TypeTokenRefreshed, id,
		fmt.Sprintf("Account #%d rotated externally — synced to vault", id))
}

// maybeSnapshotNative captures the user's pre-foxy keychain content the
// first time the daemon needs to overwrite it. The check has to skip our
// own blobs — without that, restarting the daemon after a foxy injection
// would treat our last-injected token as the "native" backup.
func (c *Coordinator) maybeSnapshotNative() {
	if _, ok, _ := readBackup(c.dataDir); ok {
		return
	}
	blob, exists, err := c.backend.ReadOAuthBlob()
	if err != nil {
		c.logger.Printf("[credinject] snapshot: read keychain: %v", err)
		return
	}
	if exists && c.isFoxyOwned(blob) {
		// Keychain holds our prior injection — we can't infer what was here
		// before that; defer the decision rather than record a misleading
		// "empty" backup that would later overwrite a real native login.
		return
	}
	bf := backupFile{SnapshotAt: c.clock().UnixMilli()}
	if exists {
		bf.OAuthBlob = blob
		if k, ok, _ := c.backend.ReadManagedAPIKey(); ok {
			bf.ManagedAPIKey = k
		}
	}
	// Capture the user's pre-foxy ~/.claude.json identity (oauthAccount +
	// onboarding) alongside the token snapshot so RestoreOnShutdown can put it
	// back. Independent of `exists`: the native token and the claude.json
	// identity can be present or absent independently. No-op path returns a nil
	// snapshot when claudeConfigPath is unset.
	c.mu.Lock()
	cfgPath := c.claudeConfigPath
	c.mu.Unlock()
	if snap, err := snapshotConfigProfile(cfgPath); err != nil {
		c.logger.Printf("[credinject] snapshot claude.json profile: %v", err)
	} else {
		bf.ConfigProfile = snap
	}
	if err := writeBackup(c.dataDir, bf); err != nil {
		c.logger.Printf("[credinject] snapshot: write backup: %v", err)
		return
	}
	if len(bf.OAuthBlob) > 0 {
		c.logger.Print("[credinject] snapshot: native Claude Code login captured to native-cred-backup.json")
	} else {
		c.logger.Print("[credinject] snapshot: no native login present — recorded empty backup")
	}
}

// isFoxyOwned answers "is this keychain blob's access_token currently in our
// store?" — used to avoid mistaking a foxy-injected blob for a user's native
// login when capturing the backup.
func (c *Coordinator) isFoxyOwned(blob []byte) bool {
	at := extractAccessToken(blob)
	if at == "" {
		return false
	}
	accs, err := c.svc.ListAccounts(context.Background())
	if err != nil {
		return false
	}
	for _, a := range accs {
		if a.AccessToken == at {
			return true
		}
	}
	return false
}

// RestoreOnShutdown is the explicit hook for graceful daemon exit. It writes
// the native backup back into the keychain (or clears it if no backup
// exists). Safe on a nil receiver.
func (c *Coordinator) RestoreOnShutdown() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	restore := c.restoreOnQuit
	c.mu.Unlock()
	if !restore {
		c.logger.Print("[credinject] shutdown: restore_native_on_quit=false, leaving injected credentials in place")
		return nil
	}
	err := c.restoreLocked()
	if err != nil {
		return err
	}
	c.releaseLease(context.Background())
	if err := clearState(c.dataDir); err != nil {
		c.logger.Printf("[credinject] clear state on shutdown: %v", err)
	}
	c.logger.Print("[credinject] shutdown: native credentials restored")
	return nil
}

// restoreLocked writes the snapshotted native blob/managed-key back into the
// backend. Missing snapshot → blank both items (the user can re-login through
// Claude Code's normal flow). Always idempotent.
func (c *Coordinator) restoreLocked() error {
	// Whatever path we take, the marker sidecar describes a foxy inject that
	// no longer applies. Clear it so VerifyMarker doesn't later report Intact
	// against the user's restored native blob (which never carries a marker).
	defer func() { _ = clearLastWrite(c.dataDir) }()

	bf, ok, err := readBackup(c.dataDir)
	if err != nil {
		return err
	}
	if !ok {
		// No backup means we never overwrote a real native login (or it was
		// already empty). Clear our injection.
		_ = c.backend.DeleteOAuthBlob()
		_ = c.backend.DeleteManagedAPIKey()
		return nil
	}
	if len(bf.OAuthBlob) > 0 {
		if err := c.backend.WriteOAuthBlob(bf.OAuthBlob); err != nil {
			return err
		}
	} else {
		if err := c.backend.DeleteOAuthBlob(); err != nil {
			return err
		}
	}
	if bf.ManagedAPIKey != "" {
		if err := c.backend.WriteManagedAPIKey(bf.ManagedAPIKey); err != nil {
			return err
		}
	} else {
		if err := c.backend.DeleteManagedAPIKey(); err != nil {
			return err
		}
	}
	// Put the user's pre-foxy claude.json identity back (present keys restored,
	// foxy-added keys deleted). Best-effort: the token restore above is the
	// load-bearing part; a profile-restore hiccup shouldn't fail shutdown and
	// strand the keychain. Nil ConfigProfile (legacy backups) no-ops.
	c.mu.Lock()
	cfgPath := c.claudeConfigPath
	c.mu.Unlock()
	if err := restoreConfigProfile(cfgPath, bf.ConfigProfile); err != nil {
		c.logger.Printf("[credinject] restore claude.json profile: %v", err)
	}
	return nil
}

// Status describes the coordinator's current state for the /api/cred/status
// route. Reads are mutex-protected; the JSON shape is part of the public API.
//
// MarkerState carries VerifyMarker's verdict so the frontend / TUI can
// distinguish "foxy's last inject is still authoritative" from "Claude Code
// rewrote it" without parsing log lines. Empty string is reserved for the
// nil-Coordinator path (vault mode) — callers treat empty as "not applicable".
type Status struct {
	ManagedAccountID    int64  `json:"managed_account_id"`
	NativeBackupPresent bool   `json:"native_backup_present"`
	InjectedAt          int64  `json:"injected_at"`
	MarkerState         string `json:"marker_state"`
}

// DeviceID returns this Coordinator's stable identity used in lease
// bookkeeping. Nil-safe — returns "" when called on a nil receiver, so
// callers like the agent's dashboard patch can probe without first
// checking whether a Coordinator was wired.
func (c *Coordinator) DeviceID() string {
	if c == nil {
		return ""
	}
	return c.deviceID
}

// Status snapshots the coordinator state for the HTTP surface.
func (c *Coordinator) Status() Status {
	if c == nil {
		return Status{}
	}
	c.mu.Lock()
	id := c.currentAccountID
	c.mu.Unlock()

	var injectedAt int64
	if st, ok, _ := readState(c.dataDir); ok {
		injectedAt = st.InjectedAt
	}
	_, hasBackup, _ := readBackup(c.dataDir)
	markerState, _ := c.VerifyMarker()
	return Status{
		ManagedAccountID:    id,
		NativeBackupPresent: hasBackup,
		InjectedAt:          injectedAt,
		MarkerState:         markerState.String(),
	}
}

// MarkerState describes whether the on-disk credentials file still carries
// the foxy marker recorded in the sidecar. Used by /api/cred/status and
// agent-side debugging to tell foxy-issued state apart from state Claude
// Code rewrote on top (logout, token refresh, IDE rewrite).
type MarkerState int

const (
	// MarkerStateUnknown is the zero value and is only returned alongside a
	// non-nil error. Callers must check err first.
	MarkerStateUnknown MarkerState = iota
	// MarkerStateIntact means the marker in .credentials.json matches the
	// sidecar's MarkerID — foxy's last inject is still authoritative.
	MarkerStateIntact
	// MarkerStateOverwritten means the credentials file exists but its
	// marker is missing or differs from the sidecar. Claude Code wrote
	// over our blob (logout, token refresh, IDE rewrite).
	MarkerStateOverwritten
	// MarkerStateMissing means the credentials file is gone. User logged
	// out, or some cleanup script deleted it.
	MarkerStateMissing
	// MarkerStateSidecarMissing means foxy has no last-write record on disk
	// — either nothing was ever injected via this dataDir, or the backend
	// doesn't support marker bookkeeping (macOS Keychain). Either way, the
	// answer is "not determinable", not a verdict on the credentials file.
	MarkerStateSidecarMissing
)

// String renders MarkerState as a short tag for structured logs.
func (s MarkerState) String() string {
	switch s {
	case MarkerStateIntact:
		return "intact"
	case MarkerStateOverwritten:
		return "overwritten"
	case MarkerStateMissing:
		return "missing"
	case MarkerStateSidecarMissing:
		return "sidecar-missing"
	default:
		return "unknown"
	}
}

// VerifyMarker compares the __foxy_marker in the on-disk credentials file
// against the sidecar's MarkerID. Errors only on unexpected I/O failure
// (a read that isn't "file not found"); the four-state result is returned
// alongside a nil error for every expected case so callers can switch on
// it cleanly.
func (c *Coordinator) VerifyMarker() (MarkerState, error) {
	path := credentialsFilePath(c.backend)
	if path == "" {
		return MarkerStateSidecarMissing, nil
	}
	lw, lwOk, err := readLastWrite(c.dataDir)
	if err != nil {
		return MarkerStateUnknown, fmt.Errorf("read sidecar: %w", err)
	}
	if !lwOk {
		return MarkerStateSidecarMissing, nil
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return MarkerStateMissing, nil
		}
		return MarkerStateUnknown, fmt.Errorf("read credentials: %w", err)
	}
	inFile := extractMarker(blob)
	if inFile != "" && inFile == lw.MarkerID {
		return MarkerStateIntact, nil
	}
	return MarkerStateOverwritten, nil
}

// credentialsVanished reports whether the injection we believe is live has
// disappeared from disk. reconcile's no-op early return compares in-memory
// state only (account id + token hash), so without this check a credentials
// file deleted behind our back is invisible forever: every 5s tick keeps
// early-returning while Claude Code sits at /login. Deletion is not
// hypothetical — a wiped ~/.claude, a `claude` logout, or an unclean reboot
// that leaves injected.json naming an account whose file is gone all produce
// it, and the last of those is what stranded mcn001 for an hour and a half.
// This is also what makes reverseSync's "the blob disappeared — let the next
// reconcile re-inject so things converge" comment true; before this, the next
// reconcile did nothing of the sort.
//
// Only MarkerStateMissing counts as vanished:
//   - Overwritten is the ordinary shape of a Claude-Code-side token rotation
//     (CC rewrites the blob without our marker). Re-injecting on it would race
//     reverseSync and could clobber CC's newer token with the store's older
//     one — the exact failure the post-inject tripwire above warns about.
//   - SidecarMissing means we have no record of our own write: a fresh
//     install, or the macOS Keychain backend, which reports no file path at
//     all. Nothing to compare against.
//   - Unknown is an I/O error, already logged.
//
// The last three all leave the no-op intact, so this can only ever add a
// write, never suppress one.
func (c *Coordinator) credentialsVanished() bool {
	state, err := c.VerifyMarker()
	if err != nil {
		c.logger.Printf("[credinject] verify marker: %v", err)
		return false
	}
	return state == MarkerStateMissing
}

// recordMarkerSidecar persists the marker sidecar after a successful inject.
// Stats the credentials file to capture mtime/size — best-effort: a stat
// failure (Linux/Windows fileBackend should always succeed, but the call is
// cheap and surfaced as a log line if it doesn't) leaves the sidecar absent
// so VerifyMarker reports SidecarMissing rather than a stale match. macOS
// Keychain backend doesn't satisfy pathReporter; the empty path short-circuits
// here and no sidecar is written.
func (c *Coordinator) recordMarkerSidecar(accountID int64, markerID string) {
	path := credentialsFilePath(c.backend)
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		c.logger.Printf("[credinject] marker sidecar: stat %s: %v", path, err)
		return
	}
	lw := lastWriteFile{
		MarkerID:        markerID,
		AccountID:       accountID,
		WrittenAt:       c.clock().UnixMilli(),
		CredentialsPath: path,
		MTimeNanos:      info.ModTime().UnixNano(),
		Size:            info.Size(),
	}
	if err := writeLastWrite(c.dataDir, lw); err != nil {
		c.logger.Printf("[credinject] marker sidecar: write: %v", err)
	}
}

// hashToken returns a short fingerprint suitable for "did this change?"
// comparisons without storing the full access_token in the state file. Full
// SHA256 hex is plenty.
func hashToken(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
