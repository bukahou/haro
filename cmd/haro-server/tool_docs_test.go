package main

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/agents"
	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/docstest"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/tools"
)

// fullTooling 按服务端的装配（buildTooling）把工具都打开：记事本、天气、联网搜索、后台调查、记账。不连网（搜索用到时才连）。
func fullTooling(t *testing.T) tooling {
	t.Helper()
	return toolingWith(t, nil)
}

// everySpec 是工具箱里的全部工具，只给一部分人的（发邮件）也在里面。
func everySpec(kit tooling) []brain.ToolSpec {
	return kit.toolbox.(*tools.Toolbox).AllSpecs()
}

// toolingWith 同 fullTooling，装配前按 adjust 改配置（例如只开某几组、接外部服务）。
func toolingWith(t *testing.T, adjust func(*config.ServerSettings)) tooling {
	t.Helper()
	kit, err := buildTestTooling(t, adjust, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return kit
}

// buildTestTooling 同 toolingWith，装配出的错交给调用方，日志写到 logger。
func buildTestTooling(t *testing.T, adjust func(*config.ServerSettings), logger *slog.Logger) (tooling, error) {
	t.Helper()
	dir := t.TempDir()
	settings := config.ServerSettings{NotesDB: filepath.Join(dir, "notes.db"), NotesListLimit: 200, // 不设 HARO_TOOLS = 全开
		ExpensesDB: filepath.Join(dir, "expenses.db"), AttachmentsDir: filepath.Join(dir, "attachments"),
		WeatherBackup: config.WeatherBackupJMA, WeatherGeocodingLanguage: "ja",
		WeatherForecastURL: "http://127.0.0.1:9/v1/forecast", WeatherGeocodingURL: "http://127.0.0.1:9/v1/search",
		WeatherJMAURL: "http://127.0.0.1:9/bosai", WeatherReverseGeocoderURL: "http://127.0.0.1:9/reverse",
		TavilyAPIKey: "test", TavilyMCPURL: "http://127.0.0.1:9/mcp/",
		LLMProvider: config.LLMCloud, CloudLLMAPI: config.CloudAPIOpenAI, CloudLLMURL: "http://127.0.0.1:9/v1", CloudLLMModel: "base-model",
		HardLLMModel: "hard-model",
		ConnectorKey: "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=", ConnectorsDB: filepath.Join(dir, "connectors.db"), AppPublicURL: "https://api.example.com",
		ConnectorGmailClientID: "id", ConnectorGmailClientSecret: "secret", ConnectorGmailSend: true, NotifyListen: "127.0.0.1:0"}
	if adjust != nil {
		adjust(&settings)
	}
	ledger, err := spending.OpenLedger(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	conversations, err := conversationstore.OpenSQLite(t.Context(), "") // 有它才有交小票的工具
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conversations.Close() })
	registered, err := accounts.Open(t.Context(), "") // 有它才有改「怎么找主人」的工具
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = registered.Close() })
	admin, err := registered.EnsureAdmin(t.Context(), accounts.Admin{Subject: "admin", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson})
	if err != nil {
		t.Fatal(err)
	}
	deps := services{conversations: conversations, accounts: appAccounts{store: registered, admin: admin}, httpClient: &http.Client{}, modelHTTP: &http.Client{}, ledger: ledger, rates: money.SameCurrencyOnly{},
		guard:   spending.NewGuard(ledger, spending.Limits{}, money.SameCurrencyOnly{}, logger),
		pricing: spending.Pricing{Models: map[string]spending.TokenPrice{"base-model": {Free: true}, "hard-model": {Free: true}}}}
	deps.hard = spending.NewHardTier(deps.guard, true)
	ctx, cancel := context.WithCancel(context.Background())
	var shutdown shutdownSteps
	shutdown.add("用量账本", ledger.Close)
	t.Cleanup(func() {
		cancel()
		shutdown.run(logger)
	})
	catalog, err := agents.Load("")
	if err != nil {
		t.Fatal(err)
	}
	kit, err := buildTooling(ctx, settings, catalog, deps, logger, &shutdown)
	if err == nil && kit.memoryBook != nil { // 装配大脑时才接上背景记录（assembleBrain）：「刚才那段别记」要用
		pool, err := backstory.Open(ctx, conversations, nil, time.Hour, logger)
		if err != nil {
			return kit, err
		}
		kit.memoryBook.Background = pool
	}
	return kit, err
}

// architecture.md 的工具表（模型能触发哪些动作）和代码对得上：工具箱里每个工具都写在表里，要不要过确认闸和工具的标注一致；
// 表里的每个名字都是代码里有的（工具箱或会话自己提供的；会话工具的标注由 brain 的测试核对）。
func TestToolTableInDocsMatchesCode(t *testing.T) {
	table := docstest.ToolTable(t, filepath.Join("..", "..", "docs", "architecture.md"))
	kit := fullTooling(t)
	specs := everySpec(kit)
	if len(specs) == 0 {
		t.Fatal("工具箱里一个工具都没有：检查装置没生效")
	}
	for _, spec := range specs {
		documented, listed := table[spec.Name]
		switch {
		case !listed:
			t.Errorf("工具 %s 没写进 architecture.md 的工具表", spec.Name)
		case documented != docstest.ConfirmMark(spec.RequiresConfirmation, spec.MayRequireConfirmation):
			t.Errorf("architecture.md 的工具表里 %s 过不过确认闸写的是 %q，代码里是 %q", spec.Name, documented,
				docstest.ConfirmMark(spec.RequiresConfirmation, spec.MayRequireConfirmation))
		}
	}
	if unknown := brain.UnknownTools(slices.Sorted(maps.Keys(table)), kit.toolbox); len(unknown) > 0 {
		t.Errorf("architecture.md 的工具表里有代码里没有的工具：%v", unknown)
	}
}

// 每个工具在对话里显示的名字，三种语言都配了：没配的只显示笼统的「用工具」。
func TestEveryToolHasLabel(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	names := brain.SessionToolNames()
	for _, spec := range everySpec(fullTooling(t)) {
		names = append(names, spec.Name)
	}
	if !slices.Contains(names, tools.WatchForTool) || !slices.Contains(names, tools.DraftMailTool) || !slices.Contains(names, tools.WebSearchTool) || len(phrases.Languages) < 3 {
		t.Fatalf("检查装置没生效：%v，%d 种语言", names, len(phrases.Languages))
	}
	for language, texts := range phrases.Languages {
		for _, name := range names {
			if texts[brain.ToolLabelKey(name)] == "" {
				t.Errorf("phrases.json 里 %s 没写工具 %s 的名字（%s）", language, name, brain.ToolLabelKey(name))
			}
		}
	}
}

// 节假日（HARO_HOLIDAYS）不是工具：关掉工具时照样接上一份说明；不支持的国家代码起不来，报错写明变量名。
func TestHolidaysBriefing(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ledger, err := spending.OpenLedger(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	deps := services{httpClient: &http.Client{}, guard: spending.NewGuard(ledger, spending.Limits{}, money.SameCurrencyOnly{}, logger)}
	catalog, err := agents.Load("")
	if err != nil {
		t.Fatal(err)
	}
	var shutdown shutdownSteps
	noTools := []string{config.ToolGroupsNone}
	without, err := buildTooling(t.Context(), config.ServerSettings{ToolGroups: noTools}, catalog, deps, logger, &shutdown)
	if err != nil {
		t.Fatal(err)
	}
	with, err := buildTooling(t.Context(), config.ServerSettings{ToolGroups: noTools, Holidays: "JP"}, catalog, deps, logger, &shutdown)
	if err != nil {
		t.Fatal(err)
	}
	// 节假日的说明一直挂着（每个账号可以自己设国家）；没有账号库时用 HARO_HOLIDAYS 的国家
	if got, want := with.household.HomeOf("").HolidaysCountry, "JP"; got != want {
		t.Errorf("设了 HARO_HOLIDAYS：节假日的国家是 %q", got)
	}
	if got := without.household.HomeOf("").HolidaysCountry; got != "" {
		t.Errorf("没设 HARO_HOLIDAYS：节假日的国家应为空，是 %q", got)
	}
	if len(with.briefers) != len(without.briefers) {
		t.Errorf("节假日的说明设没设都在：%d / %d", len(with.briefers), len(without.briefers))
	}
	if _, err := buildTooling(t.Context(), config.ServerSettings{ToolGroups: noTools, Holidays: "XX"}, catalog, deps, logger, &shutdown); err == nil ||
		!strings.Contains(err.Error(), "HARO_HOLIDAYS") {
		t.Errorf("不支持的国家代码应起不来并写明变量名：%v", err)
	}
}

// 会带回别人写的内容的工具都标了，说明里也写着怎么对待它；没标的说明里没有这一句。清单里可能有「字是看得到别人写的内容时写下的」那几条的
// 也标；按编号改、取消、恢复、删除的，结果只重复清单里看过的那一条，不另标（照样记下，见 TestWordsWrittenAfterOutsideContentStayMarked）。
func TestToolsMarkOutsideContent(t *testing.T) {
	want := map[string]brain.OutsideContent{tools.WebSearchTool: brain.OutsideAlways, tools.ReadWebPagesTool: brain.OutsideAlways,
		research.StatusTool: brain.OutsideAlways, tools.ListCalendarTool: brain.OutsideSometimes, tools.AddCalendarEventTool: brain.OutsideSometimes,
		tools.UpdateCalendarEventTool: brain.OutsideSometimes, tools.RecallTool: brain.OutsideSometimes, tools.ListRemindersTool: brain.OutsideSometimes,
		tools.FindExpensesTool: brain.OutsideSometimes, tools.ListChangesTool: brain.OutsideSometimes,
		tools.ListTodosTool: brain.OutsideSometimes, tools.WatchForTool: brain.OutsideSometimes, tools.ListWatchesTool: brain.OutsideSometimes, // 网页上看到的字
		tools.ChangeWatchTool: brain.OutsideSometimes, tools.ListFixedCostsTool: brain.OutsideSometimes, tools.ChangeFixedCostTool: brain.OutsideSometimes,
		tools.AddFixedCostTool: brain.OutsideSometimes, // 结果里提到已经有的、同名的
		tools.AddExpenseTool:   brain.OutsideSometimes} // 结果里提到像哪条固定支出
	for _, spec := range fullTooling(t).toolbox.Specs() {
		if spec.Outside != want[spec.Name] {
			t.Errorf("%s 标的是 %q，应是 %q", spec.Name, spec.Outside, want[spec.Name])
		}
		if noted := strings.Contains(spec.Description, tools.ExternalContentNote); noted != (spec.Outside != brain.OutsideNever) {
			t.Errorf("%s 的说明里有没有写怎么对待别人写的内容：%v", spec.Name, noted)
		}
		delete(want, spec.Name)
	}
	if len(want) > 0 {
		t.Errorf("没有这几个工具：%v", want)
	}
}
