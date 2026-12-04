package agy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Web login: lets a server with no local agy (the vault) add an account by
// running agy's own Google OAuth client in the browser and having the user
// paste the result back.
//
// Evidence for the parameters below (agy v1.5.12):
//   - RedirectURI: the CLI binary embeds
//     "https://accounts.google.com/o/oauth2/v2/auth?client_id=…&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback"
//     and an "oobSwitchRequest/extractSubmittedAuthCode" paste flow. That page
//     shows the code with a "Copy to Clipboard" button and strips the query
//     from the address bar, so the user usually pastes a bare code.
//   - Scopes: tokeninfo on a token agy itself obtained reports exactly this
//     set (aud = this client). Google's authorize endpoint accepts it for this
//     client (an unregistered scope is answered with restricted_client).
//   - auth_method "consumer" is what agy writes for a personal Google login.
const (
	AuthorizeEndpoint  = "https://accounts.google.com/o/oauth2/v2/auth"
	RedirectURI        = "https://antigravity.google/oauth-callback"
	AuthMethodConsumer = "consumer"
)

// Scopes is the space-separated scope list requested at login.
var Scopes = strings.Join([]string{
	"openid",
	"email",
	"profile",
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
	"https://www.googleapis.com/auth/aicode",
}, " ")

// UserinfoURL is used only when the token response carries no usable
// id_token. A var so tests can point it at httptest.
var UserinfoURL = "https://openidconnect.googleapis.com/v1/userinfo"

// AuthorizeURL builds the Google consent URL for agy's OAuth client.
// access_type=offline + prompt=consent make Google return a refresh token
// even when the account already granted this client before.
func AuthorizeURL(codeChallenge, state string) string {
	q := url.Values{}
	q.Set("client_id", oauthClientID)
	q.Set("redirect_uri", RedirectURI)
	q.Set("response_type", "code")
	q.Set("scope", Scopes)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	return AuthorizeEndpoint + "?" + q.Encode()
}

// ParsePastedCode extracts the authorization code (and state, when present)
// from what the user pasted: the bare code shown on the callback page
// ("4/0A…"), the full callback URL, or a "code=…&state=…" query string.
func ParsePastedCode(pasted string) (code, state string, err error) {
	pasted = strings.TrimSpace(pasted)
	if pasted == "" {
		return "", "", errors.New("empty code")
	}
	if strings.Contains(pasted, "code=") || strings.Contains(pasted, "error=") {
		raw := pasted
		if u, perr := url.Parse(pasted); perr == nil && u.RawQuery != "" {
			raw = u.RawQuery
		}
		q, perr := url.ParseQuery(raw)
		if perr == nil {
			if e := q.Get("error"); e != "" {
				return "", "", fmt.Errorf("Google returned an error: %s", e)
			}
			if c := q.Get("code"); c != "" {
				return c, q.Get("state"), nil
			}
		}
		return "", "", errors.New("could not find an authorization code in the pasted text")
	}
	if strings.ContainsAny(pasted, " \t\r\n?&") || strings.HasPrefix(pasted, "http") {
		return "", "", errors.New("could not find an authorization code — paste the code shown on the Antigravity page")
	}
	return pasted, "", nil
}

// CompleteLogin exchanges the code for tokens and returns the credential in
// agy's keyring format, with the Google email taken from the id_token.
func CompleteLogin(ctx context.Context, verifier, code string) (*Credential, error) {
	return completeLoginAt(ctx, verifier, code, time.Now())
}

func completeLoginAt(ctx context.Context, verifier, code string, now time.Time) (*Credential, error) {
	if verifier == "" || code == "" {
		return nil, errors.New("agy login not started or missing authorization code")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {RedirectURI},
		"client_id":     {oauthClientID},
		"client_secret": {oauthClientSecret},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("agy code exchange: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &e)
		msg := e.Error
		if e.Description != "" {
			msg += ": " + e.Description
		}
		return nil, fmt.Errorf("agy code exchange: HTTP %d %s", resp.StatusCode, msg)
	}
	var tr struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		IDToken      string `json:"id_token"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("agy code exchange: decode: %w", err)
	}
	if tr.AccessToken == "" {
		return nil, errors.New("agy code exchange: response has no access_token")
	}
	if tr.RefreshToken == "" {
		return nil, errors.New("agy code exchange: response has no refresh_token (revoke the app grant in your Google account and try again)")
	}
	email := emailFromIDToken(tr.IDToken)
	if email == "" {
		email, err = fetchUserinfoEmail(ctx, tr.AccessToken)
		if err != nil {
			return nil, err
		}
	}
	return loginCredential(tr.AccessToken, tr.TokenType, tr.RefreshToken, tr.ExpiresIn, email, now), nil
}

// loginCredential builds the keyring document for a fresh web login, in the
// shape agy writes after its own login (token + auth_method + id_token_email).
func loginCredential(accessToken, tokenType, refreshToken string, expiresIn int64, email string, now time.Time) *Credential {
	if expiresIn <= 0 {
		expiresIn = 3599
	}
	if tokenType == "" {
		tokenType = "Bearer"
	}
	return &Credential{
		Token: Token{
			AccessToken:  accessToken,
			TokenType:    tokenType,
			RefreshToken: refreshToken,
			Expiry:       now.Add(time.Duration(expiresIn) * time.Second).Local().Format(time.RFC3339Nano),
			ExpiresIn:    expiresIn,
		},
		AuthMethod:   AuthMethodConsumer,
		IDTokenEmail: email,
	}
}

// emailFromIDToken reads the email claim without verifying the signature:
// the token came straight from Google's token endpoint over TLS.
func emailFromIDToken(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Email
}

func fetchUserinfoEmail(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, UserinfoURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("agy userinfo: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("agy userinfo: HTTP %d", resp.StatusCode)
	}
	var u struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&u); err != nil {
		return "", fmt.Errorf("agy userinfo: decode: %w", err)
	}
	if u.Email == "" {
		return "", errors.New("agy login: Google did not return an email")
	}
	return u.Email, nil
}
