package credinject

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// blankedBlob is the shape Claude Code leaves behind after a refresh fails
// with a refresh token the vault already rotated away: both tokens blanked,
// expiresAt zeroed, foxy's marker still in place, and CC's own
// subscriptionType bookkeeping fields (which buildOAuthBlob never writes)
// added. Copied from the ai5090 storyboard credentials file of 2026-12-11.
func blankedBlob(t *testing.T, marker string) []byte {
	t.Helper()
	inner := map[string]any{
		"accessToken":                "",
		"refreshToken":               "",
		"expiresAt":                  0,
		"scopes":                     []string{"user:inference", "user:profile"},
		"subscriptionType":           "max",
		"subscriptionTypeSource":     "profile",
		"subscriptionTypeVerifiedAt": time.Now().UnixMilli(),
	}
	outer := map[string]any{"claudeAiOauth": inner}
	if marker != "" {
		outer[markerKey] = marker
	}
	b, err := json.Marshal(outer)
	if err != nil {
		t.Fatalf("marshal blanked blob: %v", err)
	}
	return b
}

// TestReconcile_IdleAgentReplacesBlankedCredential is the ai5090 regression.
// The storyboard writers run `claude -p --no-session-persistence`, so they
// never touch ~/.claude/projects and the activity probe calls the box idle
// forever. Its lease was taken by another device, and then CC blanked the
// credentials file after a failed refresh. The idle gate returned before
// looking at the file, so every writer call failed auth until a manual
// restart. A present-but-dead credential must count as "in use".
func TestReconcile_IdleAgentReplacesBlankedCredential(t *testing.T) {
	c, be, st, _ := newCoord(t)
	id := seedActive(t, st, "alpha", "sk-ant-oat01-alpha")
	c.activityProbe = idleProbe(c)
	be.oauthBlob = blankedBlob(t, "stale-marker")
	be.hasOAuth = true

	c.reconcile(context.Background())

	if c.CurrentAccountID() != id {
		t.Fatalf("idle agent with blanked credential must inject: got %d want %d", c.CurrentAccountID(), id)
	}
	if got := extractAccessToken(be.oauthBlob); got != "sk-ant-oat01-alpha" {
		t.Fatalf("blanked credential not replaced: token %q", got)
	}
	if c.currentLeaseID == "" {
		t.Fatal("must acquire a lease before injecting")
	}
}

func TestReconcile_IdleAgentReplacesExpiredCredential(t *testing.T) {
	c, be, st, _ := newCoord(t)
	id := seedActive(t, st, "alpha", "sk-ant-oat01-alpha")
	c.activityProbe = idleProbe(c)
	be.oauthBlob = []byte(`{"claudeAiOauth":{"accessToken":"old","refreshToken":"rotated-away","expiresAt":1}}`)
	be.hasOAuth = true

	c.reconcile(context.Background())

	if c.CurrentAccountID() != id {
		t.Fatalf("idle agent with expired credential must inject: got %d want %d", c.CurrentAccountID(), id)
	}
	if got := extractAccessToken(be.oauthBlob); got != "sk-ant-oat01-alpha" {
		t.Fatalf("expired credential not replaced: token %q", got)
	}
}

// The exception is narrow: a live credential (native or a still-valid foxy
// injection) keeps an idle agent parked, and so does an API key.
func TestReconcile_IdleAgentWithUsableCredentialStaysParked(t *testing.T) {
	c, be, st, _ := newCoord(t)
	seedActive(t, st, "alpha", "sk-ant-oat01-alpha")
	c.activityProbe = idleProbe(c)
	be.oauthBlob = []byte(`{"claudeAiOauth":{"accessToken":"native","refreshToken":"refresh","expiresAt":4102444800000}}`)
	be.hasOAuth = true

	c.reconcile(context.Background())

	if c.CurrentAccountID() != 0 || c.currentLeaseID != "" || be.writes != 0 {
		t.Fatalf("usable credential must stay parked: account=%d lease=%q writes=%d",
			c.CurrentAccountID(), c.currentLeaseID, be.writes)
	}
}

func TestReconcile_IdleAgentWithManagedAPIKeyStaysParked(t *testing.T) {
	c, be, st, _ := newCoord(t)
	seedActive(t, st, "alpha", "sk-ant-oat01-alpha")
	c.activityProbe = idleProbe(c)
	be.oauthBlob = blankedBlob(t, "")
	be.hasOAuth = true
	be.apiKey = "sk-ant-api03-user"
	be.hasAPIKey = true

	c.reconcile(context.Background())

	if c.CurrentAccountID() != 0 || be.writes != 0 {
		t.Fatalf("managed API key wins over OAuth; idle agent must stay parked: account=%d writes=%d",
			c.CurrentAccountID(), be.writes)
	}
}

// TestReconcile_RewritesBlankedCredentialForSameAccount covers the second
// gap: account and token unchanged in memory, file still present (marker
// and all) but its tokens blanked. credentialsVanished only fires on a
// missing file, so before the fix this stayed a no-op forever.
func TestReconcile_RewritesBlankedCredentialForSameAccount(t *testing.T) {
	ctx := context.Background()
	c, be, st, _ := newDiskCoord(t)
	id := seedActive(t, st, "alpha", "sk-ant-oat01-alpha")
	c.activityProbe = activeProbe()

	c.reconcile(ctx)
	if got := be.writeCount(); got != 1 {
		t.Fatalf("first reconcile: writes = %d, want 1", got)
	}
	blob, _, _ := be.ReadOAuthBlob()
	marker := extractMarker(blob)
	if marker == "" {
		t.Fatal("precondition: injected blob carries no foxy marker")
	}

	if err := os.WriteFile(be.path, blankedBlob(t, marker), 0o600); err != nil {
		t.Fatalf("simulate CC blanking: %v", err)
	}

	c.reconcile(ctx)

	if got := be.writeCount(); got != 2 {
		t.Fatalf("writes = %d, want 2 (the restore)", got)
	}
	blob, _, _ = be.ReadOAuthBlob()
	if got := extractAccessToken(blob); got != "sk-ant-oat01-alpha" {
		t.Fatalf("restored blob token = %q", got)
	}
	if c.CurrentAccountID() != id {
		t.Fatalf("restore switched accounts: %d", c.CurrentAccountID())
	}
	if state, err := c.VerifyMarker(); err != nil || state != MarkerStateIntact {
		t.Fatalf("VerifyMarker after restore = %s, %v; want intact", state, err)
	}

	// And it converges: the next tick is a no-op again.
	c.reconcile(ctx)
	if got := be.writeCount(); got != 2 {
		t.Fatalf("restore did not converge: writes = %d, want 2", got)
	}
}

func TestReconcile_RewritesExpiredCredentialForSameAccount(t *testing.T) {
	ctx := context.Background()
	c, be, st, _ := newDiskCoord(t)
	seedActive(t, st, "alpha", "sk-ant-oat01-alpha")
	c.activityProbe = activeProbe()

	c.reconcile(ctx)

	// Same token as injected (so reverseSync sees no rotation), but the
	// file's expiry is already past.
	expired, _ := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":  "sk-ant-oat01-alpha",
			"refreshToken": "sk-ant-oat01-alpha-refresh",
			"expiresAt":    1,
		},
	})
	if err := os.WriteFile(be.path, expired, 0o600); err != nil {
		t.Fatalf("write expired blob: %v", err)
	}

	c.reconcile(ctx)

	if got := be.writeCount(); got != 2 {
		t.Fatalf("writes = %d, want 2 (the restore)", got)
	}
	_, _, exp, _ := func() (string, string, int64, bool) {
		b, _, _ := be.ReadOAuthBlob()
		return extractRotation(b)
	}()
	if exp <= time.Now().UnixMilli() {
		t.Fatalf("restored blob still expired: expiresAt=%d", exp)
	}
}

// TestReconcile_Ai5090EndToEnd strings the whole incident together on a real
// file: inject, lose the lease while idle (parks, no write), then CC blanks
// the file — the next idle tick must re-acquire and rewrite.
func TestReconcile_Ai5090EndToEnd(t *testing.T) {
	ctx := context.Background()
	c, be, st, _ := newDiskCoord(t)
	seedActive(t, st, "alpha", "sk-ant-oat01-alpha")
	c.activityProbe = activeProbe()

	c.reconcile(ctx)
	leaseID := c.currentLeaseID
	if leaseID == "" {
		t.Fatal("expected a lease after active reconcile")
	}

	c.activityProbe = idleProbe(c)
	if err := st.ReleaseLease(ctx, leaseID); err != nil {
		t.Fatalf("simulate reclaim: %v", err)
	}
	c.reconcile(ctx)
	if c.currentLeaseID != "" || be.writeCount() != 1 {
		t.Fatalf("idle agent with a live injected token must park: lease=%q writes=%d",
			c.currentLeaseID, be.writeCount())
	}

	blob, _, _ := be.ReadOAuthBlob()
	if err := os.WriteFile(be.path, blankedBlob(t, extractMarker(blob)), 0o600); err != nil {
		t.Fatalf("simulate CC blanking: %v", err)
	}

	c.reconcile(ctx)

	if c.currentLeaseID == "" {
		t.Fatal("idle agent with blanked credential must re-acquire a lease")
	}
	blob, _, _ = be.ReadOAuthBlob()
	if got := extractAccessToken(blob); got != "sk-ant-oat01-alpha" {
		t.Fatalf("blanked credential not rewritten: token %q", got)
	}
}
