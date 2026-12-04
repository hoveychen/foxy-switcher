package httpapi

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hoveychen/foxy-switcher/server/activity"
	"github.com/hoveychen/foxy-switcher/server/agy"
	"github.com/hoveychen/foxy-switcher/server/refresh"
	"github.com/hoveychen/foxy-switcher/server/store"
)

// handleImportAgy adds (or refreshes) the account agy is currently logged in
// as, read from agy's keyring entry. Re-importing the same Google email
// updates the existing row. To add several accounts: import, run `/logout`
// inside agy (it only deletes the keyring entry, it does not revoke the
// token), log in as the next account, import again.
func (s *Server) handleImportAgy(w http.ResponseWriter, r *http.Request) {
	if s.Mode == "vault" {
		http.Error(w, "agy accounts must be imported on the device running agy", http.StatusConflict)
		return
	}
	storage := s.AgyStorage
	if storage == nil && s.Agy != nil {
		storage = s.Agy.Storage()
	}
	if storage == nil {
		storage = agy.DefaultStorage()
	}
	cred, err := agy.ImportCurrent(storage)
	if err != nil {
		http.Error(w, "import current agy login: "+err.Error(), http.StatusBadRequest)
		return
	}
	a, err := cred.Account()
	if err != nil {
		http.Error(w, "import current agy login: "+err.Error(), http.StatusBadRequest)
		return
	}
	a, status, err := s.saveAgyAccount(r.Context(), a, "Imported")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": toView(*a)})
}

// saveAgyAccount upserts an agy row (same Google email = same row), pulls its
// quota best-effort so an exhausted account is not activated blindly, and
// lets the local Manager re-evaluate the selection. verb labels the activity
// entry ("Imported" / "Added"). On error it returns the HTTP status to use.
func (s *Server) saveAgyAccount(ctx context.Context, a *store.Account, verb string) (*store.Account, int, error) {
	if err := s.Store.Upsert(ctx, a); err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("save agy account: %w", err)
	}
	s.Bus.EmitInfo(activity.TypeAccountAdded, a.ID, fmt.Sprintf("%s %s (agy)", verb, a.Name))
	if q, qErr := agy.FetchQuota(ctx, a.AccessToken); qErr == nil {
		_ = refresh.WriteAgyQuota(ctx, s.Store, a.ID, q)
		if updated, getErr := s.Store.Get(ctx, a.ID); getErr == nil {
			a = updated
		}
	}
	if s.Agy != nil {
		if err := s.Agy.Reconcile(ctx); err != nil {
			return nil, http.StatusInternalServerError, fmt.Errorf("activate agy account: %w", err)
		}
	}
	return a, http.StatusOK, nil
}
