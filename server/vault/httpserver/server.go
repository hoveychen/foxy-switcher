// Package httpserver wraps a vault.Service in HTTP handlers so a remote
// agent (running credinject on the user's local machine) can drive a
// vault deployed on a different host. The route surface is intentionally
// distinct from the frontend-facing httpapi: handlers here return raw
// store.Account JSON (tokens included — the agent needs them to inject)
// while the frontend surface in httpapi/ redacts tokens.
//
// Step 2 leaves authentication out — Step 3 will fold a Bearer token check
// into the middleware exposed by Handler. Until then, the assumption is
// loopback or VPN.
package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hoveychen/foxy-switcher/server/selector"
	"github.com/hoveychen/foxy-switcher/server/store"
	"github.com/hoveychen/foxy-switcher/server/vault"
	vaultauth "github.com/hoveychen/foxy-switcher/server/vault/auth"
)

// Server is the HTTP entrypoint for vault.Service plus the device-flow
// pairing surface. The store reference is needed for auth lookups and
// pairing rows that don't fit naturally on vault.Service (those operations
// are vault-internal — the agent never invokes them directly other than
// pair-init / pair-poll).
type Server struct {
	svc vault.Service
	st  *store.Store
	// PublicBaseURL is what we hand back to the agent so it can tell the
	// user where to enter the user_code. Empty falls back to the request
	// host, which is fine for combined-mode loopback.
	PublicBaseURL string
	// HasWebApp tells the Web UI handlers whether the React account
	// panel was bundled into this binary (set by main when
	// webapp.Available()). When true, the bare home page redirects
	// signed-in users to /app instead of rendering the fallback
	// summary. Defaults to false so a binary built without `pnpm build`
	// still serves something.
	HasWebApp bool
	// AppHandler is the React SPA file server (webapp.Handler()) injected
	// by main when the bundle is available. /, /devices, /pair, /password
	// hand off to it after the admin-session gate passes. Nil in builds
	// without `pnpm build`, which causes those routes to fall back to the
	// pre-merge redirect behavior (handleRoot bouncing to /admin/devices).
	AppHandler http.Handler
	// OpenRouter mints and revokes per-device OpenRouter runtime keys. It is
	// deliberately NOT part of vault.Service: derived keys have no leases and
	// remote agents must never be able to drive derivation for a *different*
	// device, so this stays a vault-internal collaborator. Nil disables the
	// provider entirely (no derivation, and therefore nothing to revoke).
	OpenRouter OpenRouterKeyService
	// DeepSeek answers "which DeepSeek key may this device have". Vault-internal
	// for the same reason as OpenRouter, and likewise nil-able: nil disables the
	// provider entirely. Unlike OpenRouter there is no revocation half, because
	// DeepSeek issues keys only from its console and the vault mints nothing.
	DeepSeek DeepSeekGrantService
}

// DeepSeekGrantService is the vault-side grant surface the agent handler
// depends on. Implemented by vault.DeepSeekGrants.
type DeepSeekGrantService interface {
	// EnsureDeviceGrant returns the device's DeepSeek grant. Returns
	// selector.ErrNoAvailable when the device isn't granted DeepSeek, and
	// vault.ErrNoDeepSeekAccount when no usable account is configured.
	EnsureDeviceGrant(ctx context.Context, deviceID string) (vault.DeepSeekGrant, error)
}

// OpenRouterKeyService is the vault-side derivation/revocation surface the
// admin and agent handlers depend on. Implemented by vault.OpenRouterKeys.
type OpenRouterKeyService interface {
	// EnsureDeviceKey returns the device's runtime key for its authorised
	// OpenRouter account, minting one on first call. Returns
	// selector.ErrNoAvailable when the device isn't granted OpenRouter or no
	// usable OpenRouter account is configured.
	EnsureDeviceKey(ctx context.Context, deviceID string) (vault.OpenRouterGrant, error)
	// RevokeDeviceKeys kills every runtime key minted for a device, upstream
	// first, then locally. Idempotent.
	RevokeDeviceKeys(ctx context.Context, deviceID string) error
}

// New constructs the handler. svc and st are non-nil. PublicBaseURL is set
// by the caller via the field; tests leave it empty.
func New(svc vault.Service, st *store.Store) *Server {
	return &Server{svc: svc, st: st}
}

// Handler returns a *http.ServeMux wired with every agent-facing route.
// Mount it on the same listener as the frontend httpapi (Step 2.6 wires
// both into a single mux so combined / vault mode share one port).
//
// Bearer auth gates every route except pair-init / pair-poll, which the
// agent calls before it has a token. Those two routes also carry CORS
// headers so the Tauri Settings page can drive the device flow from the
// React webview directly without a local proxy. Bearer-protected routes
// stay closed to browsers — exposing them via permissive CORS would let
// any origin trick the user's browser into hitting /agent/v1/accounts.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Public routes — no auth (agent doesn't have a token yet). Wrap each
	// with CORS so a browser can preflight + POST cross-origin.
	mux.Handle("POST /agent/v1/devices/pair-init", pairCORS(http.HandlerFunc(s.handlePairInit)))
	mux.Handle("OPTIONS /agent/v1/devices/pair-init", pairCORS(http.HandlerFunc(handleOK)))
	mux.Handle("POST /agent/v1/devices/pair-poll", pairCORS(http.HandlerFunc(s.handlePairPoll)))
	mux.Handle("OPTIONS /agent/v1/devices/pair-poll", pairCORS(http.HandlerFunc(handleOK)))
	// Protected routes — Bearer token required.
	protected := http.NewServeMux()
	protected.HandleFunc("GET /agent/v1/accounts", s.handleListAccounts)
	protected.HandleFunc("GET /agent/v1/auto-switch", s.handleGetAutoSwitch)
	protected.HandleFunc("POST /agent/v1/pick", s.handlePick)
	protected.HandleFunc("POST /agent/v1/accounts/{id}/used", s.handleMarkUsed)
	protected.HandleFunc("POST /agent/v1/accounts/{id}/tokens", s.handleUpdateTokens)
	protected.HandleFunc("POST /agent/v1/leases", s.handleAcquireLease)
	protected.HandleFunc("POST /agent/v1/leases/{id}/renew", s.handleRenewLease)
	protected.HandleFunc("DELETE /agent/v1/leases/{id}", s.handleReleaseLease)
	// OpenRouter is a GET with no body and no device id in the path: the
	// device's identity comes from its bearer token, so an agent can only ever
	// ask for its OWN key. There is no pick/acquire/renew/release counterpart —
	// a pay-as-you-go key is not a leased resource.
	protected.HandleFunc("GET /agent/v1/openrouter/config", s.handleOpenRouterConfig)
	protected.HandleFunc("GET /agent/v1/deepseek/config", s.handleDeepSeekConfig)
	mux.Handle("/agent/v1/", s.requireBearer(protected))
	return mux
}

// pairCORS wraps a handler with permissive CORS so the frontend's
// device-flow modal can call pair-init / pair-poll cross-origin. We
// only apply this to the two public pairing routes; bearer-protected
// routes intentionally stay un-CORS'd so browsers can't be tricked into
// driving them on behalf of a malicious origin.
func pairCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleOK is the no-op handler the OPTIONS preflight registrations
// hand to pairCORS. The wrapper writes the CORS headers and short-
// circuits before this function ever runs in practice.
func handleOK(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

// --- pairing -------------------------------------------------------------

// deviceMetaReq mirrors httpclient.PairMetadata on the wire. Defined here
// (instead of imported) so the vault doesn't take a dependency on the
// agent-side httpclient package. All fields optional — old agents that
// omit the device_meta object still pair successfully.
type deviceMetaReq struct {
	Hostname   string `json:"hostname,omitempty"`
	OS         string `json:"os,omitempty"`
	OSVersion  string `json:"os_version,omitempty"`
	Arch       string `json:"arch,omitempty"`
	Model      string `json:"model,omitempty"`
	AppVersion string `json:"app_version,omitempty"`
	ClientType string `json:"client_type,omitempty"`
}

type pairInitReq struct {
	ClientNonce string         `json:"client_nonce"`
	DeviceName  string         `json:"device_name"`
	DeviceMeta  *deviceMetaReq `json:"device_meta,omitempty"`
}

type pairInitResp struct {
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresInMillis int64  `json:"expires_in_ms"`
}

func (s *Server) handlePairInit(w http.ResponseWriter, r *http.Request) {
	var req pairInitReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.ClientNonce == "" || req.DeviceName == "" {
		writeError(w, http.StatusBadRequest, errors.New("client_nonce and device_name required"))
		return
	}
	// Sweep before insert so the user_code uniqueness constraint isn't
	// blocked by a stale row.
	_ = s.st.SweepPairings(r.Context())

	code, err := vaultauth.NewUserCode()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	expiresAt := time.Now().Add(PairingTTL).UnixMilli()
	pair := store.Pairing{
		ClientNonce: req.ClientNonce,
		UserCode:    code,
		DeviceName:  req.DeviceName,
		ExpiresAt:   expiresAt,
	}
	if m := req.DeviceMeta; m != nil {
		pair.Hostname = m.Hostname
		pair.OS = m.OS
		pair.OSVersion = m.OSVersion
		pair.Arch = m.Arch
		pair.Model = m.Model
		pair.AppVersion = m.AppVersion
		pair.ClientType = m.ClientType
	}
	if err := s.st.InsertPairing(r.Context(), pair); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, pairInitResp{
		UserCode:        code,
		VerificationURL: s.verificationURL(r),
		ExpiresInMillis: int64(PairingTTL / time.Millisecond),
	})
}

type pairPollReq struct {
	ClientNonce string `json:"client_nonce"`
}

type pairPollResp struct {
	Status      string `json:"status"`
	DeviceID    string `json:"device_id,omitempty"`
	DeviceToken string `json:"device_token,omitempty"`
}

func (s *Server) handlePairPoll(w http.ResponseWriter, r *http.Request) {
	var req pairPollReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.ClientNonce == "" {
		writeError(w, http.StatusBadRequest, errors.New("client_nonce required"))
		return
	}
	p, err := s.st.FindPairingByNonce(r.Context(), req.ClientNonce)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Expired or unknown — agent restarts the flow.
			writeJSON(w, http.StatusOK, pairPollResp{Status: "expired"})
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	switch p.Status {
	case store.PairingPending:
		writeJSON(w, http.StatusOK, pairPollResp{Status: store.PairingPending})
	case store.PairingDenied:
		// Surface and forget — the agent reads "denied" and gives up. Sweep
		// will GC the row at expiry.
		writeJSON(w, http.StatusOK, pairPollResp{Status: store.PairingDenied})
	case store.PairingApproved:
		// Approved row holds the plaintext token. We hand it back, then
		// promote it into the devices table (hashed) and delete the
		// pairing row so the plaintext doesn't linger.
		token := p.DeviceToken
		deviceID := p.DeviceID
		if token == "" || deviceID == "" {
			writeError(w, http.StatusInternalServerError, errors.New("approved pairing missing token"))
			return
		}
		if err := s.st.InsertDevice(r.Context(), store.Device{
			ID:              deviceID,
			Name:            p.DeviceName,
			TokenHash:       vaultauth.HashToken(token),
			Hostname:        p.Hostname,
			OS:              p.OS,
			OSVersion:       p.OSVersion,
			Arch:            p.Arch,
			Model:           p.Model,
			AppVersion:      p.AppVersion,
			ClientType:      p.ClientType,
			AllowClaude:     p.AllowClaude,
			AllowCodex:      p.AllowCodex,
			AllowOpenRouter: p.AllowOpenRouter,
			AllowDeepSeek:   p.AllowDeepSeek,
			AllowAgy:        p.AllowAgy,
		}); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		// Drop the pairing row — plaintext token is no longer needed once
		// the device row is in place.
		_ = s.st.SweepPairings(r.Context()) // sweeps expired; we'll explicitly delete this one below.
		// Mark this specific row as denied so the plaintext gets cleared
		// even if the sweeper hasn't fired yet. (The denied state is the
		// terminal disposal; the row is harmless after the device row exists.)
		_ = s.st.DenyPairing(r.Context(), p.UserCode)
		writeJSON(w, http.StatusOK, pairPollResp{
			Status:      store.PairingApproved,
			DeviceID:    deviceID,
			DeviceToken: token,
		})
	default:
		writeError(w, http.StatusInternalServerError, fmt.Errorf("unknown pairing status %q", p.Status))
	}
}

// verificationURL is the absolute URL the agent prints to the user. Built
// from PublicBaseURL when set (vault mode behind a reverse proxy with a
// known FQDN), or from the request host (combined mode loopback).
func (s *Server) verificationURL(r *http.Request) string {
	if s.PublicBaseURL != "" {
		return s.PublicBaseURL + VerificationPath
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host + VerificationPath
}

// --- accounts -------------------------------------------------------------

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	accs, err := s.svc.ListAccounts(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	accs, err = s.filterAllowedProviders(r.Context(), accs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// Conditional, because every agent in the field re-reads this on its 5s
	// reconcile tick and the body is dominated by OAuth blobs that change far
	// more slowly than that. On 2026-09-21 this one route accounted for 273MB
	// of egress in 45 minutes (8095 requests × 33KB) while the pool itself
	// barely moved. The ETag covers the bytes we would have sent — including
	// the per-device provider filter above — so a 304 can never hide a change
	// this device was entitled to see.
	writeJSONETag(w, r, map[string]any{"accounts": accs})
}

// filterAllowedProviders drops rows for providers the calling device's
// allowlist denies, mirroring PickProviderForDevice's gate: a device that can
// never lease a provider has no business seeing its accounts. Cookie sessions
// (admins) and callers with no device identity (combined/local mode) are
// un-gated, same as everywhere else.
//
// Why this exists beyond tidiness: the agent's Claude coordinator treats an
// eligible account with last_used_at == 0 as the legacy global "Use now" pin.
// An OpenRouter row satisfies that (no token expiry, no usage windows), so
// shipping it to a Claude-only device broke sticky selection on every 5s
// reconcile tick and made equally-ranked Claude accounts ping-pong — the
// 2026-08-18 incident. choose() now filters by provider agent-side, but old
// agents in the field don't, and the vault is the only half we can update for
// them. See TestAgentAccountsGatesOnProviderAllowlist.
func (s *Server) filterAllowedProviders(ctx context.Context, accs []vault.Account) ([]vault.Account, error) {
	devID, ok := DeviceFromContext(ctx)
	if !ok || devID == "" || devID == SessionDeviceID {
		return accs, nil
	}
	allowed := make(map[string]bool, 3)
	out := accs[:0]
	for _, a := range accs {
		ok, seen := allowed[a.Provider]
		if !seen {
			var err error
			ok, err = s.st.DeviceAllowsProvider(ctx, devID, a.Provider)
			if err != nil {
				return nil, err
			}
			allowed[a.Provider] = ok
		}
		if ok {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *Server) handleGetAutoSwitch(w http.ResponseWriter, r *http.Request) {
	v, err := s.svc.GetAutoSwitch(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type pickResponse struct {
	Account *vault.Account `json:"account,omitempty"`
}

func (s *Server) handlePick(w http.ResponseWriter, r *http.Request) {
	// Body is empty — vault uses its own clock. The agent doesn't pass a
	// `now` because clocks across hosts may differ; vault is the authority.
	// Caller device is read from BearerAuth ctx so the lease filter
	// excludes only OTHER devices' leases (own lease passes — letting the
	// caller renew on a single-account pool).
	devID, _ := DeviceFromContext(r.Context())
	if devID == SessionDeviceID {
		// Cookie sessions aren't lease holders — fall back to legacy
		// behaviour (filter every leased account).
		devID = ""
	}
	provider := r.URL.Query().Get("provider")
	if provider == "" {
		provider = store.ProviderClaude
	}
	if provider != store.ProviderClaude && provider != store.ProviderCodex && provider != store.ProviderAgy {
		writeError(w, http.StatusBadRequest, fmt.Errorf("unsupported provider %q", provider))
		return
	}
	a, err := s.svc.PickProviderForDevice(r.Context(), time.Now(), devID, provider)
	if err != nil {
		if errors.Is(err, selector.ErrNoAvailable) {
			// 204 — no account is currently eligible. Agent treats this as
			// the same signal as today's selector.ErrNoAvailable.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, pickResponse{Account: a})
}

func (s *Server) handleMarkUsed(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.svc.MarkUsed(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type updateTokensReq struct {
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token"`
	ExpiresAt      int64  `json:"expires_at"`
	CredentialJSON string `json:"credential_json"`
}

func (s *Server) handleUpdateTokens(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var req updateTokensReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if err := s.svc.UpdateProviderCredential(r.Context(), id, req.AccessToken, req.RefreshToken, req.ExpiresAt, req.CredentialJSON); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- openrouter -----------------------------------------------------------

// handleOpenRouterConfig hands the calling device its OpenRouter grant,
// deriving one on first call. The device id is read from the bearer context and
// never from the request, so a compromised agent can't mint or read a key for
// another machine.
//
// 204 means "nothing for you" and covers both "this device isn't granted
// OpenRouter" and "no OpenRouter account is configured" — from the agent's
// point of view the action is the same (write no provider block, remove any it
// previously wrote), and collapsing them avoids telling an unprivileged device
// whether the vault has OpenRouter accounts at all.
func (s *Server) handleOpenRouterConfig(w http.ResponseWriter, r *http.Request) {
	if s.OpenRouter == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	devID, _ := DeviceFromContext(r.Context())
	if devID == "" || devID == SessionDeviceID {
		// A cookie session is an admin, not a device: it has no derived key.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	grant, err := s.OpenRouter.EnsureDeviceKey(r.Context(), devID)
	if err != nil {
		if errors.Is(err, selector.ErrNoAvailable) || errors.Is(err, vault.ErrNoOpenRouterAccount) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Anything else is a real fault (upstream down, no management key, a key
		// that isn't a provisioning key). Surface it so the device logs something an
		// operator can act on rather than silently running without OpenRouter.
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, grant)
}

// --- deepseek -------------------------------------------------------------

// handleDeepSeekConfig hands the calling device its DeepSeek grant. The device
// id is read from the bearer context and never from the request, so a
// compromised agent can't read a grant meant for another machine.
//
// 204 means "nothing for you" and covers both "this device isn't granted
// DeepSeek" and "no DeepSeek account is configured", for the same reasons as
// the OpenRouter endpoint above: the device's action is identical either way,
// and collapsing them avoids telling an unprivileged device whether the vault
// has DeepSeek accounts at all.
func (s *Server) handleDeepSeekConfig(w http.ResponseWriter, r *http.Request) {
	if s.DeepSeek == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	devID, _ := DeviceFromContext(r.Context())
	if devID == "" || devID == SessionDeviceID {
		// A cookie session is an admin, not a device.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	grant, err := s.DeepSeek.EnsureDeviceGrant(r.Context(), devID)
	if err != nil {
		if errors.Is(err, selector.ErrNoAvailable) || errors.Is(err, vault.ErrNoDeepSeekAccount) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Anything else is a real fault. Surface it so the device logs something
		// an operator can act on rather than silently running without DeepSeek.
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, grant)
}

// --- leases ---------------------------------------------------------------

type acquireLeaseReq struct {
	AccountID int64  `json:"account_id"`
	DeviceID  string `json:"device_id"`
	TTLMillis int64  `json:"ttl_ms"`
}

func (s *Server) handleAcquireLease(w http.ResponseWriter, r *http.Request) {
	var req acquireLeaseReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.AccountID == 0 || req.DeviceID == "" || req.TTLMillis <= 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("account_id, device_id, ttl_ms required"))
		return
	}
	lease, err := s.svc.AcquireLease(r.Context(), req.AccountID, req.DeviceID, time.Duration(req.TTLMillis)*time.Millisecond)
	if err != nil {
		if errors.Is(err, vault.ErrLeaseLocked) {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, lease)
}

type renewLeaseReq struct {
	TTLMillis int64 `json:"ttl_ms"`
	// IdleMillis is how long the agent has gone without real local Claude Code
	// activity (0 == active). Older agents omit it → 0 → treated as active, so
	// their leases never become reclaimable — a safe, backward-compatible
	// default (the feature only ever frees leases it's sure are idle).
	IdleMillis int64 `json:"idle_ms"`
}

func (s *Server) handleRenewLease(w http.ResponseWriter, r *http.Request) {
	leaseID := r.PathValue("id")
	if leaseID == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("lease id required"))
		return
	}
	var req renewLeaseReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("decode body: %w", err))
		return
	}
	if req.TTLMillis <= 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("ttl_ms required"))
		return
	}
	lease, err := s.svc.RenewLease(r.Context(), leaseID,
		time.Duration(req.TTLMillis)*time.Millisecond,
		time.Duration(req.IdleMillis)*time.Millisecond)
	if err != nil {
		if errors.Is(err, vault.ErrLeaseNotFound) {
			writeError(w, http.StatusNotFound, err)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, lease)
}

func (s *Server) handleReleaseLease(w http.ResponseWriter, r *http.Request) {
	leaseID := r.PathValue("id")
	if leaseID == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("lease id required"))
		return
	}
	if err := s.svc.ReleaseLease(r.Context(), leaseID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- helpers -------------------------------------------------------------

func pathID(r *http.Request) (int64, error) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid id %q", raw)
	}
	return id, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeJSONETag is writeJSON plus a strong ETag derived from the exact bytes
// being sent, answering 304 when the caller's If-None-Match already names that
// version. Reach for it on routes a fleet of agents polls on a timer; plain
// writeJSON stays the default everywhere else (hashing a body nobody re-reads
// is just work).
func writeJSONETag(w http.ResponseWriter, r *http.Request, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("ETag", etag)
	// Revalidate every time — the payload carries live OAuth tokens, so a
	// stale copy served without asking us would be a correctness bug, not a
	// saved round trip. We want the request, just not the body.
	w.Header().Set("Cache-Control", "no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// etagMatches implements RFC 9110 If-None-Match evaluation for our one strong
// tag: a comma-separated candidate list, `*`, and the `W/` prefix an
// intermediary may have added.
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, cand := range strings.Split(header, ",") {
		cand = strings.TrimSpace(cand)
		if cand == "*" || cand == etag || strings.TrimPrefix(cand, "W/") == etag {
			return true
		}
	}
	return false
}

// writeError emits a JSON body so the agent can decode `{"error":"…"}`
// uniformly without sniffing Content-Type.
func writeError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

// Compile-time guard.
var _ = context.Background
