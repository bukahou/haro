package main

import (
	"log/slog"
	"testing"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
)

// 盯着的只替用着的账号去看：停用的、等着彻底删的不去，恢复了再去；管理员家的人总是去。装配好的盯着的，关停时先停它、再停「找主人」。
func TestWatchesServeActiveAccounts(t *testing.T) {
	ctx, quiet := t.Context(), slog.New(slog.DiscardHandler)
	store, err := accounts.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.EnsureAdmin(ctx, accounts.Admin{Subject: "admin", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson}); err != nil {
		t.Fatal(err)
	}
	_, _ = store.ResolveLogin(ctx, "guest", "客人", "")
	guest, err := store.BySubject(ctx, "guest")
	if err != nil {
		t.Fatal(err)
	}
	served := func(person string) bool { return watchesServed(ctx, store, person, quiet) }
	check := func(step string, want bool) {
		t.Helper()
		if got := served(guest.OwnerPerson); got != want {
			t.Errorf("%s：%v", step, got)
		}
	}
	check("等同意的", false)
	if _, err := store.Approve(ctx, guest.ID); err != nil {
		t.Fatal(err)
	}
	check("用着的", true)
	if _, err := store.Disable(ctx, guest.ID); err != nil {
		t.Fatal(err)
	}
	check("停用的", false)
	if !served("主人") || !served("老大") || !watchesServed(ctx, nil, guest.OwnerPerson, quiet) {
		t.Error("管理员家的人、没有账号库的：总是去")
	}
	kit := fullTooling(t)
	var shutdown shutdownSteps
	startWatches(ctx, 0, kit, &shutdown)
	if len(shutdown) != 2 || shutdown[0].name != "盯着的" {
		t.Errorf("登记的：%d", len(shutdown))
	}
}
