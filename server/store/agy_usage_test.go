package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSetAgyUsageRoundTripAndLeaseJoin(t *testing.T) {
	st := openTempStore(t)
	ctx := context.Background()
	a := &Account{Provider: ProviderAgy, Name: "agy", Email: "a@x.com", ProviderUserID: "a@x.com", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 1}
	if err := st.Upsert(ctx, a); err != nil {
		t.Fatal(err)
	}
	const q = `{"gemini":{"name":"Gemini Models"},"third_party":{"name":"Claude and GPT models"}}`
	if err := st.SetAgyUsage(ctx, a.ID, 95, "2026-12-04T18:00:00Z", 10, "2026-12-07T18:00:00Z", q); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AgyQuotaJSON != q || got.FiveHourUtil != 95 || got.SevenDayResetsAt != "2026-12-07T18:00:00Z" ||
		got.FiveHourWindowSeconds != 18000 || got.SevenDayWindowSeconds != 604800 || got.UsageFetchedAt == 0 {
		t.Fatalf("agy usage round-trip mismatch: %+v", got)
	}
	rows, err := st.ListAccountsWithLeases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].AgyQuotaJSON != q {
		t.Fatalf("ListAccountsWithLeases dropped agy_quota_json: %+v", rows)
	}
}

// An existing database from before agy_quota_json gains the column on open.
func TestAgyQuotaColumnMigratesOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE accounts DROP COLUMN agy_quota_json`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO accounts (provider, name, access_token, refresh_token, expires_at, created_at, updated_at) VALUES ('agy','old','at','rt',1,1,1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.List(context.Background())
	if err != nil || len(rows) != 1 || rows[0].AgyQuotaJSON != "" {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	if err := st.SetAgyUsage(context.Background(), rows[0].ID, 1, "", 2, "", `{}`); err != nil {
		t.Fatal(err)
	}
}
