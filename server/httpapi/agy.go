package httpapi

import (
	"fmt"
	"net/http"

	"github.com/hoveychen/foxy-switcher/server/activity"
	"github.com/hoveychen/foxy-switcher/server/agy"
	"github.com/hoveychen/foxy-switcher/server/refresh"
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
	if err := s.Store.Upsert(r.Context(), a); err != nil {
		http.Error(w, "save agy account: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.Bus.EmitInfo(activity.TypeAccountAdded, a.ID, fmt.Sprintf("Imported %s (agy)", a.Name))
	// Best-effort quota pull before activating, so an already-exhausted
	// account is not swapped in just because nothing is known about it yet.
	if q, qErr := agy.FetchQuota(r.Context(), a.AccessToken); qErr == nil {
		_ = refresh.WriteAgyQuota(r.Context(), s.Store, a.ID, q)
		if updated, getErr := s.Store.Get(r.Context(), a.ID); getErr == nil {
			a = updated
		}
	}
	if s.Agy != nil {
		if err := s.Agy.Reconcile(r.Context()); err != nil {
			http.Error(w, "activate agy account: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": toView(*a)})
}
