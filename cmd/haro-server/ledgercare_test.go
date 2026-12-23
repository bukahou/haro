package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/expenses"
)

// 记账替主人操心的那一处接上了：彻底删账号时一起删；用着的账号到日子的固定支出自动记上，在家里开口时能顺便问；语音记账那组工具关着、
// 只给 App 用时也在；没有账号库、没开记账时没有。
func TestLedgerCareIsWired(t *testing.T) {
	kit := fullTooling(t)
	if kit.ledgerCare == nil || !slices.ContainsFunc(kit.personData, func(data accounts.NamedData) bool { return data.Name == dataLedgerCare }) {
		t.Fatal("没接上，或者彻底删账号时漏了它")
	}
	today := time.Date(time.Now().Year(), time.Now().Month(), time.Now().Day(), 0, 0, 0, 0, time.UTC)
	for _, input := range []expenses.FixedInput{{Name: "房租", Amount: "80000"}, {Name: "电费"}} {
		input.Currency, input.Rule, input.Start = "JPY", "FREQ=MONTHLY", today
		if _, err := kit.expenses.CreateFixed(t.Context(), "主人", input); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	components, shutdown := brain.Components{}, shutdownSteps{}
	startLedgerCare(ctx, kit, &components, &shutdown)
	if len(components.VoiceBriefers) != 1 {
		t.Fatalf("在家里开口时顺便问的没接上：%d", len(components.VoiceBriefers))
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		asking, err := kit.expenses.AskingFixed(t.Context(), "主人")
		if err != nil {
			t.Fatal(err)
		}
		recorded, err := kit.expenses.Expenses(t.Context(), "主人", expenses.Filter{From: today.AddDate(0, 0, -2), To: today.AddDate(0, 0, 2)})
		if err != nil {
			t.Fatal(err)
		}
		if len(asking) == 1 && len(recorded) == 1 && recorded[0].Merchant == "房租" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("到日子的没记、没问：%v %v", recorded, asking)
		}
	}
	cancel()

	if only := toolingWith(t, func(settings *config.ServerSettings) { settings.ToolGroups = []string{config.ToolGroupReminders} }); only.ledgerCare == nil {
		t.Error("记账只给 App 用时也该在")
	}
	without := toolingWith(t, func(settings *config.ServerSettings) {
		settings.ExpensesDB, settings.ToolGroups = "", slices.DeleteFunc(slices.Clone(settings.ToolGroups), func(group string) bool { return group == config.ToolGroupExpenses })
	})
	if without.ledgerCare != nil {
		t.Error("没开记账：不该有")
	}
	startLedgerCare(t.Context(), without, &components, &shutdown) // 没有时什么都不做
	if len(components.VoiceBriefers) != 1 {
		t.Error("没开时不该接")
	}
}
