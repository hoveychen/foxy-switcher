package refresh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/agy"
	"github.com/hoveychen/foxy-switcher/server/selector"
	"github.com/hoveychen/foxy-switcher/server/store"
)

func agyQuotaBody(gem5h, gemWeek, thirdParty float64, reset time.Time) string {
	r := reset.UTC().Format(time.RFC3339)
	return fmt.Sprintf(`{"groups":[
 {"displayName":"Gemini Models","buckets":[
  {"bucketId":"gemini-5h","window":"5h","remainingFraction":%v,"resetTime":%q},
  {"bucketId":"gemini-weekly","window":"weekly","remainingFraction":%v,"resetTime":%q}]},
 {"displayName":"Claude and GPT models","buckets":[
  {"bucketId":"3p-5h","window":"5h","remainingFraction":%v,"resetTime":%q},
  {"bucketId":"3p-weekly","window":"weekly","remainingFraction":%v,"resetTime":%q}]}]}`,
		gem5h, r, gemWeek, r, thirdParty, r, thirdParty, r)
}

type agyFakeGoogle struct {
	quota        atomic.Value // string body
	validToken   atomic.Value // string
	refreshCalls atomic.Int32
	deadRefresh  atomic.Bool
}

func newAgyFakeGoogle(t *testing.T) *agyFakeGoogle {
	f := &agyFakeGoogle{}
	f.validToken.Store("at-a")
	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.validToken.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401}}`))
			return
		}
		_, _ = w.Write([]byte(f.quota.Load().(string)))
	}))
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.refreshCalls.Add(1)
		if f.deadRefresh.Load() {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"at-new","expires_in":3599,"token_type":"Bearer"}`))
	}))
	oldQ, oldT := agy.QuotaSummaryURL, agy.TokenURL
	agy.QuotaSummaryURL, agy.TokenURL = quotaSrv.URL, tokenSrv.URL
	t.Cleanup(func() {
		agy.QuotaSummaryURL, agy.TokenURL = oldQ, oldT
		quotaSrv.Close()
		tokenSrv.Close()
	})
	return f
}

func seedAgy(t *testing.T, st *store.Store, email, at string, exp time.Time) *store.Account {
	t.Helper()
	raw := fmt.Sprintf(`{"token":{"access_token":%q,"refresh_token":"rt","expiry":%q},"auth_method":"consumer","id_token_email":%q}`,
		at, exp.Format(time.RFC3339), email)
	c, err := agy.ParseCredential([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := c.Account()
	if err := st.Upsert(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func openAgyStore(t *testing.T) *store.Store {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestUsagePollerStoresAgyQuotaAndOnlyGeminiGates(t *testing.T) {
	ctx := context.Background()
	st := openAgyStore(t)
	f := newAgyFakeGoogle(t)
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	a := seedAgy(t, st, "alice@x.com", "at-a", time.Now().Add(3*time.Hour))

	// Claude/GPT group empty, Gemini healthy.
	f.quota.Store(agyQuotaBody(0.7, 0.9, 0, reset))
	p := NewUsagePoller(st, nil)
	p.tick(ctx)
	got, _ := st.Get(ctx, a.ID)
	var v agy.QuotaView
	if err := json.Unmarshal([]byte(got.AgyQuotaJSON), &v); err != nil {
		t.Fatalf("agy_quota_json %q: %v", got.AgyQuotaJSON, err)
	}
	if v.Gemini == nil || v.ThirdParty == nil || v.ThirdParty.Weekly.RemainingFraction != 0 || v.Gemini.FiveHour.RemainingFraction != 0.7 {
		t.Fatalf("stored quota = %s", got.AgyQuotaJSON)
	}
	if got.FiveHourUtil != 30 || got.SevenDayUtil != 10 || got.FiveHourResetsAt != reset.UTC().Format(time.RFC3339) || got.UsageFetchedAt == 0 {
		t.Fatalf("selector slots = 5h %v/%q 7d %v", got.FiveHourUtil, got.FiveHourResetsAt, got.SevenDayUtil)
	}
	if !selector.IsEligible(*got, time.Now()) {
		t.Fatal("Claude/GPT exhaustion made the account ineligible")
	}

	// Gemini 5h at 5% remaining: out until reset.
	p.clearBackoff(a.ID)
	f.quota.Store(agyQuotaBody(0.05, 0.9, 1, reset))
	p.tick(ctx)
	got, _ = st.Get(ctx, a.ID)
	if selector.IsEligible(*got, time.Now()) {
		t.Fatalf("Gemini 5h at 5%% still eligible (util %v)", got.FiveHourUtil)
	}
	if !selector.IsEligible(*got, reset) {
		t.Fatal("cooldown did not end at the window reset")
	}

	// Floor: an immediate second tick does not poll again.
	before := got.UsageFetchedAt
	time.Sleep(5 * time.Millisecond)
	p.tick(ctx)
	if again, _ := st.Get(ctx, a.ID); again.UsageFetchedAt != before {
		t.Fatal("agy polled again inside the usage floor")
	}
}

func TestUsagePollerAgy401RefreshesAndRetries(t *testing.T) {
	ctx := context.Background()
	st := openAgyStore(t)
	f := newAgyFakeGoogle(t)
	f.validToken.Store("at-new") // stored at-a is rejected upstream
	f.quota.Store(agyQuotaBody(1, 1, 1, time.Now().Add(time.Hour)))
	a := seedAgy(t, st, "alice@x.com", "at-a", time.Now().Add(time.Hour))

	p := NewUsagePoller(st, nil)
	p.tick(ctx)
	got, _ := st.Get(ctx, a.ID)
	if f.refreshCalls.Load() != 1 || got.AccessToken != "at-new" || !strings.Contains(got.CredentialJSON, "at-new") {
		t.Fatalf("refresh calls %d, token %q", f.refreshCalls.Load(), got.AccessToken)
	}
	if got.AgyQuotaJSON == "" {
		t.Fatal("quota not stored after retry")
	}
}

func TestUsagePollerAgyExpiredTokenRefreshesFirst(t *testing.T) {
	ctx := context.Background()
	st := openAgyStore(t)
	f := newAgyFakeGoogle(t)
	f.validToken.Store("at-new")
	f.quota.Store(agyQuotaBody(1, 1, 1, time.Now().Add(time.Hour)))
	a := seedAgy(t, st, "alice@x.com", "at-a", time.Now().Add(-time.Minute))
	NewUsagePoller(st, nil).tick(ctx)
	got, _ := st.Get(ctx, a.ID)
	if got.AccessToken != "at-new" || got.AgyQuotaJSON == "" {
		t.Fatalf("expired token not refreshed+polled: token %q quota %q", got.AccessToken, got.AgyQuotaJSON)
	}
}

func TestUsagePollerAgyInvalidGrantMarksNeedsReauth(t *testing.T) {
	ctx := context.Background()
	st := openAgyStore(t)
	f := newAgyFakeGoogle(t)
	f.validToken.Store("never")
	f.deadRefresh.Store(true)
	f.quota.Store(agyQuotaBody(1, 1, 1, time.Now().Add(time.Hour)))
	a := seedAgy(t, st, "alice@x.com", "at-a", time.Now().Add(time.Hour))
	p := NewUsagePoller(st, nil)
	changed := 0
	p.OnChange = func() { changed++ }
	p.tick(ctx)
	got, _ := st.Get(ctx, a.ID)
	if got.Status != store.StatusNeedsReauth {
		t.Fatalf("status %q, want needs_reauth", got.Status)
	}
	if changed == 0 {
		t.Fatal("OnChange not fired so the manager can reconcile away")
	}
	// needs_reauth rows are not polled again.
	p.clearBackoff(a.ID)
	calls := f.refreshCalls.Load()
	p.tick(ctx)
	if f.refreshCalls.Load() != calls {
		t.Fatal("needs_reauth account polled again")
	}
}
