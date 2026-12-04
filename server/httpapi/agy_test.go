package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hoveychen/foxy-switcher/server/agy"
	"github.com/hoveychen/foxy-switcher/server/store"
	keyring "github.com/zalando/go-keyring"
)

type memKeyring map[string]string

func (m memKeyring) Get(s, u string) (string, error) {
	if v, ok := m[s+"/"+u]; ok {
		return v, nil
	}
	return "", keyring.ErrNotFound
}
func (m memKeyring) Set(s, u, p string) error { m[s+"/"+u] = p; return nil }
func (m memKeyring) Delete(s, u string) error { delete(m, s+"/"+u); return nil }

func agyCred(email, at, rt string) string {
	return fmt.Sprintf(`{"token":{"access_token":%q,"token_type":"Bearer","refresh_token":%q,"expiry":%q,"expires_in":3599},"auth_method":"consumer","id_token_email":%q}`,
		at, rt, time.Now().Add(time.Hour).Format(time.RFC3339Nano), email)
}

func TestAgyImportListAndSelect(t *testing.T) {
	st, dir := newTestStore(t)
	kr := memKeyring{}
	key := agy.KeyringService + "/" + agy.KeyringAccount
	srv := New(st, nil, nil, dir)
	srv.Agy = agy.NewManager(st, &agy.KeyringStorage{Keyring: kr}, dir, nil)

	post := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		return w
	}
	importAs := func(email, at, rt string) accountView {
		kr[key] = agyCred(email, at, rt)
		w := post("/api/accounts/import-agy")
		if w.Code != http.StatusOK {
			t.Fatalf("import %s: %d %s", email, w.Code, w.Body.String())
		}
		var resp struct {
			Account accountView `json:"account"`
		}
		_ = json.NewDecoder(w.Body).Decode(&resp)
		return resp.Account
	}

	// No login → 400.
	if w := post("/api/accounts/import-agy"); w.Code != http.StatusBadRequest {
		t.Fatalf("import without login: %d", w.Code)
	}
	a := importAs("alice@x.com", "at-a", "rt-a")
	b := importAs("bob@x.com", "at-b", "rt-b")
	again := importAs("alice@x.com", "at-a2", "rt-a")
	if a.Provider != store.ProviderAgy || again.ID != a.ID || a.ID == b.ID {
		t.Fatalf("import ids a=%d again=%d b=%d provider=%s", a.ID, again.ID, b.ID, a.Provider)
	}

	inUse := func() map[int64]bool {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/accounts", nil))
		var resp struct {
			Accounts []accountView `json:"accounts"`
		}
		_ = json.NewDecoder(w.Body).Decode(&resp)
		out := map[int64]bool{}
		for _, v := range resp.Accounts {
			out[v.ID] = v.InUse
		}
		return out
	}
	if got := inUse(); !got[a.ID] || got[b.ID] {
		t.Fatalf("in_use after importing alice last: %v", got)
	}

	if w := post(fmt.Sprintf("/api/accounts/%d/select", b.ID)); w.Code != http.StatusNoContent {
		t.Fatalf("select: %d %s", w.Code, w.Body.String())
	}
	cur, _ := agy.ParseCredential([]byte(kr[key]))
	if cur.Identity() != "bob@x.com" {
		t.Fatalf("keyring after select holds %s", cur.Identity())
	}
	if got := inUse(); got[a.ID] || !got[b.ID] {
		t.Fatalf("in_use after select bob: %v", got)
	}
}

func TestImportAgyRejectedInVaultMode(t *testing.T) {
	st, _ := newTestStore(t)
	srv := New(st, nil, nil, "")
	srv.Mode = "vault"
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/accounts/import-agy", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("status=%d", w.Code)
	}
}
