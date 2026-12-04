package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hoveychen/foxy-switcher/server/activity"
	"github.com/hoveychen/foxy-switcher/server/agy"
	"github.com/hoveychen/foxy-switcher/server/store"
)

// agyUsageFloor is the minimum gap between two quota reads for the same agy
// account. Google publishes no rate for retrieveUserQuotaSummary, and agy
// itself only calls it when the user types /usage, so the poller stays at the
// conservative pace used for Anthropic rather than Codex's every-tick cadence.
const agyUsageFloor = 3 * time.Minute

// agyRateLimitBackoff is how long an account sits out after the quota
// endpoint answers 429 (it sends no Retry-After we rely on).
const agyRateLimitBackoff = 10 * time.Minute

// pollAgy reads one agy account's quota and stores it. It mirrors the Codex
// path's semantics: needs_reauth rows are skipped, a rejected access token is
// refreshed and retried once, and a refresh token Google refuses
// (invalid_grant) flags the row needs_reauth. Unlike Codex, a token that has
// merely expired is refreshed here rather than skipped: Google access tokens
// live one hour, and Google does not rotate the refresh token, so refreshing
// alongside the Scheduler never invalidates anyone.
func (p *UsagePoller) pollAgy(ctx context.Context, a store.Account) bool {
	if a.Status == store.StatusNeedsReauth {
		return false
	}
	token := a.AccessToken
	refreshed := false
	if a.ExpiresAt > 0 && a.ExpiresAt < time.Now().UnixMilli() {
		t, ok := p.refreshAgyToken(ctx, a)
		if !ok {
			return false
		}
		token, refreshed = t, true
	}
	q, err := agy.FetchQuota(ctx, token)
	if err != nil && agy.IsQuotaUnauthorized(err) && !refreshed {
		t, ok := p.refreshAgyToken(ctx, a)
		if !ok {
			return false
		}
		q, err = agy.FetchQuota(ctx, t)
	}
	if err != nil {
		var he *agy.QuotaHTTPError
		if errors.As(err, &he) && he.Status == http.StatusTooManyRequests {
			p.markBackoff(a.ID, agyRateLimitBackoff)
			p.logger.Printf("[usage] agy account %d (%s): rate limited, paused for %s", a.ID, a.Name, agyRateLimitBackoff)
			p.Bus.EmitInfo(activity.TypeUsageBackoff, a.ID,
				fmt.Sprintf("Usage poll for %s paused for %s (rate limited)", a.Name, agyRateLimitBackoff))
			return false
		}
		p.logger.Printf("[usage] agy account %d (%s): %v", a.ID, a.Name, err)
		p.Bus.EmitError(activity.TypeErrorUsage, a.ID,
			fmt.Sprintf("Usage poll for %s failed: %v", a.Name, err))
		return false
	}
	p.markBackoff(a.ID, agyUsageFloor-usageFloorSlack)
	if err := WriteAgyQuota(ctx, p.st, a.ID, q); err != nil {
		p.logger.Printf("[usage] agy account %d store: %v", a.ID, err)
		return false
	}
	var fhU, sdU float64
	if q.Gemini != nil {
		fhU, _ = agy.SelectorWindow(q.Gemini.FiveHour)
		sdU, _ = agy.SelectorWindow(q.Gemini.Weekly)
	}
	if err := p.st.AppendUsageHistory(ctx, a.ID, time.Now().UnixMilli(), fhU, sdU, 0); err != nil {
		p.logger.Printf("[usage] agy account %d history: %v", a.ID, err)
	}
	return true
}

// WriteAgyQuota persists the full two-group snapshot plus the Gemini group's
// projection into the selector's five_hour / seven_day slots. Only Gemini
// drives switching (boss's rule): the Claude/GPT group is stored for display
// and never reaches the selector.
func WriteAgyQuota(ctx context.Context, st *store.Store, id int64, q *agy.Quota) error {
	raw, err := json.Marshal(q.View())
	if err != nil {
		return err
	}
	var fhU, sdU float64
	var fhR, sdR string
	if q.Gemini != nil {
		fhU, fhR = agy.SelectorWindow(q.Gemini.FiveHour)
		sdU, sdR = agy.SelectorWindow(q.Gemini.Weekly)
	}
	return st.SetAgyUsage(ctx, id, fhU, fhR, sdU, sdR, string(raw))
}

// refreshAgyToken refreshes and persists an agy account's access token,
// returning the new token. invalid_grant marks the row needs_reauth.
func (p *UsagePoller) refreshAgyToken(ctx context.Context, a store.Account) (string, bool) {
	c, err := agy.ParseCredential([]byte(a.CredentialJSON))
	if err != nil {
		p.logger.Printf("[usage] agy account %d credential: %v", a.ID, err)
		return "", false
	}
	if err := agy.Refresh(ctx, c); err != nil {
		if agy.IsPermanentRefreshError(err) {
			if mErr := p.st.MarkNeedsReauth(ctx, a.ID); mErr != nil {
				p.logger.Printf("[usage] agy account %d (%s): mark needs_reauth: %v", a.ID, a.Name, mErr)
				return "", false
			}
			p.logger.Printf("[usage] agy account %d (%s): refresh token rejected; marked needs_reauth", a.ID, a.Name)
			p.Bus.EmitError(activity.TypeAccountNeedsReauth, a.ID,
				fmt.Sprintf("%s needs re-authentication — Google rejected its refresh token", a.Name))
			if p.OnChange != nil {
				p.OnChange()
			}
			return "", false
		}
		p.logger.Printf("[usage] agy account %d (%s): token refresh: %v", a.ID, a.Name, err)
		return "", false
	}
	raw, err := c.Marshal()
	if err != nil {
		return "", false
	}
	if err := p.st.UpdateProviderCredential(ctx, a.ID,
		c.Token.AccessToken, c.Token.RefreshToken, c.ExpiresAt().UnixMilli(), string(raw)); err != nil {
		p.logger.Printf("[usage] agy account %d store credential: %v", a.ID, err)
		return "", false
	}
	return c.Token.AccessToken, true
}
