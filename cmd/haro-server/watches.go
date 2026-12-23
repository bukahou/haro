package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/agents"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/watches"
	"github.com/bukahou/haro/internal/weather"
	"github.com/bukahou/haro/internal/webpage"
)

// openWatches 建好盯着的，放进 kit；接上主对话以后才自己去看（startWatches），建的时候当场看的那一次随时能做。forecaster 没开天气时为 nil。
// 网页由服务端自己去读（只连公网的地址），不经搜索服务。
func openWatches(ctx context.Context, settings config.ServerSettings, assembly agentAssembly, deps services, kit *tooling, forecaster weather.Forecaster, logger *slog.Logger,
	shutdown *shutdownSteps) error {
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return err
	}
	agent, err := assembly.withoutTools(agents.Watch, watches.JudgePromptValues())
	if err != nil {
		return err
	}
	store, err := watches.OpenStore(ctx, settings.NotesDB)
	if err != nil {
		return err
	}
	shutdown.add("盯着的", store.Close)
	kit.watches = watches.NewService(store, watches.Options{Reader: webpage.NewReader(), Judge: watches.AgentJudge{Agent: agent}, Home: kit.household, Forecaster: forecaster,
		Reach: kit.reach, Quiet: kit.preferences, Phrases: phrases, Location: time.Local, Allow: deps.guard.AllowWatch,
		OverBudget: func(err error) bool { return errors.Is(err, spending.ErrOverBudget) }, Logger: logger})
	kit.personData = append(kit.personData, accounts.NamedData{Name: dataWatches, Data: kit.watches})
	return nil
}

// startWatches 接上主对话以后开始隔一阵去看，每天清一次旧记录。关停时在「找主人」之前停下。没开时什么都不做。
func startWatches(ctx context.Context, hold time.Duration, kit tooling, shutdown *shutdownSteps) {
	if kit.watches == nil {
		return
	}
	shutdown.background("盯着的", func() { kit.watches.Run(ctx) })
	shutdown.background("清盯着的旧记录", func() { heldFor(ctx, hold, func() { kit.watches.RunCleanup(ctx) }) })
}
