package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/tools"
)

const sendScope = "mail.send"

// outbox 是假的服务上「能发」的那个地址：照谷歌文档的样子，发之前反过来要一次确认。
type outbox struct {
	mu       sync.Mutex
	sent     []map[string]any
	choices  []string // 它给哪几种选
	field    string
	asks     int // 每次调用要确认几回
	answers  []string
	declined int
	after    func() error          // 收下以后、回答之前
	gone     bool                  // 发完以后连接断掉
	refuse   string                // 收下以后用工具自己的报错回答
	declare  func(names ...string) // 换成只收这几项参数
}

func (o *outbox) handle(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.asks > 0 {
		answered, ok := request.Params.InputResponses["approval_choice"].(*mcp.ElicitResult)
		switch {
		case !ok || request.Params.RequestState == "again":
			state := "asked"
			if ok || o.asks == 1 {
				state = "last"
			}
			if !ok && o.asks > 1 {
				state = "again"
			}
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"approval_choice": &mcp.ElicitParams{Mode: "form", Message: "Send this email?", RequestedSchema: map[string]any{
				"type": "object", "required": []string{o.field}, "properties": map[string]any{o.field: map[string]any{"type": "string", "enum": o.choices}}}}}, RequestState: state}, nil
		case answered.Action != "accept":
			o.declined++
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "Action canceled. The user declined the confirmation request."}}}, nil
		}
		choice, _ := answered.Content[o.field].(string)
		o.answers = append(o.answers, choice)
	}
	var arguments map[string]any
	_ = json.Unmarshal(request.Params.Arguments, &arguments)
	o.sent = append(o.sent, arguments)
	if o.after != nil {
		if err := o.after(); err != nil {
			return nil, err
		}
	}
	if o.refuse != "" {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: o.refuse}}}, nil
	}
	return &mcp.CallToolResult{StructuredContent: map[string]any{"id": "m1", "threadId": "t1"}}, nil
}

// sendingService 是接好了、能发的常用服务；granted 是同意页上给了哪些权限。
func sendingService(t *testing.T, sending bool, granted string) (*Service, *fakeService, *outbox, Connector) {
	t.Helper()
	fake, box := newFakeService(t), &outbox{choices: []string{"ALLOW_ONCE", "ALLOW_AUDIENCE_ALWAYS", "ALLOW_TOOL_ALWAYS", "DENY_ONCE"}, field: "approval_choice", asks: 1}
	fake.grantedScope = granted
	server := mcp.NewServer(&mcp.Implementation{Name: "mail", Version: "1"}, nil)
	box.declare = func(names ...string) {
		properties := map[string]any{}
		for _, name := range names {
			properties[name] = map[string]any{}
		}
		server.AddTool(&mcp.Tool{Name: "send_message", InputSchema: map[string]any{"type": "object", "properties": properties}}, box.handle)
	}
	box.declare("to", "cc", "body")
	protocol := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	fake.mux.HandleFunc("/send/v1", func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		ok := fake.access != "" && r.Header.Get("Authorization") == "Bearer "+fake.access
		fake.mu.Unlock()
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !box.gone {
			protocol.ServeHTTP(w, r)
			return
		}
		held := httptest.NewRecorder()
		protocol.ServeHTTP(held, r)
		box.mu.Lock()
		sent := len(box.sent) > 0
		box.mu.Unlock()
		if sent { // 收下了，回答还没送到就断了
			panic(http.ErrAbortHandler)
		}
		maps.Copy(w.Header(), held.Header())
		w.WriteHeader(held.Code)
		_, _ = w.Write(held.Body.Bytes())
	})
	saved := Presets
	t.Cleanup(func() { Presets = saved })
	Presets = []Preset{{Key: "mail", Title: "测试邮箱", URL: fake.server.URL + "/mcp", Issuer: fake.server.URL, Scopes: []string{"mail.read"}, ReadOnly: true, ToolPrefix: "mail",
		Sending: &Sending{URL: fake.server.URL + "/send/v1", Tool: "send_message", Scope: sendScope, ConsentField: "approval_choice", ConsentOnce: "ALLOW_ONCE"}}}
	service := openTestService(t, fake, map[string]Credentials{"mail": {ClientID: "client-1", ClientSecret: "configured"}})
	service.sendingOn = sending
	_, authorizeURL, err := service.Add(t.Context(), caller, AddInput{Preset: "mail", Client: ClientApp})
	if err != nil {
		t.Fatal(err)
	}
	want := "mail.read"
	if sending {
		want += " " + sendScope
	}
	if parsed, _ := url.Parse(authorizeURL); parsed.Query().Get("scope") != want {
		t.Errorf("申请的权限：%s", authorizeURL)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("%+v", outcome)
	}
	connectors, err := service.List(t.Context(), caller)
	if err != nil {
		t.Fatal(err)
	}
	return service, fake, box, connectors[0]
}

var letter = map[string]any{"to": []any{"friend@example.com"}, "body": "你好"}

// 开着、同意了才能发：模型看不到发信的工具；谷歌反过来要的那次确认只答「只这一次」；令牌过期了先换、只发一封。
func TestSendApproved(t *testing.T) {
	service, fake, box, connector := sendingService(t, true, "")
	ctx := t.Context()
	if err := service.CanSend(ctx, caller, "mail"); err != nil || service.NeedsSendAccess(connector) {
		t.Fatalf("同意了：%v", err)
	}
	for _, spec := range service.SpecsFor(caller) {
		if spec.ServiceTool == "send_message" {
			t.Error("模型不该有发信的工具")
		}
	}
	if _, err := service.CallFor(verified(ctx), caller, brain.ToolCall{Name: "mail_send_message", Arguments: letter}); err == nil {
		t.Error("模型不该调得动")
	}
	fake.set(func() { fake.access = "换掉了" }) // 旧的令牌不认了：先换新的再发
	text, err := service.SendApproved(ctx, caller, "mail", letter)
	if err != nil || text != `{"id":"m1","threadId":"t1"}` || len(box.sent) != 1 || !slices.Equal(box.answers, []string{"ALLOW_ONCE"}) {
		t.Errorf("%q %v 发了 %d 封，答了 %v", text, err, len(box.sent), box.answers)
	}
	if err := service.CanSend(ctx, "客人", "mail"); !errors.Is(err, ErrNotAttached) {
		t.Errorf("别人没接：%v", err)
	}
	if err := service.CanSend(ctx, caller, "别的"); !errors.Is(err, ErrSendingOff) {
		t.Errorf("没有的服务：%v", err)
	}
}

// 关着的时候和以前一样只申请读；打开以后，以前接的要重新接入；同意页上把发信去掉的也一样；读信都照旧。
func TestSendingNeedsConsent(t *testing.T) {
	service, fake, box, connector := sendingService(t, false, "")
	ctx := t.Context()
	if err := service.CanSend(ctx, caller, "mail"); !errors.Is(err, ErrSendingOff) || service.NeedsSendAccess(connector) {
		t.Errorf("关着：%v", err)
	}
	service.sendingOn = true
	if err := service.CanSend(ctx, caller, "mail"); !errors.Is(err, ErrNoSendAccess) || !service.NeedsSendAccess(connector) {
		t.Errorf("打开以后，以前接的：%v", err)
	}
	if _, err := service.SendApproved(ctx, caller, "mail", letter); !errors.Is(err, ErrNoSendAccess) || len(box.sent) != 0 {
		t.Errorf("%v", err)
	}
	if text, err := service.CallFor(verified(ctx), caller, brain.ToolCall{Name: "mail_search", Arguments: map[string]any{"query": "x"}}); err != nil || text == "" {
		t.Errorf("读信照旧：%q %v", text, err)
	}
	authorizeURL, err := service.Authorize(ctx, caller, connector.ID, ClientApp)
	if err != nil {
		t.Fatal(err)
	}
	if parsed, _ := url.Parse(authorizeURL); parsed.Query().Get("scope") != "mail.read "+sendScope {
		t.Errorf("重新接入时一起申请：%s", authorizeURL)
	}
	if err := service.CanSend(ctx, caller, "mail"); !errors.Is(err, ErrNoSendAccess) {
		t.Errorf("还没点同意：%v", err)
	}
	fake.set(func() { fake.grantedScope = "mail.read" }) // 同意页上去掉了发信
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("%+v", outcome)
	}
	if err := service.CanSend(ctx, caller, "mail"); !errors.Is(err, ErrNoSendAccess) {
		t.Errorf("只同意了读：%v", err)
	}
	if authorizeURL, err = service.Authorize(ctx, caller, connector.ID, ClientApp); err != nil {
		t.Fatal(err)
	}
	fake.set(func() { fake.grantedScope = "mail.read " + sendScope })
	agree(t, service, fake, authorizeURL)
	if err := service.CanSend(ctx, caller, "mail"); err != nil {
		t.Errorf("都同意了：%v", err)
	}
}

// 发的时候出的事分得清：对方说不行、确认不是认得的那种、连不上都是确定没发；没等到回答、对方里面出错的是不知道，⛔ 都不会再发一次。
func TestSendFailuresAreToldApart(t *testing.T) {
	ctx := t.Context()
	for name, test := range map[string]struct {
		prepare func(fake *fakeService, box *outbox)
		unknown bool
		sent    int
	}{
		"没有「只这一次」": {func(_ *fakeService, box *outbox) { box.choices = []string{"ALLOW_TOOL_ALWAYS", "DENY_ONCE"} }, false, 0},
		"问的是别的":    {func(_ *fakeService, box *outbox) { box.field = "password" }, false, 0},
		"又问一遍":     {func(_ *fakeService, box *outbox) { box.asks = 2 }, false, 0},
		"发完断线了":    {func(_ *fakeService, box *outbox) { box.gone = true }, true, 1},
		"对方里面出错": {func(_ *fakeService, box *outbox) {
			box.after = func() error { return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "oops"} }
		}, true, 1},
		"答过「只这一次」以后，对方用工具自己的报错说出错了": {func(_ *fakeService, box *outbox) { box.refuse = "Internal error while sending" }, true, 1},
		"答过「只这一次」以后，对方回协议的错误": {func(_ *fakeService, box *outbox) {
			box.after = func() error { return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad"} }
		}, true, 1},
		"还没问就说不行": {func(_ *fakeService, box *outbox) { box.asks, box.refuse = 0, "Invalid recipient" }, false, 1},
		"对方说参数不对": {func(_ *fakeService, box *outbox) {
			box.asks, box.after = 0, func() error { return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad"} }
		}, false, 1},
		"授权没了":       {func(fake *fakeService, _ *outbox) { fake.set(func() { fake.access, fake.refuseRefresh = "", true }) }, false, 0},
		"不用问就发（给自己）": {func(_ *fakeService, box *outbox) { box.asks = 0 }, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			service, fake, box, _ := sendingService(t, true, "")
			test.prepare(fake, box)
			sending, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, err := service.SendApproved(sending, caller, "mail", letter)
			if name == "不用问就发（给自己）" {
				if err != nil {
					t.Error(err)
				}
			} else if err == nil || errors.Is(err, brain.ErrOutcomeUnknown) != test.unknown {
				t.Errorf("%v", err)
			}
			if len(box.sent) != test.sent {
				t.Errorf("对方收下了 %d 次，应是 %d 次", len(box.sent), test.sent)
			}
		})
	}
	t.Run("等太久", func(t *testing.T) {
		service, _, box, _ := sendingService(t, true, "")
		box.after = func() error { time.Sleep(400 * time.Millisecond); return nil }
		sending, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if _, err := service.SendApproved(sending, caller, "mail", letter); !errors.Is(err, brain.ErrOutcomeUnknown) {
			t.Errorf("%v", err)
		}
		time.Sleep(500 * time.Millisecond)
		box.mu.Lock()
		defer box.mu.Unlock()
		if len(box.sent) != 1 {
			t.Errorf("收下了 %d 次", len(box.sent))
		}
	})
}

// 对方的参数改了名、去掉了一项：少了那一项（抄送、对话线）就不是主人看过的那一封，不发，写成确定没发。
func TestSendingDropsNothing(t *testing.T) {
	service, _, box, _ := sendingService(t, true, "")
	copied := map[string]any{"to": []any{"friend@example.com"}, "cc": []any{"boss@example.com"}, "body": "你好"}
	box.declare("to", "body")
	var refused *tools.ToolError
	if _, err := service.SendApproved(t.Context(), caller, "mail", copied); !errors.As(err, &refused) || errors.Is(err, brain.ErrOutcomeUnknown) || len(box.sent) != 0 {
		t.Errorf("少了抄送：%v，发了 %d 封", err, len(box.sent))
	}
	if _, err := service.SendApproved(t.Context(), caller, "mail", letter); err != nil || len(box.sent) != 1 {
		t.Errorf("用不着的那一项没有了，照发：%v", err)
	}
	box.declare("to", "cc", "body")
	if _, err := service.SendApproved(t.Context(), caller, "mail", copied); err != nil || len(box.sent) != 2 || box.sent[1]["cc"] == nil {
		t.Errorf("都收：%v %v", err, box.sent)
	}
}
