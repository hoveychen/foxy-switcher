// Package agy manages Google Antigravity CLI (`agy`) accounts: importing the
// current login from the OS keyring, refreshing tokens, and swapping the
// keyring entry between pooled accounts.
//
// agy stores its login via go-keyring under service "gemini", account
// "antigravity". The value is a JSON document:
//
//	{"token":{"access_token","token_type","refresh_token","expiry","expires_in"},
//	 "auth_method":"consumer","id_token_email":"..."}
//
// Behaviour of a *running* agy, measured on v1.5.12 (see Manager docs): it
// never re-reads the keyring after start-up, and when its in-memory access
// token expires it refreshes in the background with its own refresh token and
// writes the result back — overwriting whatever Foxy put there. A swap
// therefore only affects agy processes started afterwards, and the Manager
// must keep re-asserting the selected account.
package agy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hoveychen/foxy-switcher/server/store"
)

const (
	KeyringService = "gemini"
	KeyringAccount = "antigravity"
)

// ErrNotOAuthLogin means the keyring holds something other than an OAuth
// token agy can refresh (e.g. a malformed or empty document).
var ErrNotOAuthLogin = errors.New("agy credential is not an OAuth login")

// Token is the oauth2.Token shape agy persists.
type Token struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type,omitempty"`
	RefreshToken string `json:"refresh_token"`
	Expiry       string `json:"expiry,omitempty"` // RFC3339 (with zone)
	ExpiresIn    int64  `json:"expires_in,omitempty"`
}

// Credential is agy's keyring document. Unknown fields (top-level and inside
// "token") are preserved verbatim so a newer agy that adds e.g. a billing
// project to the stored token doesn't lose it when Foxy writes the doc back.
type Credential struct {
	Token        Token
	AuthMethod   string
	IDTokenEmail string

	raw      map[string]json.RawMessage
	rawToken map[string]json.RawMessage
}

// ParseCredential decodes agy's keyring JSON.
func ParseCredential(data []byte) (*Credential, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse agy credential: %w", err)
	}
	c := &Credential{raw: raw}
	tokRaw, ok := raw["token"]
	if !ok {
		return nil, fmt.Errorf("%w: token is missing", ErrNotOAuthLogin)
	}
	if err := json.Unmarshal(tokRaw, &c.rawToken); err != nil {
		return nil, fmt.Errorf("parse agy credential token: %w", err)
	}
	if err := json.Unmarshal(tokRaw, &c.Token); err != nil {
		return nil, fmt.Errorf("parse agy credential token: %w", err)
	}
	if v, ok := raw["auth_method"]; ok {
		_ = json.Unmarshal(v, &c.AuthMethod)
	}
	if v, ok := raw["id_token_email"]; ok {
		_ = json.Unmarshal(v, &c.IDTokenEmail)
	}
	if c.Token.RefreshToken == "" {
		return nil, fmt.Errorf("%w: refresh_token is missing", ErrNotOAuthLogin)
	}
	return c, nil
}

// Marshal renders the document with known fields updated and unknown fields
// preserved. Output is compact JSON, like agy's own writes.
func (c *Credential) Marshal() ([]byte, error) {
	tok := make(map[string]json.RawMessage, len(c.rawToken)+5)
	for k, v := range c.rawToken {
		tok[k] = v
	}
	set := func(m map[string]json.RawMessage, k string, v any, omitEmpty bool) {
		if omitEmpty {
			switch x := v.(type) {
			case string:
				if x == "" {
					if _, had := m[k]; !had {
						return
					}
				}
			case int64:
				if x == 0 {
					if _, had := m[k]; !had {
						return
					}
				}
			}
		}
		b, _ := json.Marshal(v)
		m[k] = b
	}
	set(tok, "access_token", c.Token.AccessToken, false)
	set(tok, "token_type", c.Token.TokenType, true)
	set(tok, "refresh_token", c.Token.RefreshToken, false)
	set(tok, "expiry", c.Token.Expiry, true)
	set(tok, "expires_in", c.Token.ExpiresIn, true)
	tokRaw, err := json.Marshal(tok)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(c.raw)+3)
	for k, v := range c.raw {
		out[k] = v
	}
	out["token"] = tokRaw
	set(out, "auth_method", c.AuthMethod, true)
	set(out, "id_token_email", c.IDTokenEmail, true)
	return json.Marshal(out)
}

// ExpiresAt returns the access-token expiry, zero when unknown.
func (c *Credential) ExpiresAt() time.Time {
	if c.Token.Expiry == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, c.Token.Expiry)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Identity is the per-person dedup key: the lower-cased Google email. It is
// stored in store.Account.ProviderUserID.
func (c *Credential) Identity() string {
	return strings.ToLower(strings.TrimSpace(c.IDTokenEmail))
}

// Matches reports whether acc is the pooled row for this credential. Email
// decides when both sides have one. Google does not rotate agy's refresh
// token on refresh, so an equal refresh token is a reliable fallback for a
// document that lacks id_token_email.
func (c *Credential) Matches(acc *store.Account) bool {
	if acc.Provider != store.ProviderAgy {
		return false
	}
	if id := c.Identity(); id != "" && acc.ProviderUserID != "" {
		return acc.ProviderUserID == id
	}
	return acc.RefreshToken != "" && acc.RefreshToken == c.Token.RefreshToken
}

// Account converts the credential into a store row for Upsert.
func (c *Credential) Account() (*store.Account, error) {
	id := c.Identity()
	if id == "" {
		return nil, fmt.Errorf("%w: id_token_email is missing", ErrNotOAuthLogin)
	}
	raw, err := c.Marshal()
	if err != nil {
		return nil, err
	}
	var expMs int64
	if t := c.ExpiresAt(); !t.IsZero() {
		expMs = t.UnixMilli()
	}
	return &store.Account{
		Provider:         store.ProviderAgy,
		Name:             c.IDTokenEmail,
		AccessToken:      c.Token.AccessToken,
		RefreshToken:     c.Token.RefreshToken,
		ExpiresAt:        expMs,
		SubscriptionType: c.AuthMethod,
		ProviderUserID:   id,
		Email:            c.IDTokenEmail,
		Plan:             "Antigravity",
		CredentialJSON:   string(raw),
		Status:           store.StatusActive,
	}, nil
}
