package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/briefing"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/weather"
)

// openBriefings 建好早晚的简报，放进 kit；接上主对话以后才跑（assembleBrain）。要有账号库（几点出按账号定）、开着提醒那组工具
// （日程、要办的都在里面）；forecaster 是查天气的，没开天气时为 nil。
func openBriefings(ctx context.Context, settings config.ServerSettings, deps services, kit *tooling, forecaster weather.Forecaster, logger *slog.Logger,
	shutdown *shutdownSteps) error {
	if deps.accounts.store == nil || kit.calendar == nil || kit.todos == nil {
		return nil
	}
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return err
	}
	store, err := briefing.OpenStore(ctx, settings.NotesDB)
	if err != nil {
		return err
	}
	shutdown.add("简报", store.Close)
	options := briefing.Options{Store: store, Calendar: kit.calendar, Todos: kit.todos, Home: kit.household, Forecaster: forecaster, Settings: kit.preferences,
		Reach: kit.reach, Phrases: phrases, Location: time.Local, Logger: logger, Owners: func(ctx context.Context) ([]string, error) {
			return briefedOwners(ctx, deps.accounts.store)
		}}
	if kit.expenses != nil {
		options.Receipts = kit.expenses
	}
	if kit.ledgerCare != nil {
		options.Ledger = kit.ledgerCare
	}
	if deps.conversations != nil {
		options.Messages = deps.conversations
	}
	kit.briefings = briefing.NewService(options)
	kit.preferences.OnChange(kit.briefings.Wake)
	kit.personData = append(kit.personData, accounts.NamedData{Name: dataBriefings, Data: kit.briefings})
	return nil
}

// startBriefings 接上主对话以后开始到点出简报；早上那份只在语音上由模型带出来。关停时在「找主人」之前停下。没开简报时什么都不做。
func startBriefings(ctx context.Context, kit tooling, components *brain.Components, shutdown *shutdownSteps) {
	if kit.briefings == nil {
		return
	}
	components.VoiceBriefers = []brain.Briefer{kit.briefings}
	shutdown.background("早晚的简报", func() { kit.briefings.Run(ctx) })
}

// briefedOwners 是要出简报的人：每个用着的账号的本人。匿名终端的账号没有 App，也没有人登录过，不出。
func briefedOwners(ctx context.Context, store *accounts.Store) ([]string, error) {
	list, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	var owners []string
	for _, account := range list {
		if account.Status == accounts.StatusActive && account.DeletionDueAt.IsZero() && account.JoinedVia != accounts.JoinedViaTerminal {
			owners = append(owners, account.OwnerPerson)
		}
	}
	return owners, nil
}
