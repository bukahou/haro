package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/agents"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/appserver"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brainserver"
	"github.com/bukahou/haro/internal/briefing"
	"github.com/bukahou/haro/internal/buildinfo"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/embedding"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/graceful"
	"github.com/bukahou/haro/internal/household"
	"github.com/bukahou/haro/internal/ledgercare"
	"github.com/bukahou/haro/internal/llm"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorybook"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/profile"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/readiness"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/servicealerts"
	"github.com/bukahou/haro/internal/speech"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/telemetry"
	"github.com/bukahou/haro/internal/terminaltools"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/tools"
	"github.com/bukahou/haro/internal/vision"
	"github.com/bukahou/haro/internal/watches"
	"github.com/bukahou/haro/internal/weather"
)

// 服务端按部件装配：外部服务与费用 → 工具 → 大脑 → 对外服务。每一步把关停时要收尾的事登记进 shutdownSteps。

// shutdownSteps 是关停时要依次收尾的事：后开的先关（和 defer 一样）。
type shutdownSteps []shutdownStep

// shutdownStep 是关停时的一步：name 是日志里写的名字。
type shutdownStep struct {
	name string
	run  func() error
}

func (s *shutdownSteps) add(name string, step func() error) {
	*s = append(*s, shutdownStep{name: name, run: step})
}

// background 在后台跑 loop（它随服务端的 ctx 停），并登记一步：关停时等它停下，之后才关它要用的库。
func (s *shutdownSteps) background(name string, loop func()) {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		loop()
	}()
	s.add(name, func() error { <-stopped; return nil })
}

// 收尾的期限：每一步最多 shutdownStepLimit，全部加起来最多 shutdownStepsLimit（到了之后剩下的每步只给 shutdownLastChance，
// 关库平常几毫秒）。加上停止接新连接、会话收尾的 7 秒，比 k8s 的宽限期 30 秒短。
const (
	shutdownStepLimit  = 4 * time.Second
	shutdownStepsLimit = 15 * time.Second
	shutdownLastChance = 200 * time.Millisecond
)

// run 依次收尾；出了错的、到期限还没做完的各步不吞掉，最后合成一行警告（数据库的 WAL 没合并、遥测没发出去之类：
// 数据还在，但要留痕）。接收者是指针：`defer steps.run(logger)` 写在登记之前也看得到后来登记的
// （接收者是值的话，执行到 defer 那一行就把空的清单拷走了，一步都不做）。
func (s *shutdownSteps) run(logger *slog.Logger) {
	started := time.Now()
	var problems []error
	for i := len(*s) - 1; i >= 0; i-- {
		step := (*s)[i]
		limit := max(min(shutdownStepLimit, shutdownStepsLimit-time.Since(started)), shutdownLastChance)
		done := make(chan error, 1)
		go func() { done <- step.run() }()
		select {
		case err := <-done:
			if err != nil {
				problems = append(problems, fmt.Errorf("%s：%w", step.name, err))
			}
		case <-time.After(limit):
			problems = append(problems, fmt.Errorf("%s：%v 内没做完，照样往下关", step.name, limit))
		}
	}
	elapsed := time.Since(started).Round(time.Millisecond)
	if len(problems) > 0 {
		logger.Warn("关停时有几步没做好", "steps", len(problems), "elapsed", elapsed, "err", errors.Join(problems...))
		return
	}
	logger.Info("收尾都做完了", "steps", len(*s), "elapsed", elapsed)
}

// startTelemetry 开启遥测；关停的最后一步在期限内（telemetry.ShutdownTimeout）把还没发出的发出去，采集器连不上时不卡住退出。
func startTelemetry(ctx context.Context, settings config.ServerSettings, shutdown *shutdownSteps) error {
	shutdownTelemetry, err := telemetry.Setup(ctx, telemetry.ServiceServer, settings.OTLPEndpoint)
	if err != nil {
		return err
	}
	shutdown.add("遥测", shutdownTelemetry)
	return nil
}

// services 是服务端连着的外部服务，以及费用的账本、额度、单价。
type services struct {
	httpClient *http.Client // 普通请求（带总超时）
	modelHTTP  *http.Client // 模型的流式请求（不带总超时：各用途按自己的期限）
	claude     *llm.ClaudeAPI
	synthesis  brain.SpeechSynthesizer
	streaming  brain.StreamingRecognizer
	ledger     spending.Ledger
	guard      *spending.Guard
	hard       *spending.HardTier // 难题那一档的门；没配、没有价时是关着的
	pricing    spending.Pricing
	rates      money.Converter // 参考汇率（花费上限、记账的汇总共用）
	// conversations 是对话库（没设 HARO_CONVERSATIONS_DB 时为 nil：对话只在内存里）：大脑存对话，长期记忆从完整记录里按意思找
	conversations *conversationstore.SQLiteStore
	embedder      *embedding.Client // 嵌入服务（没设 HARO_EMBEDDING_URL 时为 nil：长期记忆不按意思找）
	accounts      appAccounts       // App 接口的账号库和管理员（没开时为空）
	cleanupHold   time.Duration     // 启动后多久才开始按时间清理（系统时间看着不对时不为 0）
	removed       *retention.Window // 删掉的对话、日程、记忆、背景留多久再彻底删
	removedTodos  *retention.Window // 删掉的要办的留多久再彻底删：留得一样久，第一次彻底删之前自己等自己的
}

// connectServices 准备外部服务（语音合成、识别、模型的客户端）和费用的刹车：先有刹车，再接搜索、后台调查。
func connectServices(ctx context.Context, settings config.ServerSettings, logger *slog.Logger, shutdown *shutdownSteps) (services, error) {
	deps := services{httpClient: &http.Client{Timeout: settings.RequestTimeout},
		// 模型的流式请求不用带总超时的客户端：客户端的总超时连读流也算在内，各用途要的长短不同 ⇒
		// 每个模型按用途给请求设期限（cloudModelSpec.requestTimeout；调查受它自己的总时限管）
		modelHTTP: &http.Client{}}
	// Claude 的客户端全进程只建一个，所有用途共用（见 llm.ClaudeAPI：多一个客户端 / HTTP 客户端就多一份令牌缓存，
	// 集群令牌只能换一次 ⇒ 互相把令牌用掉）。不用 Claude 时为 nil
	var err error
	if deps.claude, err = newClaudeAPI(settings, deps.modelHTTP); err != nil {
		return deps, err
	}
	if _, err := llm.ParseToolCallIDStyle(settings.CloudLLMToolCallIDs); err != nil {
		return deps, fmt.Errorf("HARO_CLOUD_LLM_TOOL_CALL_IDS: %w", err)
	}
	synthesizer, err := buildSynthesizer(settings, deps.httpClient, logger)
	if err != nil {
		return deps, err
	}
	deps.synthesis = speech.NewGuardedSynthesizer(synthesizer, speech.DefaultGuardTiming, logger)
	deps.streaming = speech.NewRealtimeTranscriptionClient(settings.ASRURL)
	logger.Info("语音识别：haro-asr", "url", settings.ASRURL)

	ledger, err := spending.OpenLedger(ctx, settings.UsageDB)
	if err != nil {
		return deps, err
	}
	// 最外层按 ctx 里标的人记上账号（写不进、留着补写的那笔也带着）；没开 App 的接口时只有管理员的人，都记成管理员的
	deps.ledger = spending.WithAttribution(spending.WithBookkeeping(ledger, logger), accounts.BillingAccountOf)
	shutdown.add("用量账本", deps.ledger.Close)
	if settings.UsageDB == "" {
		logger.Warn("没设 HARO_USAGE_DB：用量只记在内存里，服务端重启后额度重新计算")
	}
	// 汇率、模型单价要连外网：同时拉（外网连得上却不回答时，一个接一个等要一分钟，启动探针等不了那么久）
	var rates money.Converter
	var fetching errgroup.Group
	fetching.Go(func() (err error) {
		rates, err = exchangeRates(ctx, settings, deps.httpClient, logger)
		return err
	})
	fetching.Go(func() (err error) {
		deps.pricing, err = loadPricing(ctx, settings, deps.httpClient, logger)
		return err
	})
	if err := fetching.Wait(); err != nil {
		return deps, err
	}
	currency := settings.Currency()
	limits := spending.Limits{Currency: currency, ResearchDaily: money.Of(settings.ResearchDailyCap, currency), WatchDaily: money.Of(settings.WatchDailyCap, currency),
		Monthly: money.Of(settings.MonthlyCap, currency), SearchDailyCredits: settings.SearchDailyCredits,
		WarnRatio: spending.DefaultWarnRatio, MonthlyRaise: money.Of(settings.MonthlyRaise, currency)}
	if settings.HardLLMModel != "" {
		limits.HardMonthly = money.Of(settings.HardMonthlyCap, currency)
	}
	deps.guard, deps.rates = spending.NewGuard(deps.ledger, limits, rates, logger), rates
	deps.hard = spending.NewHardTier(deps.guard, settings.HardLLMModel != "" && deps.pricing.Knows(settings.HardLLMModel))
	logger.Info("费用上限（默认货币；账本按原始币种记，判断时按参考汇率换算）", "currency", currency,
		"research_daily", limits.ResearchDaily.String(), "watch_daily", limits.WatchDaily.String(), "monthly", limits.Monthly.String(), "hard_monthly", limits.HardMonthly.String(), "search_daily_credits", settings.SearchDailyCredits)
	if deps.conversations, err = openConversationStore(ctx, settings, shutdown); err != nil {
		return deps, err
	}
	if settings.EmbeddingURL != "" {
		deps.embedder = embedding.NewClient(embedding.Options{BaseURL: settings.EmbeddingURL, Model: settings.EmbeddingModel,
			APIKey: settings.EmbeddingAPIKey, QueryPrefix: settings.EmbeddingQueryPrefix, DocumentPrefix: settings.EmbeddingDocumentPrefix})
		logger.Info("长期记忆按意思找：嵌入服务", "url", settings.EmbeddingURL, "model", settings.EmbeddingModel)
	} else {
		logger.Warn("没设 HARO_EMBEDDING_URL：长期记忆不按意思找（照样能记、列、忘、恢复；查只给最近记的，以前的对话查不了）")
	}
	return deps, nil
}

// tooling 是工具，以及每轮补充给模型的情况说明、给终端的提示。
type tooling struct {
	toolbox       brain.Toolbox            // 没开工具时为 nil
	briefers      []brain.Briefer          // 每轮补充给模型的即时情况：现在几号几点、额度提醒、主人家大致在哪、任务板
	notices       *brain.NoticeHub         // 给终端的提示（后台调查查完了让终端响一声）和服务端自己开口（到点的提醒）
	expertSearch  vision.Search            // 看画面的专家联网查：和主对话的快查同一套搜索与额度；不能查时为 nil
	memory        *memory.Keeper           // 长期记忆（App 的概览数条数）；没开那组工具时为 nil
	memoryImports notes.ImportStore        // 搬过来的草稿，和记事在同一个库
	memoryBook    *memorybook.Book         // 「haro 记得的」那一页；没开那组工具、没设对话库时为 nil
	research      *research.Runner         // 后台调查（App 的概览数进行中的）；没开时为 nil
	household     *household.Service       // 每个账号的主人资料、家的位置、节假日（大脑、天气、App 都从这里取）
	places        *weather.OpenMeteoClient // 搜地名（App 设家的位置用）；天气那组工具关着时为 nil
	calendar      *calendar.Service        // 日历；提醒那组工具关着时为 nil
	todos         *todos.Service           // 要办的；提醒那组工具关着时为 nil
	watches       *watches.Service         // 盯着的；那组工具关着时为 nil
	reminders     *reminders.Scheduler     // 提醒的调度；提醒那组工具关着时为 nil
	reach         *outreach.Service        // 走哪条路去找主人：提醒、催、调查查完了都经它
	preferences   *outreach.Settings       // 每个账号怎么找他（安静时段、每一类走哪条路）
	connectors    *connectors.Service      // 每个人自己接的外部服务；没开时为 nil
	mail          *outgoingmail.Service    // 起草过、发过的邮件；连接器没开时为 nil。替不替主人发另看 sendsMail
	sendsMail     bool                     // 给不给起草的工具、App 里发的接口（HARO_CONNECTOR_GMAIL_SEND）
	expenses      *expenses.Service        // 记账（App 交小票、语音记账）；没设 HARO_EXPENSES_DB 时为 nil
	ledgerCare    *ledgercare.Service      // 记账替主人操心的那几件事；没开记账、没有账号库时为 nil
	services      *servicealerts.Service   // 集群里的服务说的事；没开那个入口（HARO_NOTIFY_LISTEN）时为 nil
	// closed 是库打不开、单独关掉的几块（上面对应的那个字段是 nil）
	closed []appapi.UnavailableFeature
	// briefings 是早晚的简报；没有账号库、提醒那组工具关着时为 nil
	briefings *briefing.Service
	// personData 是按人存数据的地方（彻底删账号时逐个删）：每建好一处就登记在这里（App 的接口那边再加对话）
	personData []accounts.NamedData
}

// buildTooling 准备工具：自研工具内置（长期记忆（记事已并进来）、提醒直接连数据库；天气；联网搜索与后台调查），MCP 只接第三方（现在还没有）。
// catalog 是代理定义（后台调查的代理按它装配）。
func buildTooling(ctx context.Context, settings config.ServerSettings, catalog agents.Catalog, deps services, logger *slog.Logger,
	shutdown *shutdownSteps) (tooling, error) {
	kit := tooling{briefers: []brain.Briefer{brain.ClockBriefer{}, deps.guard}, notices: brain.NewNoticeHub()}
	kit.notices.UseAccounts(accounts.BillingAccountOf) // 提醒、提示音只送到本人所在账号的终端
	defaults := household.Defaults{Holidays: settings.Holidays}
	if settings.ProfileDir != "" { // 主人资料文件：管理员账号没在 App 里改过时用它，改了文件下一轮就生效
		defaults.Profiles = profile.OpenDir(settings.ProfileDir, logger)
		householdRunes, people := defaults.Profiles.Summary()
		logger.Info("主人资料文件", "dir", settings.ProfileDir, "household_runes", householdRunes, "people", people)
	}
	var weatherHTTP *http.Client
	if settings.ToolGroupOn(config.ToolGroupWeather) {
		weatherHTTP = weather.NewHTTPClient() // 连接等得短：连不上就早点交给备用
		defaults.Home = weatherHome(ctx, settings, weatherHTTP, logger)
	}
	var err error
	if kit.household, err = household.Open(ctx, householdStore(deps.accounts), deps.accounts.household(), defaults, logger); err != nil {
		return kit, err
	}
	if settings.Holidays != "" {
		logger.Info("节假日：今天、明天是节假日时告诉模型（没在 App 里设过的管理员账号用这个国家）", "country", settings.Holidays)
	}
	if err := openOutreach(ctx, settings, deps, &kit, logger, shutdown); err != nil {
		return kit, err
	}
	kit.briefers = append(kit.briefers, brain.BriefLines(kit.household.HolidayNote)) // 不是工具：关掉工具时照样有
	var builtins []tools.Builtin                                                     // 内置工具按组开（HARO_TOOLS，不设 = 全开）
	if settings.ToolGroupOn(config.ToolGroupMemory) {
		household := func(person string) bool { // 管理员家的人（别的账号的人带着账号编号；到家里来的访客不算）
			return accounts.BillingAccountOf(person) == "" && person != brain.VisitorPerson
		}
		store, err := notes.Open(ctx, settings.NotesDB, notes.WithHousehold(household), notes.WithRetention(deps.removed))
		if err != nil {
			return kit, err
		}
		shutdown.add("记事库", store.Close)
		kit.personData = append(kit.personData, accounts.NamedData{Name: dataMemory, Data: store})
		keeper, stopMemory := startMemory(ctx, settings, store, deps, logger)
		kit.memory, kit.memoryImports = keeper, store
		shutdown.add("长期记忆", stopMemory)
		var page tools.MemoryPage
		if deps.conversations != nil {
			kit.memoryBook = memorybook.NewBook(memorybook.Options{Notes: keeper, Conversations: deps.conversations, Retention: deps.removed, Logger: logger})
			page = kit.memoryBook // 背景记录、后台的整理等代理装配好了再接上（assembleBrain）
		}
		builtins = append(builtins, tools.MemoryTools(keeper, page, time.Local, logger))
		kit.briefers = append(kit.briefers, keeper) // 常驻记忆：每轮附在情况说明里
	}
	if settings.ToolGroupOn(config.ToolGroupReminders) {
		kept, err := startReminders(ctx, settings, deps, kit.notices, kit.reach, kit.preferences, logger)
		if err != nil {
			return kit, err
		}
		shutdown.add("提醒", kept.stop)
		kit.calendar, kit.todos, kit.reminders = kept.calendar, kept.todos, kept.scheduler
		kit.personData = append(kit.personData, accounts.NamedData{Name: dataReminders, Data: kept.scheduler},
			accounts.NamedData{Name: dataCalendar, Data: kept.calendar}, accounts.NamedData{Name: dataTodos, Data: kept.todos})
		// 语音的提醒工具接在日历上：定提醒同时建日程（App 里看得到）；「查日程」给模型
		builtins = append(builtins, tools.ReminderTools(calendar.ReminderDesk{Calendar: kept.calendar, Scheduler: kept.scheduler}, logger),
			tools.CalendarTools(kept.calendar, kept.scheduler.Location(), logger),
			tools.TodoTools(kept.todos, kept.todos.NagClocks(quietHours(settings)), logger))
		kit.briefers = append(kit.briefers, kept.scheduler, kit.reach, kept.todos) // 错过的提醒、一直没人应的要紧提醒（主人下次开口时告诉他）；今天到期、过期没办的
	}
	var forecaster weather.Forecaster                  // 没开天气时为 nil
	if settings.ToolGroupOn(config.ToolGroupWeather) { // 天气：Open-Meteo 为主（备用按 HARO_WEATHER_BACKUP）；都不用密钥
		openMeteo := weather.NewOpenMeteoClient(settings.WeatherForecastURL, settings.WeatherGeocodingURL, weatherHTTP)
		kit.places = openMeteo
		forecaster = weatherForecaster(ctx, settings, openMeteo, defaults.Home, weatherHTTP, logger)
		// 家按这一轮说话的人所在的账号取（kit.household）
		builtins = append(builtins, tools.WeatherTools(openMeteo, forecaster, kit.household, settings.WeatherGeocodingLanguage, logger))
		kit.briefers = append(kit.briefers, brain.BriefLines(weather.LocationNote{Home: kit.household}.Brief)) // 每轮告诉模型主人家大致在哪（城市级）
	}
	// 联网搜索服务：设了密钥就有。前台的搜索工具、后台调查各是一组；看画面的专家查资料也用它（不算前台的工具组）
	var topics watches.Searcher // 盯话题用的联网搜索；没开时为 nil
	if free := connectWebSearch(settings, deps.httpClient, logger); free != nil {
		shutdown.add("联网搜索", free.Close)
		assembly, outage := newAgentAssembly(settings, catalog, deps, logger), &tools.SearchOutage{}
		searcher, meter, err := assembly.webSearch(free, spending.PurposeSearch, outage)
		if err != nil {
			return kit, err
		}
		kit.expertSearch = func(ctx context.Context, query string) (string, error) {
			return tools.QuickSearch(ctx, searcher, meter, query, logger)
		}
		if settings.ToolGroupOn(config.ToolGroupWatches) { // 单独一套：花的算在盯着的上面
			watchSearcher, watchMeter, err := assembly.webSearch(free, spending.PurposeWatch, outage)
			if err != nil {
				return kit, err
			}
			topics = topicSearch{searcher: watchSearcher, meter: watchMeter}
		}
		if settings.ToolGroupOn(config.ToolGroupSearch) {
			builtins = append(builtins, tools.WebSearchTools(searcher, meter, logger))
		}
		if settings.ResearchesWithCloud() {
			runner, closeRunner, err := startResearch(ctx, settings, assembly, free, outage, logger)
			if err := kit.closeIfUnreadable(appapi.UnavailableFeatureResearch, err, logger); err != nil {
				return kit, err
			}
			if runner == nil {
				kit.personData = append(kit.personData, accounts.NamedData{Name: dataResearch, Data: closedData{appapi.UnavailableFeatureResearch}})
			} else {
				kit.research = runner
				kit.personData = append(kit.personData, accounts.NamedData{Name: dataResearch, Data: runner})
				shutdown.add("后台调查", closeRunner)
				builtins = append(builtins, tools.ResearchTools(runner, kit.reach))
				kit.briefers = append(kit.briefers, runner)
				if err := tellWhenResearched(settings, runner, kit.reach); err != nil {
					return kit, err
				}
			}
		}
	}
	personal := map[string]tools.Personalizer{} // 说明要按人补一段的工具
	if kit.todos != nil {
		usual := kit.todos.NagClocks(quietHours(settings))
		personal[tools.AddTodoTool] = tools.TodoNagNote(usual, func(person string) []time.Duration { return kit.todos.NagClocks(kit.preferences.Of(person)) })
	}
	// 记账：App 交小票、语音记账共用（配置校验保证了有存原图的目录）
	if settings.ExpensesDB != "" {
		service, err := openExpenses(ctx, settings, catalog, deps, logger, shutdown)
		if err := kit.closeIfUnreadable(appapi.UnavailableFeatureExpenses, err, logger); err != nil {
			return kit, err
		}
		kit.expenses = service
		if service == nil {
			kit.personData = append(kit.personData, accounts.NamedData{Name: dataExpenses, Data: closedData{appapi.UnavailableFeatureExpenses}})
		} else {
			kit.personData = append(kit.personData, accounts.NamedData{Name: dataExpenses, Data: service})
		}
		if err := openLedgerCare(ctx, settings, deps, &kit, logger, shutdown); err != nil {
			return kit, err
		}
		if service != nil && settings.ToolGroupOn(config.ToolGroupExpenses) {
			cash := tools.ExpenseMoney{CurrencyOf: personCurrency{accounts: deps.accounts.store, fallback: settings.Currency()}.of, Rates: deps.rates}
			pictures, err := conversationPictures(settings, deps.conversations)
			if err != nil {
				return kit, err
			}
			builtins = append(builtins, tools.ExpenseTools(service, pictures, cash, time.Local, logger), tools.FixedCostTools(service, cash, time.Local, time.Now, kit.ledgerCare.Wake, logger))
			note := tools.ExpenseCategoryNote(service) // 这个人自己加的分类
			for _, name := range []string{tools.AddExpenseTool, tools.FindExpensesTool, tools.UpdateExpenseTool, tools.AddFixedCostTool, tools.ChangeFixedCostTool} {
				personal[name] = note
			}
			if pictures != nil {
				personal[tools.FileReceiptTool] = note
			}
		}
	}
	if err := openBriefings(ctx, settings, deps, &kit, forecaster, logger, shutdown); err != nil {
		return kit, err
	}
	if settings.ToolGroupOn(config.ToolGroupWatches) {
		if err := openWatches(ctx, settings, newAgentAssembly(settings, catalog, deps, logger), deps, &kit, forecaster, topics, logger, shutdown); err != nil {
			return kit, err
		}
		var places tools.PlaceFinder // 没开天气时是 nil 接口
		if kit.places != nil {
			places = kit.places
		}
		builtins = append(builtins, tools.WatchTools(kit.watches, places, settings.WeatherGeocodingLanguage, time.Local, logger))
	}
	if deps.accounts.store != nil && (kit.todos != nil || kit.research != nil || kit.watches != nil) { // 没有账号库的改了没处存；一样会来找他的都没开，也不用给
		var ringing tools.RingingReminders
		if kit.reminders != nil {
			ringing = kit.reminders
		}
		builtins = append(builtins, tools.OutreachTools(kit.preferences, ringing, time.Now, logger))
	}
	if err := openServiceAlerts(ctx, settings, deps, &kit, logger, shutdown); err != nil {
		return kit, err
	}
	if kit.services != nil {
		builtins = append(builtins, tools.ServiceAlertTools(kit.services, time.Local, logger))
	}
	if err := openMail(ctx, settings, &kit, logger); err != nil {
		return kit, err
	}
	if kit.sendsMail {
		builtins = append(builtins, tools.MailTools(kit.mail, time.Local, logger))
	}
	if sources := kit.changeSources(settings); len(sources) > 0 {
		builtins = append(builtins, tools.ChangeTools(changes.NewBook(sources...), time.Local, logger))
	}
	if len(builtins) == 0 {
		logger.Info("工具：内置的一组都没开")
	} else {
		box, err := tools.NewToolbox(ctx, logger, builtins...)
		if err != nil {
			return kit, err
		}
		shutdown.add("工具箱", func() error { box.Close(); return nil })
		for tool, describe := range personal {
			if err := box.Personalize(tool, describe); err != nil {
				return kit, err
			}
		}
		if kit.sendsMail {
			if err := offerMail(box, &kit); err != nil {
				return kit, err
			}
		}
		if kit.services != nil { // 集群的事只有管理员本人看得到
			if err := box.OfferOnlyTo(tools.ListServiceAlertsTool, func(person string) bool { return person == deps.accounts.admin.OwnerPerson }); err != nil {
				return kit, err
			}
		}
		kit.toolbox = box
	}
	if err := openConnectors(ctx, settings, deps, &kit, logger, shutdown); err != nil {
		return kit, err
	}
	if kit.mail != nil { // 关停时先等正在发的发完，再关连接器
		shutdown.add("发邮件", kit.mail.Close)
		shutdown.background("清没发出去的邮件", func() { heldFor(ctx, deps.cleanupHold, func() { kit.mail.Run(ctx) }) })
	}
	return kit, nil
}

// quietHours 是服务端默认的安静时段，按服务端的时区（和日程、提醒同一个）。
func quietHours(settings config.ServerSettings) quiethours.Hours {
	return quiethours.Hours{Start: time.Duration(settings.QuietHours.Start), End: time.Duration(settings.QuietHours.End), Location: time.Local}
}

// changeSources 是对话里动得了的、有改动记录的几块（那组工具没开、库打不开单独关掉的不在里面）。
func (kit tooling) changeSources(settings config.ServerSettings) []changes.Source {
	if !settings.ToolGroupOn(config.ToolGroupExpenses) { // 记账给 App 用时，这组工具可以关着
		kit.expenses = nil
	}
	return kit.appChangeSources()
}

// appChangeSources 是 App 的接口看得到、撤得了的几块（库打不开单独关掉的不在里面）。
func (kit tooling) appChangeSources() []changes.Source {
	var sources []changes.Source
	if kit.calendar != nil {
		sources = append(sources, kit.calendar)
	}
	if kit.todos != nil {
		sources = append(sources, kit.todos)
	}
	if kit.watches != nil {
		sources = append(sources, kit.watches)
	}
	if kit.memory != nil {
		sources = append(sources, kit.memory)
	}
	if kit.expenses != nil {
		sources = append(sources, kit.expenses)
	}
	return sources
}

// openConnectors 打开连接器（设了 HARO_CONNECTOR_KEY 才开）：每个人在 App、网页上自己接的外部服务。
// 工具名不能和自带的、会话自己的撞（连接器的工具名带前缀，撞了的不提供）。
func openConnectors(ctx context.Context, settings config.ServerSettings, deps services, kit *tooling, logger *slog.Logger,
	shutdown *shutdownSteps) error {
	if !settings.ConnectorsEnabled() {
		logger.Info("连接器：没设 HARO_CONNECTOR_KEY，不开")
		return nil
	}
	reserved := brain.SessionToolNames()
	if kit.toolbox != nil {
		for _, spec := range kit.toolbox.Specs() {
			reserved = append(reserved, spec.Name)
		}
		if kit.sendsMail { // 只给一部分人的，不在上面那份清单里
			reserved = append(reserved, tools.MailToolNames...)
		}
		if kit.services != nil {
			reserved = append(reserved, tools.ListServiceAlertsTool)
		}
	}
	public := strings.TrimRight(settings.AppPublicURL, "/")
	credentials := map[string]connectors.Credentials{}
	if settings.ConnectorGmailClientID != "" {
		credentials["gmail"] = connectors.Credentials{ClientID: settings.ConnectorGmailClientID, ClientSecret: settings.ConnectorGmailClientSecret}
	}
	service, err := connectors.Open(ctx, connectors.Options{DB: settings.ConnectorsDB, Key: settings.ConnectorKeyBytes(),
		CallbackURL: public + appserver.ConnectorCallbackPath, ClientMetadataURL: public + appserver.ConnectorMetadataPath,
		ClientURI: settings.AppWebURL, Credentials: credentials, Sending: settings.SendsMail(), Client: deps.httpClient, Reserved: reserved,
		Logger: logger.With("component", "connectors")})
	if err := kit.closeIfUnreadable(appapi.UnavailableFeatureConnectors, err, logger); err != nil {
		return err
	}
	if service == nil {
		kit.personData = append(kit.personData, accounts.NamedData{Name: dataConnectors, Data: closedData{appapi.UnavailableFeatureConnectors}})
		return nil
	}
	shutdown.add("连接器", service.Close)
	kit.connectors = service
	kit.personData = append(kit.personData, accounts.NamedData{Name: dataConnectors, Data: service})
	presets := make([]string, 0, len(credentials))
	for key := range credentials {
		presets = append(presets, key)
	}
	logger.Info("连接器：每个人在 App 里自己接外部服务", "db", settings.ConnectorsDB, "callback", public+appserver.ConnectorCallbackPath,
		"registered_presets", presets)
	return nil
}

// assembleBrain 装配大脑：代理（模型）、对话簿、主人资料、多终端仲裁、月度上限的口头提高。
func assembleBrain(ctx context.Context, settings config.ServerSettings, catalog agents.Catalog, deps services, kit tooling,
	logger *slog.Logger, shutdown *shutdownSteps) (brain.Components, brain.Options, brainExtras, error) {
	options, err := buildBrainOptions(settings)
	if err != nil {
		return brain.Components{}, options, brainExtras{}, err
	}
	assembly := newAgentAssembly(settings, catalog, deps, logger)
	built, err := assembly.build(kit.toolbox, kit.expertSearch)
	if err != nil {
		return brain.Components{}, options, brainExtras{}, err
	}
	go assembly.checkModelSettings(ctx)
	logger.Info("预热模型（本地第一次可能要几十秒；云端不用预热）", "model", activeModel(settings))
	if err := brain.WarmUp(ctx, built.front.Model); err != nil {
		logger.Warn("模型预热失败，第一轮对话会比较慢", "err", err)
	}
	components := brain.Components{Hard: built.hard, HardGate: deps.hard, Consulted: tools.ConsultedPages,
		Streaming: deps.streaming, Front: built.front, TextFront: built.frontText, Handoff: built.handoff, FrameExpert: built.expert,
		Synthesizer: deps.synthesis, Tools: kit.toolbox, Notices: kit.notices, Connectors: connectorTools(kit.connectors),
		VisitorTools: []string{tools.WeatherTool, tools.WebSearchTool, tools.ReadWebPagesTool},
		Briefers:     append(kit.briefers, built.breaker), // 连不上之后刚恢复时，告诉模型断过多久
		NewSegmenter: func() brain.TextSegmenter {
			return speech.NewSentenceSegmenter(settings.FirstSegmentMinRunes, settings.MaxSegmentRunes)
		},
	}
	if built.overBudget != nil { // 月度上限到了以后，主人可以口头临时提高（判断交给代理「额度判断」）
		components.MonthlyCap = deps.guard
		components.OverBudget = built.overBudget
		logger.Info("月度上限到了以后可以口头临时提高", "raise", options.MonthlyRaise.String(), "daily_checks", settings.OverBudgetDailyCalls)
	}
	var store brain.ConversationStore // 没设对话库时是 nil 接口（不是装着 nil 指针的接口）
	if deps.conversations != nil {
		store = deps.conversations
	}
	components.Conversations = brain.NewConversationBook(store, options, logger) // 所有终端连接共用：换终端、重连、服务端重启都接得上
	shutdown.add("对话簿", components.Conversations.Close)                          // 正在写的摘要停下、记完账
	if settings.AttachmentsDir != "" {                                           // 历史里主人发过的图也带给模型（家里、App 里都一样）
		pictures, err := attachments.OpenFiles(settings.AttachmentsDir)
		if err != nil {
			return brain.Components{}, options, brainExtras{}, err
		}
		components.Conversations.ShowPicturesFrom(pictures)
		documents, err := attachments.OpenDocuments(settings.AttachmentsDir)
		if err != nil {
			return brain.Components{}, options, brainExtras{}, err
		}
		components.Conversations.ShowFilesFrom(documents)
	}
	if kit.reach != nil {
		connectOutreach(kit.reach, components.Conversations, deps.conversations, shutdown)
	}
	startBriefings(ctx, kit, &components, shutdown)
	startLedgerCare(ctx, kit, &components, shutdown)
	startWatches(ctx, deps.cleanupHold, kit, shutdown)
	startServiceAlerts(ctx, deps.cleanupHold, kit, shutdown)
	if deps.conversations != nil { // 等主人确认的操作存进对话库：发版、重启以后还能点
		components.Conversations.KeepConfirmationsIn(deps.conversations)
		shutdown.background("清处理完的确认", func() {
			heldFor(ctx, deps.cleanupHold, func() { components.Conversations.RunConfirmationCleanup(ctx) })
		})
	}
	if deps.conversations != nil {
		components.Conversations.SkipUnremembered(deps.conversations) // 「刚才那段别记」的几轮不压进摘要
	}
	if built.summary != nil { // 滚动摘要：代理「摘要」，按它自己的用途记账
		components.Conversations.SummarizeWith(*built.summary)
		components.Conversations.SummarizeTypedWith(*built.summaryTyped)
		components.Conversations.ForgetFromSummaryWith(*built.summaryForget)
		if kit.memoryBook != nil {
			kit.memoryBook.DropFromSummary = components.Conversations.DropFromSummary
		}
	}
	shutdown.background("闲着的打字对话", func() { components.Conversations.RunEviction(ctx) }) // 从内存里拿掉，库里的不动
	if options.IdleCompactAfter > 0 {                                                    // 语音那条对话闲了一阵，在后台提前压缩：随 ctx（服务端的运行期）结束
		shutdown.background("闲置压缩", func() { components.Conversations.RunIdleCompaction(ctx) })
		logger.Info("对话闲了一阵就在后台提前压缩", "idle", options.IdleCompactAfter)
	}
	var extras brainExtras
	components.Profiles = kit.household                      // 主人资料：按说话的人所在的账号（管理员没在 App 里改过时用资料文件）
	if deps.conversations != nil && built.backstory != nil { // 背景记录池：从对话压出来，接在主人资料后面
		idle := options.IdleCompactAfter
		if idle <= 0 {
			idle = backstory.DefaultIdle
		}
		pool, err := backstory.Open(ctx, deps.conversations, backstory.AgentMerger{Agent: *built.backstory}, idle, logger)
		if err != nil {
			return brain.Components{}, options, brainExtras{}, err
		}
		pool.KeepRemovedFor(deps.removed)
		shutdown.background("背景记录池", func() { pool.Run(ctx) }) // 正在并的那次随 ctx 停下，等它记完账
		if kit.memoryBook != nil {
			kit.memory.UseAutoMemory(pool.AutoMemory)
			kit.memoryBook.Background = pool
			kit.memoryBook.Tidier = memorybook.AgentTidier{Sorter: *built.memorySort, Combiner: *built.memoryMerge}
			shutdown.background("整理记忆", func() { kit.memoryBook.Run(ctx) })
		}
		components.Profiles = backstory.WithProfile{Profiles: kit.household, Pool: pool}
		extras.backstory = pool
		logger.Info("背景记录池：对话闲下来后并入、每天整理，接在主人资料后面", "idle", idle, "max_runes", backstory.MaxRunes)
	}
	if kit.sendsMail {
		kit.mail.ProofreadWith(outgoingmail.AgentProofreader{Agent: *built.mailCheck})
	}
	if kit.memory != nil {
		imports := memoryimport.NewService(ctx, memoryimport.Options{Store: kit.memoryImports, Keeper: kit.memory, Background: importBackground(extras.backstory),
			Written: kit.household.Profile, Sorter: memoryimport.AgentSorter{Drafter: *built.memoryImport, Comparer: *built.memoryCheck, Logger: logger},
			OverBudget: func(err error) bool { return errors.Is(err, spending.ErrOverBudget) }, Logger: logger})
		shutdown.add("搬过来", imports.Close)
		shutdown.background("清过期的搬过来的草稿", func() { heldFor(ctx, deps.cleanupHold, func() { imports.Run(ctx) }) })
		extras.memoryImports = imports
	}
	if err := startPurge(ctx, settings, deps, kit, components.Conversations, extras.backstory, logger, shutdown); err != nil {
		return brain.Components{}, options, brainExtras{}, err
	}
	startBackupCleanup(ctx, settings, deps.cleanupHold, logger, shutdown)
	if settings.WakeArbitration > 0 { // 多台终端同时听到唤醒词：只让最合适的那台回答
		components.WakeArbiter = brain.NewWakeArbiter(settings.WakeArbitration)
	}
	extras.title = built.title
	return components, options, extras, nil
}

// brainExtras 是组装大脑时一起建好、App 的接口要用的：起标题的代理、背景记录池（没有时为 nil）。
type brainExtras struct {
	title     *brain.Agent
	backstory *backstory.Service
	// memoryImports 是搬过来；没开记忆时为 nil
	memoryImports *memoryimport.Service
}

// importBackground 是搬过来时一起比对的背景（没有背景记录池时是 nil 接口）。
func importBackground(pool *backstory.Service) memoryimport.Background {
	if pool == nil {
		return nil
	}
	return pool
}

// openConversationStore 打开对话库（没设 HARO_CONVERSATIONS_DB 时为 nil：对话只在内存里）；打不开就不启动（不带着空历史开始）。
func openConversationStore(ctx context.Context, settings config.ServerSettings, shutdown *shutdownSteps) (*conversationstore.SQLiteStore, error) {
	if settings.ConversationsDB == "" {
		return nil, nil
	}
	store, err := conversationstore.OpenSQLite(ctx, settings.ConversationsDB)
	if err != nil {
		return nil, err
	}
	shutdown.add("对话库", store.Close)
	return store, nil
}

// serve 对外提供服务，直到收到退出信号：停止接新连接 → 结束会话（每一轮收尾、落盘）→ 返回后由 shutdownSteps 依次收尾。
func serve(ctx context.Context, settings config.ServerSettings, components brain.Components, options brain.Options, deps services,
	entry entrypoints, logger *slog.Logger) error {
	newSession := func(terminal brainserver.Terminal) brainserver.Session {
		parts := components
		parts.Residents = residentsOf(terminal)         // 别的账号的终端只认它的本人
		if store := deps.accounts.store; store != nil { // 注销了的人：声音不再认得，彻底删的时候才删声纹（撤销了接着认）
			parts.Residents.Forgotten = func(speaker string) bool { return store.OwnerForgotten(ctx, speaker) }
		}
		if terminal.Identity != nil {
			parts.TerminalID = terminal.Identity.TerminalID
		}
		if terminal.DeviceTools != nil { // haro 终端：它的摄像头经 MCP 用（普通 Realtime 客户端没有）
			parts.Camera = terminaltools.ConnectCamera(terminal.DeviceTools, buildinfo.Version, logger)
		}
		return brain.NewSession(parts, options, logger)
	}
	listener, err := net.Listen("tcp", settings.ServerListen)
	if err != nil {
		return err
	}
	checks, err := readinessChecks(settings, deps)
	if err != nil {
		return err
	}
	monitor := readiness.NewMonitor(checks, readinessInterval, readinessTimeout, logger)
	go monitor.Run(ctx)
	handler, err := brainHandler(settings, newSession, monitor, entry, logger, false)
	if err != nil {
		return err
	}
	endpoints := []graceful.Endpoint{{Listener: listener, Handler: handler}}
	public := ""
	if settings.PublicListen != "" { // 公网的入口：只收配对过的终端
		publicListener, err := net.Listen("tcp", settings.PublicListen)
		if err != nil {
			return err
		}
		publicHandler, err := brainHandler(settings, newSession, monitor, entry, logger, true)
		if err != nil {
			return err
		}
		endpoints, public = append(endpoints, graceful.Endpoint{Listener: publicListener, Handler: publicHandler}), publicListener.Addr().String()
	}
	if entry.notify != nil { // 集群内的通知入口：单独一个地址，别的入口上没有它
		notifyListener, err := net.Listen("tcp", settings.NotifyListen)
		if err != nil {
			return err
		}
		endpoints = append(endpoints, graceful.Endpoint{Listener: notifyListener, Handler: entry.notify})
		logger.Info("集群内的通知入口（只给集群里连，⛔ 不接公网的网关、隧道）", "listen", notifyListener.Addr().String())
	}
	logger.Info("haro-server 启动", "version", buildinfo.Version, "listen", listener.Addr().String(), "public", public,
		"model", activeModel(settings), "tts", settings.TTS, "personas", len(options.Personas), "terminal_max_online", settings.TerminalMaxOnline)
	if settings.LLMProvider != config.LLMLocal && settings.CloudLLMAPI == config.CloudAPIAnthropic { // 思考和力度只有 anthropic 的接口认
		logger.Info("前台模型的思考", "thinking", settings.CloudLLMThinking, "effort", settings.CloudLLMEffort,
			"max_tokens", settings.CloudMaxTokens, "cache_ttl", settings.CloudLLMCacheTTL)
	}
	if _, err := graceful.ServeAll(ctx, endpoints, graceful.Timing{Shutdown: shutdownRequests, Drain: shutdownSessions},
		logger); err != nil {
		return err
	}
	return ctx.Err()
}

// householdStore 是「家」那一层存设置的地方：App 的接口没开（没有账号库）时为 nil，只用服务端的配置。
func householdStore(opened appAccounts) household.Store {
	if opened.store == nil {
		return nil
	}
	return opened.store
}

// connectorTools 是交给大脑的连接器（没开时是 nil 接口，不是装着 nil 的接口）。
func connectorTools(service *connectors.Service) brain.ConnectorTools {
	if service == nil {
		return nil
	}
	return service
}
