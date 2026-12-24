package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/bukahou/haro/internal/brain"
)

func modelAt(t *testing.T, url string, client *http.Client, options AnthropicOptions) *AnthropicChatModel {
	t.Helper()
	api, err := NewClaudeAPI("test-key", url, client)
	if err != nil {
		t.Fatal(err)
	}
	options.API, options.Model = api, "claude-haiku-5-5"
	if options.MaxTokens == 0 {
		options.MaxTokens = 100
	}
	return NewAnthropicChatModel(options)
}

// thinkingOnly 是把输出上限全用在思考上的回答。
var thinkingOnly = []string{
	`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":30000,"output_tokens":1}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":8000}}`,
	`{"type":"message_stop"}`,
}

// eventServer 每次请求都回这一串事件；status 不是 200 时回那个状态的错误。count 数请求。
func eventServer(t *testing.T, events []string, status int, count *int) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		*count++
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"not supported"}}`)
			return
		}
		writeEvents(w, events)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

var oneQuestion = brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "u"}}}

// 同样的请求组装多少次字节都一样（工具定义在提示词缓存的最前面，字节一变后面全部重付）；参数定义原来的内容都还在。
func TestRequestBytesAreStable(t *testing.T) {
	model := modelAt(t, "http://127.0.0.1:1", nil, AnthropicOptions{})
	const schema = `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`
	seen := map[string]bool{}
	for range 50 {
		var tools []brain.ToolSpec
		for i := range 5 {
			tools = append(tools, brain.ToolSpec{Name: fmt.Sprintf("tool_%d", i), Parameters: json.RawMessage(schema)})
		}
		params, _, err := model.request(brain.ChatRequest{Messages: oneQuestion.Messages, Tools: tools})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		seen[string(data)] = true
	}
	if len(seen) != 1 {
		t.Errorf("出现了 %d 种不同的字节", len(seen))
	}
	for data := range seen {
		for _, part := range []string{`"$schema"`, `"additionalProperties":false`, `"required":["q"]`, `"type":"object"`, `"properties":{"q"`} {
			if !strings.Contains(data, part) {
				t.Errorf("少了 %s：%s", part, data)
			}
		}
	}
}

// 空的、只有空白的文字不发空文字块（接口不收）：工具结果写明没有内容，助手只有空白的话不带。
func TestNoEmptyTextBlocks(t *testing.T) {
	_, converted := withoutCitations([]brain.ChatMessage{
		{Role: brain.RoleUser, Text: "查一下"},
		{Role: brain.RoleAssistant, Text: "\n\n", ToolCalls: []brain.ToolCall{{ID: "a", Name: "read"}}},
		{Role: brain.RoleTool, ToolName: "read", ToolCallID: "a", Text: " "},
	})
	data, err := json.Marshal(converted)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), emptyToolResult) || strings.Contains(string(data), `"text":" "`) || strings.Contains(string(data), `"text":"\n\n"`) {
		t.Errorf("%s", data)
	}
}

// HTTP/2 上流读到一半被重置，和 HTTP/1.1 断开一样算连不上。
func TestHTTP2ResetIsUnavailable(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		writeEvents(w, shortTextEvents[:3])
		w.(http.Flusher).Flush()
		time.Sleep(20 * time.Millisecond)
		panic(http.ErrAbortHandler)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	_, err := brain.CollectReply(t.Context(), modelAt(t, server.URL, server.Client(), AnthropicOptions{}), oneQuestion)
	if !errors.Is(err, brain.ErrModelUnavailable) {
		t.Errorf("应算连不上：%v", err)
	}
}

// 连上之后一直在想、不开口：到「等它开口」的期限就放手，算连不上；开口之后不再管。
func TestThinkingTooLongGivesUp(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		writeEvents(w, thinkingOnly[:2])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	options := AnthropicOptions{FirstTokenTimeout: 50 * time.Millisecond, FirstOutputTimeout: 150 * time.Millisecond, RequestTimeout: 5 * time.Second}
	started := time.Now()
	reply, err := brain.CollectReply(t.Context(), modelAt(t, server.URL, nil, options), oneQuestion)
	if elapsed := time.Since(started); !errors.Is(err, brain.ErrModelUnavailable) || elapsed > 2*time.Second || elapsed < 100*time.Millisecond {
		t.Errorf("等了 %v：%v", elapsed, err)
	}
	if reply.Usage.PromptTokens != 30000 {
		t.Errorf("输入照样记账：%+v", reply.Usage)
	}
}

// 放行试探的那一句还没得到结果就被打断：不算通了，也不告诉模型「恢复了」。
func TestInterruptedTrialIsNotRecovery(t *testing.T) {
	breaker := NewUnavailabilityBreaker(20*time.Millisecond, slog.New(slog.DiscardHandler))
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer hang.Close()
	model := breaker.Guard(modelAt(t, hang.URL, nil, AnthropicOptions{FirstTokenTimeout: 50 * time.Millisecond}))
	if _, err := brain.CollectReply(t.Context(), model, oneQuestion); !errors.Is(err, brain.ErrModelUnavailable) {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
	defer cancel()
	if _, err := brain.CollectReply(ctx, model, oneQuestion); err == nil {
		t.Fatal("被打断应报错")
	}
	if lines := breaker.Brief("").Lines; len(lines) != 0 {
		t.Errorf("一次都没连上，却说恢复了：%q", lines)
	}
}

// 强模型一个字都没说就结束（思考把输出上限用完了）：由前台接着答。
func TestSilentPrimaryFallsBack(t *testing.T) {
	var strongCalls, frontCalls int
	strong := modelAt(t, eventServer(t, thinkingOnly, http.StatusOK, &strongCalls), nil, AnthropicOptions{})
	front := modelAt(t, eventServer(t, shortTextEvents, http.StatusOK, &frontCalls), nil, AnthropicOptions{})
	model := NewFallbackChatModel(strong, "强模型", front, "前台", time.Minute, slog.New(slog.DiscardHandler))
	reply, err := brain.CollectReply(t.Context(), model, oneQuestion)
	if err != nil || reply.Text == "" || strongCalls != 1 || frontCalls != 1 {
		t.Errorf("回答 %q（%v），强模型 %d 次、前台 %d 次", reply.Text, err, strongCalls, frontCalls)
	}
}

// 工具参数里的 64 位编号一位都不变；平常的数照旧是 float64。
func TestLargeIntegerArgumentsAreExact(t *testing.T) {
	arguments, err := decodeArguments([]byte(`{"id":1234567890123456789,"n":3,"list":[9007199254740993],"x":1.5}`))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(arguments)
	if string(data) != `{"id":1234567890123456789,"list":[9007199254740993],"n":3,"x":1.5}` {
		t.Errorf("%s", data)
	}
	if _, ok := arguments["n"].(float64); !ok {
		t.Errorf("平常的数应是 float64：%T", arguments["n"])
	}
}

// 启动时核对设置：模型不收思考的写法、没有这个模型，要认得出来；收的不报错。
func TestCheckSettings(t *testing.T) {
	for status, want := range map[int]error{http.StatusBadRequest: brain.ErrRequestRejected, http.StatusNotFound: ErrModelNotFound} {
		var count int
		if err := modelAt(t, eventServer(t, nil, status, &count), nil, AnthropicOptions{}).CheckSettings(t.Context()); !errors.Is(err, want) {
			t.Errorf("%d：%v", status, err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":3}`)
	}))
	defer server.Close()
	if err := modelAt(t, server.URL, nil, AnthropicOptions{Thinking: ThinkingAdaptive}).CheckSettings(t.Context()); err != nil {
		t.Errorf("收的不报错：%v", err)
	}
}

// withoutCitations 是没开引用时的消息转换。
func withoutCitations(messages []brain.ChatMessage) (string, []anthropic.MessageParam) {
	system, converted, _, _ := convertMessages(messages, nil)
	return system, converted
}
