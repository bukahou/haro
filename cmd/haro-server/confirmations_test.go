package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/agents"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/spending"
)

// 按服务端的装配，等主人确认的操作存在对话库里：重启以后从对话簿还读得到。
func TestAssemblyKeepsConfirmationsInTheDatabase(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "conversations.db")
	now := time.Now()
	assembled := func(before func(*conversationstore.SQLiteStore)) *brain.ConversationBook {
		store, err := conversationstore.OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		before(store)
		ledger, err := spending.OpenLedger(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		catalog, err := agents.Load("")
		if err != nil {
			t.Fatal(err)
		}
		var shutdown shutdownSteps
		shutdown.add("对话库", store.Close)
		t.Cleanup(func() { shutdown.run(logger) })
		settings := config.ServerSettings{LLMProvider: config.LLMCloud, CloudLLMAPI: config.CloudAPIOpenAI,
			CloudLLMURL: "http://127.0.0.1:9/v1", CloudLLMModel: "base-model", ToolGroups: []string{config.ToolGroupsNone}}
		deps := services{conversations: store, removed: retention.NewWindow(time.Hour, 0, time.Now), ledger: ledger, rates: money.SameCurrencyOnly{},
			guard:   spending.NewGuard(ledger, spending.Limits{}, money.SameCurrencyOnly{}, logger),
			pricing: spending.Pricing{Models: map[string]spending.TokenPrice{"base-model": {Free: true}}}}
		deps.hard = spending.NewHardTier(deps.guard, false)
		components, _, _, err := assembleBrain(t.Context(), settings, catalog, deps, tooling{}, logger, &shutdown)
		if err != nil {
			t.Fatal(err)
		}
		return components.Conversations
	}
	assembled(func(store *conversationstore.SQLiteStore) {
		if err := store.AddConfirmation(brain.ConfirmationRecord{Person: "主人", ActionID: "act_1", Source: brain.ViaApp, Tool: "forget", Arguments: []byte(`{}`),
			ProposedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	})
	book := assembled(func(*conversationstore.SQLiteStore) {})
	if action, ok, err := book.Confirmation("主人", "", "act_1"); err != nil || !ok || action.StateAt(time.Now()) != brain.ConfirmationOpen {
		t.Errorf("%+v %v %v", action, ok, err)
	}
}
