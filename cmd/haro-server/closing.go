package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brainserver"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/dataexport"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// 自己注销账号时要做的几件、导出全部数据的装配。

// 注销时要做的几件（accounts.ClosingStep.Name，记在账号上：⛔ 不改名）。每一件都能重来：半路停了，下次启动、之后每小时接着做。
const (
	stepAnswers    = "answers"    // 停下在答的
	stepResearch   = "research"   // 停下在查的
	stepImports    = "imports"    // 停下在整理的「搬过来」
	stepExport     = "export"     // 删掉导出
	stepConnectors = "connectors" // 收回外部服务的授权
)

// closingParts 是注销时要碰到的几处；没开的是 nil。
type closingParts struct {
	chat    *chat.Service
	kit     tooling
	imports *memoryimport.Service
	exports *dataexport.Service
	online  *brainserver.OnlineTerminals
}

// newCloser 建好注销账号的那一处，在后台把没做完的接着做、对方没作废成的授权接着请。
func newCloser(ctx context.Context, store *accounts.Store, parts closingParts, logger *slog.Logger, shutdown *shutdownSteps) closerWithTerminals {
	var steps []accounts.ClosingStep
	add := func(name string, run func(ctx context.Context, person string) error) {
		steps = append(steps, accounts.ClosingStep{Name: name, Run: func(ctx context.Context, account accounts.Account) error { return run(ctx, account.OwnerPerson) }})
	}
	if parts.chat != nil {
		add(stepAnswers, parts.chat.StopPerson)
	}
	if parts.kit.research != nil {
		add(stepResearch, parts.kit.research.CancelAll)
	}
	if parts.imports != nil {
		add(stepImports, func(ctx context.Context, person string) error { return stopImport(ctx, parts.imports, person) })
	}
	if parts.exports != nil {
		steps = append(steps, accounts.ClosingStep{Name: stepExport, Run: func(ctx context.Context, account accounts.Account) error {
			return parts.exports.Discard(ctx, account.ID)
		}})
	}
	if service := parts.kit.connectors; service != nil {
		add(stepConnectors, func(ctx context.Context, person string) error { // 对方没作废成的，连接器那边自己接着请：这一件算做完了
			_, err := service.Withdraw(ctx, person)
			return err
		})
		shutdown.background("请对方作废收回的授权", func() { retryWithdrawn(ctx, service.RetryWithdrawn, logger) })
	}
	closer := &accounts.Closer{Store: store, Steps: steps, Logger: logger.With("component", "account-closing")}
	shutdown.background("接着做没注销完的", func() { closer.Run(ctx) })
	return closerWithTerminals{Closer: closer, store: store, online: parts.online}
}

// closerWithTerminals 注销以前先看好名下有哪几台终端：注销的同时它们从账号库里删掉，连着的要断开。
type closerWithTerminals struct {
	*accounts.Closer
	store  *accounts.Store
	online *brainserver.OnlineTerminals
}

// Close 实现 appserver.AccountCloser。
func (c closerWithTerminals) Close(ctx context.Context, id string) (accounts.Account, error) {
	terminals, err := c.store.TerminalsOf(ctx, id)
	if err != nil {
		return accounts.Account{}, err
	}
	account, err := c.Closer.Close(ctx, id)
	if err == nil && c.online != nil {
		for _, terminal := range terminals {
			c.online.Disconnect(terminal.ID)
		}
	}
	return account, err
}

// stopImport 停下这个人正在整理的「搬过来」（要重新粘贴）；整理好了、等他点头的草稿留着，照常七天没点头就删。没有时什么都不做。
func stopImport(ctx context.Context, imports *memoryimport.Service, person string) error {
	open, err := imports.Open(ctx, person)
	if err != nil || open.State != notes.ImportSorting {
		return err
	}
	if err := imports.Discard(ctx, person, open.ID); !errors.Is(err, notes.ErrImportNotFound) {
		return err
	}
	return nil
}

// withdrawnRetry：对方没作废成的授权隔多久再请一次。定值
const withdrawnRetry = time.Hour

func retryWithdrawn(ctx context.Context, retry func(context.Context) error, logger *slog.Logger) {
	for {
		if err := retry(ctx); err != nil && ctx.Err() == nil {
			logger.Error("读收回的授权出错（过一会儿再试）", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(withdrawnRetry):
		}
	}
}

// --- 导出全部数据

// exportMargin：除了图片、文件和对话，别的（日程、账目……）往多了估多大。定值
const exportMargin = 20 << 20

// openExports 建好导出（没设 HARO_EXPORTS_DIR、没有对话库时没有，返回 nil）。
func openExports(ctx context.Context, settings config.ServerSettings, deps services, kit tooling, images *attachments.Files, logger *slog.Logger, shutdown *shutdownSteps) (*dataexport.Service, error) {
	if settings.ExportsDir == "" || deps.conversations == nil {
		logger.Info("导出全部数据：没设 HARO_EXPORTS_DIR（或者没有对话库），不开")
		return nil, nil
	}
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return nil, err
	}
	service, err := dataexport.Open(ctx, dataexport.Options{Dir: settings.ExportsDir, Records: deps.accounts.store, Logger: logger.With("component", "data-export"),
		Size: func(ctx context.Context, account accounts.Account) (int64, error) {
			return exportSize(ctx, deps, kit, images, account.OwnerPerson)
		},
		Tell: func(export accounts.DataExport) { // 总是只放 App，不出声
			key := brain.PhraseExportReady
			if export.State != accounts.ExportReady {
				key = brain.PhraseExportFailed
			}
			owner, _ := accounts.PersonsOf(export.AccountID)
			if export.AccountID == deps.accounts.admin.ID {
				owner = deps.accounts.admin.OwnerPerson
			}
			const about = "主人要的数据导出有了结果（在 App 里下载）"
			kit.reach.Tell(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: owner, Language: export.Language, Text: phrases.Say(export.Language, key, nil),
				Outreach: outreach.ExportMessage(export.ID), About: about, Note: about + "：下面这句是 haro 自己说的，不是在回答主人。", Done: func(brain.AnnouncementOutcome) {}}, outreach.RouteApp, time.Now())
		}})
	if err != nil {
		return nil, err
	}
	shutdown.add("导出", service.Close)
	shutdown.background("清到期的导出", func() { service.Run(ctx) })
	return service, nil
}

// exportSize 往多了估这个人的导出多大：图片、文件照实际的大小，对话的字按写两遍（JSON 和网页）。
func exportSize(ctx context.Context, deps services, kit tooling, images *attachments.Files, person string) (int64, error) {
	ids, text, err := deps.conversations.PersonSize(ctx, person)
	if err != nil {
		return 0, err
	}
	total := 2*text + exportMargin
	if images == nil {
		return total, nil
	}
	if kit.expenses != nil {
		receipts, err := kit.expenses.PersonImageIDs(ctx, person)
		if err != nil {
			return 0, err
		}
		ids = append(ids, receipts...)
	}
	stored, err := images.List()
	if err != nil {
		return 0, err
	}
	documents, err := images.Documents()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	sizes := map[string]int64{}
	for _, file := range append(stored, documents...) {
		sizes[file.ID] = file.Size
	}
	for _, id := range ids {
		total += sizes[id]
	}
	return total, nil
}
