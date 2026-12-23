package main

import (
	"context"
	"log/slog"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/agents"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/expenses"
)

// openExpenses 建记账（设了 HARO_EXPENSES_DB 才调用）：账目的库、存小票原图的目录、读小票的代理；后台解析、清理随 ctx 跑。
// App 的交小票和语音记账共用这一个。按月汇总的「月」按服务端的时区（和提醒、日历一样：time.Local，即 TZ）。
func openExpenses(ctx context.Context, settings config.ServerSettings, catalog agents.Catalog, deps services, logger *slog.Logger,
	shutdown *shutdownSteps) (*expenses.Service, error) {
	books, err := expenses.OpenStore(ctx, settings.ExpensesDB)
	if err != nil {
		return nil, err
	}
	shutdown.add("账目的库", books.Close)
	images, err := attachments.OpenFiles(settings.AttachmentsDir)
	if err != nil {
		return nil, err
	}
	receipt, err := newAgentAssembly(settings, catalog, deps, logger).receiptAgent()
	if err != nil {
		return nil, err
	}
	var embedder expenses.Embedder // 没配嵌入服务时是 nil 接口：搜账目只按文字找
	if deps.embedder != nil {
		embedder = deps.embedder
	}
	service := expenses.NewService(ctx, expenses.Options{Store: books, Images: images, Parser: expenses.AgentParser{Agent: receipt},
		Logger: logger, Embedder: embedder, PruneAfter: deps.cleanupHold, KeepDeleted: settings.KeepDeleted(config.KeptExpenses)})
	shutdown.background("读小票", func() { service.Run(ctx); service.Wait() })
	logger.Info("记账：交小票由代理读成草稿，主人确认才入账", "db", settings.ExpensesDB, "search_by_meaning", service.SearchesByMeaning(),
		"keep_deleted", settings.KeepDeleted(config.KeptExpenses))
	return service, nil
}

// personCurrency 是语音记账时这个人的默认货币：他所在账号设的，没设、找不到（没开分账号、查不了）时用服务端的默认货币。
type personCurrency struct {
	accounts *accounts.Store // nil = 没开分账号
	fallback string
}

func (c personCurrency) of(ctx context.Context, person string) string {
	if c.accounts == nil {
		return c.fallback
	}
	var account accounts.Account
	if id := accounts.BillingAccountOf(person); id != "" {
		found, err := c.accounts.ByID(ctx, id)
		if err != nil {
			return c.fallback
		}
		account = found
	} else { // 管理员沿用的名字（声纹名、全家共用）：找本人或访客是这个人的账号
		all, err := c.accounts.List(ctx)
		if err != nil {
			return c.fallback
		}
		for _, candidate := range all {
			if candidate.OwnerPerson == person || candidate.GuestPerson == person {
				account = candidate
				break
			}
		}
	}
	if account.DefaultCurrency != "" {
		return account.DefaultCurrency
	}
	return c.fallback
}
