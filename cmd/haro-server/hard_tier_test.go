package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/llm"
	"github.com/bukahou/haro/internal/llm/llmtest"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/spending"
)

// hardSettings 是配了难题那一档的配置。
func hardSettings() config.ServerSettings {
	s := cloudSettings([]string{config.StrongForCorrection}, "")
	s.CloudLLMAPI, s.HardLLMModel, s.HardLLMMaxTokens, s.HardLLMEffort = config.CloudAPIAnthropic, "hard-model", 32000, "high"
	return s
}

func hardAssembly(t *testing.T, settings config.ServerSettings, claude *llm.ClaudeAPI) agentAssembly {
	t.Helper()
	assembly := testAssembly(t, settings, nil)
	assembly.pricing.Models["hard-model"] = spending.TokenPrice{InputUSDPerMillion: 4, OutputUSDPerMillion: 20}
	assembly.claude, assembly.hard = claude, spending.NewHardTier(assembly.guard, settings.HardLLMModel != "")
	return assembly
}

func claudeAt(t *testing.T, server *httptest.Server) *llm.ClaudeAPI {
	t.Helper()
	claude, err := llm.NewClaudeAPI("test-key", server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return claude
}

// 引用只给难题那一档：平常回答的两个（前台、接手的强模型）、调查、摘要的请求里都没有。
func TestOnlyHardTierCites(t *testing.T) {
	question := []brain.ChatMessage{{Role: brain.RoleUser, Text: "天气"},
		{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "s1", Name: "web_search"}}},
		{Role: brain.RoleTool, ToolName: "web_search", ToolCallID: "s1", Text: `{"results":[{"title":"甲","url":"https://a.example","snippet":"28 度"}]}`}}
	answer := llmtest.Script{Events: []string{
		`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`}}
	server := llmtest.NewClaudeServer(t, answer)
	assembly := hardAssembly(t, hardSettings(), claudeAt(t, server.Server))
	for i, name := range []string{"hard", "front", "strong", "summary", "research"} {
		model, _, err := assembly.metered(assembly.catalog[name])
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		for _, err := range model.StreamReply(t.Context(), brain.ChatRequest{Messages: question}) {
			if err != nil {
				t.Fatalf("%s：%v", name, err)
			}
		}
		body, _ := json.Marshal(server.Request(i))
		if cited := strings.Contains(string(body), "search_result"); cited != (name == "hard") {
			t.Errorf("%s：请求里有没有引用 = %v", name, cited)
		}
		if name == "hard" && (server.Request(i)["model"] != "hard-model" || server.Request(i)["max_tokens"] != 32000.0 ||
			!strings.Contains(string(body), `"effort":"high"`) || !strings.Contains(string(body), `"thinking":{"type":"adaptive"}`)) {
			t.Errorf("难题的请求：%s", body)
		}
	}
}

// 难题连不上：只有它自己熔断，前台照常；没配的时候没有这一档。
func TestHardTierFailsAlone(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "hard-model") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{"message_start\ndata: " + `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"base-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
			"message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`, "message_stop\ndata: " + `{"type":"message_stop"}`} {
			_, _ = io.WriteString(w, "event: "+event+"\n\n")
		}
	}))
	defer server.Close()
	built, err := hardAssembly(t, hardSettings(), claudeAt(t, server)).build(nil, nil)
	if err != nil || built.hard == nil {
		t.Fatalf("%v %v", built.hard, err)
	}
	ask := func(model brain.ChatModel) (failure error) {
		for _, err := range model.StreamReply(t.Context(), brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "嗨"}}}) {
			failure = err
		}
		return failure
	}
	if err := ask(built.hard.Model); err == nil {
		t.Fatal("难题应连不上")
	}
	if err := ask(built.front.Model); err != nil {
		t.Errorf("难题连不上时前台应照常：%v", err)
	}
	none := hardSettings()
	none.HardLLMModel = ""
	if built, err := hardAssembly(t, none, claudeAt(t, server)).build(nil, nil); err != nil || built.hard != nil {
		t.Errorf("没配就没有这一档：%v %v", built.hard, err)
	}
}

// 启动后的核对：难题的模型不收现在的设置就只关掉这一档；一时连不上的不关。
func TestHardTierClosesWhenSettingsAreRefused(t *testing.T) {
	for status, open := range map[int]bool{http.StatusBadRequest: false, http.StatusNotFound: false, http.StatusServiceUnavailable: true, http.StatusOK: true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(string(body), "hard-model") && status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"input_tokens":1}`)
		}))
		assembly := hardAssembly(t, hardSettings(), claudeAt(t, server))
		assembly.checkModelSettings(t.Context())
		if assembly.hard.Open() != open {
			t.Errorf("HTTP %d：难题开着 = %v，应为 %v", status, assembly.hard.Open(), open)
		}
		server.Close()
	}
}

// 价格目录里没有难题的模型：照常启动，只是它没有价（组装时这一档就是关着的）；前台的没有价照旧起不来。
func TestMissingHardPriceDoesNotStopTheServer(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"anthropic":{"models":{"base-model":{"cost":{"input":1,"output":5}},"strong-model":{"cost":{"input":1,"output":5}}}}}`)
	}))
	defer catalog.Close()
	settings := hardSettings()
	settings.ModelPricesURL, settings.ModelPricesProvider = catalog.URL, "anthropic"
	settings.ModelPricesCache = filepath.Join(t.TempDir(), "prices.json")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pricing, err := loadPricing(t.Context(), settings, catalog.Client(), logger)
	if err != nil || pricing.Knows("hard-model") || !pricing.Knows("base-model") {
		t.Errorf("%v %+v", err, pricing.Models)
	}
	settings.CloudLLMModel = "missing"
	if _, err := loadPricing(t.Context(), settings, catalog.Client(), logger); err == nil {
		t.Error("前台的模型没有价应起不来")
	}
}

// 换过去之前的估算：对话越长越贵；按难题的单价（写进留得久的缓存）和一份平常长短的回答算。
func TestSwitchCostGrowsWithTheConversation(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	book := brain.NewConversationBook(store, brain.Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	record := brain.ConversationRecord{Person: "主人", Thread: "t1", TurnCount: 1, UpdatedAt: time.Now(), History: []brain.ConversationTurn{{At: time.Now(), Seq: 1,
		Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: strings.Repeat("长", 30_000)}, {Role: brain.RoleAssistant, Text: "好"}}}}}
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	assembly := hardAssembly(t, hardSettings(), nil)
	assembly.pricing.Models["hard-model"] = spending.TokenPrice{InputUSDPerMillion: 4, OutputUSDPerMillion: 20, CacheWriteUSDPerMillion: 5, LongCacheWriteFactor: 2}
	guard := spending.NewGuard(assembly.ledger, spending.Limits{Currency: money.USD}, money.SameCurrencyOnly{}, assembly.logger)
	view := newHardTierView(services{guard: guard, pricing: assembly.pricing, hard: assembly.hard}, "hard-model",
		brain.Components{Conversations: book, TextFront: brain.Agent{Instructions: strings.Repeat("a", 2500)}})
	fresh, err := view.SwitchCost(t.Context(), "主人", "")
	if err != nil || fresh.Value() < 0.045 || fresh.Value() > 0.052 { // 1,000 token 的提示词 + 2,000 token 的回答
		t.Errorf("新对话：%v %v", fresh, err)
	}
	long, err := view.SwitchCost(t.Context(), "主人", "t1")
	if err != nil || long.Value() < 0.35 || long.Value() > 0.45 { // 约 45,000 token，每百万 8 美元
		t.Errorf("长对话：%v %v", long, err)
	}
}
