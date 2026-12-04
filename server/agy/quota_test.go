package agy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func loadQuotaFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/quota_summary.json")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseQuotaSummaryFixture(t *testing.T) {
	q, err := ParseQuotaSummary(loadQuotaFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if q.Gemini == nil || q.ThirdParty == nil {
		t.Fatalf("missing group: %+v", q)
	}
	if q.Gemini.Name != "Gemini Models" || q.ThirdParty.Name != "Claude and GPT models" {
		t.Fatalf("names: %q %q", q.Gemini.Name, q.ThirdParty.Name)
	}

	// gemini-weekly: exhausted; remainingFraction 0 is present in the fixture.
	gw := q.Gemini.Weekly
	if gw == nil || gw.RemainingFraction != 0 || gw.Disabled {
		t.Fatalf("gemini weekly: %+v", gw)
	}
	if want := time.Date(2026, 12, 8, 6, 16, 37, 0, time.UTC); !gw.ResetsAt.Equal(want) {
		t.Fatalf("gemini weekly reset: %v", gw.ResetsAt)
	}
	g5 := q.Gemini.FiveHour
	if g5 == nil || !g5.Disabled || g5.RemainingFraction != 1 {
		t.Fatalf("gemini 5h: %+v", g5)
	}

	tw := q.ThirdParty.Weekly
	if tw == nil || tw.RemainingFraction < 0.952 || tw.RemainingFraction > 0.953 {
		t.Fatalf("3p weekly: %+v", tw)
	}
	t5 := q.ThirdParty.FiveHour
	if t5 == nil || t5.RemainingFraction != 1 || !t5.ResetsAt.IsZero() {
		t.Fatalf("3p 5h (no resetTime => zero): %+v", t5)
	}
}

func TestParseQuotaSummaryOmittedFractionAndEpoch(t *testing.T) {
	// proto3 JSON drops zero values; agy prints 1970 for unused windows.
	raw := `{"groups":[{"displayName":"Claude and GPT models","buckets":[
		{"bucketId":"3p-weekly","window":"weekly","resetTime":"2026-12-09T05:08:27Z"},
		{"bucketId":"3p-5h","window":"5h","remainingFraction":1,"resetTime":"1970-01-01T00:00:00Z"}]}]}`
	q, err := ParseQuotaSummary([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if q.Gemini != nil {
		t.Fatalf("unexpected gemini group")
	}
	if q.ThirdParty.Weekly.RemainingFraction != 0 {
		t.Fatalf("omitted fraction should be 0: %+v", q.ThirdParty.Weekly)
	}
	if !q.ThirdParty.FiveHour.ResetsAt.IsZero() {
		t.Fatalf("epoch reset should be zero: %v", q.ThirdParty.FiveHour.ResetsAt)
	}
}

func withQuotaServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	old := QuotaSummaryURL
	QuotaSummaryURL = srv.URL + "/v1internal:retrieveUserQuotaSummary"
	t.Cleanup(func() { QuotaSummaryURL = old })
}

func TestFetchQuotaRequestShape(t *testing.T) {
	fixture := loadQuotaFixture(t)
	withQuotaServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1internal:retrieveUserQuotaSummary" {
			t.Errorf("method/path: %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-123" {
			t.Errorf("auth header: %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != quotaUserAgent() {
			t.Errorf("UA: %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]string
		if err := json.Unmarshal(body, &m); err != nil || m["project"] != "aicode-consumers" {
			t.Errorf("body: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(fixture)
	})
	q, err := FetchQuota(context.Background(), "tok-123")
	if err != nil {
		t.Fatal(err)
	}
	if q.Gemini == nil || q.ThirdParty == nil {
		t.Fatalf("groups: %+v", q)
	}
}

func TestFetchQuotaErrors(t *testing.T) {
	withQuotaServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer bad" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SUBSCRIPTION_REQUIRED"}]}}`))
	})
	_, err := FetchQuota(context.Background(), "bad")
	if !IsQuotaUnauthorized(err) {
		t.Fatalf("want unauthorized, got %v", err)
	}
	_, err = FetchQuota(context.Background(), "ok")
	qe, ok := err.(*QuotaHTTPError)
	if !ok || qe.Status != 403 || qe.Reason != "SUBSCRIPTION_REQUIRED" || IsQuotaUnauthorized(err) {
		t.Fatalf("want 403 SUBSCRIPTION_REQUIRED, got %v", err)
	}
}

// TestFetchQuotaLive hits the real endpoint. Run with
//
//	AGY_ACCESS_TOKEN=ya29... go test ./agy -run Live -v
func TestFetchQuotaLive(t *testing.T) {
	tok := os.Getenv("AGY_ACCESS_TOKEN")
	if tok == "" {
		t.Skip("AGY_ACCESS_TOKEN not set")
	}
	q, err := FetchQuota(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []*QuotaGroup{q.Gemini, q.ThirdParty} {
		if g == nil {
			t.Errorf("missing group")
			continue
		}
		for _, w := range []struct {
			name string
			w    *QuotaWindow
		}{{"5h", g.FiveHour}, {"weekly", g.Weekly}} {
			if w.w == nil {
				t.Logf("%s\t%s\t<absent>", g.Name, w.name)
				continue
			}
			t.Logf("%s\t%s\tremaining=%.4f\tdisabled=%v\treset=%s", g.Name, w.name, w.w.RemainingFraction, w.w.Disabled, w.w.ResetsAt.Format(time.RFC3339))
		}
	}
}
