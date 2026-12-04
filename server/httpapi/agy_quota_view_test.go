package httpapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hoveychen/foxy-switcher/server/store"
)

func TestToViewExposesAgyQuota(t *testing.T) {
	const q = `{"gemini":{"name":"Gemini Models","five_hour":{"remaining_fraction":0.05,"resets_at":"2026-12-04T18:00:00Z"},"weekly":{"remaining_fraction":0.9,"resets_at":"2026-12-07T18:00:00Z"}},"third_party":{"name":"Claude and GPT models","five_hour":{"remaining_fraction":1,"disabled":true},"weekly":{"remaining_fraction":0}}}`
	v := toView(store.Account{Provider: store.ProviderAgy, AgyQuotaJSON: q, FiveHourUtil: 95, FiveHourResetsAt: "2026-12-04T18:00:00Z"})
	if v.AgyQuota == nil || v.AgyQuota.Gemini.FiveHour.RemainingFraction != 0.05 || !v.AgyQuota.ThirdParty.FiveHour.Disabled {
		t.Fatalf("agy_quota = %+v", v.AgyQuota)
	}
	raw, _ := json.Marshal(v)
	for _, want := range []string{`"agy_quota":{"gemini":{"name":"Gemini Models","five_hour":{"remaining_fraction":0.05,"resets_at":"2026-12-04T18:00:00Z"}`, `"third_party":`, `"five_hour":{"utilization":95`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}
	// Other providers never carry agy_quota.
	if raw, _ := json.Marshal(toView(store.Account{Provider: store.ProviderCodex, AgyQuotaJSON: q})); strings.Contains(string(raw), "agy_quota") {
		t.Fatal("agy_quota leaked onto a non-agy row")
	}
}
