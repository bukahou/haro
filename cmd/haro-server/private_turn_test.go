package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/pdfpages/pdfsample"
	"github.com/bukahou/haro/internal/research"
)

// logged 是写到内存里的日志。
type logged struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// leakyCloud 是一个什么都往外带的模型服务：搜的词、结论、写坏的参数、报错里都有 secret。failing 时每次都回 400。
type leakyCloud struct {
	*httptest.Server
	mu      sync.Mutex
	failing map[string]bool // 只有交这个工具时才回 400；"" = 全部
	asked   map[string]int
}

func newLeakyCloud(t *testing.T, secret string) *leakyCloud {
	cloud := &leakyCloud{failing: map[string]bool{}, asked: map[string]int{}}
	cloud.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct{ Function struct{ Name string } }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tool, arguments := "", any(nil)
		for _, offered := range body.Tools {
			switch offered.Function.Name {
			case "submit_conclusion", "report_changes", "submit_share":
				tool = offered.Function.Name
			}
		}
		cloud.mu.Lock()
		cloud.asked[tool]++
		turn, failing := cloud.asked[tool], cloud.failing[tool] || cloud.failing[""]
		cloud.mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"error":{"type":"invalid_request_error","message":"看不懂 %s"}}`, secret)
			return
		}
		switch tool {
		case "submit_conclusion":
			switch turn % 3 {
			case 1:
				tool, arguments = "search_web", map[string]any{"query": secret + " 怎么治"}
			case 2:
				arguments = map[string]any{secret: secret} // 写坏的参数
			default:
				arguments = map[string]any{"conclusion": secret + " 要看医生", "sources": []string{"https://" + secret + ".example/1"}}
			}
		case "report_changes":
			arguments = map[string]any{"changes": []string{secret + " 便宜了"}}
		case "submit_share":
			arguments = map[string]any{"title": secret, "conclusion": secret + " 12345"} // 多写了数字
		}
		written, _ := json.Marshal(arguments)
		call, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant",
			"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("c%d", turn), "type": "function", "function": map[string]any{"name": tool, "arguments": string(written)}}}}}}})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", call)
	}))
	t.Cleanup(cloud.Close)
	return cloud
}

// leakySearch 是假的联网搜索（Tavily 的工具服务），结果里都是 secret。
func leakySearch(t *testing.T, secret string) string {
	server := mcp.NewServer(&mcp.Implementation{Name: "fake"}, nil)
	found := map[string]any{"results": []any{map[string]any{"title": secret, "url": "https://" + secret + ".example/1", "content": secret, "raw_content": secret, "score": 0.9}}}
	for _, name := range []string{"tavily_search", "tavily_extract"} {
		mcp.AddTool(server, &mcp.Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
			text, _ := json.Marshal(found)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, nil, nil
		})
	}
	listening := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(listening.Close)
	return listening.URL
}

func (c *leakyCloud) fail(tool string, failing bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failing[tool] = failing
}

// 无痕对话（家里别人的对话同一个标记）里从头走到尾 —— 发文件、带着一条问、派调查、搜、写坏参数、再查一次、和上次比、分享，成的、没成的都来一遍 ——
// 日志里找不到一个字。对照：平常的对话同样走一遍，日志里有。
func TestPrivateTurnLeavesNothingInTheLog(t *testing.T) {
	const secret = "HIMITSU"
	walk := func(t *testing.T, incognito bool) string {
		cloud, written := newLeakyCloud(t, secret), &logged{}
		logger := slog.New(slog.NewTextHandler(written, &slog.HandlerOptions{Level: slog.LevelDebug}))
		kit, err := buildTestTooling(t, func(settings *config.ServerSettings) {
			settings.CloudLLMURL, settings.TavilyMCPURL = cloud.URL, leakySearch(t, secret)
		}, logger)
		if err != nil {
			t.Fatal(err)
		}
		store, err := conversationstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "conversations.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		book := brain.NewConversationBook(store, brain.Options{}, logger)
		say := func(input brain.TextInput, replies ...braintest.Reply) {
			t.Helper()
			session := brain.NewSession(brain.Components{Front: brain.Agent{Model: braintest.NewModel(t, replies...), MaxSteps: 8}, Tools: kit.toolbox, Conversations: book,
				TextOnly: true, Incognito: incognito}, brain.Options{}, logger)
			defer session.Close()
			input.Person = "主人"
			if err := session.SubmitText(input); err != nil {
				t.Fatalf("%v\n%s", err, written)
			}
			braintest.CollectUntilDone(t, session)
		}
		finished := func(id int64) {
			t.Helper()
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if task, err := kit.research.Task(t.Context(), "主人", id); err == nil && task.Status.Finished() {
					return
				}
			}
			t.Fatalf("调查 #%d 没结束\n%s", id, written)
		}
		again := func(id int64) { // App 里点的：请求上没有「这一轮不写」的标记
			t.Helper()
			task, err := kit.research.Again(t.Context(), "主人", id)
			if err != nil {
				t.Fatalf("%v\n%s", err, written)
			}
			finished(task.ID)
			if _, err := kit.research.Share(t.Context(), "主人", id); err != nil {
				t.Fatalf("%v\n%s", err, written)
			}
		}
		file := brain.File{FileAttachment: brain.FileAttachment{ID: "f1", Kind: brain.FilePDF, Name: secret + ".pdf", Pages: 1, Bytes: 900}, Content: func() ([]byte, error) { return pdfsample.Pages(1, 0), nil }}
		say(brain.TextInput{Text: secret + " 病", Files: []brain.File{file}}, braintest.Reply{Err: fmt.Errorf("%w：%s", brain.ErrRequestRejected, secret)}, braintest.Say(secret))
		say(brain.TextInput{Text: secret, About: &brain.About{Kind: brain.AboutTodo, ID: "7", Label: secret}, Lookup: &brain.ToolCall{Name: "list_todos", Arguments: map[string]any{"id": secret}}},
			braintest.Call(research.StartTool, map[string]any{"question": secret + " 怎么治", "tell_aloud": false, "depth": "normal"}), braintest.Say("在查了。"))
		finished(1)
		again(1)
		cloud.fail("report_changes", true)
		cloud.fail("submit_share", true)
		again(2)
		cloud.fail("submit_conclusion", true)
		again(3)
		return written.String()
	}
	private := walk(t, true)
	for _, expected := range []string{"派出调查", "调查：搜索", "调查结束", "没和上一次的结论比成", "能发给别人的一份多写了数字", "能发给别人的一份没写成", "去掉这一句带的文件再试一次", "调用工具"} {
		if !strings.Contains(private, expected) {
			t.Errorf("日志里应有「%s」这一行：这一步没走到", expected)
		}
	}
	for line := range strings.Lines(private) {
		if strings.Contains(line, secret) {
			t.Errorf("写进了日志：%s", line)
		}
	}
	if !strings.Contains(walk(t, false), secret) {
		t.Error("对照：平常的对话照写")
	}
}
