package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestDashboardHeroFollowsCodexAndAgy(t *testing.T) {
	accs := []Account{
		{ID: 1, Name: "claude-a", Provider: "claude"},
		{ID: 2, Name: "codex-a", Provider: "codex"},
		{ID: 3, Name: "agy-a", Provider: "agy"},
		{ID: 4, Name: "agy-b", Provider: "agy"},
	}
	names := func(as []Account) string {
		var out []string
		for _, a := range as {
			out = append(out, a.Name)
		}
		return strings.Join(out, ",")
	}

	p := newDashboardPage()
	p.dataReady = true
	p.setSize(120, 40)

	// Agent mode: ids come from /api/cred/status.
	p.setAccounts(accs, CredStatus{ManagedAccountID: 1, CodexManagedAccountID: 2, AgyManagedAccountID: 4})
	if got := names(p.inUseAccounts()); got != "claude-a,codex-a,agy-b" {
		t.Fatalf("agent mode in-use = %q", got)
	}
	hero := ansi.Strip(p.renderHero())
	for _, want := range []string{"claude-a", "codex-a", "agy-b", "Codex", "agy"} {
		if !strings.Contains(hero, want) {
			t.Fatalf("hero missing %q:\n%s", want, hero)
		}
	}

	// Combined mode, no Claude account injected: agy picked via in_use.
	withInUse := append([]Account(nil), accs...)
	withInUse[2].InUse = true
	p.setAccounts(withInUse, CredStatus{})
	if got := names(p.inUseAccounts()); got != "agy-a" {
		t.Fatalf("combined agy-only in-use = %q", got)
	}
	hero = ansi.Strip(p.renderHero())
	if !strings.Contains(hero, "agy-a") || strings.Contains(hero, "no account injected") {
		t.Fatalf("agy-only hero:\n%s", hero)
	}

	// A stale id pointing at a different provider is ignored.
	p.setAccounts(accs, CredStatus{AgyManagedAccountID: 2})
	if got := names(p.inUseAccounts()); got != "" {
		t.Fatalf("mismatched id in-use = %q", got)
	}

	// Narrow terminal stacks the cards; every line still fits.
	p.setSize(50, 40)
	p.setAccounts(accs, CredStatus{ManagedAccountID: 1, CodexManagedAccountID: 2, AgyManagedAccountID: 3})
	for _, ln := range strings.Split(ansi.Strip(p.renderHero()), "\n") {
		if w := ansi.StringWidth(ln); w > 50 {
			t.Fatalf("line wider than terminal (%d): %q", w, ln)
		}
	}
}
