package llm

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/llm/llmtest"
)

const (
	searchedPages = `{"results":[{"title":"甲","url":"https://a.example/1","snippet":"28 度"},{"title":"乙","url":"https://b.example/2","snippet":"30 度"}]}`
	readPage      = `{"pages":[{"url":"https://b.example/2","content":"明天 30 度"}],"not_read":[{"url":"https://c.example","reason":"没有读到"}]}`
)

// searchedConversation 是搜过、读过网页的一段对话：上一轮搜索，这一轮（开着思考）读网页。
func searchedConversation() brain.ChatRequest {
	return brain.ChatRequest{Messages: []brain.ChatMessage{
		{Role: brain.RoleSystem, Text: "你是 haro。"},
		{Role: brain.RoleUser, Text: "天气"},
		{Role: brain.RoleAssistant, Text: "我查一下。", ToolCalls: []brain.ToolCall{{ID: "s1", Name: "web_search", Arguments: map[string]any{"query": "天气"}}}},
		{Role: brain.RoleTool, ToolName: "web_search", ToolCallID: "s1", Text: searchedPages},
		{Role: brain.RoleAssistant, Text: "28 度。"},
		{Role: brain.RoleUser, Text: "明天呢"},
		{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "r1", Name: "read_web_pages", Arguments: map[string]any{"urls": []any{"https://b.example/2"}}}},
			Replay: &brain.ProviderReplay{Provider: claudeReplayProvider, Data: []byte(`[{"type":"thinking","thinking":"看乙","signature":"sig"},{"type":"tool_use","tool_use_id":"r1"}]`)}},
		{Role: brain.RoleTool, ToolName: "read_web_pages", ToolCallID: "r1", Text: readPage},
	}, Tools: []brain.ToolSpec{{Name: "web_search", Description: "搜", Parameters: json.RawMessage(`{"type":"object"}`)}}}
}

// citableForTest 把上面两个结果列成资料：搜索的两条，读到的一页带一句说明。
func citableForTest(messages []brain.ChatMessage) map[int][]brain.CitableResult {
	page := func(url, title string) brain.Source {
		return brain.Source{Kind: brain.SourceWeb, URL: url, Title: title}
	}
	citable := map[int][]brain.CitableResult{}
	for i, message := range messages {
		switch message.Text {
		case searchedPages:
			citable[i] = []brain.CitableResult{{Source: page("https://a.example/1", "甲"), Text: "28 度"}, {Source: page("https://b.example/2", "乙"), Text: "30 度"}}
		case readPage:
			citable[i] = []brain.CitableResult{{Source: page("https://b.example/2", "乙"), Text: "明天 30 度", Note: "c 没有读到"}}
		}
	}
	return citable
}

// 关着引用时，发给 Claude 的请求和加这个功能之前逐字节一样（golden 是用那时的程序写下的；
// 之后只改过两处：一轮里连着调工具的那个缓存断点改成留 5 分钟；工具结果不再写 "is_error":false，那是接口的默认值）。
func TestRequestWithoutCitationsIsUnchanged(t *testing.T) {
	golden, err := os.ReadFile("testdata/request-before-citations.json")
	if err != nil {
		t.Fatal(err)
	}
	server := llmtest.NewClaudeServer(t, llmtest.Script{Events: textThenToolEvents}, llmtest.Script{Events: textThenToolEvents})
	send := func(citable brain.CitableResults) string {
		model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", server.URL, server.Client()), Model: "claude-haiku-5-5",
			MaxTokens: 800, Effort: "low", Thinking: ThinkingAdaptive, CacheTTL: CacheTTL1h, Citable: citable})
		params, _, err := model.request(searchedConversation())
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	if got := send(nil); got != strings.TrimSpace(string(golden)) {
		t.Errorf("请求变了：\n%s\n原来：\n%s", got, golden)
	}
	if send(citableForTest) == strings.TrimSpace(string(golden)) { // 对照：开着时要不一样
		t.Error("开着引用时请求应该换写法")
	}
}

// 开着时：资料各是一个开着引用的 search_result 块（同一个工具结果里全是它），说明跟在最后一份后面；缓存断点、思考块照旧。
func TestCitableResultsAreSearchResultBlocks(t *testing.T) {
	server := llmtest.NewClaudeServer(t, llmtest.Script{Events: textThenToolEvents})
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", server.URL, server.Client()), Model: "claude-haiku-5-5",
		MaxTokens: 800, Thinking: ThinkingAdaptive, Citable: citableForTest})
	for _, err := range model.StreamReply(t.Context(), searchedConversation()) {
		if err != nil {
			t.Fatal(err)
		}
	}
	var body struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	raw, _ := json.Marshal(server.Request(0))
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	searched, read := body.Messages[2].Content[0], body.Messages[len(body.Messages)-1].Content[0]
	block := func(url, title string, texts ...string) any {
		content := []any{}
		for _, text := range texts {
			content = append(content, map[string]any{"type": "text", "text": text})
		}
		return map[string]any{"type": "search_result", "source": url, "title": title, "content": content, "citations": map[string]any{"enabled": true}}
	}
	if want := []any{block("https://a.example/1", "甲", "28 度"), block("https://b.example/2", "乙", "30 度")}; !reflect.DeepEqual(searched["content"], want) {
		t.Errorf("搜索的结果 = %v", searched["content"])
	}
	if want := []any{block("https://b.example/2", "乙", "明天 30 度", "c 没有读到")}; !reflect.DeepEqual(read["content"], want) {
		t.Errorf("读网页的结果 = %v", read["content"])
	}
	if read["cache_control"] == nil || read["tool_use_id"] != "call_1" {
		t.Errorf("缓存断点、调用编号照旧：%v", read)
	}
	if thinking := body.Messages[len(body.Messages)-2].Content[0]; thinking["type"] != "thinking" {
		t.Errorf("思考块照样带回：%v", thinking)
	}
}

// 引用随文字交出：编号跨消息数，引用在文字前、后到都行；指不回发出去的资料的、只引用了说明的不算；网址用发出去的那份。
func TestCitationsComeWithTheText(t *testing.T) {
	cite := func(index string, source string, start, end string) string {
		return `{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"type":"search_result_location","cited_text":"…","source":"` +
			source + `","title":"乙","search_result_index":` + index + `,"start_block_index":` + start + `,"end_block_index":` + end + `}}}`
	}
	text := func(index, text string) string {
		return `{"type":"content_block_delta","index":` + index + `,"delta":{"type":"text_delta","text":"` + text + `"}}`
	}
	start := func(index string) string {
		return `{"type":"content_block_start","index":` + index + `,"content_block":{"type":"text","text":""}}`
	}
	stop := func(index string) string { return `{"type":"content_block_stop","index":` + index + `}` }
	events := []string{textThenToolEvents[0], start("0"), text("0", "明天"), stop("0"),
		start("1"), cite("2", "https://b.example/2", "0", "1"), text("1", "30"), text("1", " 度"), cite("0", "https://a.example/1", "0", "1"),
		cite("1", "https://b.example/2", "0", "1"), cite("9", "https://z.example", "0", "1"), cite("0", "https://别的.example", "0", "1"), stop("1"),
		start("2"), text("2", "。c 没读到"), strings.Replace(cite("2", "https://b.example/2", "1", "2"), `"index":1`, `"index":2`, 1), stop("2"),
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":42}}`, `{"type":"message_stop"}`}
	server := llmtest.NewClaudeServer(t, llmtest.Script{Events: events})
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", server.URL, server.Client()), Model: "claude-haiku-5-5",
		MaxTokens: 800, Citable: citableForTest})
	written := ""
	var cited []string
	var urls []string
	for delta, err := range model.StreamReply(t.Context(), searchedConversation()) {
		if err != nil {
			t.Fatal(err)
		}
		written += delta.Text
		if delta.Cited != nil {
			cited = append(cited, written[len(written)-delta.Cited.Bytes:])
			for _, source := range delta.Cited.Sources {
				urls = append(urls, source.URL)
			}
		}
	}
	if written != "明天30 度。c 没读到" || !reflect.DeepEqual(cited, []string{"30 度"}) ||
		!reflect.DeepEqual(urls, []string{"https://b.example/2", "https://a.example/1"}) {
		t.Errorf("文字 %q，引用 %q → %q", written, cited, urls)
	}
}
