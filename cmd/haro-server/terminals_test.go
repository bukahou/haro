package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/bukahou/haro/internal/accounts"
)

// 账号名下有没有终端：配对了才有；管理员家的总算有，读不出来的当成有，没开 App 的接口时不看。
func TestTerminalLookup(t *testing.T) {
	ctx, logger := t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil))
	if (appAccounts{}).terminalLookup(ctx, logger) != nil {
		t.Error("没有账号库的不看")
	}
	store, err := accounts.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveLogin(ctx, "sub-guest", "客人", ""); err != nil {
		t.Logf("还在等同意：%v", err)
	}
	guest, err := store.BySubject(ctx, "sub-guest")
	if err != nil {
		t.Fatal(err)
	}
	has := appAccounts{store: store}.terminalLookup(ctx, logger)
	if has(guest.OwnerPerson) || !has("主人") {
		t.Errorf("只用 App 的账号 %v，管理员家 %v", has(guest.OwnerPerson), has("主人"))
	}
	registration, err := store.StartRegistration(ctx, "客厅", "v1", "192.0.2.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PairRegistration(ctx, guest.ID, registration.Code); err != nil {
		t.Fatal(err)
	}
	if !has(guest.OwnerPerson) {
		t.Error("配对了一台，还说没有")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if !has(guest.OwnerPerson) {
		t.Error("读不出来的当成有")
	}
}
