package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/tools"
)

// 后台调查的装配：任务账本、调查和审查的代理（按定义，见 agentAssembly.researchAgents）、上限，接上联网搜索（internal/tools）
// 与额度、记账（internal/spending）。

// startResearch 开启后台调查：先按定义装配好代理（写错了就起不来），再开任务账本，在后台开始处理队列。
func startResearch(ctx context.Context, settings config.ServerSettings, assembly agentAssembly, free webSearchService, outage *tools.SearchOutage,
	logger *slog.Logger) (*research.Runner, func() error, error) {
	limits := researchLimits(settings)
	built, err := assembly.researchAgents(limits)
	if err != nil {
		return nil, nil, err
	}
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return nil, nil, err
	}
	searcher, meter, err := assembly.webSearch(free, spending.PurposeResearch, outage)
	if err != nil {
		return nil, nil, err
	}
	store, err := research.OpenTaskStore(ctx, settings.ResearchDB)
	if err != nil {
		return nil, nil, err
	}
	if settings.ResearchDB == "" {
		logger.Warn("没设 HARO_RESEARCH_DB：调查任务只记在内存里，服务端重启后就忘了")
	}
	runner, err := research.NewRunner(store, built, researchSearch{searcher: searcher}, meter, assembly.guard, limits, logger)
	if err != nil {
		return nil, nil, errors.Join(err, store.Close())
	}
	runner.UsePhrases(phrases)
	careful, err := assembly.carefulResearch()
	if err == nil && careful != nil {
		err = runner.OfferCareful(*careful)
	}
	if err != nil {
		return nil, nil, errors.Join(err, store.Close())
	}
	runner.UseCosts(assembly.researchCost)
	running := make(chan struct{})
	go func() {
		defer close(running)
		runner.Run(ctx) // ctx 随退出信号结束：手上的调查停下（下次启动标成被中断）
	}()
	logger.Info("后台调查已开启", "timeout", limits.Timeout, "max_rounds", built.Investigator.MaxSteps,
		"max_searches", limits.MaxSearches, "max_tokens", limits.MaxTokens, "reviewed", built.Reviewer != nil,
		"longest_wait", runner.LongestWait(research.DepthNormal), "careful", runner.CarefulOffered())
	stop := func() error { // 先等调查的循环退出，再关任务账本：不然它最后一次写任务时库已经关了
		select {
		case <-running:
		case <-time.After(shutdownResearch):
			logger.Warn("后台调查没在期限内停下：照样关任务账本", "timeout", shutdownResearch)
		}
		return store.Close()
	}
	return runner, stop, nil
}

// modelRequests 是平常请求一个模型几次、每次多少 token。
type modelRequests struct {
	count int
	each  brain.ReplyUsage
}

// typicalResearch 是一次调查平常怎么请求模型（估「大约多少钱」用）：查资料的模型，和仔细的那种写结论、核对的更强的模型。
// 普通的照对比试验里的平均（一个任务 8–9 万 token）；仔细的按二十次搜索、三十页估的，跑过一阵照账本改。
var typicalResearch = map[research.Depth]struct{ investigator, writer modelRequests }{
	research.DepthNormal: {investigator: modelRequests{8, brain.ReplyUsage{PromptTokens: 10_500, CacheReadTokens: 7_500, CacheWriteTokens: 3_000, OutputTokens: 1_100}}},
	research.DepthCareful: {investigator: modelRequests{35, brain.ReplyUsage{PromptTokens: 34_000, CacheReadTokens: 29_000, CacheWriteTokens: 5_000, OutputTokens: 1_100}},
		writer: modelRequests{2, brain.ReplyUsage{PromptTokens: 35_000, OutputTokens: 5_000}}},
}

// researchCost 估一次调查大约多少钱（默认货币，按现在的单价和汇率）；换算不了时 ok 为 false。搜索在免费额度内不收钱，超出以后另有按次的。
func (a agentAssembly) researchCost(depth research.Depth) (money.Amount, bool) {
	typical := typicalResearch[depth]
	cost := a.pricing.LLMCost(a.settings.CloudLLMModel, typical.investigator.each)
	cost.Micros *= int64(typical.investigator.count)
	if typical.writer.count > 0 {
		cost.Micros += int64(typical.writer.count) * a.pricing.LLMCost(a.settings.HardLLMModel, typical.writer.each).Micros
	}
	amount, err := a.guard.InDefaultCurrency(cost)
	return amount, err == nil
}

// researchLimits 是每个调查任务的上限：配置里设了的用配置的，没设（0）的用程序里的默认值（research.DefaultLimits，默认值只在
// 那里写）。轮数不在这里：是调查的代理的步数（见 agentAssembly.researchAgents）。
func researchLimits(settings config.ServerSettings) research.Limits {
	limits := research.DefaultLimits
	limits.Timeout = cmp.Or(settings.ResearchTimeout, limits.Timeout)
	limits.MaxSearches = cmp.Or(settings.ResearchMaxSearches, limits.MaxSearches)
	limits.MaxTokens = cmp.Or(settings.ResearchMaxTokens, limits.MaxTokens)
	limits.MaxCallTokens = cmp.Or(settings.ResearchMaxCallTokens, limits.MaxCallTokens)
	limits.WriteUpTimeout = cmp.Or(settings.ResearchWriteUpTimeout, limits.WriteUpTimeout)
	limits.RecheckTimeout = cmp.Or(settings.ResearchRecheckTimeout, limits.RecheckTimeout)
	return limits
}

// researchSearch 把联网搜索（tools.WebSearcher）接成调查要的样子（research.Searcher）：调用照转，结果换成调查的类型。
type researchSearch struct {
	searcher tools.WebSearcher
}

func (s researchSearch) Search(ctx context.Context, query string, maxResults int, record research.Recorder) ([]research.SearchHit, error) {
	results, err := s.searcher.Search(ctx, query, maxResults, record)
	if err != nil {
		return nil, err
	}
	hits := make([]research.SearchHit, len(results))
	for i, result := range results {
		hits[i] = research.SearchHit(result)
	}
	return hits, nil
}

func (s researchSearch) ReadPages(ctx context.Context, urls []string, maxRunesPerPage int, focus string,
	record research.Recorder) ([]research.Page, error) {
	contents, err := s.searcher.ReadPages(ctx, urls, maxRunesPerPage, focus, record)
	if err != nil {
		return nil, err
	}
	pages := make([]research.Page, len(contents))
	for i, content := range contents {
		pages[i] = research.Page(content)
	}
	return pages, nil
}

func (s researchSearch) SearchCredits() int { return s.searcher.SearchCredits() }

func (s researchSearch) ReadCredits(pages int) int { return s.searcher.ReadCredits(pages) }
