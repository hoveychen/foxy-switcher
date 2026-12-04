package agy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/selector"
	"github.com/hoveychen/foxy-switcher/server/store"
)

func TestSelectorWindowProjection(t *testing.T) {
	reset := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		w         *QuotaWindow
		util      float64
		resetsAt  string
		exhausted bool // against the default 95 threshold
	}{
		{"nil", nil, 0, "", false},
		{"unused", &QuotaWindow{RemainingFraction: 1}, 0, "", false},
		{"exactly 5% left", &QuotaWindow{RemainingFraction: 0.05, ResetsAt: reset}, 95, "2026-12-04T18:00:00Z", true},
		{"4% left", &QuotaWindow{RemainingFraction: 0.04, ResetsAt: reset}, 96, "2026-12-04T18:00:00Z", true},
		{"6% left", &QuotaWindow{RemainingFraction: 0.06, ResetsAt: reset}, 94, "2026-12-04T18:00:00Z", false},
		{"empty (proto3 omits 0)", &QuotaWindow{RemainingFraction: 0, ResetsAt: reset}, 100, "2026-12-04T18:00:00Z", true},
		// Measured: the 5h window turns Disabled with remaining 1 once the
		// weekly limit is hit — it does not apply, the weekly one does.
		{"disabled", &QuotaWindow{RemainingFraction: 0, ResetsAt: reset, Disabled: true}, 0, "", false},
	}
	for _, c := range cases {
		util, r := SelectorWindow(c.w)
		if util != c.util || r != c.resetsAt {
			t.Errorf("%s: got (%v, %q) want (%v, %q)", c.name, util, r, c.util, c.resetsAt)
		}
		if got := r != "" && util >= 95; got != c.exhausted {
			t.Errorf("%s: exhausted=%v want %v", c.name, got, c.exhausted)
		}
	}
}

func TestQuotaViewKeepsBothGroups(t *testing.T) {
	raw, err := os.ReadFile("testdata/quota_summary.json")
	if err != nil {
		t.Fatal(err)
	}
	q, err := ParseQuotaSummary(raw)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(q.View())
	var v QuotaView
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if v.Gemini == nil || v.ThirdParty == nil || v.Gemini.Weekly == nil || v.ThirdParty.Weekly == nil {
		t.Fatalf("groups lost: %s", b)
	}
	if v.Gemini.FiveHour == nil || !v.Gemini.FiveHour.Disabled {
		t.Fatalf("disabled flag lost: %s", b)
	}
}

// setGemini stores a quota whose Gemini group has the given remaining
// fractions (weekly, 5h) resetting at reset, and whose Claude/GPT group has
// thirdParty remaining on both windows.
func setGemini(t *testing.T, st *store.Store, id int64, fiveHour, weekly, thirdParty float64, reset time.Time) {
	t.Helper()
	q := &Quota{
		Gemini: &QuotaGroup{Name: "Gemini Models",
			FiveHour: &QuotaWindow{RemainingFraction: fiveHour, ResetsAt: reset},
			Weekly:   &QuotaWindow{RemainingFraction: weekly, ResetsAt: reset.Add(72 * time.Hour)}},
		ThirdParty: &QuotaGroup{Name: "Claude and GPT models",
			FiveHour: &QuotaWindow{RemainingFraction: thirdParty, ResetsAt: reset},
			Weekly:   &QuotaWindow{RemainingFraction: thirdParty, ResetsAt: reset}},
	}
	raw, _ := json.Marshal(q.View())
	fhU, fhR := SelectorWindow(q.Gemini.FiveHour)
	sdU, sdR := SelectorWindow(q.Gemini.Weekly)
	if err := st.SetAgyUsage(context.Background(), id, fhU, fhR, sdU, sdR, string(raw)); err != nil {
		t.Fatal(err)
	}
}

func TestManagerSwitchesWhenGeminiExhausted(t *testing.T) {
	st, dir := openStore(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)
	kr := newFakeKeyring()
	kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("alice@x.com", "at-a", "rt-a", exp))
	a := importInto(t, st, credJSON("alice@x.com", "at-a", "rt-a", exp))
	b := importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", exp))
	_ = st.MarkUsed(ctx, a.ID)
	_ = st.MarkUsed(ctx, b.ID)
	m := newTestManager(t, st, dir, kr)
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if m.ManagedAccountID(ctx) != a.ID {
		t.Fatal("alice should stay current")
	}

	// Claude/GPT group empty on alice: must NOT trigger a switch.
	setGemini(t, st, a.ID, 0.8, 0.8, 0, time.Now().Add(2*time.Hour))
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := keyringCred(t, kr).Identity(); got != "alice@x.com" {
		t.Fatalf("switched on Claude/GPT exhaustion: keyring holds %s", got)
	}

	// Gemini 5h at 5% remaining: switch to bob.
	setGemini(t, st, a.ID, 0.05, 0.8, 1, time.Now().Add(2*time.Hour))
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := keyringCred(t, kr).Identity(); got != "bob@x.com" {
		t.Fatalf("keyring holds %s after alice hit 5%%, want bob", got)
	}
}

func TestManagerGeminiWeeklyExhaustedSwitches(t *testing.T) {
	st, dir := openStore(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)
	kr := newFakeKeyring()
	kr.vals[KeyringService+"/"+KeyringAccount] = string(credJSON("alice@x.com", "at-a", "rt-a", exp))
	a := importInto(t, st, credJSON("alice@x.com", "at-a", "rt-a", exp))
	b := importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", exp))
	_ = st.MarkUsed(ctx, a.ID)
	_ = st.MarkUsed(ctx, b.ID)
	m := newTestManager(t, st, dir, kr)
	setGemini(t, st, a.ID, 1, 0.02, 1, time.Now().Add(2*time.Hour))
	if err := m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := keyringCred(t, kr).Identity(); got != "bob@x.com" {
		t.Fatalf("keyring holds %s, want bob (alice weekly at 2%%)", got)
	}
}

func TestGeminiCooldownEndsAtReset(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	a := importInto(t, st, credJSON("alice@x.com", "at-a", "rt-a", time.Now().Add(200*time.Hour)))
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	setGemini(t, st, a.ID, 0, 0.5, 1, reset)
	row, _ := st.Get(ctx, a.ID)
	if selector.IsEligible(*row, reset.Add(-time.Second)) {
		t.Fatal("exhausted account eligible before its 5h reset")
	}
	if !selector.IsEligible(*row, reset) {
		t.Fatal("account still cooling after its 5h reset passed (no new poll needed)")
	}
	// Weekly exhausted: cools until the weekly reset, not the 5h one.
	setGemini(t, st, a.ID, 1, 0, 1, reset)
	row, _ = st.Get(ctx, a.ID)
	if selector.IsEligible(*row, reset.Add(time.Hour)) {
		t.Fatal("weekly-exhausted account eligible before weekly reset")
	}
	if !selector.IsEligible(*row, reset.Add(72*time.Hour)) {
		t.Fatal("weekly-exhausted account not eligible after weekly reset")
	}
}

func TestManagerRestoreOnQuitToggle(t *testing.T) {
	for _, restore := range []bool{true, false} {
		st, dir := openStore(t)
		exp := time.Now().Add(time.Hour)
		native := string(credJSON("carol@x.com", "at-c", "rt-c", exp))
		kr := newFakeKeyring()
		kr.vals[KeyringService+"/"+KeyringAccount] = native
		importInto(t, st, credJSON("bob@x.com", "at-b", "rt-b", exp))
		m := newTestManager(t, st, dir, kr)
		m.SetRestoreOnQuit(restore)
		ctx, cancel := context.WithCancel(context.Background())
		m.Start(ctx) // first reconcile runs synchronously in the goroutine
		deadline := time.Now().Add(2 * time.Second)
		for keyringCred(t, kr).Identity() != "bob@x.com" && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		<-m.done
		got := kr.vals[KeyringService+"/"+KeyringAccount]
		_, backupErr := os.Stat(filepath.Join(dir, BackupFileName))
		if restore {
			if got != native || !os.IsNotExist(backupErr) {
				t.Fatalf("restore=on: native login not restored")
			}
		} else {
			if got == native || keyringCred(t, kr).Identity() != "bob@x.com" {
				t.Fatalf("restore=off: keyring was restored anyway")
			}
			if backupErr != nil {
				t.Fatal("restore=off must keep the backup for a later restore")
			}
		}
	}
}
