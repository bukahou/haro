package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/llm/llmtest"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/tools"
	"github.com/bukahou/haro/internal/watches"
)

// freeSearch 是假的免费搜索（一次 1 个积分）。
type freeSearch struct{ searched int }

func (f *freeSearch) Search(ctx context.Context, _ string, _ int, record tools.SearchRecorder) ([]tools.SearchResult, error) {
	f.searched++
	return []tools.SearchResult{{Title: "免费的", URL: "https://free.example"}}, record.RecordSearch(ctx, 1, false)
}
func (f *freeSearch) ReadPages(context.Context, []string, int, string, tools.SearchRecorder) ([]tools.PageContent, error) {
	return nil, nil
}
func (f *freeSearch) SearchCredits() int  { return 1 }
func (f *freeSearch) ReadCredits(int) int { return 1 }
func (f *freeSearch) Name() string        { return tools.TavilyName }
func (f *freeSearch) Close() error        { return nil }

var searchedByClaude = llmtest.Script{Events: []string{
	`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10000,"output_tokens":1}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"q"}}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://a.example/1","title":"甲","encrypted_content":"x","page_age":null}]}}`,
	`{"type":"content_block_stop","index":1}`,
	`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"","citations":[]}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":"https://a.example/1","title":"甲","encrypted_index":"i","cited_text":"9 時"}}}`,
	`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"9 点开门。"}}`,
	`{"type":"content_block_stop","index":2}`,
	`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":100,"server_tool_use":{"web_search_requests":1,"web_fetch_requests":0}}}`,
	`{"type":"message_stop"}`}}

// 今天免费的次数用完：改用 Claude 自己的搜，请求里只有搜索词；按次的钱另记一笔、token 照记，都算进每月的上限；到了上限就不搜。
// 后台调查用的记在调查上，难题的那一轮、仔细的调查里搜的算难题。
func TestFreeSearchesRunOutThenClaudeSearches(t *testing.T) {
	settings := hardSettings()
	settings.SearchOverflow, settings.SearchDailyCredits = true, 1
	server := llmtest.NewClaudeServer(t, searchedByClaude)
	assembly := hardAssembly(t, settings, claudeAt(t, server.Server))
	assembly.pricing.Models["base-model"] = spending.TokenPrice{InputUSDPerMillion: 1, OutputUSDPerMillion: 5}
	assembly.ledger = spending.WithAttribution(assembly.ledger, func(string) string { return "" })
	limits := spending.Limits{Currency: money.USD, SearchDailyCredits: 1, Monthly: money.Of(0.05, money.USD)}
	assembly.guard = spending.NewGuard(assembly.ledger, limits, money.SameCurrencyOnly{}, assembly.logger)

	free, outage := &freeSearch{}, &tools.SearchOutage{}
	quick, quickMeter, err := assembly.webSearch(free, spending.PurposeSearch, outage)
	if err != nil {
		t.Fatal(err)
	}
	research, researchMeter, err := assembly.webSearch(free, spending.PurposeResearch, outage)
	if err != nil {
		t.Fatal(err)
	}
	if results, err := quick.Search(t.Context(), "q", 3, quickMeter); err != nil || results[0].Title != "免费的" || server.Count() != 0 {
		t.Fatalf("还没用完时用免费的：%+v %v", results, err)
	}
	results, err := quick.Search(t.Context(), "几点开门", 3, quickMeter)
	if err != nil || len(results) != 1 || results[0] != (tools.SearchResult{Title: "甲", URL: "https://a.example/1", Snippet: "9 点开门。"}) || free.searched != 1 {
		t.Fatalf("用完以后：%+v %v", results, err)
	}
	body, _ := json.Marshal(server.Request(0))
	for _, want := range []string{`"type":"web_search_20250305"`, `"max_uses":1`, `"model":"base-model"`, `"thinking":{"type":"disabled"}`, "几点开门"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("请求里没有 %s：%s", want, body)
		}
	}
	if _, err := research.Search(brain.WithTier(t.Context(), brain.TierHard), "q", 3, researchMeter); err != nil {
		t.Fatal(err)
	}
	// 一次：按次 0.01 + 输入 0.01 + 输出 0.0005
	const once = 20_500
	month := time.Now().AddDate(0, 0, -1)
	search, _ := assembly.ledger.Total(t.Context(), month, spending.PurposeSearch)
	inResearch, _ := assembly.ledger.Total(t.Context(), month, spending.PurposeResearch)
	hard, _ := assembly.ledger.TierTotal(t.Context(), brain.TierHard, month)
	if search.Spent[money.USD] != once || inResearch.Spent[money.USD] != once || hard.Spent[money.USD] != once {
		t.Errorf("记的钱：快查 %v 调查 %v 难题 %v", search.Spent, inResearch.Spent, hard.Spent)
	}
	if _, err := quick.Search(t.Context(), "q", 3, quickMeter); err != nil {
		t.Fatal(err)
	}
	sent := server.Count()
	if _, err := quick.Search(t.Context(), "q", 3, quickMeter); !errors.Is(err, spending.ErrOverBudget) || server.Count() != sent {
		t.Errorf("到了每月的上限就不搜：%v", err)
	}
}

// 关掉了、接的不是 Claude 的接口：免费的用完就搜不了，等第二天。
func TestNoModelSearchWhenUnavailable(t *testing.T) {
	for name, change := range map[string]func(*agentAssembly){
		"关掉了":         func(a *agentAssembly) { a.settings.SearchOverflow = false },
		"不是 Claude 的": func(a *agentAssembly) { a.settings.CloudLLMAPI = "openai" },
	} {
		settings := hardSettings()
		settings.SearchOverflow, settings.SearchDailyCredits = true, 1
		assembly := hardAssembly(t, settings, claudeAt(t, llmtest.NewClaudeServer(t, searchedByClaude).Server))
		assembly.guard = spending.NewGuard(assembly.ledger, spending.Limits{SearchDailyCredits: 1}, money.SameCurrencyOnly{}, assembly.logger)
		change(&assembly)
		free := &freeSearch{}
		searcher, meter, err := assembly.webSearch(free, spending.PurposeSearch, &tools.SearchOutage{})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = searcher.Search(t.Context(), "q", 3, meter)
		if err := meter.AllowSearch(t.Context(), 1); !errors.Is(err, brain.ErrFreeSearchesUsed) || !errors.Is(err, spending.ErrOverBudget) {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// 盯话题的搜索：免费的次数和快查、调查合在一起算；用完改用 Claude 自己的搜，只要最近的，按次的钱和 token 都记在盯着的上面、只记一遍；
// 今天盯着的钱到了就不搜（哪怕这个月还有）；没有按钱算的可用时说是次数用完了，不说成钱用完了。
func TestTopicSearchIsPaidFromWatching(t *testing.T) {
	settings := hardSettings()
	settings.SearchOverflow, settings.SearchDailyCredits = true, 1
	server := llmtest.NewClaudeServer(t, searchedByClaude)
	assembly := hardAssembly(t, settings, claudeAt(t, server.Server))
	assembly.pricing.Models["base-model"] = spending.TokenPrice{InputUSDPerMillion: 1, OutputUSDPerMillion: 5}
	assembly.ledger = spending.WithAttribution(assembly.ledger, func(string) string { return "" })
	limits := spending.Limits{Currency: money.USD, SearchDailyCredits: 1, Monthly: money.Of(5, money.USD), WatchDaily: money.Of(0.02, money.USD)}
	assembly.guard = spending.NewGuard(assembly.ledger, limits, money.SameCurrencyOnly{}, assembly.logger)
	free, outage := &freeSearch{}, &tools.SearchOutage{}
	searcher, meter, err := assembly.webSearch(free, spending.PurposeWatch, outage)
	if err != nil {
		t.Fatal(err)
	}
	topics := topicSearch{searcher: searcher, meter: meter}
	if hits, err := topics.Search(t.Context(), "iPhone", true); err != nil || hits[0].Title != "免费的" || server.Count() != 0 {
		t.Fatalf("还没用完时用免费的：%+v %v", hits, err)
	}
	if hits, err := topics.Search(t.Context(), "iPhone", true); err != nil || len(hits) != 1 || hits[0].URL != "https://a.example/1" || server.Count() != 1 {
		t.Fatalf("用完以后：%+v %v，请求了 %d 次", hits, err, server.Count())
	}
	if body, _ := json.Marshal(server.Request(0)); !strings.Contains(string(body), "只要最近 7 天") {
		t.Errorf("要写明只要最近的：%s", body)
	}
	summary, err := assembly.guard.Summary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spent := map[spending.Purpose]int64{}
	for _, purpose := range summary.ByPurpose {
		if micros := purpose.Spent.Total.Amount.Micros; micros != 0 {
			spent[purpose.Purpose] = micros
		}
	}
	if len(spent) != 1 || spent[spending.PurposeWatch] != 20_500 { // 1 万输入 0.01 + 100 输出 0.0005 + 搜一次 0.01
		t.Errorf("只记在盯着的上面、只记一遍：%v", spent)
	}
	if _, err := topics.Search(t.Context(), "iPhone", true); !errors.Is(err, spending.ErrOverBudget) || errors.Is(err, watches.ErrSearchesUsed) || server.Count() != 1 {
		t.Errorf("今天盯着的钱到了：%v，请求了 %d 次", err, server.Count())
	}

	settings.SearchOverflow = false
	assembly.settings = settings
	assembly.guard = spending.NewGuard(assembly.ledger, spending.Limits{Currency: money.USD, SearchDailyCredits: 1}, money.SameCurrencyOnly{}, assembly.logger)
	if searcher, meter, err = assembly.webSearch(free, spending.PurposeWatch, outage); err != nil {
		t.Fatal(err)
	}
	if _, err := (topicSearch{searcher: searcher, meter: meter}).Search(t.Context(), "iPhone", false); !errors.Is(err, watches.ErrSearchesUsed) {
		t.Errorf("次数用完、没有别的：%v", err)
	}
}
