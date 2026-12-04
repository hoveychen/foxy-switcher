package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hoveychen/foxy-switcher/server/store"
	vaultauth "github.com/hoveychen/foxy-switcher/server/vault/auth"
)

// TestAgyGrantFlowsFromApprovalToDevice: allow_agy chosen at approval lands on
// the device row created by pair-poll, shows in the devices list, and an admin
// providers payload that omits it preserves it.
func TestAgyGrantFlowsFromApprovalToDevice(t *testing.T) {
	f := newAuthFixture(t)
	ctx := context.Background()
	hash, _ := vaultauth.HashPassword("pw")
	_ = f.st.SetPasswordHash(ctx, hash)

	nonce := vaultauth.NewID()
	initBody, _ := json.Marshal(map[string]string{"client_nonce": nonce, "device_name": "agy-box"})
	resp, err := http.Post(f.server.URL+"/agent/v1/devices/pair-init", "application/json", strings.NewReader(string(initBody)))
	if err != nil {
		t.Fatal(err)
	}
	var init pairInitResp
	_ = json.NewDecoder(resp.Body).Decode(&init)
	resp.Body.Close()

	jar := newCookieJar(t)
	postJSON(t, f.server.URL+"/admin/api/login", jar, map[string]string{"password": "pw"}).Body.Close()
	postJSON(t, f.server.URL+"/admin/api/pair", jar, map[string]any{
		"code": init.UserCode, "action": "approve", "allow_agy": true,
	}).Body.Close()

	pollBody, _ := json.Marshal(map[string]string{"client_nonce": nonce})
	resp, err = http.Post(f.server.URL+"/agent/v1/devices/pair-poll", "application/json", strings.NewReader(string(pollBody)))
	if err != nil {
		t.Fatal(err)
	}
	var poll pairPollResp
	_ = json.NewDecoder(resp.Body).Decode(&poll)
	resp.Body.Close()
	if poll.DeviceID == "" {
		t.Fatalf("pair-poll: %+v", poll)
	}
	if ok, _ := f.st.DeviceAllowsProvider(ctx, poll.DeviceID, store.ProviderAgy); !ok {
		t.Fatal("allow_agy chosen at approval was not copied onto the device")
	}

	resp = getWith(t, f.server.URL+"/admin/api/devices", jar)
	var list apiDevicesResp
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Devices) != 1 || !list.Devices[0].AllowAgy {
		t.Fatalf("devices list = %+v, want allow_agy=true", list.Devices)
	}

	// Older DevicesPage without the agy toggle must not revoke it.
	postJSON(t, f.server.URL+"/admin/api/devices/providers", jar, map[string]any{
		"id": poll.DeviceID, "allow_claude": true, "allow_codex": false,
	}).Body.Close()
	if ok, _ := f.st.DeviceAllowsProvider(ctx, poll.DeviceID, store.ProviderAgy); !ok {
		t.Fatal("providers payload without allow_agy revoked the grant")
	}
	postJSON(t, f.server.URL+"/admin/api/devices/providers", jar, map[string]any{
		"id": poll.DeviceID, "allow_claude": true, "allow_codex": false, "allow_agy": false,
	}).Body.Close()
	if ok, _ := f.st.DeviceAllowsProvider(ctx, poll.DeviceID, store.ProviderAgy); ok {
		t.Fatal("explicit allow_agy=false not applied")
	}
}

// TestDeepSeekGrantFlowsFromApprovalToDevice: allow_deepseek chosen at
// approval must land on the device row pair-poll creates (it used to be
// dropped there).
func TestDeepSeekGrantFlowsFromApprovalToDevice(t *testing.T) {
	f := newAuthFixture(t)
	ctx := context.Background()
	hash, _ := vaultauth.HashPassword("pw")
	_ = f.st.SetPasswordHash(ctx, hash)

	nonce := vaultauth.NewID()
	initBody, _ := json.Marshal(map[string]string{"client_nonce": nonce, "device_name": "ds-box"})
	resp, err := http.Post(f.server.URL+"/agent/v1/devices/pair-init", "application/json", strings.NewReader(string(initBody)))
	if err != nil {
		t.Fatal(err)
	}
	var init pairInitResp
	_ = json.NewDecoder(resp.Body).Decode(&init)
	resp.Body.Close()

	jar := newCookieJar(t)
	postJSON(t, f.server.URL+"/admin/api/login", jar, map[string]string{"password": "pw"}).Body.Close()
	postJSON(t, f.server.URL+"/admin/api/pair", jar, map[string]any{
		"code": init.UserCode, "action": "approve", "allow_deepseek": true,
	}).Body.Close()

	pollBody, _ := json.Marshal(map[string]string{"client_nonce": nonce})
	resp, err = http.Post(f.server.URL+"/agent/v1/devices/pair-poll", "application/json", strings.NewReader(string(pollBody)))
	if err != nil {
		t.Fatal(err)
	}
	var poll pairPollResp
	_ = json.NewDecoder(resp.Body).Decode(&poll)
	resp.Body.Close()
	if poll.DeviceID == "" {
		t.Fatalf("pair-poll: %+v", poll)
	}
	if ok, _ := f.st.DeviceAllowsProvider(ctx, poll.DeviceID, store.ProviderDeepSeek); !ok {
		t.Fatal("allow_deepseek chosen at approval was not copied onto the device")
	}
}
