package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/agents"
	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/llm"
	"github.com/bukahou/haro/internal/memorybook"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/tools"
	"github.com/bukahou/haro/internal/vision"
)

// 代理的装配：按定义（internal/agents：程序里带的，HARO_AGENTS_DIR 里同名的替换）接好模型交给大脑。
// 模型档（base / strong）换成具体模型、按代理的用途记账，都在这里一处。

// loadAgentDefinitions 读代理定义；用了覆盖目录里的哪份写进日志（程序里带的那份以后更新了，覆盖的不会跟着变）。
func loadAgentDefinitions(settings config.ServerSettings, logger *slog.Logger) (agents.Catalog, error) {
	catalog, err := agents.Load(settings.AgentsDir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(catalog))
	for name := range catalog {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if definition := catalog[name]; !definition.Builtin {
			logger.Warn("代理定义：用覆盖目录里的这份（程序里带的那份以后更新了也不会跟着变）", "agent", name, "file", definition.Source)
		}
	}
	return catalog, nil
}

// agentAssembly 是装配代理要用的东西（对话的代理、后台调查的代理共用一套）。
type agentAssembly struct {
	settings config.ServerSettings
	catalog  agents.Catalog
	claude   *llm.ClaudeAPI
	client   *http.Client
	pricing  spending.Pricing
	ledger   spending.Ledger
	guard    *spending.Guard
	hard     *spending.HardTier
	logger   *slog.Logger
}

// newAgentAssembly 由配置、代理定义和已经连好的外部服务（模型的客户端、费用的账本与额度）得到 agentAssembly。
func newAgentAssembly(settings config.ServerSettings, catalog agents.Catalog, deps services, logger *slog.Logger) agentAssembly {
	return agentAssembly{settings: settings, catalog: catalog, claude: deps.claude, client: deps.modelHTTP, pricing: deps.pricing,
		ledger: deps.ledger, guard: deps.guard, hard: deps.hard, logger: logger}
}

// receiptAgent 是记账时看小票读成草稿的代理（不用工具箱：只交回一份草稿）。
func (a agentAssembly) receiptAgent() (brain.Agent, error) {
	return a.withoutTools(agents.Receipt, expenses.PromptValues())
}

// receiptMatchAgent 是认读好的小票和先前记过的哪一笔账是同一次消费的代理（同样不用工具箱）。
func (a agentAssembly) receiptMatchAgent() (brain.Agent, error) {
	return a.withoutTools(agents.ReceiptMatch, expenses.MatchPromptValues())
}

// withoutTools 装配一个不用工具箱、受月度上限管的代理。
func (a agentAssembly) withoutTools(name string, values map[string]any) (brain.Agent, error) {
	definition := a.catalog[name]
	model, _, err := a.metered(definition)
	if err != nil {
		return brain.Agent{}, err
	}
	return a.agent(definition, spending.NewBudgetedChatModel(model, a.guard, a.logger), values, nil)
}

// conversationAgents 是对话用的代理。
type conversationAgents struct {
	front brain.Agent
	// frontText 是打字会话用的前台：同一个模型和工具，说话格式按打字渲染（能用 Markdown、不用情绪标记）
	frontText brain.Agent
	hard      *brain.Agent      // 难题那一档；没有这一档时为 nil
	handoff   brain.Handoff     // 主人纠正时（或看画面接手时）接手的强模型；没配时为零值
	expert    brain.FrameExpert // 看画面的专家；没配时为 nil
	summary   *brain.Agent      // 写滚动摘要；没开时为 nil
	// summaryTyped 写打字对话的摘要（留得更多、写得更长）；没开时为 nil
	summaryTyped *brain.Agent
	// summaryForget 把主人说过别记的几轮从旧摘要里去掉；没开时为 nil
	summaryForget *brain.Agent
	title         *brain.Agent // App 里的对话起标题
	backstory     *brain.Agent // 背景记录池
	memorySort    *brain.Agent // 记忆分组
	memoryMerge   *brain.Agent // 合起记忆
	memoryImport  *brain.Agent // 搬过来
	memoryCheck   *brain.Agent // 比对搬过来的
	mailCheck     *brain.Agent // 核对替主人写的邮件
	// overBudget：月度上限到了以后判断主人要不要临时提高（不受额度管、按天限次数）；不能口头提高时为 nil
	overBudget *brain.Agent
	// breaker：前台和接手的模型共用的「连不上」熔断；刚恢复时由它告诉模型断过多久（每轮的情况说明）
	breaker *llm.UnavailabilityBreaker
}

// build 按配置装配要用的代理：toolbox 用来检查定义里的工具名，expertSearch 是看画面的专家联网查的做法（nil = 不能查）。
func (a agentAssembly) build(toolbox brain.Toolbox, expertSearch vision.Search) (conversationAgents, error) {
	s := a.settings
	built := conversationAgents{breaker: llm.NewUnavailabilityBreaker(unavailableRetry, a.logger)}
	frontDefinition := a.catalog[agents.Front]
	frontModel, _, err := a.metered(frontDefinition)
	if err != nil {
		return built, err
	}
	// 前台外面依次套：连不上时的熔断、按月度额度放行
	front, err := a.agent(frontDefinition, spending.NewBudgetedChatModel(built.breaker.Guard(frontModel), a.guard, a.logger),
		brain.PromptValues(), toolbox)
	if err != nil {
		return built, err
	}
	typedModel, _, err := a.meteredAs(frontDefinition, usedTyped)
	if err != nil {
		return built, err
	}
	frontText := front
	frontText.Model = spending.NewBudgetedChatModel(built.breaker.Guard(typedModel), a.guard, a.logger)
	if frontText.Instructions, err = frontDefinition.RenderPrompt(brain.PromptValuesFor(brain.MediumText)); err != nil {
		return built, fmt.Errorf("前台（打字）: %w", err)
	}
	if s.ExtraSystemPrompt != "" {
		front.Instructions += "\n\n" + s.ExtraSystemPrompt
		frontText.Instructions += "\n\n" + s.ExtraSystemPrompt
	}
	built.front, built.frontText = front, frontText
	if a.hard.Open() {
		definition := a.catalog[agents.Hard]
		hardModel, model, err := a.metered(definition)
		if err != nil {
			return built, err
		}
		// 熔断单独一个：它连不上不影响前台和家里。外面是难题那一档的门（只有管理员、自己的上限、每月总上限），不给用、出错都不换模型
		alone := llm.NewUnavailabilityBreaker(unavailableRetry, a.logger.With("tier", brain.TierHard))
		hard, err := a.agent(definition, a.hard.Model(alone.Guard(hardModel), a.logger), nil, toolbox)
		if err != nil {
			return built, err
		}
		built.hard = &hard
		a.logger.Info("代理：App 里能选难题那一档（只有管理员）", "agent", hard.Name, "model", model, "effort", s.HardLLMEffort,
			"max_tokens", s.HardLLMMaxTokens, "thinking_timeout", s.HardLLMOutputTimeout)
	}

	if correction, frames := s.StrongLLMFor(config.StrongForCorrection), s.VisionTakeover(); correction || frames {
		definition := a.catalog[agents.Strong]
		strongModel, model, err := a.metered(definition)
		if err != nil {
			return built, err
		}
		// 它出错或等太久时由前台的模型接手（照常按前台的用途记账）；和前台共用熔断：同一个模型服务
		strongOrFront := llm.NewFallbackChatModel(strongModel, definition.Title, frontModel, frontDefinition.Title, strongCooldown, a.logger)
		strong, err := a.agent(definition, spending.NewBudgetedChatModel(built.breaker.Guard(strongOrFront), a.guard, a.logger), nil, toolbox)
		if err != nil {
			return built, err
		}
		built.handoff = brain.Handoff{Agent: &strong, OnCorrection: correction, OnFrame: frames}
		a.logger.Info("代理：可以交给强模型接手", "agent", strong.Name, "model", model, "on_correction", correction, "on_frame", frames,
			"effort", s.StrongLLMEffort, "thinking", s.StrongLLMThinking)
	}

	if s.VisionExpert() {
		definition := a.catalog[agents.Vision]
		visionModel, model, err := a.metered(definition)
		if err != nil {
			return built, err
		}
		rules, err := vision.RulesFrom(definition)
		if err != nil {
			return built, err
		}
		// 它出错或等太久时，brain 退回把画面直接交给前台模型
		expert, err := vision.NewExpert(spending.NewBudgetedChatModel(visionModel, a.guard, a.logger), model, rules, expertSearch, a.logger)
		if err != nil {
			return built, err
		}
		built.expert = expert
		a.logger.Info("代理：看画面交给幕后专家，判断由前台转述", "agent", rules.Name, "model", model, "search", expertSearch != nil)
	}

	titleDefinition := a.catalog[agents.Title]
	titleModel, _, err := a.metered(titleDefinition)
	if err != nil {
		return built, err
	}
	title, err := a.agent(titleDefinition, spending.NewBudgetedChatModel(titleModel, a.guard, a.logger), chat.TitlePromptValues(), nil)
	if err != nil {
		return built, err
	}
	built.title = &title
	for _, kind := range []struct {
		name   string
		use    modelUse
		values map[string]any
		into   **brain.Agent
	}{{agents.Backstory, usedLive, backstory.PromptValues(), &built.backstory}, {agents.MemorySort, usedLive, memorybook.SortPromptValues(), &built.memorySort},
		{agents.MailCheck, usedForCheck, outgoingmail.ProofPromptValues(), &built.mailCheck}, {agents.MemoryCombine, usedLive, memorybook.CombinePromptValues(), &built.memoryMerge},
		{agents.MemoryImport, usedForImport, memoryimport.DraftPromptValues(), &built.memoryImport}, {agents.MemoryCompare, usedForImport, memoryimport.ComparePromptValues(), &built.memoryCheck}} {
		definition := a.catalog[kind.name]
		model, _, err := a.meteredAs(definition, kind.use)
		if err != nil {
			return built, err
		}
		agent, err := a.agent(definition, spending.NewBudgetedChatModel(model, a.guard, a.logger), kind.values, nil)
		if err != nil {
			return built, err
		}
		*kind.into = &agent
	}

	if s.ConversationSummary {
		for _, kind := range []struct {
			name   string
			values map[string]any
			into   **brain.Agent
		}{{agents.Summary, brain.SummaryPromptValues(), &built.summary}, {agents.SummaryTyped, brain.TypedSummaryPromptValues(), &built.summaryTyped},
			{agents.SummaryForget, brain.SummaryForgetPromptValues(), &built.summaryForget}} {
			definition := a.catalog[kind.name]
			if len(definition.Tools) > 0 { // 写摘要不调用工具箱里的：写了名单也不会生效，不如起不来
				return built, fmt.Errorf("代理 %s（%s）写摘要不用工具，tools 要留空：%v", definition.Name, definition.Source, definition.Tools)
			}
			summaryModel, _, err := a.metered(definition)
			if err != nil {
				return built, err
			}
			summary, err := a.agent(definition, spending.NewBudgetedChatModel(summaryModel, a.guard, a.logger), kind.values, nil)
			if err != nil {
				return built, err
			}
			*kind.into = &summary
		}
	}

	if s.CanRaiseMonthlyCap() {
		definition := a.catalog[agents.OverBudget]
		judgeModel, _, err := a.metered(definition)
		if err != nil {
			return built, err
		}
		// 不受额度管（否则上限到了就没法判断），按天限次数、照样记账
		judge, err := a.agent(definition, spending.NewDailyCallLimit(judgeModel, s.OverBudgetDailyCalls),
			brain.OverBudgetPromptValues(definition.Tools), toolbox)
		if err != nil {
			return built, err
		}
		built.overBudget = &judge
	}
	return built, nil
}

// researchAgents 按定义装配后台调查的代理：调查（research）一定有；审查（research_review）见 ResearchReviewed。
// 调查的轮数默认是定义的 max_steps，设了 HARO_RESEARCH_MAX_ROUNDS 时用它；审查用哪个模型、审一次多久默认按定义，
// 设了 HARO_RESEARCH_REVIEWER、HARO_RESEARCH_REVIEW_TIMEOUT 时用它们。工具名按 research 自己提供的查（不在会话和
// 工具箱里），正文里的工具名、上限由 research 填。模型不套额度（调查自己每一轮之前查）、不熔断（后台做，不急）。
func (a agentAssembly) researchAgents(limits research.Limits) (research.Agents, error) {
	reviewed := a.settings.ResearchReviewed()
	definition := a.catalog[agents.Research]
	model, investigatorModel, err := a.meteredForResearch(definition)
	if err != nil {
		return research.Agents{}, err
	}
	rounds := cmp.Or(a.settings.ResearchMaxRounds, definition.MaxSteps)
	investigator, err := a.agentChecked(definition, model, research.InvestigationPromptValues(definition.Tools, rounds, limits, reviewed),
		unknownNames(definition.Tools, research.InvestigationTools()))
	if err != nil {
		return research.Agents{}, err
	}
	investigator.MaxSteps = rounds
	built := research.Agents{Investigator: investigator}
	for _, kind := range []struct {
		name   string
		values map[string]any
		into   **brain.Agent
	}{{agents.ResearchCompare, research.ComparePromptValues(), &built.Comparer}, {agents.ResearchShare, research.SharePromptValues(), &built.Sharer}} {
		definition := a.catalog[kind.name]
		model, _, err := a.metered(definition)
		if err != nil {
			return research.Agents{}, err
		}
		agent, err := a.agentChecked(definition, spending.NewBudgetedChatModel(model, a.guard, a.logger), kind.values, nil)
		if err != nil {
			return research.Agents{}, err
		}
		*kind.into = &agent
	}
	reviewerModel := "（不审查）"
	if reviewed {
		definition := a.catalog[agents.ResearchReview]
		definition.Model = agents.TierBase // 审查用哪档只看 HARO_RESEARCH_REVIEWER（取值启动时查过）
		if a.settings.ResearchReviewer == config.ReviewerStrong {
			definition.Model = agents.TierStrong
		}
		definition.Timeout = cmp.Or(a.settings.ResearchReviewTimeout, definition.Timeout)
		model, id, err := a.meteredForResearch(definition)
		if err != nil {
			return research.Agents{}, err
		}
		reviewer, err := a.agentChecked(definition, model, research.ReviewPromptValues(definition.Tools),
			unknownNames(definition.Tools, research.ReviewTools()))
		if err != nil {
			return research.Agents{}, err
		}
		built.Reviewer, reviewerModel = &reviewer, id
	}
	a.logger.Info("代理：后台调查", "agent", investigator.Name, "model", investigatorModel, "max_rounds", rounds,
		"reviewer", reviewerModel, "effort", a.settings.ResearchEffort, "thinking", cmp.Or(a.settings.ResearchThinking, "（各用各的）"))
	return built, nil
}

// modelSearcher 是免费的搜索次数用完以后接着用的：模型自己的联网搜索、读网页，花费记在 purpose 上。用不了这种工具（不是 Claude 的接口）、
// 关掉了时为 nil。
func (a agentAssembly) modelSearcher(purpose spending.Purpose, outage *tools.SearchOutage) (*tools.ModelSearcher, error) {
	if !a.settings.OwnWebSearch() || a.claude == nil {
		return nil, nil
	}
	build := func(name string) (brain.Agent, error) {
		definition := a.catalog[name]
		definition.Purpose = string(purpose)
		model, _, err := a.meteredAs(definition, usedForWeb)
		if err != nil {
			return brain.Agent{}, err
		}
		return a.agent(definition, spending.NewBudgetedChatModel(model, a.guard, a.logger), tools.ModelSearchPromptValues(), nil)
	}
	search, err := build(agents.WebSearch)
	if err != nil {
		return nil, err
	}
	read, err := build(agents.WebRead)
	if err != nil {
		return nil, err
	}
	return tools.NewModelSearcher(search, read, outage, a.logger), nil
}

// webSearch 是一个用途的联网搜索和它的额度：平常用 free，今天免费的次数用完以后改用模型自己的（见 modelSearcher；没有就等第二天）。
func (a agentAssembly) webSearch(free webSearchService, purpose spending.Purpose, outage *tools.SearchOutage) (tools.WebSearcher, tools.SearchMeter, error) {
	meter := spending.NewSearchMeter(a.guard, a.ledger, a.pricing, purpose, free.Name())
	paid, err := a.modelSearcher(purpose, outage)
	if err != nil {
		return nil, nil, err
	}
	if paid == nil {
		return free, meter, nil
	}
	overflow := tools.NewOverflowSearch(free, meter, paid, cmp.Or(a.settings.ToolTimeout, brain.DefaultToolTimeout))
	return overflow, overflow, nil
}

// carefulResearch 是仔细的调查：便宜的模型查资料，难题那一档的模型写结论、核对（每次请求前都过难题那道门）。没配难题那一档时为 nil。
func (a agentAssembly) carefulResearch() (*research.Careful, error) {
	if !a.hard.Open() {
		return nil, nil
	}
	careful := research.Careful{Gate: a.hard, Limits: research.DefaultCarefulLimits}
	definition := a.catalog[agents.ResearchCareful]
	model, investigator, err := a.meteredForResearch(definition)
	if err != nil {
		return nil, err
	}
	if careful.Investigator, err = a.agentChecked(definition, model, research.CarefulPromptValues(definition.Tools, definition.MaxSteps, careful.Limits),
		unknownNames(definition.Tools, research.InvestigationTools())); err != nil {
		return nil, err
	}
	writer := a.catalog[agents.ResearchWriter]
	model, strong, err := a.meteredForResearch(writer)
	if err != nil {
		return nil, err
	}
	if careful.Writer, err = a.agentChecked(writer, a.hard.Model(model, a.logger), research.WriterPromptValues(writer.Tools),
		unknownNames(writer.Tools, research.WriterTools())); err != nil {
		return nil, err
	}
	review := a.catalog[agents.ResearchReview]
	review.Model, review.Timeout = agents.TierHard, max(review.Timeout, carefulReviewTimeout)
	if model, _, err = a.meteredForResearch(review); err != nil {
		return nil, err
	}
	if careful.Reviewer, err = a.agentChecked(review, a.hard.Model(model, a.logger), research.ReviewPromptValues(review.Tools),
		unknownNames(review.Tools, research.ReviewTools())); err != nil {
		return nil, err
	}
	a.logger.Info("代理：仔细的后台调查（只有管理员）", "investigator", investigator, "writer", strong, "max_rounds", careful.Investigator.MaxSteps,
		"max_searches", careful.Limits.MaxSearches, "timeout", careful.Limits.Timeout)
	return &careful, nil
}

// carefulReviewTimeout 是仔细的调查核对一次最多多久：来源多、模型想得久。定值
const carefulReviewTimeout = 3 * time.Minute

// agent 按定义组装一个代理：model 是已经套好额度（和熔断）的模型，正文按 values 填好；定义里的工具名都要是会话或工具箱提供的。
func (a agentAssembly) agent(definition agents.Definition, model brain.ChatModel, values map[string]any, toolbox brain.Toolbox) (brain.Agent, error) {
	return a.agentChecked(definition, model, values, brain.UnknownTools(definition.Tools, toolbox))
}

// agentChecked 同 agent；unknown 是定义的允许名单里认不出的工具名（不为空就起不来）。
func (a agentAssembly) agentChecked(definition agents.Definition, model brain.ChatModel, values map[string]any, unknown []string) (brain.Agent, error) {
	instructions, err := definition.RenderPrompt(values)
	if err != nil {
		return brain.Agent{}, err
	}
	if len(unknown) > 0 {
		return brain.Agent{}, fmt.Errorf("代理 %s（%s）的工具名不认识：%s", definition.Name, definition.Source, strings.Join(unknown, "、"))
	}
	return brain.Agent{Name: definition.Title, Model: model, Instructions: instructions, Tools: definition.Tools,
		MaxSteps: definition.MaxSteps, RepeatLimit: definition.RepeatLimit, RepeatWindow: definition.RepeatWindow,
		Timeout: definition.Timeout}, nil
}

// unknownNames 是 names 里不在 known 中的名字。
func unknownNames(names, known []string) []string {
	var unknown []string
	for _, name := range names {
		if !slices.Contains(known, name) {
			unknown = append(unknown, name)
		}
	}
	return unknown
}

// metered 是按定义接好的具体模型（模型档换成具体模型，按代理的用途记账；不查额度、不熔断），以及模型 ID（日志用）。
// 用在对话里等着回答的代理上：力度、等多久按各档的配置，base 档跟着 HARO_LLM_PROVIDER（本地或云端）。
func (a agentAssembly) metered(definition agents.Definition) (brain.ChatModel, string, error) {
	return a.meteredAs(definition, usedLive)
}

// meteredForResearch 同 metered，用在后台调查的代理上：只用云端模型（HARO_LLM_PROVIDER=local 时也是），力度用
// HARO_RESEARCH_EFFORT；在后台、不急：限流 / 服务端一时出错时让 SDK 重试 researchRetries 次，每次请求不另设期限
// （受调查自己的时限、审查的 timeout 管）。
func (a agentAssembly) meteredForResearch(definition agents.Definition) (brain.ChatModel, string, error) {
	return a.meteredAs(definition, usedInBackground)
}

// researchRetries 是后台调查的请求在限流、服务端一时出错、断线时让 SDK 重试几次。
const researchRetries = 2

// hardRetries 是难题那一档在限流、过载、断线时让 SDK 重试几次：没有别的模型替它答，值得多等几秒（都在等它开始响应的时限之内）。
const hardRetries = 2

// modelUse 是模型用在哪：决定等它多久、要不要重试。
type modelUse int

const (
	usedLive         modelUse = iota // 主人在等它说话
	usedTyped                        // 打字：屏幕上看得到它在想、随时能停，等得久一些
	usedInBackground                 // 后台调查（见 meteredForResearch）
	usedForWeb                       // 只为了联网搜一次、读一页（见 modelSearcher）：时限由代理的 timeout 管
	usedForCheck                     // 核对写好的邮件：主人在等，多等几秒比没核对过好；一共多久由它自己限（outgoingmail）
	usedForImport                    // 搬过来：一次写几千 token，主人看得到进度、能取消，不用抢那几秒
)

// importFirstToken 是搬过来时等它开始响应的上限：聊天的 4 秒是怕主人干等，这里慢一点也比没整理成好。定值
const importFirstToken = 30 * time.Second

// checkFirstToken 是核对邮件时等它开始响应的上限：限流、过载时留得出时间再试一次。定值
const checkFirstToken = 8 * time.Second

// meteredAs 是 metered、meteredForResearch 和打字用的前台共用的部分。
func (a agentAssembly) meteredAs(definition agents.Definition, use modelUse) (brain.ChatModel, string, error) {
	background := use == usedInBackground
	ownWeb := map[string]llm.WebTool{agents.WebSearch: llm.WebToolSearch, agents.WebRead: llm.WebToolFetch}[definition.Name]
	purpose, err := spending.ParsePurpose(definition.Purpose)
	if err != nil {
		return nil, "", fmt.Errorf("代理 %s（%s）：%w", definition.Name, definition.Source, err)
	}
	s := a.settings
	maxTokens := cmp.Or(definition.MaxOutputTokens, s.CloudMaxTokens)
	logger := a.logger.With("agent", definition.Title)
	var spec cloudModelSpec
	switch {
	case definition.Model == agents.TierStrong:
		if s.StrongLLMModel == "" {
			return nil, "", fmt.Errorf("代理 %s 用更强的模型，但没设 HARO_STRONG_LLM_MODEL", definition.Name)
		}
		maxTokens = cmp.Or(definition.MaxOutputTokens, s.StrongLLMMaxTokens) // 它开着思考时思考也算在里面，比聊天的上限大
		spec = cloudModelSpec{model: s.StrongLLMModel, maxTokens: maxTokens, effort: s.StrongLLMEffort,
			thinking: s.StrongLLMThinking, firstTokenTimeout: s.StrongLLMTimeout, requestTimeout: s.RequestTimeout}
		if definition.Name == agents.Strong { // 主人在等它开口
			spec.firstOutputTimeout = s.StrongLLMOutputTimeout
		}
	case definition.Model == agents.TierHard:
		spec = cloudModelSpec{model: s.HardLLMModel, maxTokens: cmp.Or(definition.MaxOutputTokens, s.HardLLMMaxTokens), effort: s.HardLLMEffort,
			thinking: llm.ThinkingAdaptive, cacheTTL: s.HardLLMCacheTTL, firstTokenTimeout: s.HardLLMTimeout,
			firstOutputTimeout: s.HardLLMOutputTimeout, requestTimeout: s.HardLLMRequestTimeout, retries: hardRetries}
		if definition.Name == agents.Hard { // 直接回答主人的：出处标到每一句。平常的那档不开（见 docs/architecture.md「回答的出处」）
			spec.citable = tools.CitableResults
		}
	case s.LLMProvider == config.LLMLocal && !background && ownWeb == "": // base 档、本地模型
		local, err := llm.NewOllamaChatModel(s.OllamaURL, s.Model, maxTokens, localModelOptions(s, a.client))
		if err != nil {
			return nil, "", err
		}
		// 每个具体模型都记账（本地模型在价格表里标了不花钱，照样记 token）
		return spending.NewMeteredChatModel(llm.WithRequestTelemetry(local, llm.ProviderOllama, s.Model), s.Model, purpose,
			a.pricing, a.ledger, logger), s.Model, nil
	default: // base 档、云端模型
		spec = cloudModelSpec{model: s.CloudLLMModel, maxTokens: maxTokens, effort: s.CloudLLMEffort,
			thinking: s.CloudLLMThinking, cacheTTL: s.CloudLLMCacheTTL, firstTokenTimeout: s.CloudLLMTimeout,
			requestTimeout: s.RequestTimeout}
		if use == usedTyped { // 长文要写几分钟；家里说话的写不了那么长，卡住时早点停
			spec.requestTimeout = max(s.RequestTimeout, s.CloudLLMRequestTimeout)
		}
		if definition.Name == agents.Front {
			if spec.firstOutputTimeout = s.CloudLLMOutputTimeout; use == usedTyped {
				spec.firstOutputTimeout = max(s.CloudLLMOutputTimeout, s.CloudLLMTypedOutputTimeout)
			}
		}
	}
	if use == usedForWeb { // 照抄搜到的内容，不用使劲想；每次的开头都不一样，不值得写缓存一小时
		spec.web, spec.effort, spec.cacheTTL, spec.firstTokenTimeout, spec.requestTimeout = ownWeb, "low", "", 0, 0
	}
	if use == usedForCheck {
		spec.firstTokenTimeout, spec.retries = max(spec.firstTokenTimeout, checkFirstToken), 1
	}
	if use == usedForImport {
		spec.firstTokenTimeout, spec.requestTimeout, spec.retries = importFirstToken, max(s.RequestTimeout, s.CloudLLMRequestTimeout), researchRetries
	}
	if definition.NoThinking && spec.thinking == llm.ThinkingAdaptive {
		spec.thinking = llm.ThinkingDisabled
	}
	if background && definition.Model == agents.TierHard { // 力度、输出上限照难题那一档的，思考关不掉
		spec.retries, spec.firstTokenTimeout, spec.firstOutputTimeout, spec.requestTimeout, spec.cacheTTL = researchRetries, 0, 0, 0, ""
	} else if background {
		spec.effort, spec.retries, spec.firstTokenTimeout, spec.firstOutputTimeout, spec.requestTimeout = s.ResearchEffort, researchRetries, 0, 0, 0
		spec.cacheTTL = "" // 一步接一步地请求：5 分钟的缓存就够，1 小时的写缓存贵
		spec.thinking = cmp.Or(s.ResearchThinking, spec.thinking)
		spec.maxTokens = cmp.Or(s.ResearchMaxOutputTokens, spec.maxTokens)
	}
	return spending.NewMeteredChatModel(newCloudChatModel(s, a.claude, spec, a.client), spec.model, purpose, a.pricing, a.ledger, logger),
		spec.model, nil
}

// checkModelSettings 启动后在后台核对一次：前台、更强的模型、难题那一档收不收现在的设置（名字、思考的写法）。不收的话每次请求都会失败，
// 更强的模型还会一直由前台悄悄顶替，听不出来，所以在日志里报错；难题那一档不收时关掉它（选它的人会被告知），别的照常。只数 token，不花钱；一时连不上的不在这里报（就绪检查管）。
func (a agentAssembly) checkModelSettings(ctx context.Context) {
	s := a.settings
	if s.CloudLLMAPI != config.CloudAPIAnthropic {
		return // OpenAI 兼容的接口没有不花钱的核对办法
	}
	specs := map[string]cloudModelSpec{}
	if s.UsesCloudLLM() {
		specs["前台"] = cloudModelSpec{model: s.CloudLLMModel, thinking: s.CloudLLMThinking}
	}
	if s.StrongLLMModel != "" {
		specs["更强的模型"] = cloudModelSpec{model: s.StrongLLMModel, thinking: s.StrongLLMThinking}
	}
	const hardName = "难题"
	if a.hard.Open() {
		specs[hardName] = cloudModelSpec{model: s.HardLLMModel, thinking: llm.ThinkingAdaptive}
	}
	for name, spec := range specs {
		checkCtx, cancel := context.WithTimeout(ctx, readinessTimeout)
		err := llm.NewAnthropicChatModel(llm.AnthropicOptions{API: a.claude, Model: spec.model, Thinking: spec.thinking}).CheckSettings(checkCtx)
		cancel()
		if errors.Is(err, brain.ErrRequestRejected) || errors.Is(err, llm.ErrModelNotFound) {
			a.logger.Error("模型不收现在的设置：用到它的每次请求都会失败，改配置", "use", name, "model", spec.model, "thinking", spec.thinking, "err", err)
			if name == hardName {
				a.hard.Close()
				a.logger.Error("难题这一档关掉了：改好设置后重启才会再开", "model", spec.model)
			}
		}
	}
}

// localModelOptions 是本地模型（ollama）的请求参数：等它开始回答按本地的上限（冷启动要先载入模型），不按云端的。
func localModelOptions(s config.ServerSettings, client *http.Client) llm.OpenAIOptions {
	return llm.OpenAIOptions{HTTPClient: client, FirstTokenTimeout: s.LocalLLMTimeout, RequestTimeout: s.RequestTimeout}
}
