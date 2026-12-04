// Package store wraps a SQLite database holding the credential pool used by
// the foxy-switcher account selector. The schema is intentionally tiny: one
// row per Claude subscription account, plus a couple of denormalised counters
// the selector reads on every credinject reconcile.
package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	ProviderClaude = "claude"
	ProviderCodex  = "codex"
	// ProviderOpenRouter is the pay-as-you-go third-party pool. Unlike the two
	// subscription providers it is NOT lease-managed: OpenRouter bills per token
	// and caps spend per key, so concurrent use of one account from many devices
	// is harmless and LRU rotation buys nothing. Each authorised device instead
	// gets its own derived runtime key, tracked in
	// device_openrouter_keys (see openrouter.go). An OpenRouter accounts row
	// carries no secret at all: access_token / refresh_token stay empty and
	// credential_json holds only the policy template (OpenRouterAccountConfig).
	// The account's API key lives in openrouter_credentials.
	ProviderOpenRouter = "openrouter"
	// ProviderDeepSeek is the DeepSeek Harness (`dsh`) pool. Like OpenRouter it
	// is pay-as-you-go and NOT lease-managed, so many devices may use one key at
	// once. Unlike OpenRouter there is nothing to derive: DeepSeek issues keys
	// only from its console, so each authorised device is served the account's
	// own key. A DeepSeek accounts row carries no secret — the key lives in
	// deepseek_credentials (see deepseek.go).
	ProviderDeepSeek = "deepseek"
	// ProviderAgy is the Google Antigravity CLI (`agy`) subscription pool.
	// Like Codex it is an OAuth login swapped into the CLI's own credential
	// store (the OS keyring). credential_json holds agy's keyring document;
	// provider_user_id holds the lower-cased Google email (the dedup key);
	// account_uuid stays empty.
	ProviderAgy = "agy"
)

// Account is the in-memory representation of a row in the accounts table.
// Token fields are stored unencrypted; the SQLite file lives at 0600 inside
// ~/.foxy-switcher.
type Account struct {
	ID               int64
	Provider         string // "claude" | "codex" | "openrouter" | "deepseek" | "agy"
	Name             string
	AccessToken      string
	RefreshToken     string
	ExpiresAt        int64 // unix millis
	Scopes           string
	SubscriptionType string // "max" | "pro" | "team_premium" | "team" | "free"
	OrganizationUUID string
	Status           string // "active" | "paused" | "needs_reauth" | "org_disabled"
	LastUsedAt       int64  // unix millis
	// PinnedDeviceID scopes a "Use now" pin to the device that asked for
	// it. Only that device's selector promotes the row to the front;
	// other devices follow plain LRU. Empty = not device-pinned (the
	// legacy global pin is last_used_at == 0). Cleared by MarkUsed once
	// any device actually injects the account.
	PinnedDeviceID string
	CreatedAt      int64
	UpdatedAt      int64

	// Profile fields populated once at login from /api/oauth/profile.
	// AccountUUID is the stable per-user id and the dedup key used by Upsert.
	// Email / FullName can change (alias swap, SSO rebind, primary-email
	// migration on Anthropic's side); uuid does not. Older rows that predate
	// this column carry "" until the next UsagePoller tick fills them in.
	AccountUUID string
	// ProviderUserID is the per-person id for providers whose AccountUUID
	// identifies something coarser. Codex stores `chatgpt_user_id` here,
	// because its AccountUUID carries `chatgpt_account_id` — the ChatGPT
	// *workspace* id, which every member of a Business/Team workspace shares
	// (verified against two id_tokens from one workspace). Upsert prefers
	// this over AccountUUID whenever both rows have one, so two colleagues
	// no longer collapse onto a single row. Empty for Claude/OpenRouter and
	// for Codex rows written before this column existed.
	ProviderUserID   string
	Email            string
	FullName         string
	OrganizationName string
	Plan             string // "Claude Max" | "Claude Pro" | "Claude Team Premium" | "Claude Team" | "API / Free"
	// RateLimitTier is the raw `organization.rate_limit_tier` from
	// /api/oauth/profile — "default_claude_pro" | "default_claude_max_5x" |
	// "default_claude_max_20x" (and "" for legacy rows that haven't been
	// backfilled yet). The pool-aggregate dashboard weights off this so we
	// can distinguish personal Max 5x from Max 20x; subscription_type maps
	// both to "max".
	RateLimitTier string
	// CredentialJSON stores the provider-native credential document when a
	// provider needs more than the common access/refresh token tuple. Codex
	// accounts keep their complete auth.json here so id_token and refresh
	// metadata survive switching; Claude rows leave it empty.
	CredentialJSON string
	// CodexUsageJSON preserves the provider's dynamic rate-limit bucket array.
	// The legacy five_hour/seven_day fields remain the canonical bucket's
	// compatibility projection for older clients and selector thresholds.
	CodexUsageJSON string
	// AgyQuotaJSON is the last agy quota snapshot (agy.QuotaView: Gemini and
	// Claude/GPT groups, each with 5h / weekly windows). The five_hour /
	// seven_day slots hold the Gemini group's projection for the selector.
	AgyQuotaJSON string

	// Usage fields refreshed periodically from /api/oauth/usage.
	// Utilization is 0–100 (percent). ResetsAt is RFC3339; empty when the
	// API didn't return that window.
	FiveHourUtil          float64
	FiveHourResetsAt      string
	FiveHourWindowSeconds int64
	SevenDayUtil          float64
	SevenDayResetsAt      string
	SevenDayWindowSeconds int64
	// LEGACY NAME — READ THIS BEFORE USING SevenDaySonnet*:
	// The `sonnet` name is kept only to avoid a wire/DB/settings-key migration.
	// This slot no longer means "Sonnet": it holds the per-model *weekly-scoped*
	// usage window, whose model is whatever Anthropic scopes the weekly cap to
	// (currently Fable, historically Sonnet). The model's display name lives in
	// SevenDayScopedLabel. Source of truth for the semantics: anthropic.Usage
	// (SevenDaySonnet + ScopedLabel) and anthropic.parseScopedLimit. Don't add
	// Sonnet-specific logic here — treat it as a generic scoped window.
	SevenDaySonnetUtil     float64
	SevenDaySonnetResetsAt string
	// SevenDayScopedLabel is the model display name for the seven_day_sonnet
	// slot, which now holds the per-model weekly-scoped window parsed from the
	// usage API's limits[] (e.g. "Fable"). Empty when no scoped window / legacy
	// data. Lets the UI label the bar dynamically instead of hardcoding
	// "Sonnet". See anthropic.Usage.ScopedLabel.
	SevenDayScopedLabel string
	UsageFetchedAt      int64 // unix millis; 0 = never

	// Per-account utilization thresholds (0–100). The selector skips an
	// account when any window's util has reached the matching threshold.
	// Default 95 leaves a small buffer below the upstream 429 line; raise
	// to 100 to opt out of pre-emptive skipping for that window.
	FiveHourThreshold float64
	SevenDayThreshold float64
	// Threshold for the weekly-scoped window above (Fable/…), NOT Sonnet —
	// see the SevenDaySonnetUtil legacy-name note.
	SevenDaySonnetThreshold float64
}

// TokenExpired reports whether the access_token is past its lifetime at
// `now`. ExpiresAt==0 is treated as "unknown / not expired" so freshly-added
// rows that haven't received a server-assigned expiry don't get gated out
// before their first refresh tick.
func (a Account) TokenExpired(now time.Time) bool {
	if a.ExpiresAt <= 0 {
		return false
	}
	return a.ExpiresAt <= now.UnixMilli()
}

// tableSchema is the create-from-scratch table DDL. For existing databases,
// columnMigrations adds any columns that were introduced after the initial
// release and migrateLegacyOrgUnique drops the obsolete UNIQUE constraint.
//
// Uniqueness is enforced via a partial index on `email` (see indexSchema)
// rather than a column-level constraint: empty emails (the fallback when the
// OAuth profile API doesn't surface one) must be allowed to coexist as
// distinct rows.
const tableSchema = `
CREATE TABLE IF NOT EXISTS accounts (
  id                         INTEGER PRIMARY KEY AUTOINCREMENT,
  provider                   TEXT    NOT NULL DEFAULT 'claude',
  name                       TEXT    NOT NULL,
  access_token               TEXT    NOT NULL,
  refresh_token              TEXT    NOT NULL,
  expires_at                 INTEGER NOT NULL,
  scopes                     TEXT    NOT NULL DEFAULT '',
  subscription_type          TEXT    NOT NULL DEFAULT '',
  organization_uuid          TEXT    NOT NULL DEFAULT '',
  status                     TEXT    NOT NULL DEFAULT 'active',
  last_used_at               INTEGER NOT NULL DEFAULT 0,
  created_at                 INTEGER NOT NULL,
  updated_at                 INTEGER NOT NULL,
  email                      TEXT    NOT NULL DEFAULT '',
  full_name                  TEXT    NOT NULL DEFAULT '',
  organization_name          TEXT    NOT NULL DEFAULT '',
  plan                       TEXT    NOT NULL DEFAULT '',
  five_hour_util             REAL    NOT NULL DEFAULT 0,
  five_hour_resets_at        TEXT    NOT NULL DEFAULT '',
  five_hour_window_seconds   INTEGER NOT NULL DEFAULT 0,
  seven_day_util             REAL    NOT NULL DEFAULT 0,
  seven_day_resets_at        TEXT    NOT NULL DEFAULT '',
  seven_day_window_seconds   INTEGER NOT NULL DEFAULT 0,
  -- The seven_day_sonnet_* columns are a LEGACY NAME: they store the per-model
  -- weekly-scoped window (Fable/…), not a Sonnet-specific one. The scoped
  -- model's display name is in seven_day_scoped_label. Name kept to avoid a
  -- column-rename migration; see Account.SevenDaySonnetUtil.
  seven_day_sonnet_util      REAL    NOT NULL DEFAULT 0,
  seven_day_sonnet_resets_at TEXT    NOT NULL DEFAULT '',
  seven_day_scoped_label     TEXT    NOT NULL DEFAULT '',
  usage_fetched_at           INTEGER NOT NULL DEFAULT 0,
  five_hour_threshold        REAL    NOT NULL DEFAULT 95,
  seven_day_threshold        REAL    NOT NULL DEFAULT 95,
  seven_day_sonnet_threshold REAL    NOT NULL DEFAULT 95,
  account_uuid               TEXT    NOT NULL DEFAULT '',
  provider_user_id           TEXT    NOT NULL DEFAULT '',
  rate_limit_tier            TEXT    NOT NULL DEFAULT '',
  credential_json            TEXT    NOT NULL DEFAULT '',
  codex_usage_json           TEXT    NOT NULL DEFAULT '',
  pinned_device_id           TEXT    NOT NULL DEFAULT '',
  agy_quota_json             TEXT    NOT NULL DEFAULT ''
);
`

// indexSchema's accounts_provider_identity_uniq is the canonical dedup key —
// email can shift over time (alias swap, SSO rebind), but Anthropic's
// account.uuid is stable, so two re-logins of the same user collapse onto one
// row. provider_user_id joins the key because Codex's account_uuid is the
// ChatGPT *workspace* id, shared by every member of a Business/Team
// workspace; without it the index rejected the second colleague's row. It is
// ” for Claude/OpenRouter, so their uniqueness is unchanged. The pre-existing
// email_uniq is kept as a soft guardrail for rows that don't yet have an
// account_uuid (older installs before the next UsagePoller tick fills it in).
const indexSchema = `
DROP INDEX IF EXISTS accounts_status_lru;
DROP INDEX IF EXISTS accounts_email_uniq;
DROP INDEX IF EXISTS accounts_uuid_uniq;
DROP INDEX IF EXISTS accounts_provider_uuid_uniq;
CREATE INDEX IF NOT EXISTS accounts_provider_status_lru
  ON accounts (provider, status, last_used_at);
CREATE UNIQUE INDEX IF NOT EXISTS accounts_provider_email_uniq
  ON accounts (provider, email) WHERE email != '';
CREATE UNIQUE INDEX IF NOT EXISTS accounts_provider_identity_uniq
  ON accounts (provider, account_uuid, provider_user_id) WHERE account_uuid != '';
`

// kvSchema holds simple daemon-wide key/value settings (auto-switch toggle,
// future preferences). Idempotent CREATE so existing databases pick it up on
// next start.
const kvSchema = `
CREATE TABLE IF NOT EXISTS kv (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);
`

// usageHistorySchema records successful usage snapshots so the Dashboard can
// render a 24h trend chart without re-fetching from Anthropic. UsagePoller
// appends one row per account per successful tick; rows older than 7 days
// are pruned (well past the 24h chart window, plenty of headroom).
const usageHistorySchema = `
CREATE TABLE IF NOT EXISTS usage_history (
  id                    INTEGER PRIMARY KEY AUTOINCREMENT,
  account_id            INTEGER NOT NULL,
  ts                    INTEGER NOT NULL,
  five_hour_util        REAL NOT NULL DEFAULT 0,
  seven_day_util        REAL NOT NULL DEFAULT 0,
  -- Legacy name: samples of the weekly-scoped window (Fable/…), not Sonnet.
  -- Feeds per-device attribution. See Account.SevenDaySonnetUtil.
  seven_day_sonnet_util REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS usage_history_ts ON usage_history (ts DESC);
CREATE INDEX IF NOT EXISTS usage_history_account_ts ON usage_history (account_id, ts DESC);
`

// UsageHistoryRetention is how far back we keep snapshots. 7 days is well
// past the 24h chart window with enough slack to support a future "1 week"
// view without a schema change.
const UsageHistoryRetention = 7 * 24 * time.Hour

// columnMigrations adds columns to existing databases. Each entry is run in
// order and is idempotent (failures with "duplicate column" are silently
// ignored, so re-running on an already-migrated DB is fine).
var columnMigrations = []string{
	`ALTER TABLE accounts ADD COLUMN provider TEXT NOT NULL DEFAULT 'claude'`,
	`ALTER TABLE accounts ADD COLUMN email TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN full_name TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN organization_name TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN plan TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN five_hour_util REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE accounts ADD COLUMN five_hour_resets_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN five_hour_window_seconds INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE accounts ADD COLUMN seven_day_util REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE accounts ADD COLUMN seven_day_resets_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN seven_day_window_seconds INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE accounts ADD COLUMN seven_day_sonnet_util REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE accounts ADD COLUMN seven_day_sonnet_resets_at TEXT NOT NULL DEFAULT ''`,
	// Model display name for the seven_day_sonnet slot's now per-model scoped
	// window (e.g. "Fable"); see Account.SevenDayScopedLabel.
	`ALTER TABLE accounts ADD COLUMN seven_day_scoped_label TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN usage_fetched_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE accounts ADD COLUMN five_hour_threshold REAL NOT NULL DEFAULT 95`,
	`ALTER TABLE accounts ADD COLUMN seven_day_threshold REAL NOT NULL DEFAULT 95`,
	`ALTER TABLE accounts ADD COLUMN seven_day_sonnet_threshold REAL NOT NULL DEFAULT 95`,
	// account_uuid is the stable per-user id from /api/oauth/profile. Older
	// rows backfill this on the next UsagePoller tick (see refresh.UsagePoller).
	`ALTER TABLE accounts ADD COLUMN account_uuid TEXT NOT NULL DEFAULT ''`,
	// provider_user_id is the per-person id for providers whose account_uuid is
	// coarser than a person. Codex puts `chatgpt_user_id` here; its account_uuid
	// is the workspace-wide `chatgpt_account_id`. Existing Codex rows backfill
	// from credential_json in migrateCodexProviderUserID.
	`ALTER TABLE accounts ADD COLUMN provider_user_id TEXT NOT NULL DEFAULT ''`,
	// rate_limit_tier is the authoritative quota label from
	// /api/oauth/profile.organization.rate_limit_tier — values like
	// "default_claude_pro", "default_claude_max_5x", "default_claude_max_20x".
	// We use it (not subscription_type) to weight pool-aggregate dashboards,
	// because subscription_type can't tell personal Max 5x from Max 20x.
	// Older rows backfill on the next UsagePoller tick.
	`ALTER TABLE accounts ADD COLUMN rate_limit_tier TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN credential_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN codex_usage_json TEXT NOT NULL DEFAULT ''`,
	// pinned_device_id scopes a "Use now" pin to the requesting device so
	// other devices' reconcile ticks don't race to grab the account.
	`ALTER TABLE accounts ADD COLUMN pinned_device_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE accounts ADD COLUMN agy_quota_json TEXT NOT NULL DEFAULT ''`,
}

type Store struct {
	db *sql.DB
}

// Open opens (or creates) the SQLite file at path. Sets WAL + 0600 perms.
func Open(path string) (*Store, error) {
	// _txlock=immediate: BeginTx issues BEGIN IMMEDIATE. Our transactions are
	// read-then-write; under DEFERRED the lock upgrade at the first write
	// fails with SQLITE_BUSY immediately (busy_timeout is not consulted) when
	// another connection committed meanwhile — seen in prod as
	// "save account: database is locked". IMMEDIATE waits at BEGIN instead.
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if _, err := db.Exec(tableSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	for _, stmt := range columnMigrations {
		if _, err := db.Exec(stmt); err != nil && !isDuplicateColumn(err) {
			db.Close()
			return nil, fmt.Errorf("migrate %q: %w", stmt, err)
		}
	}
	if err := migrateLegacyOrgUnique(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate legacy org-unique: %w", err)
	}
	if err := migrateDropCooldownColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate drop cooldown columns: %w", err)
	}
	if err := migrateCodexProviderUserID(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate codex provider_user_id: %w", err)
	}
	// Rename legacy 'disabled' status to 'paused'. Idempotent: matches no rows
	// once migration has run. The off-state was renamed when pause/resume
	// replaced enable/disable in the desktop UI.
	if _, err := db.Exec(`UPDATE accounts SET status='paused' WHERE status='disabled'`); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate disabled->paused: %w", err)
	}
	// Drop the legacy cooldown index if it survived (e.g. from an older
	// install). The replacement accounts_status_lru is created via indexSchema
	// below.
	if _, err := db.Exec(`DROP INDEX IF EXISTS accounts_status_cooldown`); err != nil {
		db.Close()
		return nil, fmt.Errorf("drop legacy cooldown index: %w", err)
	}
	if _, err := db.Exec(indexSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply indexes: %w", err)
	}
	if _, err := db.Exec(kvSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply kv schema: %w", err)
	}
	if _, err := db.Exec(usageHistorySchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply usage_history schema: %w", err)
	}
	if _, err := db.Exec(authSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply auth schema: %w", err)
	}
	for _, stmt := range authColumnMigrations {
		if _, err := db.Exec(stmt); err != nil && !isDuplicateColumn(err) {
			db.Close()
			return nil, fmt.Errorf("migrate %q: %w", stmt, err)
		}
	}
	if _, err := db.Exec(openrouterSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply openrouter schema: %w", err)
	}
	if err := migrateOpenRouterManagementKeys(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate openrouter management keys: %w", err)
	}
	if _, err := db.Exec(deepseekSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply deepseek schema: %w", err)
	}
	return &Store{db: db}, nil
}

// migrateOpenRouterManagementKeys carries rows over from the original
// openrouter_management_keys table, which only ever held provisioning keys, into
// openrouter_credentials. The rename happened when ordinary (non-provisioning)
// API keys became supported and "management key" stopped being an accurate name
// for the column's contents.
//
// The old table is left in place rather than dropped: it is inert once copied,
// and dropping a table holding the only copy of a credential is the one mistake
// here that can't be undone. Idempotent — the INSERT ignores rows already
// migrated, and is_provisioning is 1 because that table could only hold
// provisioning keys.
func migrateOpenRouterManagementKeys(db *sql.DB) error {
	var name string
	err := db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name='openrouter_management_keys'`).
		Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // fresh install, nothing to carry over
	}
	if err != nil {
		return err
	}
	_, err = db.Exec(`
INSERT OR IGNORE INTO openrouter_credentials
  (account_id, api_key, is_provisioning, credit_total, credit_remaining, credit_checked_at, updated_at)
SELECT account_id, management_key, 1, 0, 0, 0, updated_at
  FROM openrouter_management_keys`)
	return err
}

// migrateLegacyOrgUnique rebuilds the accounts table without the original
// `UNIQUE (organization_uuid)` column constraint. The constraint was a
// dead-letter from a planned dedup-by-org feature: the OAuth profile API
// never populated organization_uuid, so every login landed with org="" and
// silently overwrote the previous row. We can't DROP a column-level UNIQUE
// in SQLite, hence the table-rebuild dance.
//
// Idempotent: returns immediately when the legacy constraint isn't present
// (fresh installs, or already-migrated databases).
func migrateLegacyOrgUnique(db *sql.DB) error {
	var sqlText string
	row := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='accounts'`)
	if err := row.Scan(&sqlText); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !strings.Contains(sqlText, "UNIQUE (organization_uuid)") {
		return nil
	}
	const rebuild = `
BEGIN TRANSACTION;
CREATE TABLE accounts_new (
  id                         INTEGER PRIMARY KEY AUTOINCREMENT,
  provider                   TEXT    NOT NULL DEFAULT 'claude',
  name                       TEXT    NOT NULL,
  access_token               TEXT    NOT NULL,
  refresh_token              TEXT    NOT NULL,
  expires_at                 INTEGER NOT NULL,
  scopes                     TEXT    NOT NULL DEFAULT '',
  subscription_type          TEXT    NOT NULL DEFAULT '',
  organization_uuid          TEXT    NOT NULL DEFAULT '',
  status                     TEXT    NOT NULL DEFAULT 'active',
  cooldown_until             INTEGER NOT NULL DEFAULT 0,
  last_used_at               INTEGER NOT NULL DEFAULT 0,
  last_429_at                INTEGER NOT NULL DEFAULT 0,
  created_at                 INTEGER NOT NULL,
  updated_at                 INTEGER NOT NULL,
  email                      TEXT    NOT NULL DEFAULT '',
  full_name                  TEXT    NOT NULL DEFAULT '',
  organization_name          TEXT    NOT NULL DEFAULT '',
  plan                       TEXT    NOT NULL DEFAULT '',
  five_hour_util             REAL    NOT NULL DEFAULT 0,
  five_hour_resets_at        TEXT    NOT NULL DEFAULT '',
  five_hour_window_seconds   INTEGER NOT NULL DEFAULT 0,
  seven_day_util             REAL    NOT NULL DEFAULT 0,
  seven_day_resets_at        TEXT    NOT NULL DEFAULT '',
  seven_day_window_seconds   INTEGER NOT NULL DEFAULT 0,
  seven_day_sonnet_util      REAL    NOT NULL DEFAULT 0,
  seven_day_sonnet_resets_at TEXT    NOT NULL DEFAULT '',
  seven_day_scoped_label     TEXT    NOT NULL DEFAULT '',
  usage_fetched_at           INTEGER NOT NULL DEFAULT 0,
  five_hour_threshold        REAL    NOT NULL DEFAULT 95,
  seven_day_threshold        REAL    NOT NULL DEFAULT 95,
  seven_day_sonnet_threshold REAL    NOT NULL DEFAULT 95,
  account_uuid               TEXT    NOT NULL DEFAULT '',
  provider_user_id           TEXT    NOT NULL DEFAULT '',
  rate_limit_tier            TEXT    NOT NULL DEFAULT '',
  credential_json            TEXT    NOT NULL DEFAULT '',
  codex_usage_json           TEXT    NOT NULL DEFAULT '',
  pinned_device_id           TEXT    NOT NULL DEFAULT '',
  agy_quota_json             TEXT    NOT NULL DEFAULT ''
);
INSERT INTO accounts_new SELECT
  id, provider, name, access_token, refresh_token, expires_at, scopes,
  subscription_type, organization_uuid, status, cooldown_until,
  last_used_at, last_429_at, created_at, updated_at,
  email, full_name, organization_name, plan,
  five_hour_util, five_hour_resets_at, five_hour_window_seconds,
  seven_day_util, seven_day_resets_at, seven_day_window_seconds,
  seven_day_sonnet_util, seven_day_sonnet_resets_at,
  seven_day_scoped_label,
  usage_fetched_at,
  five_hour_threshold, seven_day_threshold, seven_day_sonnet_threshold,
  account_uuid, provider_user_id, rate_limit_tier, credential_json, codex_usage_json, pinned_device_id, agy_quota_json FROM accounts;
DROP TABLE accounts;
ALTER TABLE accounts_new RENAME TO accounts;
COMMIT;
`
	_, err := db.Exec(rebuild)
	return err
}

// migrateDropCooldownColumns drops the legacy `cooldown_until` and `last_429_at`
// columns. They backed a manual / planned-429-driven cooldown feature that was
// removed in favour of the per-window utilization thresholds (see
// selector.hardThreshold / scopedThreshold) and the existing pause/resume controls.
//
// SQLite < 3.35 doesn't support DROP COLUMN, so we go through the same
// table-rebuild dance as migrateLegacyOrgUnique. Idempotent: returns
// immediately when the columns are already gone (fresh installs, or already-
// migrated databases).
func migrateDropCooldownColumns(db *sql.DB) error {
	var sqlText string
	row := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='accounts'`)
	if err := row.Scan(&sqlText); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !strings.Contains(sqlText, "cooldown_until") && !strings.Contains(sqlText, "last_429_at") {
		return nil
	}
	const rebuild = `
BEGIN TRANSACTION;
CREATE TABLE accounts_new (
  id                         INTEGER PRIMARY KEY AUTOINCREMENT,
  provider                   TEXT    NOT NULL DEFAULT 'claude',
  name                       TEXT    NOT NULL,
  access_token               TEXT    NOT NULL,
  refresh_token              TEXT    NOT NULL,
  expires_at                 INTEGER NOT NULL,
  scopes                     TEXT    NOT NULL DEFAULT '',
  subscription_type          TEXT    NOT NULL DEFAULT '',
  organization_uuid          TEXT    NOT NULL DEFAULT '',
  status                     TEXT    NOT NULL DEFAULT 'active',
  last_used_at               INTEGER NOT NULL DEFAULT 0,
  created_at                 INTEGER NOT NULL,
  updated_at                 INTEGER NOT NULL,
  email                      TEXT    NOT NULL DEFAULT '',
  full_name                  TEXT    NOT NULL DEFAULT '',
  organization_name          TEXT    NOT NULL DEFAULT '',
  plan                       TEXT    NOT NULL DEFAULT '',
  five_hour_util             REAL    NOT NULL DEFAULT 0,
  five_hour_resets_at        TEXT    NOT NULL DEFAULT '',
  five_hour_window_seconds   INTEGER NOT NULL DEFAULT 0,
  seven_day_util             REAL    NOT NULL DEFAULT 0,
  seven_day_resets_at        TEXT    NOT NULL DEFAULT '',
  seven_day_window_seconds   INTEGER NOT NULL DEFAULT 0,
  seven_day_sonnet_util      REAL    NOT NULL DEFAULT 0,
  seven_day_sonnet_resets_at TEXT    NOT NULL DEFAULT '',
  seven_day_scoped_label     TEXT    NOT NULL DEFAULT '',
  usage_fetched_at           INTEGER NOT NULL DEFAULT 0,
  five_hour_threshold        REAL    NOT NULL DEFAULT 95,
  seven_day_threshold        REAL    NOT NULL DEFAULT 95,
  seven_day_sonnet_threshold REAL    NOT NULL DEFAULT 95,
  account_uuid               TEXT    NOT NULL DEFAULT '',
  provider_user_id           TEXT    NOT NULL DEFAULT '',
  rate_limit_tier            TEXT    NOT NULL DEFAULT '',
  credential_json            TEXT    NOT NULL DEFAULT '',
  codex_usage_json           TEXT    NOT NULL DEFAULT '',
  pinned_device_id           TEXT    NOT NULL DEFAULT '',
  agy_quota_json             TEXT    NOT NULL DEFAULT ''
);
INSERT INTO accounts_new SELECT
  id, provider, name, access_token, refresh_token, expires_at, scopes,
  subscription_type, organization_uuid, status,
  last_used_at, created_at, updated_at,
  email, full_name, organization_name, plan,
  five_hour_util, five_hour_resets_at, five_hour_window_seconds,
  seven_day_util, seven_day_resets_at, seven_day_window_seconds,
  seven_day_sonnet_util, seven_day_sonnet_resets_at,
  seven_day_scoped_label,
  usage_fetched_at,
  five_hour_threshold, seven_day_threshold, seven_day_sonnet_threshold,
  account_uuid, provider_user_id, rate_limit_tier, credential_json, codex_usage_json, pinned_device_id, agy_quota_json FROM accounts;
DROP TABLE accounts;
ALTER TABLE accounts_new RENAME TO accounts;
COMMIT;
`
	_, err := db.Exec(rebuild)
	return err
}

// migrateCodexProviderUserID backfills provider_user_id for Codex rows
// written before that column existed. Left empty, those rows still match on
// account_uuid alone, so a second member of the same ChatGPT workspace could
// adopt a colleague's row. The person id is already sitting in the stored
// auth.json blob, so no network call is needed.
//
// The claim decoding is duplicated from openai.parseJWTClaims rather than
// reused: the openai package imports this one, so calling into it here would
// be an import cycle. Idempotent — backfilled rows no longer match the WHERE.
func migrateCodexProviderUserID(db *sql.DB) error {
	rows, err := db.Query(`
SELECT id, credential_json FROM accounts
 WHERE provider = ? AND provider_user_id = '' AND credential_json != ''`,
		ProviderCodex)
	if err != nil {
		return err
	}
	type pending struct {
		id     int64
		userID string
	}
	var updates []pending
	for rows.Next() {
		var id int64
		var cred string
		if err := rows.Scan(&id, &cred); err != nil {
			rows.Close()
			return err
		}
		if uid := codexUserIDFromCredential(cred); uid != "" {
			updates = append(updates, pending{id: id, userID: uid})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err := db.Exec(`UPDATE accounts SET provider_user_id = ? WHERE id = ?`, u.userID, u.id); err != nil {
			return err
		}
	}
	return nil
}

// codexUserIDFromCredential digs chatgpt_user_id out of a stored Codex
// auth.json blob. Returns "" for anything it can't read — a row that keeps an
// empty provider_user_id simply falls back to the old account_uuid matching.
func codexUserIDFromCredential(cred string) string {
	var blob struct {
		Tokens struct {
			IDToken string `json:"id_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(cred), &blob); err != nil {
		return ""
	}
	parts := strings.Split(blob.Tokens.IDToken, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Auth struct {
			ChatGPTUserID string `json:"chatgpt_user_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return claims.Auth.ChatGPTUserID
}

func isDuplicateColumn(err error) bool {
	return err != nil && strings.Contains(err.Error(), "duplicate column name")
}

func (s *Store) Close() error { return s.db.Close() }

// DB exposes the underlying *sql.DB for callers that need transactions
// (currently only the OAuth refresh path uses this, to take a row-level lock
// before issuing the network exchange).
func (s *Store) DB() *sql.DB { return s.db }

// Upsert inserts a new account or, when one already represents the same
// underlying Anthropic user, replaces its tokens / metadata in place. The id
// of the resulting row is set on a.ID.
//
// Dedup precedence:
//  1. provider_user_id — the per-person id, when the provider surfaces one.
//     Codex does (chatgpt_user_id) and needs it: its account_uuid is the
//     workspace-wide chatgpt_account_id, so keying on uuid alone made the
//     second member of a Business/Team workspace overwrite the first.
//  2. account_uuid (the stable id from /api/oauth/profile). This is the
//     canonical key for Claude — Anthropic's primary email can shift over
//     time (alias swap, SSO rebind, account migration), but uuid does not.
//     Also the adoption path for Codex rows written before provider_user_id
//     existed: an incoming user id matches such a row only when the emails
//     agree (or one side has none), so a colleague's login can't silently
//     claim someone else's legacy row.
//  3. email — only when the existing row has no account_uuid yet (legacy
//     rows from before that column existed). This is the transition path:
//     once UsagePoller's profile-backfill writes account_uuid into older
//     rows, future Upserts hit case 2 cleanly.
//
// Every key is skipped when its value is empty, so accounts that haven't
// surfaced any of them coexist as distinct rows.
func (s *Store) Upsert(ctx context.Context, a *Account) error {
	if a.Provider == "" {
		a.Provider = ProviderClaude
	}
	now := time.Now().UnixMilli()
	if a.CreatedAt == 0 {
		a.CreatedAt = now
	}
	a.UpdatedAt = now
	if a.LastUsedAt == 0 {
		a.LastUsedAt = now
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// The ORDER BY keeps case 1 ahead of the weaker keys: when an incoming
	// login matches one row on provider_user_id and an older row on
	// account_uuid alone, the per-person match must win regardless of row age.
	var existingID int64
	err = tx.QueryRowContext(ctx, `
SELECT id FROM accounts
 WHERE provider = :provider
   AND ((:uid != '' AND provider_user_id = :uid)
    OR (:uid = '' AND :uuid != '' AND account_uuid = :uuid)
    OR (:uid != '' AND :uuid != '' AND provider_user_id = ''
        AND account_uuid = :uuid
        AND (:email = '' OR email = '' OR email = :email))
    OR (:email != '' AND account_uuid = '' AND email = :email))
 ORDER BY CASE WHEN :uid != '' AND provider_user_id = :uid THEN 0 ELSE 1 END, id
 LIMIT 1`,
		sql.Named("provider", a.Provider),
		sql.Named("uid", a.ProviderUserID),
		sql.Named("uuid", a.AccountUUID),
		sql.Named("email", a.Email),
	).Scan(&existingID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if existingID > 0 {
		a.ID = existingID
		if _, err := tx.ExecContext(ctx, `
UPDATE accounts SET
  provider = ?,
  name = ?,
  access_token = ?, refresh_token = ?, expires_at = ?,
  scopes = ?, subscription_type = ?, organization_uuid = ?,
  email = ?, full_name = ?, organization_name = ?, plan = ?,
  account_uuid = ?, provider_user_id = ?, rate_limit_tier = ?, credential_json = ?,
  status = 'active',
  updated_at = ?
WHERE id = ?`,
			a.Provider, a.Name,
			a.AccessToken, a.RefreshToken, a.ExpiresAt,
			a.Scopes, a.SubscriptionType, a.OrganizationUUID,
			a.Email, a.FullName, a.OrganizationName, a.Plan,
			a.AccountUUID, a.ProviderUserID, a.RateLimitTier, a.CredentialJSON,
			a.UpdatedAt, existingID,
		); err != nil {
			return err
		}
		return tx.Commit()
	}

	// Seed per-window thresholds from the pool-wide defaults for brand-new
	// accounts (existing rows above keep their own values). The caller rarely
	// populates these on the Account; when a field is left at its zero value
	// we fall back to the configured default so the "default threshold" knob
	// actually governs new accounts. GetSettings is read here, before the
	// INSERT acquires the write lock, so it doesn't deadlock the open tx.
	defaults, derr := s.GetSettings(ctx)
	if derr != nil {
		defaults = DefaultSettings
	}
	if a.FiveHourThreshold <= 0 {
		a.FiveHourThreshold = defaults.DefaultFiveHourThreshold
	}
	if a.SevenDayThreshold <= 0 {
		a.SevenDayThreshold = defaults.DefaultSevenDayThreshold
	}
	if a.SevenDaySonnetThreshold <= 0 {
		a.SevenDaySonnetThreshold = defaults.DefaultSevenDaySonnetThreshold
	}

	res, err := tx.ExecContext(ctx, `
INSERT INTO accounts
  (provider, name, access_token, refresh_token, expires_at, scopes, subscription_type,
   organization_uuid, status, last_used_at,
   created_at, updated_at,
   email, full_name, organization_name, plan, account_uuid, provider_user_id, rate_limit_tier, credential_json,
   five_hour_threshold, seven_day_threshold, seven_day_sonnet_threshold)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.Provider, a.Name, a.AccessToken, a.RefreshToken, a.ExpiresAt,
		a.Scopes, a.SubscriptionType, a.OrganizationUUID,
		ifEmpty(a.Status, "active"), a.LastUsedAt,
		a.CreatedAt, a.UpdatedAt,
		a.Email, a.FullName, a.OrganizationName, a.Plan,
		a.AccountUUID, a.ProviderUserID, a.RateLimitTier, a.CredentialJSON,
		clampPercent(a.FiveHourThreshold), clampPercent(a.SevenDayThreshold), clampPercent(a.SevenDaySonnetThreshold),
	)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	a.ID = id
	return tx.Commit()
}

// UpdateTokens rewrites the access/refresh/expires columns for one account,
// typically after a refresh exchange.
func (s *Store) UpdateTokens(ctx context.Context, id int64, accessToken, refreshToken string, expiresAt int64) error {
	const q = `
UPDATE accounts
   SET access_token = ?, refresh_token = ?, expires_at = ?, updated_at = ?
 WHERE id = ?`
	_, err := s.db.ExecContext(ctx, q, accessToken, refreshToken, expiresAt, time.Now().UnixMilli(), id)
	return err
}

// UpdateProviderCredential atomically keeps the common token columns and the
// provider-native credential document in sync.
func (s *Store) UpdateProviderCredential(ctx context.Context, id int64, accessToken, refreshToken string, expiresAt int64, credentialJSON string) error {
	const q = `
UPDATE accounts
   SET access_token = ?, refresh_token = ?, expires_at = ?, credential_json = ?, updated_at = ?
 WHERE id = ?`
	_, err := s.db.ExecContext(ctx, q, accessToken, refreshToken, expiresAt, credentialJSON, time.Now().UnixMilli(), id)
	return err
}

// SetProfile rewrites the columns populated by /api/oauth/profile. Called
// at login time and as a one-shot backfill for accounts that predate the
// profile-fetching feature.
//
// account_uuid is only written when (a) the existing row has none, (b) the
// caller actually has a uuid, and (c) no other row has already claimed
// that uuid. Condition (c) is the legacy-duplicate guard: when two rows
// historically represent the same Anthropic user (e.g. an email-shifted
// re-login created a second row before this column existed), only the
// first poll wins; the loser keeps account_uuid=” so the partial unique
// index doesn't trip. The user resolves the duplicate by deleting one row
// in the UI.
func (s *Store) SetProfile(ctx context.Context, id int64,
	accountUUID, email, fullName, organizationName, plan, subscriptionType, rateLimitTier string,
) error {
	const q = `
UPDATE accounts
   SET email = ?, full_name = ?, organization_name = ?, plan = ?,
       subscription_type = ?, rate_limit_tier = ?,
       account_uuid = CASE
         WHEN account_uuid = ''
              AND ? != ''
              AND NOT EXISTS (
                SELECT 1 FROM accounts
                 WHERE provider = (SELECT provider FROM accounts WHERE id = ?)
                   AND account_uuid = ? AND id != ?
              )
           THEN ?
         ELSE account_uuid
       END,
       updated_at = ?
 WHERE id = ?`
	_, err := s.db.ExecContext(ctx, q,
		email, fullName, organizationName, plan, subscriptionType, rateLimitTier,
		accountUUID, id, accountUUID, id, accountUUID,
		time.Now().UnixMilli(), id)
	return err
}

// UsageHistoryRow is one snapshot from usage_history. Always sorted ascending
// by ts when returned from UsageHistorySince so chart code can plot directly.
type UsageHistoryRow struct {
	AccountID          int64
	Timestamp          int64
	FiveHourUtil       float64
	SevenDayUtil       float64
	SevenDaySonnetUtil float64
}

// AppendUsageHistory inserts one snapshot row, then prunes rows older than
// UsageHistoryRetention so the table never grows unboundedly. UsagePoller
// calls this from inside its tick after writeUsage succeeds.
func (s *Store) AppendUsageHistory(ctx context.Context, accountID int64,
	ts int64, fhU, sdU, ssU float64,
) error {
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO usage_history (account_id, ts, five_hour_util, seven_day_util, seven_day_sonnet_util)
VALUES (?, ?, ?, ?, ?)`, accountID, ts, fhU, sdU, ssU); err != nil {
		return err
	}
	cutoff := time.Now().Add(-UsageHistoryRetention).UnixMilli()
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM usage_history WHERE ts < ?`, cutoff); err != nil {
		return err
	}
	return nil
}

// UsageHistorySince returns every snapshot row with ts >= since, ordered
// ascending by ts so the caller can iterate in time order. The Dashboard
// trend handler buckets these into hours; tests use the raw rows.
func (s *Store) UsageHistorySince(ctx context.Context, since int64) ([]UsageHistoryRow, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT account_id, ts, five_hour_util, seven_day_util, seven_day_sonnet_util
  FROM usage_history
 WHERE ts >= ?
 ORDER BY ts ASC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageHistoryRow
	for rows.Next() {
		var r UsageHistoryRow
		if err := rows.Scan(&r.AccountID, &r.Timestamp, &r.FiveHourUtil, &r.SevenDayUtil, &r.SevenDaySonnetUtil); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageHistoryForAccountSince returns one account's snapshots with ts >= since,
// ordered ascending by ts. Per-device quota attribution walks these deltas;
// the (account_id, ts DESC) index keeps the scan cheap.
func (s *Store) UsageHistoryForAccountSince(ctx context.Context, accountID, since int64) ([]UsageHistoryRow, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT account_id, ts, five_hour_util, seven_day_util, seven_day_sonnet_util
  FROM usage_history
 WHERE account_id = ? AND ts >= ?
 ORDER BY ts ASC`, accountID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageHistoryRow
	for rows.Next() {
		var r UsageHistoryRow
		if err := rows.Scan(&r.AccountID, &r.Timestamp, &r.FiveHourUtil, &r.SevenDayUtil, &r.SevenDaySonnetUtil); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetUsage replaces the usage snapshot for one account. Zero util + empty
// resets_at means "the API didn't return that window this poll".
//
// The sevenDaySonnet* args are a legacy name: they carry the per-model
// weekly-scoped window (Fable/…), and sevenDayScopedLabel is that model's
// display name. See Account.SevenDaySonnetUtil.
func (s *Store) SetUsage(ctx context.Context, id int64,
	fiveHourUtil float64, fiveHourResetsAt string,
	sevenDayUtil float64, sevenDayResetsAt string,
	sevenDaySonnetUtil float64, sevenDaySonnetResetsAt string,
	sevenDayScopedLabel string,
) error {
	return s.SetUsageWithWindowSeconds(ctx, id,
		fiveHourUtil, fiveHourResetsAt,
		sevenDayUtil, sevenDayResetsAt,
		sevenDaySonnetUtil, sevenDaySonnetResetsAt,
		sevenDayScopedLabel, 0, 0)
}

// SetUsageWithWindowSeconds preserves provider-reported window durations for
// Codex. The first two storage slots retain their historical names for wire
// compatibility, but callers must not assume they are always 5h and 7d.
func (s *Store) SetUsageWithWindowSeconds(ctx context.Context, id int64,
	fiveHourUtil float64, fiveHourResetsAt string,
	sevenDayUtil float64, sevenDayResetsAt string,
	sevenDaySonnetUtil float64, sevenDaySonnetResetsAt string,
	sevenDayScopedLabel string,
	fiveHourWindowSeconds, sevenDayWindowSeconds int64,
) error {
	const q = `
UPDATE accounts
   SET five_hour_util = ?, five_hour_resets_at = ?, five_hour_window_seconds = ?,
       seven_day_util = ?, seven_day_resets_at = ?, seven_day_window_seconds = ?,
       seven_day_sonnet_util = ?, seven_day_sonnet_resets_at = ?,
       seven_day_scoped_label = ?,
       usage_fetched_at = ?, updated_at = ?
 WHERE id = ?`
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, q,
		fiveHourUtil, fiveHourResetsAt, fiveHourWindowSeconds,
		sevenDayUtil, sevenDayResetsAt, sevenDayWindowSeconds,
		sevenDaySonnetUtil, sevenDaySonnetResetsAt,
		sevenDayScopedLabel,
		now, now, id)
	return err
}

// SetCodexUsage atomically updates the canonical compatibility windows and the
// complete provider-native bucket array. Keeping both writes in one statement
// prevents old and new clients from observing different poll generations.
func (s *Store) SetCodexUsage(ctx context.Context, id int64,
	primaryUtil float64, primaryResetsAt string, primaryWindowSeconds int64,
	secondaryUtil float64, secondaryResetsAt string, secondaryWindowSeconds int64,
	codexUsageJSON string,
) error {
	const q = `
UPDATE accounts
   SET five_hour_util = ?, five_hour_resets_at = ?, five_hour_window_seconds = ?,
       seven_day_util = ?, seven_day_resets_at = ?, seven_day_window_seconds = ?,
       seven_day_sonnet_util = 0, seven_day_sonnet_resets_at = '',
       seven_day_scoped_label = '', codex_usage_json = ?,
       usage_fetched_at = ?, updated_at = ?
 WHERE id = ?`
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, q,
		primaryUtil, primaryResetsAt, primaryWindowSeconds,
		secondaryUtil, secondaryResetsAt, secondaryWindowSeconds,
		codexUsageJSON, now, now, id)
	return err
}

// SetAgyUsage stores an agy quota snapshot: the Gemini group's 5h / weekly
// projection into the five_hour / seven_day slots (what the selector and old
// clients read) plus the full two-group snapshot, in one statement so readers
// never see two poll generations mixed.
func (s *Store) SetAgyUsage(ctx context.Context, id int64,
	fiveHourUtil float64, fiveHourResetsAt string,
	sevenDayUtil float64, sevenDayResetsAt string,
	quotaJSON string,
) error {
	const q = `
UPDATE accounts
   SET five_hour_util = ?, five_hour_resets_at = ?, five_hour_window_seconds = ?,
       seven_day_util = ?, seven_day_resets_at = ?, seven_day_window_seconds = ?,
       seven_day_sonnet_util = 0, seven_day_sonnet_resets_at = '',
       seven_day_scoped_label = '', agy_quota_json = ?,
       usage_fetched_at = ?, updated_at = ?
 WHERE id = ?`
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, q,
		fiveHourUtil, fiveHourResetsAt, int64(5*60*60),
		sevenDayUtil, sevenDayResetsAt, int64(7*24*60*60),
		quotaJSON, now, now, id)
	return err
}

// MarkUsed bumps last_used_at to now. Called by credinject after a successful
// inject so the selector's LRU tiebreaker reflects real pool usage. Also
// consumes any device pin on the row — the pin is a one-shot "switch to this
// next" request, satisfied the moment some device actually injects it.
func (s *Store) MarkUsed(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE accounts SET last_used_at = ?, pinned_device_id = '' WHERE id = ?`,
		time.Now().UnixMilli(), id)
	return err
}

// MarkForNextPick requests a one-shot manual switch to this account ("Use
// now" in the UI). With a non-empty deviceID the pin is scoped to that
// device: only its selector promotes the row, so other devices' reconcile
// ticks can't race to grab the account first. Any previous pin held by the
// same device is replaced. deviceID == "" falls back to the legacy global
// pin (last_used_at = 0) used by callers with no device identity (web-admin
// sessions); every auto-mode device races for those, by design. Either form
// is consumed by the next MarkUsed.
func (s *Store) MarkForNextPick(ctx context.Context, id int64, deviceID string) error {
	now := time.Now().UnixMilli()
	if deviceID == "" {
		_, err := s.db.ExecContext(ctx,
			`UPDATE accounts SET last_used_at = 0, updated_at = ? WHERE id = ?`,
			now, id)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`UPDATE accounts SET pinned_device_id = '', updated_at = ? WHERE pinned_device_id = ?`,
		now, deviceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE accounts SET pinned_device_id = ?, updated_at = ? WHERE id = ?`,
		deviceID, now, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetThresholds rewrites the per-window utilization thresholds for one
// account. Inputs are clamped to [0, 100]. The selector skips accounts whose
// util on any window has reached the matching threshold; the schema default
// is 95 (small pre-emptive buffer); 100 disables skipping for that window.
func (s *Store) SetThresholds(ctx context.Context, id int64, fiveHour, sevenDay, sevenDaySonnet float64) error {
	const q = `
UPDATE accounts
   SET five_hour_threshold = ?, seven_day_threshold = ?, seven_day_sonnet_threshold = ?,
       updated_at = ?
 WHERE id = ?`
	_, err := s.db.ExecContext(ctx, q,
		clampPercent(fiveHour), clampPercent(sevenDay), clampPercent(sevenDaySonnet),
		time.Now().UnixMilli(), id)
	return err
}

// ApplyThresholdsToAll overwrites every account's per-window thresholds with
// the supplied values (clamped to [0, 100]), returning the number of rows
// updated. This is an intentional, indiscriminate overwrite — accounts that
// were manually tuned are reset too, which is the documented behaviour of the
// operator's "apply default thresholds to all accounts" action.
func (s *Store) ApplyThresholdsToAll(ctx context.Context, fiveHour, sevenDay, sevenDaySonnet float64) (int64, error) {
	const q = `
UPDATE accounts
   SET five_hour_threshold = ?, seven_day_threshold = ?, seven_day_sonnet_threshold = ?,
       updated_at = ?`
	res, err := s.db.ExecContext(ctx, q,
		clampPercent(fiveHour), clampPercent(sevenDay), clampPercent(sevenDaySonnet),
		time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func clampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// Account status values. Stored verbatim in the `status` TEXT column. The
// selector treats any value other than StatusActive as "do not route here".
const (
	StatusActive = "active"
	StatusPaused = "paused"
	// StatusNeedsReauth marks an account whose refresh_token was rejected by
	// the token endpoint with invalid_grant — the token is dead and only the
	// user re-authenticating can revive it. Being non-active it's already
	// excluded from routing; unlike StatusPaused it's set by the system (the
	// refresh scheduler), and the scheduler stops retrying it. A successful
	// re-login flows through Upsert, which resets status back to active.
	StatusNeedsReauth = "needs_reauth"
	// StatusOrgDisabled marks an account whose organization has OAuth/API
	// access disabled (Anthropic answers the OAuth API with 403
	// permission_error). The token still refreshes fine, but every API call —
	// usage poll AND inference — is rejected, so routing to it just breaks the
	// user's session. Unlike needs_reauth, re-login can't fix it (it's an org
	// policy); the fix is at the org level or removing the account. Set by the
	// usage poller and auto-cleared back to active on the next successful poll
	// (so a transient block or a re-enabled org self-heals).
	StatusOrgDisabled = "org_disabled"
)

// SetStatus toggles between "active" and "paused". "paused" only suppresses
// routing (selector skips it, credinject won't inject it) — refresh and usage
// pollers continue to maintain the row. needs_reauth is intentionally NOT a
// valid target here: it's a system verdict set via MarkNeedsReauth, not a
// user toggle.
func (s *Store) SetStatus(ctx context.Context, id int64, status string) error {
	if status != StatusActive && status != StatusPaused {
		return fmt.Errorf("invalid status %q", status)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE accounts SET status = ?, updated_at = ? WHERE id = ?`,
		status, time.Now().UnixMilli(), id)
	return err
}

// MarkNeedsReauth flags an account as requiring re-authentication after its
// refresh_token was permanently rejected (see StatusNeedsReauth). Idempotent.
func (s *Store) MarkNeedsReauth(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE accounts SET status = ?, updated_at = ? WHERE id = ?`,
		StatusNeedsReauth, time.Now().UnixMilli(), id)
	return err
}

// MarkOrgDisabled flags an account whose organization has OAuth disabled (see
// StatusOrgDisabled). Idempotent. Cleared by the usage poller via SetStatus on
// the next successful poll.
func (s *Store) MarkOrgDisabled(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE accounts SET status = ?, updated_at = ? WHERE id = ?`,
		StatusOrgDisabled, time.Now().UnixMilli(), id)
	return err
}

// Delete removes the row entirely. Called when the user clicks "Remove" in
// the UI. The Claude side keeps no state we need to clean up; the
// refresh_token simply expires.
func (s *Store) Delete(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, id)
	return err
}

const selectColumns = `
id, provider, name, access_token, refresh_token, expires_at, scopes,
subscription_type, organization_uuid, status,
last_used_at, created_at, updated_at,
email, full_name, organization_name, plan,
five_hour_util, five_hour_resets_at, five_hour_window_seconds,
seven_day_util, seven_day_resets_at, seven_day_window_seconds,
seven_day_sonnet_util, seven_day_sonnet_resets_at,
seven_day_scoped_label,
usage_fetched_at,
five_hour_threshold, seven_day_threshold, seven_day_sonnet_threshold,
account_uuid, provider_user_id, rate_limit_tier, credential_json, codex_usage_json, pinned_device_id, agy_quota_json`

// List returns every row ordered by id (stable insertion order).
func (s *Store) List(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+selectColumns+` FROM accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAccounts(rows)
}

// ListProvider returns one credential pool without mixing providers.
func (s *Store) ListProvider(ctx context.Context, provider string) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+selectColumns+` FROM accounts WHERE provider = ? ORDER BY id`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAccounts(rows)
}

// Get fetches one row by id; returns ErrNotFound when missing.
var ErrNotFound = errors.New("account not found")

func (s *Store) Get(ctx context.Context, id int64) (*Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+selectColumns+` FROM accounts WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accs, err := scanAccounts(rows)
	if err != nil {
		return nil, err
	}
	if len(accs) == 0 {
		return nil, ErrNotFound
	}
	return &accs[0], nil
}

func scanAccounts(rows *sql.Rows) ([]Account, error) {
	var out []Account
	for rows.Next() {
		var a Account
		if err := rows.Scan(
			&a.ID, &a.Provider, &a.Name, &a.AccessToken, &a.RefreshToken, &a.ExpiresAt,
			&a.Scopes, &a.SubscriptionType,
			&a.OrganizationUUID, &a.Status, &a.LastUsedAt,
			&a.CreatedAt, &a.UpdatedAt,
			&a.Email, &a.FullName, &a.OrganizationName, &a.Plan,
			&a.FiveHourUtil, &a.FiveHourResetsAt, &a.FiveHourWindowSeconds,
			&a.SevenDayUtil, &a.SevenDayResetsAt, &a.SevenDayWindowSeconds,
			&a.SevenDaySonnetUtil, &a.SevenDaySonnetResetsAt,
			&a.SevenDayScopedLabel,
			&a.UsageFetchedAt,
			&a.FiveHourThreshold, &a.SevenDayThreshold, &a.SevenDaySonnetThreshold,
			&a.AccountUUID, &a.ProviderUserID, &a.RateLimitTier, &a.CredentialJSON, &a.CodexUsageJSON, &a.PinnedDeviceID, &a.AgyQuotaJSON,
		); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AutoSwitch holds the daemon-wide policy that the credinject coordinator
// consults on every reconcile tick. Persisted to the kv table under key
// "auto_switch" as JSON; defaults are returned for missing rows so a fresh
// install behaves like the old "always rotate" behaviour.
type AutoSwitch struct {
	Enabled bool   `json:"enabled"`
	Policy  string `json:"policy"`
}

const autoSwitchKey = "auto_switch"

// DefaultAutoSwitch is the fallback returned by GetAutoSwitch when no row
// has ever been written. Matches the pre-feature behaviour: rotate on LRU.
var DefaultAutoSwitch = AutoSwitch{Enabled: true, Policy: "lru"}

// GetAutoSwitch reads the auto-switch setting. Missing row → defaults; a
// corrupt JSON value is treated as missing (defaults returned, no error)
// so a malformed manual edit can't brick the daemon.
func (s *Store) GetAutoSwitch(ctx context.Context) (AutoSwitch, error) {
	var raw string
	row := s.db.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, autoSwitchKey)
	if err := row.Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DefaultAutoSwitch, nil
		}
		return AutoSwitch{}, err
	}
	var v AutoSwitch
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return DefaultAutoSwitch, nil
	}
	if v.Policy == "" {
		v.Policy = DefaultAutoSwitch.Policy
	}
	return v, nil
}

// SetAutoSwitch persists the auto-switch setting. Caller is expected to have
// already validated `policy` against the allowed set.
func (s *Store) SetAutoSwitch(ctx context.Context, v AutoSwitch) error {
	buf, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal auto-switch: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO kv (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		autoSwitchKey, string(buf), time.Now().UnixMilli())
	return err
}

// Settings is the user-preference blob persisted under one kv row. Frontend
// edits go through PUT /api/settings; backend components read at startup
// (refresh interval) or on every consult (theme is frontend-only, restore
// flag is read in the shutdown defer). Keep new fields backward-compatible
// — missing fields fall back to DefaultSettings via a zero-aware merge.
type Settings struct {
	// Theme: "system" | "light" | "dark". Frontend-only — server stores
	// verbatim and the UI applies via `data-theme` on the document root.
	Theme string `json:"theme"`
	// SidebarMode: "expanded" | "auto". Frontend-only.
	SidebarMode string `json:"sidebar_mode"`
	// UsagePollIntervalSec controls UsagePoller's ticker. Range 30–300; the
	// server clamps. Applies on next daemon start (the existing ticker is
	// fixed-period; rebuilding it on every PUT would race with in-flight ticks).
	UsagePollIntervalSec int `json:"usage_poll_interval_sec"`
	// Default{FiveHour,SevenDay,SevenDaySonnet}Threshold are the pool-wide
	// defaults for new accounts' per-window thresholds, and the values the
	// "apply to all accounts" action writes across every existing account.
	// Existing accounts otherwise keep their own per-window values.
	//
	// The JSON form was historically a single `default_threshold_percent`
	// (and, even earlier, `cooldown_threshold_percent`). GetSettings lifts
	// either legacy single value into all three windows so old persisted
	// blobs survive the split into per-window defaults.
	DefaultFiveHourThreshold float64 `json:"default_five_hour"`
	DefaultSevenDayThreshold float64 `json:"default_seven_day"`
	// Pool-wide default threshold for the weekly-scoped window (Fable/…), NOT
	// Sonnet. The `sonnet` name (field + json key) is legacy, kept to avoid a
	// persisted-settings-key migration; the window it gates is the generic
	// per-model scoped one. See Account.SevenDaySonnetUtil.
	DefaultSevenDaySonnetThreshold float64 `json:"default_seven_day_sonnet"`
	// RestoreNativeOnQuit gates the credinject Restore call at shutdown. Off
	// is "leave whatever was last injected in place" — useful for users who
	// don't want their native login auto-replaced on quit.
	RestoreNativeOnQuit bool `json:"restore_native_on_quit"`
}

const settingsKey = "settings"

// DefaultSettings mirrors PRD §5.4 defaults: System theme, 60s poll interval,
// 95% default per-window threshold, restore native on quit.
var DefaultSettings = Settings{
	Theme:                          "system",
	SidebarMode:                    "auto",
	UsagePollIntervalSec:           60,
	DefaultFiveHourThreshold:       95,
	DefaultSevenDayThreshold:       95,
	DefaultSevenDaySonnetThreshold: 95,
	RestoreNativeOnQuit:            true,
}

// GetSettings reads the settings blob. Missing row → defaults. Corrupt JSON
// is treated like missing so a hand-edited kv row can't brick startup.
func (s *Store) GetSettings(ctx context.Context) (Settings, error) {
	var raw string
	row := s.db.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, settingsKey)
	if err := row.Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DefaultSettings, nil
		}
		return Settings{}, err
	}
	v := DefaultSettings
	// Unmarshal into a copy of defaults so missing fields stay populated.
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return DefaultSettings, nil
	}
	// Legacy fallback: blobs written before the per-window split stored a
	// single threshold under `default_threshold_percent` (and, even earlier,
	// `cooldown_threshold_percent`). Lift that single value into all three
	// windows, but only when none of the new per-window keys are present so a
	// co-resident new key always wins. Prefer the newer legacy key when both
	// single-value keys somehow coexist.
	var probe struct {
		FiveHour       *float64 `json:"default_five_hour"`
		SevenDay       *float64 `json:"default_seven_day"`
		SevenDaySonnet *float64 `json:"default_seven_day_sonnet"`
		LegacyDefault  *float64 `json:"default_threshold_percent"`
		LegacyCooldown *float64 `json:"cooldown_threshold_percent"`
	}
	if json.Unmarshal([]byte(raw), &probe) == nil &&
		probe.FiveHour == nil && probe.SevenDay == nil && probe.SevenDaySonnet == nil {
		legacy := probe.LegacyDefault
		if legacy == nil {
			legacy = probe.LegacyCooldown
		}
		if legacy != nil {
			v.DefaultFiveHourThreshold = *legacy
			v.DefaultSevenDayThreshold = *legacy
			v.DefaultSevenDaySonnetThreshold = *legacy
		}
	}
	return mergeSettingsDefaults(v), nil
}

// SetSettings writes the settings blob, after clamping numeric ranges and
// substituting defaults for empty strings — the frontend can submit raw
// values and trust the server to land on a valid state.
func (s *Store) SetSettings(ctx context.Context, v Settings) (Settings, error) {
	v = mergeSettingsDefaults(v)
	buf, err := json.Marshal(v)
	if err != nil {
		return Settings{}, fmt.Errorf("marshal settings: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO kv (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		settingsKey, string(buf), time.Now().UnixMilli())
	if err != nil {
		return Settings{}, err
	}
	return v, nil
}

// mergeSettingsDefaults clamps numeric ranges and substitutes empty strings
// with their default, so a partial PUT body (or a hand-edited kv row) lands
// on a coherent value rather than a half-zeroed struct.
func mergeSettingsDefaults(v Settings) Settings {
	if v.Theme == "" {
		v.Theme = DefaultSettings.Theme
	}
	if v.SidebarMode == "" {
		v.SidebarMode = DefaultSettings.SidebarMode
	}
	if v.UsagePollIntervalSec <= 0 {
		v.UsagePollIntervalSec = DefaultSettings.UsagePollIntervalSec
	}
	if v.UsagePollIntervalSec < 30 {
		v.UsagePollIntervalSec = 30
	}
	if v.UsagePollIntervalSec > 300 {
		v.UsagePollIntervalSec = 300
	}
	if v.DefaultFiveHourThreshold <= 0 {
		v.DefaultFiveHourThreshold = DefaultSettings.DefaultFiveHourThreshold
	}
	if v.DefaultSevenDayThreshold <= 0 {
		v.DefaultSevenDayThreshold = DefaultSettings.DefaultSevenDayThreshold
	}
	if v.DefaultSevenDaySonnetThreshold <= 0 {
		v.DefaultSevenDaySonnetThreshold = DefaultSettings.DefaultSevenDaySonnetThreshold
	}
	v.DefaultFiveHourThreshold = clampPercent(v.DefaultFiveHourThreshold)
	v.DefaultSevenDayThreshold = clampPercent(v.DefaultSevenDayThreshold)
	v.DefaultSevenDaySonnetThreshold = clampPercent(v.DefaultSevenDaySonnetThreshold)
	return v
}

func ifEmpty(s, dflt string) string {
	if strings.TrimSpace(s) == "" {
		return dflt
	}
	return s
}
