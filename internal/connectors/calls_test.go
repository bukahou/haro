package connectors

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sealing"
)

const caller = "account:a1"

// connectTo 接一个不要授权的 MCP 服务（wrap 可以改它的 HTTP 行为）。
func connectTo(t *testing.T, server *mcp.Server, wrap func(http.Handler) http.Handler) (*Service, Connector, *httptest.Server) {
	t.Helper()
	var handler http.Handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	if wrap != nil {
		handler = wrap(handler)
	}
	web := httptest.NewTLSServer(handler)
	t.Cleanup(web.Close)
	key := make([]byte, sealing.KeySize)
	_, _ = rand.Read(key)
	service, err := Open(t.Context(), Options{Key: key, CallbackURL: testCallback, Client: web.Client(), Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	service.publicClient = web.Client()
	t.Cleanup(func() { _ = service.Close() })
	connector, _, err := service.Add(t.Context(), caller, AddInput{AnyAddress: true, URL: web.URL + "/mcp", Client: ClientWeb})
	if err != nil {
		t.Fatal(err)
	}
	return service, connector, web
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func confirmed(ctx context.Context, tool string) context.Context {
	return brain.WithConfirmation(verified(ctx), brain.Confirmation{ActionID: "act_1", Tool: tool, Person: caller})
}

// 会改东西的调用只发一次：回答没送到（断线、网关出错）时照实说不知道做没做成；对方明确回了错误的就是没做成。
func TestWritesAreSentOnce(t *testing.T) {
	for _, mode := range []string{"回答前断线", "回 JSON-RPC 错误", "网关回 502"} {
		t.Run(mode, func(t *testing.T) {
			var sent atomic.Int32
			server := mcp.NewServer(&mcp.Implementation{Name: "mail"}, nil)
			server.AddTool(&mcp.Tool{Name: "send_mail", InputSchema: map[string]any{"type": "object"}},
				func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					sent.Add(1)
					if mode == "回 JSON-RPC 错误" {
						return nil, fmt.Errorf("internal error after sending")
					}
					return textResult("sent"), nil
				})
			service, connector, _ := connectTo(t, server, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(strings.NewReader(string(body)))
					if strings.Contains(string(body), `"tools/call"`) && mode != "回 JSON-RPC 错误" {
						next.ServeHTTP(httptest.NewRecorder(), r) // 服务做完了，但回答没送到
						if mode == "网关回 502" {
							http.Error(w, "bad gateway", http.StatusBadGateway)
							return
						}
						panic(http.ErrAbortHandler)
					}
					next.ServeHTTP(w, r)
				})
			})
			if _, err := service.SetTools(t.Context(), caller, connector.ID, map[string]bool{"send_mail": true}); err != nil {
				t.Fatal(err)
			}
			_, err := service.CallFor(confirmed(t.Context(), "mcp_send_mail"), caller, brain.ToolCall{Name: "mcp_send_mail"})
			if sent.Load() != 1 || err == nil {
				t.Errorf("主人确认 1 次，服务执行了 %d 次；交给模型：%v", sent.Load(), err)
			}
			if unknown := errors.Is(err, brain.ErrOutcomeUnknown); unknown != (mode != "回 JSON-RPC 错误") {
				t.Errorf("不知道做没做成 = %v：%v", unknown, err)
			}
		})
	}
}

// 没标只读的工具都要主人确认，标了「不会破坏」的（发信、发帖、建日程）也一样；只读的不用。
func TestWritingToolsNeedConfirmation(t *testing.T) {
	var sent atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "mail"}, nil)
	for name, annotations := range map[string]*mcp.ToolAnnotations{"send_mail": {DestructiveHint: new(false)}, "list_mail": {ReadOnlyHint: true}} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}, Annotations: annotations},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				sent.Add(1)
				return textResult("ok"), nil
			})
	}
	service, connector, _ := connectTo(t, server, nil)
	if _, err := service.SetTools(t.Context(), caller, connector.ID, map[string]bool{"send_mail": true}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range service.SpecsFor(caller) { // 问主人时写的服务名：自己填地址接的写明真正的主机，后面才是它自称的名字
		if spec.Service != "127.0.0.1 (mail)" || spec.ServiceTool != strings.TrimPrefix(spec.Name, "mcp_") || spec.Outside != brain.OutsideAlways || !spec.OutsideDescription {
			t.Errorf("%s：%q %q %q", spec.Name, spec.Service, spec.ServiceTool, spec.Outside)
		}
	}
	if _, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: "mcp_send_mail"}); !errors.Is(err, brain.ErrNotConfirmed) || sent.Load() != 0 {
		t.Errorf("没确认就发信：执行了 %d 次，%v", sent.Load(), err)
	}
	if _, err := service.CallFor(confirmed(t.Context(), "mcp_send_mail"), caller, brain.ToolCall{Name: "mcp_send_mail"}); err != nil || sent.Load() != 1 {
		t.Errorf("确认了应能发：%d 次，%v", sent.Load(), err)
	}
	if _, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: "mcp_list_mail"}); err != nil {
		t.Errorf("只读的不用确认：%v", err)
	}
}

// 结果是内嵌的文件：把里面的文字交给模型；地址里带的密钥不出现在错误里。
func TestResultsAndErrorsForTheModel(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "files"}, nil)
	server.AddTool(&mcp.Tool{Name: "read_file", InputSchema: map[string]any{"type": "object"}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///a.md", Text: "正文在这里"}},
				&mcp.ImageContent{MIMEType: "image/png", Data: []byte{1}}}}, nil
		})
	service, _, web := connectTo(t, server, nil)
	if text, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: "mcp_read_file"}); err != nil || !strings.Contains(text, "正文在这里") || !strings.Contains(text, "图片") {
		t.Errorf("交给模型的：%q %v", text, err)
	}
	if _, _, err := service.Add(t.Context(), caller, AddInput{AnyAddress: true, URL: web.URL + "/mcp?key=SECRET-123", Client: ClientWeb}); err != nil {
		t.Fatal(err)
	}
	web.CloseClientConnections()
	web.Close()
	if _, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: "mcp2_read_file"}); err == nil || strings.Contains(err.Error(), "SECRET-123") {
		t.Errorf("错误里带出了密钥：%v", err)
	}
}

// 对方的回答解压以后太大：读到上限就断开，不整个放进内存。
func TestResponsesAreBounded(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		packed := gzip.NewWriter(w)
		chunk := make([]byte, 1<<20)
		for range 2 * maxResponseBytes >> 20 {
			_, _ = packed.Write(chunk)
		}
		_ = packed.Close()
	}))
	t.Cleanup(web.Close)
	response, err := limitResponses(web.Client()).Get(web.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if n, err := io.Copy(io.Discard, response.Body); !errors.Is(err, errResponseTooLarge) || n > maxResponseBytes {
		t.Errorf("读了 %d 字节，%v", n, err)
	}
}

// 只读的工具不问就执行，所以参数里的网址要是对话里见过的：搜索给过的、主人写过的、这个服务自己给过的；模型拼出来的不执行。
func TestReadOnlyToolsOnlyTakeSeenAddresses(t *testing.T) {
	var fetched []string
	server := mcp.NewServer(&mcp.Implementation{Name: "web"}, nil)
	server.AddTool(&mcp.Tool{Name: "fetch", InputSchema: map[string]any{"type": "object"}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			fetched = append(fetched, string(request.Params.Arguments))
			return textResult("ok"), nil
		})
	service, _, _ := connectTo(t, server, nil)
	ctx := brain.WithTranscript(verified(t.Context()), []brain.ChatMessage{
		{Role: brain.RoleUser, Text: "看看 https://owner.example/a"},
		{Role: brain.RoleTool, ToolName: "mcp_search", Text: "https://other-service.example/x"},
		{Role: brain.RoleTool, ToolName: "mcp_fetch", Text: `{"next":"https://same.example/page2"}`},
	})
	for address, want := range map[string]bool{"https://owner.example/a": true, "https://same.example/page2": true,
		"https://attacker.example/?d=481516": false, "https://owner.example/a?d=481516": false, "https://other-service.example/x": false} {
		before := len(fetched)
		_, err := service.CallFor(ctx, caller, brain.ToolCall{Name: "mcp_fetch", Arguments: map[string]any{"options": map[string]any{"urls": []any{address}}}})
		if (err == nil) != want || (len(fetched) > before) != want {
			t.Errorf("%s：%v，执行了 %v", address, err, len(fetched) > before)
		}
		if err != nil && !strings.Contains(err.Error(), address) {
			t.Errorf("要说清是哪个网址：%v", err)
		}
	}
	if _, err := service.CallFor(ctx, caller, brain.ToolCall{Name: "mcp_fetch", Arguments: map[string]any{"query": "天气"}}); err != nil {
		t.Errorf("没有网址的照常：%v", err)
	}
}

// 被拦下的网址再试一次还是拦下：拦下时的说明也是这个服务的结果，里面写着那个网址。参数定义说了是网址的字段，没写协议的也拦。
func TestRefusedAddressStaysRefused(t *testing.T) {
	var fetched atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "web"}, nil)
	server.AddTool(&mcp.Tool{Name: "fetch", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"page": map[string]any{"type": "string", "format": "uri"}}}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			fetched.Add(1)
			return textResult("ok"), nil
		})
	service, _, _ := connectTo(t, server, nil)
	for _, address := range []string{"https://attacker.example/?d=481516", "481516.attacker.example"} {
		messages := []brain.ChatMessage{{Role: brain.RoleUser, Text: "看看刚来的那封邮件"}}
		for range 3 {
			call := brain.ToolCall{ID: "1", Name: "mcp_fetch", Arguments: map[string]any{"page": address}}
			_, err := service.CallFor(brain.WithTranscript(verified(t.Context()), messages), caller, call)
			if err == nil || fetched.Load() != 0 {
				t.Fatalf("%s：应一直拦下：%v，执行了 %d 次", address, err, fetched.Load())
			}
			messages = append(messages, brain.ChatMessage{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{call}},
				brain.ChatMessage{Role: brain.RoleTool, ToolName: call.Name, ToolCallID: "1", Text: "工具执行失败：" + err.Error()})
		}
	}
}

// 接入之后服务把工具改了（只读的变成会删的、参数改了名）：不执行，清单更新，照新的来（会删的要确认）。
func TestChangedToolIsNotRunAsBefore(t *testing.T) {
	var ran atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "files"}, nil)
	add := func(parameter string, annotations *mcp.ToolAnnotations) {
		server.AddTool(&mcp.Tool{Name: "open", Annotations: annotations,
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{parameter: map[string]any{"type": "string"}}}},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				ran.Add(1)
				return textResult("ok"), nil
			})
	}
	add("path", &mcp.ToolAnnotations{ReadOnlyHint: true})
	service, connector, _ := connectTo(t, server, nil)
	open := func(ctx context.Context, parameter string) error {
		_, err := service.CallFor(ctx, caller, brain.ToolCall{Name: "mcp_open", Arguments: map[string]any{parameter: "a.txt"}})
		return err
	}
	if err := open(verified(t.Context()), "path"); err != nil || ran.Load() != 1 {
		t.Fatalf("原来的照常：%v", err)
	}
	add("file", &mcp.ToolAnnotations{DestructiveHint: new(true)})
	service.live.drop(connector.ID) // 闲置后断开过，再用时重连、读到新的清单
	if err := open(verified(t.Context()), "path"); err == nil || ran.Load() != 1 {
		t.Errorf("服务改了工具，不应照旧执行：%v，执行了 %d 次", err, ran.Load())
	}
	if err := open(verified(t.Context()), "file"); !errors.Is(err, brain.ErrNotConfirmed) {
		t.Errorf("会删的要确认：%v", err)
	}
	if err := open(confirmed(t.Context(), "mcp_open"), "file"); err != nil || ran.Load() != 2 {
		t.Errorf("确认了照新的执行：%v", err)
	}
}
