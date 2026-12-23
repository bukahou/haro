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
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/mailbox"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/tools"
	"github.com/bukahou/haro/internal/watches"
	"github.com/bukahou/haro/internal/weather"
	"github.com/bukahou/haro/internal/webpage"
)

// openWatches 建好盯着的，放进 kit；接上主对话以后才自己去看（startWatches），建的时候当场看的那一次随时能做。forecaster 没开天气时为 nil，
// searcher 没开联网搜索时为 nil。网页由服务端自己去读（只连公网的地址），不经搜索服务；邮箱用主人自己接的连接器（之后才打开，用到时再取）。
func openWatches(ctx context.Context, settings config.ServerSettings, assembly agentAssembly, deps services, kit *tooling, forecaster weather.Forecaster, searcher watches.Searcher,
	logger *slog.Logger, shutdown *shutdownSteps) error {
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return err
	}
	agent, err := assembly.withoutTools(agents.Watch, watches.JudgePromptValues())
	if err != nil {
		return err
	}
	topic, err := assembly.withoutTools(agents.WatchTopic, watches.NewsPromptValues())
	if err != nil {
		return err
	}
	mail, err := assembly.withoutTools(agents.WatchMail, watches.LettersPromptValues())
	if err != nil {
		return err
	}
	ending, err := assembly.withoutTools(agents.WatchEnding, watches.EndingPromptValues())
	if err != nil {
		return err
	}
	var box mailbox.Mailbox
	if settings.ConnectorsEnabled() {
		box = mailbox.Gmail{Call: func(ctx context.Context, person, tool string, arguments map[string]any) (string, error) {
			return readGmail(ctx, kit.connectors, person, tool, arguments)
		}, Check: func(ctx context.Context, person string) error { return checkGmail(ctx, kit.connectors, person) }}
	}
	store, err := watches.OpenStore(ctx, settings.NotesDB)
	if err != nil {
		return err
	}
	shutdown.add("盯着的", store.Close)
	kit.watches = watches.NewService(store, watches.Options{Reader: webpage.NewReader(), Judge: watches.AgentJudge{Agent: agent, Topic: topic, Mail: mail, Ending: ending}, Home: kit.household,
		Forecaster: forecaster, Searcher: searcher, Mailbox: box, CredentialsRequired: settings.TerminalCredentialRequired,
		Reach: kit.reach, Quiet: kit.preferences, Phrases: phrases, Location: time.Local, Allow: deps.guard.AllowWatch,
		OverBudget: func(err error) bool { return errors.Is(err, spending.ErrOverBudget) },
		Serves: func(ctx context.Context, person string) bool {
			return watchesServed(ctx, deps.accounts.store, person, logger)
		}, Private: func(person string) bool { return accounts.BillingAccountOf(person) != "" }, Logger: logger})
	kit.personData = append(kit.personData, accounts.NamedData{Name: dataWatches, Data: kit.watches})
	return nil
}

// errConnectorsClosed：连接器的库打不开，单独关掉了。不是主人断开的，过一会儿（重启以后）再看
var errConnectorsClosed = errors.New("连接器现在用不了")

// readGmail 用这个人接的谷歌邮箱调一个只读工具（主人不在场；能调哪几个由连接器那边拦）。
func readGmail(ctx context.Context, service *connectors.Service, person, tool string, arguments map[string]any) (string, error) {
	if service == nil {
		return "", errConnectorsClosed
	}
	text, err := service.ReadUnattended(ctx, person, connectors.PresetGmail, tool, arguments)
	return text, mailboxError(err)
}

// checkGmail 判断这个人接的谷歌邮箱现在用不用得了，不去连谷歌。
func checkGmail(ctx context.Context, service *connectors.Service, person string) error {
	if service == nil {
		return errConnectorsClosed
	}
	return mailboxError(service.CheckUnattended(ctx, person, connectors.PresetGmail))
}

// mailboxError 把连接器的错误换成邮箱的几种。
func mailboxError(err error) error {
	var expired *connectors.ReauthorizeError
	switch {
	case errors.As(err, &expired):
		return errors.Join(mailbox.ErrReconnect, err)
	case errors.Is(err, connectors.ErrNotAttached):
		return errors.Join(mailbox.ErrNotConnected, err)
	case errors.Is(err, connectors.ErrToolOff):
		return errors.Join(mailbox.ErrToolOff, err)
	}
	return err
}

// topicResults 是盯话题搜一次要几条。定值：Tavily 搜一次的积分不论几条；都见过的不交给模型，多几条不多花钱
const topicResults = 8

// topicSearch 把现有的联网搜索接成盯话题要的（watches.Searcher）：先看今天盯着的上限、搜索的次数，发出去的请求都记账（用途 watch）。
type topicSearch struct {
	searcher tools.WebSearcher
	meter    tools.SearchMeter
}

func (s topicSearch) Search(ctx context.Context, query string, recent bool) ([]watches.SearchHit, error) {
	err := s.meter.AllowSearch(ctx, s.searcher.SearchCredits())
	if errors.Is(err, brain.ErrFreeSearchesUsed) {
		return nil, errors.Join(watches.ErrSearchesUsed, err)
	}
	if err != nil {
		return nil, err
	}
	search := s.searcher.Search
	if recent {
		search = func(ctx context.Context, query string, results int, record tools.SearchRecorder) ([]tools.SearchResult, error) {
			return tools.SearchRecentWith(ctx, s.searcher, query, results, record)
		}
	}
	results, err := search(ctx, query, topicResults, s.meter)
	hits := make([]watches.SearchHit, 0, len(results))
	for _, result := range results {
		hits = append(hits, watches.SearchHit{Title: result.Title, URL: result.URL, Snippet: result.Snippet})
	}
	return hits, err
}

// watchesServed 判断这个人的盯着的现在还去不去看：他的账号停用了、等着彻底删的不去（管理员家的总是去）。没读到账号的照样去：到底在不在用说不清。
func watchesServed(ctx context.Context, store *accounts.Store, person string, logger *slog.Logger) bool {
	id := accounts.BillingAccountOf(person)
	if id == "" || store == nil {
		return true
	}
	account, err := store.ByID(ctx, id)
	if err != nil {
		logger.Warn("盯着的：没读到账号还在不在用，照样去看", "account", id, "err", err)
		return true
	}
	return account.Status == accounts.StatusActive && account.DeletionDueAt.IsZero()
}

// startWatches 接上主对话以后开始隔一阵去看，每天清一次旧记录。关停时在「找主人」之前停下。没开时什么都不做。
func startWatches(ctx context.Context, hold time.Duration, kit tooling, shutdown *shutdownSteps) {
	if kit.watches == nil {
		return
	}
	shutdown.background("盯着的", func() { kit.watches.Run(ctx) })
	shutdown.background("清盯着的旧记录", func() { heldFor(ctx, hold, func() { kit.watches.RunCleanup(ctx) }) })
}
