package agy

import (
	"strings"
	"testing"
	"time"
)

func withAgyVersionProbe(t *testing.T, probe func() string) {
	t.Helper()
	old := agyVersionProbe
	agyVersionProbe = probe
	agyVersionMu.Lock()
	agyVersionCached, agyVersionFetched = "", time.Time{}
	agyVersionMu.Unlock()
	t.Cleanup(func() {
		agyVersionProbe = old
		agyVersionMu.Lock()
		agyVersionCached, agyVersionFetched = "", time.Time{}
		agyVersionMu.Unlock()
	})
}

func TestQuotaUserAgentFollowsInstalledAgy(t *testing.T) {
	withAgyVersionProbe(t, func() string { return "1.7.3" })
	ua := quotaUserAgent()
	if !strings.HasPrefix(ua, "antigravity/cli/1.7.3 (") {
		t.Fatalf("UA = %q, want installed version", ua)
	}
}

func TestQuotaUserAgentFallsBackWithoutAgy(t *testing.T) {
	withAgyVersionProbe(t, func() string { return "" })
	if got := quotaUserAgent(); !strings.HasPrefix(got, "antigravity/cli/"+fallbackAgyVersion+" (") {
		t.Fatalf("UA = %q, want fallback %s", got, fallbackAgyVersion)
	}
}

func TestInstalledAgyVersionIsCachedThenRefreshed(t *testing.T) {
	calls := 0
	withAgyVersionProbe(t, func() string { calls++; return "1.6.0" })
	installedAgyVersion()
	installedAgyVersion()
	if calls != 1 {
		t.Fatalf("probe ran %d times within TTL, want 1", calls)
	}
	agyVersionMu.Lock()
	agyVersionFetched = time.Now().Add(-agyVersionTTL - time.Second)
	agyVersionMu.Unlock()
	installedAgyVersion()
	if calls != 2 {
		t.Fatalf("probe ran %d times after TTL, want 2", calls)
	}
}

func TestAgyVersionRegexp(t *testing.T) {
	for in, want := range map[string]string{"1.5.12\n": "1.5.12", "antigravity 2.0.1 (abc)": "2.0.1"} {
		if m := agyVersionRe.FindStringSubmatch(in); m == nil || m[1] != want {
			t.Errorf("%q → %v, want %s", in, m, want)
		}
	}
}
