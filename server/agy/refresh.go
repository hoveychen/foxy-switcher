package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// agy's installed-app OAuth client (public; embedded in the CLI binary).
const (
	oauthClientID     = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	oauthClientSecret = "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"
)

// TokenURL is Google's token endpoint. A var so tests can point it at httptest.
var TokenURL = "https://oauth2.googleapis.com/token"

var httpClient = &http.Client{Timeout: 30 * time.Second}

// ErrInvalidGrant means Google rejected the refresh token (revoked, expired
// or the user removed the app grant). Only a re-login can fix it.
var ErrInvalidGrant = errors.New("agy refresh token rejected (invalid_grant)")

// IsPermanentRefreshError reports whether err means the account needs re-auth.
func IsPermanentRefreshError(err error) bool { return errors.Is(err, ErrInvalidGrant) }

// Refresh exchanges the refresh token for a new access token and updates c in
// place. Google does not rotate this client's refresh token (verified: the
// response has no refresh_token), so the old one is kept unless a new one is
// returned. Pooling one account on several machines is therefore safe.
func Refresh(ctx context.Context, c *Credential) error {
	return refreshAt(ctx, c, time.Now())
}

func refreshAt(ctx context.Context, c *Credential, now time.Time) error {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {c.Token.RefreshToken},
		"client_id":     {oauthClientID},
		"client_secret": {oauthClientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("agy token refresh: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		if e.Error == "invalid_grant" {
			return ErrInvalidGrant
		}
		return fmt.Errorf("agy token refresh: HTTP %d %s", resp.StatusCode, e.Error)
	}
	var tr struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return fmt.Errorf("agy token refresh: decode: %w", err)
	}
	if tr.AccessToken == "" {
		return errors.New("agy token refresh: response has no access_token")
	}
	c.Token.AccessToken = tr.AccessToken
	if tr.TokenType != "" {
		c.Token.TokenType = tr.TokenType
	}
	if tr.RefreshToken != "" {
		c.Token.RefreshToken = tr.RefreshToken
	}
	if tr.ExpiresIn <= 0 {
		tr.ExpiresIn = 3599
	}
	c.Token.ExpiresIn = tr.ExpiresIn
	// agy writes local-zone RFC3339 with fractional seconds; any RFC3339 parses.
	c.Token.Expiry = now.Add(time.Duration(tr.ExpiresIn) * time.Second).Local().Format(time.RFC3339Nano)
	return nil
}
