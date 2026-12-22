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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/bukahou/haro/internal/brain"
)

// 2026-11-18 集群实测的 bug：聊天、摘要、调查各建一个 Claude 客户端，各自拿同一张集群令牌去换（令牌带 jti，只能换一次），
// 第一个之后全被拒（401）。这几个测试守住「全进程共用一个 ClaudeAPI」。

// 一次只说「好」的回答。
var shortTextEvents = []string{
	`{"type":"message_start","message":{"id":"msg_s","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":1}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"好"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
	`{"type":"message_stop"}`,
}

func writeEvents(w http.ResponseWriter, events []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		var head struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(event), &head)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", head.Type, event)
	}
}

// workloadIdentityServer 是假的 Claude API + 换令牌接口：同一张身份令牌只能换一次（和集群令牌带 jti 时一样）。
type workloadIdentityServer struct {
	*httptest.Server
	mu        sync.Mutex
	exchanges int
	rejected  int // 拿已经换过的身份令牌来换、被拒的次数
	used      map[string]bool
}

func newWorkloadIdentityServer(t *testing.T) *workloadIdentityServer {
	t.Helper()
	server := &workloadIdentityServer{used: map[string]bool{}}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/oauth/token":
			var body struct {
				Assertion string `json:"assertion"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			server.mu.Lock()
			reused := server.used[body.Assertion]
			server.used[body.Assertion] = true
			server.exchanges++
			server.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if reused {
				server.mu.Lock()
				server.rejected++
				server.mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"Authentication failed"}}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"sk-ant-oat01-fake","token_type":"Bearer","expires_in":3600,"scope":"workspace:developer"}`)
		case "/v1/messages":
			if r.Header.Get("Authorization") != "Bearer sk-ant-oat01-fake" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"bad token"}}`)
				return
			}
			writeEvents(w, shortTextEvents)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *workloadIdentityServer) rejectedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejected
}

func (s *workloadIdentityServer) exchangeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exchanges
}

// useWorkloadIdentity 让 SDK 走 Workload Identity Federation（和集群里一样），并清掉会排在它前面的凭证变量。
func useWorkloadIdentity(t *testing.T) {
	t.Helper()
	for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE", "ANTHROPIC_BASE_URL",
		"ANTHROPIC_WORKSPACE_ID", "ANTHROPIC_SERVICE_ACCOUNT_ID", "ANTHROPIC_IDENTITY_TOKEN"} {
		if value, ok := os.LookupEnv(name); ok { // 设成空串也会占住它在凭证链里的位置：要真的去掉
			os.Unsetenv(name)
			t.Cleanup(func() { os.Setenv(name, value) })
		}
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("header.payload.signature"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_CONFIG_DIR", t.TempDir()) // 不读开发机上真的登录档案
	t.Setenv("ANTHROPIC_FEDERATION_RULE_ID", "fdrl_test")
	t.Setenv("ANTHROPIC_ORGANIZATION_ID", "00000000-0000-0000-0000-000000000000")
	t.Setenv("ANTHROPIC_IDENTITY_TOKEN_FILE", tokenFile)
}

func replyText(t *testing.T, model brain.ChatModel) (string, error) {
	t.Helper()
	text, _, _, err := collect(t, model.StreamReply(context.Background(), brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "?"}}}))
	return text, err
}

func TestClaudeAPISharedByModelsExchangesIdentityTokenOnce(t *testing.T) {
	useWorkloadIdentity(t)
	server := newWorkloadIdentityServer(t)
	shared := claudeAPIForTest("", server.URL, server.Client())
	// 不同用途的设置不同（主对话快速失败、调查重试），但共用同一个客户端
	chat := NewAnthropicChatModel(AnthropicOptions{API: shared, Model: "claude-haiku-5-5", MaxTokens: 100, FirstTokenTimeout: 5 * time.Second})
	summary := NewAnthropicChatModel(AnthropicOptions{API: shared, Model: "claude-haiku-5-5", MaxTokens: 300})
	research := NewAnthropicChatModel(AnthropicOptions{API: shared, Model: "claude-haiku-5-5", MaxTokens: 100, MaxRetries: 2})
	for name, model := range map[string]*AnthropicChatModel{"聊天": chat, "摘要": summary, "调查": research} {
		if text, err := replyText(t, model); err != nil || text != "好" {
			t.Errorf("%s：%q %v", name, text, err)
		}
	}
	if got := server.exchangeCount(); got != 1 {
		t.Errorf("共用一个客户端时只应换 1 次令牌，实际 %d 次", got)
	}

	// 阳性对照：各建各的客户端（修之前的做法）⇒ 第二个客户端拿同一张身份令牌去换，被拒
	separate := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("", server.URL, server.Client()),
		Model: "claude-haiku-5-5", MaxTokens: 100})
	if _, err := replyText(t, separate); err == nil || server.rejectedCount() != 1 {
		t.Errorf("另建的客户端拿同一张身份令牌去换应被拒（被拒 %d 次）并报错，实际 %v", server.rejectedCount(), err)
	}
}

// 等不到 Claude 开始回答：在 FirstTokenTimeout 内报错，而且不能被当成「主人打断了」——退路要接手。
func TestAnthropicFirstTokenTimeoutHandsOverToFallback(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select { // 一直不开始回答
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", slow.URL, slow.Client()),
		Model: "claude-haiku-5-5", MaxTokens: 100, FirstTokenTimeout: 100 * time.Millisecond})

	started := time.Now()
	_, err := replyText(t, model)
	if !errors.Is(err, errNoFirstToken) || errors.Is(err, context.Canceled) {
		t.Fatalf("应报「没等到开始回答」且不包着 context.Canceled：%v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("应在约 100 ms 后放弃，实际等了 %v", elapsed)
	}

	local := &scriptedModel{deltas: []brain.ReplyDelta{{Text: "本地回答"}}}
	fallback := NewFallbackChatModel(model, "cloud", local, "local", time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if text, err := replyText(t, fallback); err != nil || text != "本地回答" {
		t.Errorf("退路应接手：%q %v", text, err)
	}
}

// 缓存断点 ② 打在「上一轮结束处」：这一轮主人的话（附着每轮都变的「现在的情况」）在断点之后；
// 断点 ③：一轮里连着调工具时打在最后一个工具结果上，这一轮的下一步从缓存读已有的工具往来。
func TestAnthropicMarksPreviousTurnForCache(t *testing.T) {
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", "", nil), Model: "claude-haiku-5-5", MaxTokens: 100})
	system := brain.ChatMessage{Role: brain.RoleSystem, Text: "你是 haro。"}
	cases := []struct {
		name     string
		messages []brain.ChatMessage
		marked   []string // 依次带断点的那几块里出现的文字；空 = 不该有断点
	}{
		{"第一轮：前面没有对话", []brain.ChatMessage{system, {Role: brain.RoleUser, Text: "现在 10 点。你好"}}, nil},
		{"上一轮的回答", []brain.ChatMessage{system,
			{Role: brain.RoleUser, Text: "你好"}, {Role: brain.RoleAssistant, Text: "上一轮的回答"},
			{Role: brain.RoleUser, Text: "现在 10 点。几点了"}}, []string{"上一轮的回答"}},
		{"这一轮正在调工具", []brain.ChatMessage{system,
			{Role: brain.RoleUser, Text: "你好"}, {Role: brain.RoleAssistant, Text: "上一轮的回答"},
			{Role: brain.RoleUser, Text: "现在 10 点。天气"},
			{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "w", Name: "get_weather"}}},
			{Role: brain.RoleTool, ToolName: "get_weather", ToolCallID: "w", Text: "晴"}}, []string{"上一轮的回答", "晴"}},
		{"第一轮就在调工具（后台调查）", []brain.ChatMessage{system,
			{Role: brain.RoleUser, Text: "查一下"},
			{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "s", Name: "search_web"}}},
			{Role: brain.RoleTool, ToolName: "search_web", ToolCallID: "s", Text: "搜到的结果"}}, []string{"搜到的结果"}},
		{"上一轮有工具往来", []brain.ChatMessage{system,
			{Role: brain.RoleUser, Text: "记一下"},
			{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "n", Name: "save_note"}}},
			{Role: brain.RoleTool, ToolName: "save_note", ToolCallID: "n", Text: "已记下"},
			{Role: brain.RoleAssistant, Text: "记下了"},
			{Role: brain.RoleUser, Text: "现在 10 点。还有呢"}}, []string{"记下了"}},
	}
	for _, c := range cases {
		params, _, err := model.request(brain.ChatRequest{Messages: c.messages})
		if err != nil {
			t.Fatal(err)
		}
		var marked []string
		for _, message := range params.Messages {
			var blocks []string
			raw, _ := json.Marshal(message)
			var decoded struct {
				Content []map[string]any `json:"content"`
			}
			_ = json.Unmarshal(raw, &decoded)
			for _, block := range decoded.Content {
				if block["cache_control"] != nil {
					text, _ := json.Marshal(block)
					blocks = append(blocks, string(text))
				}
			}
			marked = append(marked, blocks...)
		}
		matches := len(marked) == len(c.marked)
		for i := 0; matches && i < len(marked); i++ {
			matches = strings.Contains(marked[i], c.marked[i])
		}
		if !matches {
			t.Errorf("%s：断点应依次打在 %q 这几块，实际 %v", c.name, c.marked, marked)
		}
	}
}

// 就绪检查数一次 token：成功 = 凭证能用；401 / 403 按状态码认出是认证失败（不看说明文字）。
func TestClaudeCheckCredentials(t *testing.T) {
	status := http.StatusOK
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(w, `{"input_tokens":3}`)
			return
		}
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer server.Close()
	api := claudeAPIForTest("test-key", server.URL, server.Client())

	if err := api.CheckCredentials(context.Background(), "claude-haiku-5-5"); err != nil {
		t.Fatalf("数 token 成功应算正常：%v", err)
	}
	if len(paths) != 1 || paths[0] != "/v1/messages/count_tokens" {
		t.Errorf("只应请求数 token 的接口（不调用模型）：%v", paths)
	}
	status = http.StatusUnauthorized
	err := api.CheckCredentials(context.Background(), "claude-haiku-5-5")
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("认证失败应保留带状态码的错误：%v", err)
	}
	if len(paths) != 2 {
		t.Errorf("就绪检查不重试：请求了 %d 次", len(paths))
	}
}

// 回答被打断（请求被取消）：Claude 在流的开头报了输入，结尾才报输出；照样交出知道的输入，输出不编，标不完整。
func TestClaudeReportsPartialUsageWhenCancelled(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeEvents(w, []string{
			`{"type":"message_start","message":{"id":"msg_p","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1200,"cache_read_input_tokens":800,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"从前"}}`,
		})
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done() // 还在生成
	}))
	defer server.Close()
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", server.URL, server.Client()), Model: "claude-haiku-5-5", MaxTokens: 100})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var usage *brain.ReplyUsage
	for delta, err := range model.StreamReply(ctx, brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "讲个故事"}}}) {
		if delta.Text != "" {
			<-started
			cancel() // 主人打断
		}
		if delta.Usage != nil {
			usage = delta.Usage
		}
		if err != nil {
			break
		}
	}
	if usage == nil || !usage.Incomplete || usage.TokensUnknown || usage.PromptTokens != 2000 || usage.CacheReadTokens != 800 || usage.OutputTokens != 0 {
		t.Errorf("被取消时应交出开头报的输入（含缓存读）、输出不编、标不完整：%+v", usage)
	}
}

// 凭证：填了 haro 自己的 key 就用它；没填时只认配齐的 Workload Identity Federation，缺什么写明。
func TestClaudeCredentialChoice(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	wif := map[string]string{"ANTHROPIC_FEDERATION_RULE_ID": "fdrl_test", "ANTHROPIC_ORGANIZATION_ID": "00000000-0000-0000-0000-000000000000",
		"ANTHROPIC_IDENTITY_TOKEN_FILE": "/var/run/secrets/token"}
	if _, err := claudeCredential("haro-key", env(nil)); err != nil {
		t.Errorf("填了 key 应直接用：%v", err)
	}
	if _, err := claudeCredential("", env(wif)); err != nil {
		t.Errorf("没填 key、WIF 配齐了应通过：%v", err)
	}
	if _, err := claudeCredential("", env(map[string]string{"ANTHROPIC_API_KEY": "claude-code-key"})); err == nil ||
		!strings.Contains(err.Error(), "HARO_ANTHROPIC_API_KEY") {
		t.Errorf("没填 key 时不能用环境里别的 key（开发机上是 Claude Code 的）：%v", err)
	}
	partial := map[string]string{"ANTHROPIC_FEDERATION_RULE_ID": "fdrl_test"}
	if _, err := claudeCredential("", env(partial)); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_ORGANIZATION_ID") {
		t.Errorf("WIF 没配齐要写明缺什么：%v", err)
	}
	noToken := map[string]string{"ANTHROPIC_FEDERATION_RULE_ID": "fdrl_test", "ANTHROPIC_ORGANIZATION_ID": "00000000-0000-0000-0000-000000000000"}
	if _, err := claudeCredential("", env(noToken)); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_IDENTITY_TOKEN_FILE") {
		t.Errorf("没有身份令牌也算没配齐：%v", err)
	}
}

// 建客户端时同样只认 key 或配齐的 WIF：环境里只有 ANTHROPIC_API_KEY 时建不起来，不悄悄拿它去花钱。
func TestClaudeAPIIgnoresAmbientKey(t *testing.T) {
	for _, name := range []string{"ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_ORGANIZATION_ID", "ANTHROPIC_IDENTITY_TOKEN_FILE", "ANTHROPIC_IDENTITY_TOKEN"} {
		t.Setenv(name, "")
	}
	t.Setenv("ANTHROPIC_API_KEY", "claude-code-key")
	if api, err := NewClaudeAPI("", "", nil); err == nil {
		t.Errorf("环境里只有 ANTHROPIC_API_KEY 时不该建得起来：%v", api)
	}
}
