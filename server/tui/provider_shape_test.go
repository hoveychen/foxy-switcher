package tui

import (
	"strings"
	"testing"
)

// The TUI rendered every account in Claude's shape: three subscription usage
// windows (5h / 7d total / 7d scoped) and an OAuth token countdown. An
// OpenRouter account has none of those — it is a long-lived API key with no
// expiry and no Anthropic usage windows — so those rows printed "no data" and
// "expired" on a perfectly healthy account. Same bug the web UI carried.
func TestInlineDetail_OpenRouterHasNoClaudeShape(t *testing.T) {
	a := Account{
		ID: 51, Name: "foxy", Provider: "openrouter",
		Status: "active", Plan: "OpenRouter",
		ExpiresAt: 0, // no OAuth token — the vault never sets one
	}
	m := &model{width: 140, height: 40}
	out := m.renderInlineDetail(a, 120)
	for _, banned := range []string{"5h", "7d total", "token"} {
		if strings.Contains(out, banned) {
			t.Errorf("OpenRouter inline detail still renders Claude-shaped %q:\n%s", banned, out)
		}
	}
}

func TestDetailPanel_OpenRouterHasNoClaudeShape(t *testing.T) {
	a := Account{
		ID: 51, Name: "foxy", Provider: "openrouter",
		Status: "active", Plan: "OpenRouter", ExpiresAt: 0,
	}
	m := &model{width: 140, height: 40, accounts: []Account{a}, cursor: 0}
	out := m.renderDetailBody(60)
	for _, banned := range []string{"7d total", "Token"} {
		if strings.Contains(out, banned) {
			t.Errorf("OpenRouter detail panel still renders Claude-shaped %q:\n%s", banned, out)
		}
	}
}

// Codex has two usage windows, not three, and they are not Anthropic's — the
// web UI already labels them Primary/Secondary and drops the scoped bar.
func TestDetailPanel_CodexUsesItsOwnWindowLabels(t *testing.T) {
	a := Account{
		ID: 3, Name: "harry", Provider: "codex",
		Status: "active", Plan: "Codex Team",
		FiveHour: &UsageWindow{Utilization: 10},
		SevenDay: &UsageWindow{Utilization: 20},
	}
	m := &model{width: 140, height: 40, accounts: []Account{a}, cursor: 0}
	out := m.renderDetailBody(60)
	if strings.Contains(out, "7d total") {
		t.Errorf("Codex detail panel labels a window as Claude's 7d total:\n%s", out)
	}
	if !strings.Contains(out, "Primary") || !strings.Contains(out, "Secondary") {
		t.Errorf("Codex detail panel should use Primary/Secondary labels:\n%s", out)
	}
}

// A Claude account must be untouched by all of the above.
func TestDetailPanel_ClaudeUnchanged(t *testing.T) {
	a := Account{
		ID: 1, Name: "alpha", Provider: "claude",
		Status: "active", Plan: "Claude Team Premium",
		ExpiresAt: 1 << 40,
		FiveHour:  &UsageWindow{Utilization: 10},
	}
	m := &model{width: 140, height: 40, accounts: []Account{a}, cursor: 0}
	out := m.renderDetailBody(60)
	for _, want := range []string{"5h", "7d total", "Token"} {
		if !strings.Contains(out, want) {
			t.Errorf("Claude detail panel lost %q:\n%s", want, out)
		}
	}
}

// agyFixture is the shape of server/agy/testdata/quota_summary.json: Gemini's
// weekly limit used up, which turns its 5h window Disabled with remaining 1;
// the Claude/GPT 5h window unused (no reset time).
func agyFixture() Account {
	return Account{
		ID: 7, Name: "gem", Provider: "agy", Status: "active",
		ExpiresAt: 1 << 40,
		SevenDay:  &UsageWindow{Utilization: 100, ResetsAt: "2026-12-08T06:16:37Z"},
		AgyQuota: &AgyQuota{
			Gemini: &AgyQuotaGroup{
				Name:     "Gemini Models",
				FiveHour: &AgyQuotaWindow{RemainingFraction: 1, ResetsAt: "2026-12-04T16:45:28Z", Disabled: true},
				Weekly:   &AgyQuotaWindow{RemainingFraction: 0, ResetsAt: "2026-12-08T06:16:37Z"},
			},
			ThirdParty: &AgyQuotaGroup{
				Name:     "Claude and GPT models",
				FiveHour: &AgyQuotaWindow{RemainingFraction: 1},
				Weekly:   &AgyQuotaWindow{RemainingFraction: 0.95216346, ResetsAt: "2026-12-09T05:08:27Z"},
			},
		},
	}
}

// Both agy groups are shown (only Gemini drives switching, but the user wants
// to see the Claude/GPT budget too), and a disabled window is "paused" — not a
// 0% or 100% bar.
func TestUsageRows_AgyShowsBothGroupsAndPaused(t *testing.T) {
	rows := usageRows(agyFixture())
	if len(rows) != 4 {
		t.Fatalf("agy rows = %d, want 4", len(rows))
	}
	wantLabels := []string{"Gemini 5h", "Gemini 7d", "C/GPT 5h", "C/GPT 7d"}
	for i, r := range rows {
		if r.Label != wantLabels[i] {
			t.Errorf("row %d label = %q, want %q", i, r.Label, wantLabels[i])
		}
	}
	if !rows[0].Paused || rows[0].Win != nil {
		t.Errorf("disabled Gemini 5h should be paused with no bar: %+v", rows[0])
	}
	if rows[1].Win == nil || rows[1].Win.Utilization != 100 {
		t.Errorf("Gemini 7d with 0 remaining should be 100%% used: %+v", rows[1].Win)
	}
	if rows[2].Win == nil || rows[2].Win.Utilization != 0 || rows[2].Win.ResetsAt != "" {
		t.Errorf("unused C/GPT 5h should be 0%% with no reset: %+v", rows[2].Win)
	}
	if u := rows[3].Win.Utilization; u < 4.7 || u > 4.9 {
		t.Errorf("C/GPT 7d utilization = %v, want ~4.78", u)
	}
}

func TestDetailPanel_AgyRendersPausedNotPercent(t *testing.T) {
	a := agyFixture()
	m := &model{width: 140, height: 40, accounts: []Account{a}, cursor: 0}
	out := m.renderDetailBody(60)
	for _, want := range []string{"Gemini 5h", "Gemini 7d", "C/GPT 5h", "C/GPT 7d", "paused"} {
		if !strings.Contains(out, want) {
			t.Errorf("agy detail panel missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "7d total") {
		t.Errorf("agy detail panel renders Claude's 7d total:\n%s", out)
	}
}

// Before the first quota poll there is no agy_quota: still four rows, all
// "no data", so the card shape doesn't jump once data lands.
func TestUsageRows_AgyNoQuotaYet(t *testing.T) {
	rows := usageRows(Account{Provider: "agy"})
	if len(rows) != 4 {
		t.Fatalf("agy rows = %d, want 4", len(rows))
	}
	for _, r := range rows {
		if r.Win != nil || r.Paused {
			t.Errorf("row %q should be empty: %+v", r.Label, r)
		}
	}
}
