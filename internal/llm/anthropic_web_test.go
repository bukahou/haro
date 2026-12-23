package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
)

const webStart = `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1000,"output_tokens":1}}}`

// searchedThenPaused 是想了一下、搜了一次、搜到两个网页以后停在半路的回答。
var searchedThenPaused = []string{webStart,
	`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"先搜"}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-1"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"q\"}"}}`,
	`{"type":"content_block_stop","index":1}`,
	`{"type":"content_block_start","index":2,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://a.example/1","title":"A","encrypted_content":"secret-a","page_age":null},{"type":"web_search_result","url":"https://b.example/2","title":"B","encrypted_content":"secret-b","page_age":null}]}}`,
	`{"type":"content_block_stop","index":2}`,
	`{"type":"message_delta","delta":{"stop_reason":"pause_turn","stop_sequence":null},"usage":{"output_tokens":30,"server_tool_use":{"web_search_requests":1,"web_fetch_requests":0}}}`,
	`{"type":"message_stop"}`,
}

var answeredWithCitation = []string{webStart,
	`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"搜到这些："}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"","citations":[]}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":"https://b.example/2","title":"B","encrypted_index":"i","cited_text":"9 時"}}}`,
	`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"9 点开门。"}}`,
	`{"type":"content_block_stop","index":1}`,
	`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":20}}`,
	`{"type":"message_stop"}`,
}

// scriptedServer 按次序回这几串事件，记下每次的请求。
func scriptedServer(t *testing.T, replies ...[]string) (url string, requests *[]map[string]any) {
	t.Helper()
	requests = &[]map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Error(err)
		}
		*requests = append(*requests, body)
		writeEvents(w, replies[min(len(*requests), len(replies))-1])
	}))
	t.Cleanup(server.Close)
	return server.URL, requests
}

// 停在半路时把这次的回答原样带回接着请求：思考和签名、搜索的调用、搜索结果的密文都在，工具清单不变；两次的用量、搜索次数合在一起。
func TestWebSearchContinuesPausedTurn(t *testing.T) {
	url, requests := scriptedServer(t, searchedThenPaused, answeredWithCitation)
	model := modelAt(t, url, nil, AnthropicOptions{Thinking: ThinkingAdaptive, Web: WebToolSearch})
	var last brain.ReplyDelta
	var text strings.Builder
	for delta, err := range model.StreamReply(t.Context(), oneQuestion) {
		if err != nil {
			t.Fatal(err)
		}
		text.WriteString(delta.Text)
		last = delta
	}
	if len(*requests) != 2 {
		t.Fatalf("要接着请求一次：%d", len(*requests))
	}
	first, second := (*requests)[0], (*requests)[1]
	if marshal(t, first["tools"]) != marshal(t, second["tools"]) || !strings.Contains(marshal(t, first["tools"]), `"max_uses":1`) {
		t.Errorf("工具清单不对：%s %s", marshal(t, first["tools"]), marshal(t, second["tools"]))
	}
	messages := second["messages"].([]any)
	carried := marshal(t, messages[len(messages)-1])
	for _, want := range []string{`"signature":"sig-1"`, `"thinking":"先搜"`, `"id":"srvtoolu_1"`, `"query":"q"`, `"encrypted_content":"secret-a"`, `"encrypted_content":"secret-b"`, `"tool_use_id":"srvtoolu_1"`} {
		if !strings.Contains(carried, want) {
			t.Errorf("接着请求时没有原样带回 %s：%s", want, carried)
		}
	}
	if last.Stop != brain.StopCompleted || last.Usage.WebSearches != 1 || last.Usage.PromptTokens != 2000 || last.Usage.OutputTokens != 50 {
		t.Errorf("结尾、用量不对：%+v %+v", last, last.Usage)
	}
	want := []brain.WebHit{{URL: "https://a.example/1", Title: "A"}, {URL: "https://b.example/2", Title: "B", Text: "9 点开门。"}}
	if last.Web == nil || !last.Web.Asked || marshal(t, last.Web.Hits) != marshal(t, want) {
		t.Errorf("搜到的不对：%+v", last.Web)
	}
	if text.String() != "搜到这些：9 点开门。" {
		t.Errorf("文字不对：%q", text.String())
	}
}

// 没用联网工具的模型遇到 pause_turn 照旧报错；一直停在半路的不会没完没了。
func TestPausedTurnIsBounded(t *testing.T) {
	url, requests := scriptedServer(t, searchedThenPaused)
	for _, c := range []struct {
		web  WebTool
		want int
	}{{"", 1}, {WebToolSearch, 1 + maxPauses}} {
		*requests = nil
		reply, err := brain.CollectReply(t.Context(), modelAt(t, url, nil, AnthropicOptions{Web: c.web}), oneQuestion)
		if err == nil || len(*requests) != c.want {
			t.Errorf("%q：请求了 %d 次，要 %d 次；%v", c.web, len(*requests), c.want, err)
		}
		if reply.Usage.WebSearches != c.want {
			t.Errorf("%q：搜了的每一次都要记：%+v", c.web, reply.Usage)
		}
	}
}

// 工具没做成（错误码在结果里）：交出错误码，不算搜过；断在搜的时候，开始了的那次算上。
func TestWebSearchFailureAndInterruption(t *testing.T) {
	failed := []string{webStart, searchedThenPaused[5], searchedThenPaused[7],
		`{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"web_search_tool_result_error","error_code":"unavailable"}}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`, `{"type":"message_stop"}`}
	for i := range failed {
		failed[i] = strings.Replace(failed[i], `"index":1,"content_block":{"type":"server`, `"index":0,"content_block":{"type":"server`, 1)
	}
	failed[2] = `{"type":"content_block_stop","index":0}`
	url, _ := scriptedServer(t, failed, failed[:3])
	model := modelAt(t, url, nil, AnthropicOptions{Web: WebToolSearch})
	reply, err := brain.CollectReply(t.Context(), model, oneQuestion)
	if err != nil || reply.Web == nil || reply.Web.Failure != "unavailable" || reply.Usage.WebSearches != 0 {
		t.Errorf("没搜成的：%+v %+v %v", reply.Web, reply.Usage, err)
	}
	reply, err = brain.CollectReply(t.Context(), model, oneQuestion)
	if err == nil || reply.Usage.WebSearches != 1 || !reply.Usage.Incomplete {
		t.Errorf("断在搜的时候，那一次要算上：%+v %v", reply.Usage, err)
	}
}

// 读网页：正文照原样交出；PDF 没有文字，只有模型写的。
func TestWebFetchReturnsPageText(t *testing.T) {
	page := func(source string) []string {
		return []string{webStart,
			`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_2","name":"web_fetch","input":{"url":"https://a.example/1"}}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_2","content":{"type":"web_fetch_result","url":"https://a.example/1","retrieved_at":"2026-12-23T00:00:00Z","content":{"type":"document","source":` + source + `,"title":"T","citations":null}}}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"摘出来的"}}`,
			`{"type":"content_block_stop","index":2}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":1}}}`, `{"type":"message_stop"}`}
	}
	url, requests := scriptedServer(t, page(`{"type":"text","media_type":"text/plain","data":"正文"}`), page(`{"type":"base64","media_type":"application/pdf","data":"JVBE"}`))
	model := modelAt(t, url, nil, AnthropicOptions{Web: WebToolFetch})
	for _, want := range []string{"正文", ""} {
		reply, err := brain.CollectReply(t.Context(), model, oneQuestion)
		if err != nil || len(reply.Web.Pages) != 1 || reply.Web.Pages[0] != (brain.WebPage{URL: "https://a.example/1", Title: "T", Text: want}) || reply.Text != "摘出来的" {
			t.Errorf("读到的不对：%+v %v", reply, err)
		}
	}
	if tools := marshal(t, (*requests)[0]["tools"]); !strings.Contains(tools, `"type":"web_fetch_20250910"`) || !strings.Contains(tools, `"max_content_tokens":10000`) {
		t.Errorf("工具不对：%s", tools)
	}
}

func marshal(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
