package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/ledgercare"
	"github.com/bukahou/haro/internal/outreach"
)

// openLedgerCare 建好记账替主人操心的那几件事（到日子记固定支出、花多了、上月小结……），放进 kit；接上主对话以后才跑（startLedgerCare）。没开记账、
// 没有账号库（看谁的按账号）时没有。每天看的钟点是他早上那份简报的。
func openLedgerCare(ctx context.Context, settings config.ServerSettings, deps services, kit *tooling, logger *slog.Logger, shutdown *shutdownSteps) error {
	if kit.expenses == nil || deps.accounts.store == nil {
		return nil
	}
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return err
	}
	store, err := ledgercare.OpenStore(ctx, settings.ExpensesDB)
	if err != nil {
		return err
	}
	shutdown.add("记账的提醒", store.Close)
	kit.ledgerCare = ledgercare.NewService(ledgercare.Options{Store: store, Books: kit.expenses, Reach: kit.reach, Phrases: phrases, Location: time.Local, Rates: deps.rates, Logger: logger,
		CurrencyOf: personCurrency{accounts: deps.accounts.store, fallback: settings.Currency()}.of,
		Clock: func(person string) time.Duration {
			return kit.preferences.BriefingOf(person, outreach.EditionMorning).At
		},
		Serves: func(person string) bool { return watchesServed(ctx, deps.accounts.store, person, logger) },
		Owners: func(ctx context.Context) ([]string, error) { return briefedOwners(ctx, deps.accounts.store) }})
	kit.preferences.OnChange(kit.ledgerCare.Wake)
	kit.personData = append(kit.personData, accounts.NamedData{Name: dataLedgerCare, Data: kit.ledgerCare})
	return nil
}

// startLedgerCare 接上主对话以后开始；每次不一样的固定支出，在家里开口时顺便问一句。关停时在「找主人」之前停下。没开时什么都不做。
func startLedgerCare(ctx context.Context, kit tooling, components *brain.Components, shutdown *shutdownSteps) {
	if kit.ledgerCare == nil {
		return
	}
	components.VoiceBriefers = append(components.VoiceBriefers, kit.ledgerCare)
	shutdown.background("记账的提醒", func() { kit.ledgerCare.Run(ctx) })
}
