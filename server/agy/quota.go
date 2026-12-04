package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// QuotaSummaryURL is the Cloud Code endpoint agy itself polls for `/usage`.
// Captured from agy 1.5.12 via mitmproxy; agy uses the daily- host, and the
// prod host (cloudcode-pa.googleapis.com) answers identically.
var QuotaSummaryURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"

// The User-Agent is what the server gates on:
//   - a UA that does not contain "antigravity" gets 403 SUBSCRIPTION_REQUIRED;
//   - "antigravity/<ver>" or an old "antigravity/cli/1.0.0" gets 200 but only
//     the "Claude and GPT models" group;
//   - "antigravity/cli/1.5.12 ..." (what agy 1.5.12 sends) gets both groups.
//
// So the version in it follows the agy installed on this machine
// (`agy --version`), falling back to fallbackAgyVersion where there is none
// (e.g. a vault host). The rest of the string is what agy 1.5.12 sent.
const (
	fallbackAgyVersion = "1.5.12"
	quotaUASuffix      = " (aidev_client; os_type=darwin; arch=arm64; cl=1024904911; auth_method=consumer)"
	agyVersionTTL      = time.Hour
)

var (
	agyVersionRe = regexp.MustCompile(`\b(\d+\.\d+\.\d+)\b`)
	// agyVersionProbe returns the installed agy's version; a var for tests.
	agyVersionProbe = probeInstalledAgyVersion

	agyVersionMu      sync.Mutex
	agyVersionCached  string
	agyVersionFetched time.Time
)

// quotaUserAgent is the UA FetchQuota sends.
func quotaUserAgent() string {
	return "antigravity/cli/" + installedAgyVersion() + quotaUASuffix
}

// installedAgyVersion is the local agy's version, re-read at most once per
// agyVersionTTL so an agy upgrade is picked up without restarting foxy.
func installedAgyVersion() string {
	agyVersionMu.Lock()
	defer agyVersionMu.Unlock()
	if agyVersionCached == "" || time.Since(agyVersionFetched) >= agyVersionTTL {
		v := agyVersionProbe()
		if v == "" {
			v = fallbackAgyVersion
		}
		agyVersionCached, agyVersionFetched = v, time.Now()
	}
	return agyVersionCached
}

// probeInstalledAgyVersion runs `agy --version`. A GUI-launched foxy often has
// no Homebrew on PATH, so the usual install locations are tried as well.
func probeInstalledAgyVersion() string {
	candidates := []string{"/opt/homebrew/bin/agy", "/usr/local/bin/agy"}
	if p, err := exec.LookPath("agy"); err == nil {
		candidates = append([]string{p}, candidates...)
	}
	for _, bin := range candidates {
		if _, err := os.Stat(bin); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, bin, "--version")
		cmd.Env = append(os.Environ(), "AGY_CLI_DISABLE_AUTO_UPDATE=true")
		out, err := cmd.Output()
		cancel()
		if err != nil {
			continue
		}
		if m := agyVersionRe.FindStringSubmatch(string(out)); m != nil {
			return m[1]
		}
	}
	return ""
}

// quotaProject is the body agy sends for consumer (personal Google) logins.
// Measured: the server returns the same data with an empty body, but we
// mirror agy exactly.
const quotaProject = "aicode-consumers"

var quotaHTTPClient = &http.Client{Timeout: 15 * time.Second}

// QuotaWindow is one rate-limit window (5h or weekly) of a model group.
type QuotaWindow struct {
	// RemainingFraction is 0..1; 1 means untouched.
	RemainingFraction float64
	// ResetsAt is zero when the server omitted reset_time or sent the Unix
	// epoch (both mean the window has not been used yet).
	ResetsAt time.Time
	// Disabled is set when the window does not currently apply (e.g. the 5h
	// window once the weekly limit is exhausted).
	Disabled bool
}

// QuotaGroup is a model group sharing one 5h and one weekly limit.
type QuotaGroup struct {
	Name     string
	FiveHour *QuotaWindow // nil if the server sent no 5h bucket
	Weekly   *QuotaWindow // nil if the server sent no weekly bucket
}

// Quota is a per-account usage snapshot.
type Quota struct {
	Gemini     *QuotaGroup // "Gemini Models"; nil if absent
	ThirdParty *QuotaGroup // "Claude and GPT models"; nil if absent
}

// QuotaHTTPError is a non-2xx answer from the quota endpoint.
type QuotaHTTPError struct {
	Status int
	Reason string // google.rpc.ErrorInfo reason, e.g. SUBSCRIPTION_REQUIRED
	Body   string // truncated
}

func (e *QuotaHTTPError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("agy quota: HTTP %d (%s)", e.Status, e.Reason)
	}
	return fmt.Sprintf("agy quota: HTTP %d: %s", e.Status, e.Body)
}

// IsQuotaUnauthorized reports whether the access token itself was rejected.
func IsQuotaUnauthorized(err error) bool {
	var target *QuotaHTTPError
	return errors.As(err, &target) && target.Status == http.StatusUnauthorized
}

// FetchQuota queries retrieveUserQuotaSummary with the given OAuth access
// token. It needs no keychain access, so any pooled account can be queried.
func FetchQuota(ctx context.Context, accessToken string) (*Quota, error) {
	body, _ := json.Marshal(map[string]string{"project": quotaProject})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, QuotaSummaryURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", quotaUserAgent())

	resp, err := quotaHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agy quota: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("agy quota: read body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, newQuotaHTTPError(resp.StatusCode, raw)
	}
	return ParseQuotaSummary(raw)
}

type quotaSummaryWire struct {
	Groups []struct {
		DisplayName string `json:"displayName"`
		Buckets     []struct {
			BucketID          string   `json:"bucketId"`
			Window            string   `json:"window"`
			RemainingFraction *float64 `json:"remainingFraction"`
			ResetTime         string   `json:"resetTime"`
			Disabled          bool     `json:"disabled"`
		} `json:"buckets"`
	} `json:"groups"`
}

// ParseQuotaSummary decodes a retrieveUserQuotaSummary JSON response.
func ParseQuotaSummary(raw []byte) (*Quota, error) {
	var w quotaSummaryWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("agy quota: decode: %w", err)
	}
	q := &Quota{}
	for _, g := range w.Groups {
		group := &QuotaGroup{Name: g.DisplayName}
		kind := ""
		for _, b := range g.Buckets {
			switch {
			case strings.HasPrefix(b.BucketID, "gemini-"):
				kind = "gemini"
			case strings.HasPrefix(b.BucketID, "3p-"):
				kind = "3p"
			}
			win := &QuotaWindow{Disabled: b.Disabled}
			// proto3 JSON omits a zero remainingFraction; absent means 0.
			if b.RemainingFraction != nil {
				win.RemainingFraction = *b.RemainingFraction
			}
			if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil && t.Unix() > 0 {
				win.ResetsAt = t
			}
			switch b.Window {
			case "5h":
				group.FiveHour = win
			case "weekly":
				group.Weekly = win
			}
		}
		if kind == "" {
			name := strings.ToLower(g.DisplayName)
			switch {
			case strings.Contains(name, "gemini"):
				kind = "gemini"
			case strings.Contains(name, "claude"), strings.Contains(name, "gpt"):
				kind = "3p"
			}
		}
		switch kind {
		case "gemini":
			q.Gemini = group
		case "3p":
			q.ThirdParty = group
		}
	}
	return q, nil
}

func newQuotaHTTPError(status int, raw []byte) *QuotaHTTPError {
	e := &QuotaHTTPError{Status: status, Body: string(raw)}
	if len(e.Body) > 300 {
		e.Body = e.Body[:300]
	}
	var env struct {
		Error struct {
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &env) == nil {
		for _, d := range env.Error.Details {
			if d.Reason != "" {
				e.Reason = d.Reason
				break
			}
		}
	}
	return e
}

// ExhaustedRemaining is the Gemini-group remaining fraction at or below which
// an agy account counts as used up (boss's rule, 2026-12-04: ≤ 5% on either
// the 5h or weekly window). It is the complement of the pool's default 95%
// utilisation threshold, which is what the selector actually compares against.
const ExhaustedRemaining = 0.05

// QuotaWindowView is the persisted / API form of a QuotaWindow.
type QuotaWindowView struct {
	RemainingFraction float64 `json:"remaining_fraction"`
	// ResetsAt is RFC3339; empty when the window has not been used yet.
	ResetsAt string `json:"resets_at,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
}

// QuotaGroupView is the persisted / API form of a QuotaGroup.
type QuotaGroupView struct {
	Name     string           `json:"name"`
	FiveHour *QuotaWindowView `json:"five_hour,omitempty"`
	Weekly   *QuotaWindowView `json:"weekly,omitempty"`
}

// QuotaView is what the usage poller stores in accounts.agy_quota_json and
// what GET /api/accounts returns as agy_quota.
type QuotaView struct {
	Gemini     *QuotaGroupView `json:"gemini,omitempty"`
	ThirdParty *QuotaGroupView `json:"third_party,omitempty"`
}

// View converts a fetched Quota into its stored form.
func (q *Quota) View() QuotaView {
	if q == nil {
		return QuotaView{}
	}
	return QuotaView{Gemini: q.Gemini.view(), ThirdParty: q.ThirdParty.view()}
}

func (g *QuotaGroup) view() *QuotaGroupView {
	if g == nil {
		return nil
	}
	return &QuotaGroupView{Name: g.Name, FiveHour: g.FiveHour.view(), Weekly: g.Weekly.view()}
}

func (w *QuotaWindow) view() *QuotaWindowView {
	if w == nil {
		return nil
	}
	v := &QuotaWindowView{RemainingFraction: w.RemainingFraction, Disabled: w.Disabled}
	if !w.ResetsAt.IsZero() {
		v.ResetsAt = w.ResetsAt.UTC().Format(time.RFC3339)
	}
	return v
}

// SelectorWindow projects one Gemini window onto the shared five_hour /
// seven_day account slots the selector reads: utilisation in percent (rounded
// so 5% remaining lands exactly on 95, not 94.999…) and its reset time.
//
// A missing or Disabled window projects to (0, ""), which the selector treats
// as "not measured" and ignores. Disabled means the server says the window
// does not currently apply — measured: the 5h window turns Disabled (with
// remaining 1) once the weekly limit is hit, so the weekly window carries the
// exhaustion signal on its own. An unused window has no reset time and full
// remaining, so it also projects to "".
func SelectorWindow(w *QuotaWindow) (util float64, resetsAt string) {
	if w == nil || w.Disabled || w.ResetsAt.IsZero() {
		return 0, ""
	}
	util = math.Round((1-w.RemainingFraction)*100*1e6) / 1e6
	if util < 0 {
		util = 0
	}
	return util, w.ResetsAt.UTC().Format(time.RFC3339)
}
