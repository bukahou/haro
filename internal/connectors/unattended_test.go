package connectors

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 主人不在场时：只有谷歌邮箱的搜信、读信两个，用他自己的授权；别的工具（只读的也不行）、别的服务、别人的都拒绝，请求根本没发出去；
// 主人关掉的、断开的、授权过期的说得出是哪一种。
func TestReadUnattended(t *testing.T) {
	fake := newFakeService(t)
	saved := Presets
	t.Cleanup(func() { Presets = saved })
	preset := gmailPreset
	preset.URL, preset.FullURL, preset.Issuer = fake.server.URL+"/mcp", fake.server.URL+"/full", fake.server.URL
	Presets = []Preset{preset}
	var called []string
	for _, name := range append([]string{"send_message", "list_everything"}, preset.DefaultTools...) {
		fake.tools.AddTool(&mcp.Tool{Name: name, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: name != "send_message"},
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}, "threadId": map[string]any{"type": "string"}}}},
			func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				called = append(called, request.Params.Name)
				return &mcp.CallToolResult{StructuredContent: map[string]any{"threads": []any{}}}, nil
			})
	}
	service := openTestService(t, fake, map[string]Credentials{"gmail": {ClientID: "client-1", ClientSecret: "configured"}})
	ctx := t.Context() // 没有认出本人：这里用不着
	read := func(person, key, tool string) error {
		_, err := service.ReadUnattended(ctx, person, key, tool, map[string]any{"query": "x"})
		return err
	}
	check := func() error { return service.CheckUnattended(ctx, caller, "gmail") } // 不去连对方，也说得出是哪一种
	if err := read(caller, "gmail", "search_threads"); !errors.Is(err, ErrNotAttached) || !errors.Is(check(), ErrNotAttached) {
		t.Errorf("还没接：%v %v", err, check())
	}
	connector, authorizeURL, err := service.Add(ctx, caller, AddInput{Preset: "gmail", Client: ClientApp})
	if err != nil {
		t.Fatal(err)
	}
	if err := read(caller, "gmail", "search_threads"); !errors.Is(err, ErrNotAttached) {
		t.Errorf("还没同意完：%v", err)
	}
	parsed, _ := url.Parse(authorizeURL)
	fake.challenge = parsed.Query().Get("code_challenge")
	if outcome := service.FinishAuthorization(ctx, url.Values{"code": {"code-1"}, "state": {parsed.Query().Get("state")}}); outcome.Result != ResultConnected {
		t.Fatalf("%+v", outcome)
	}
	if text, err := service.ReadUnattended(ctx, caller, "gmail", "search_threads", map[string]any{"query": "from:x"}); err != nil || text != `{"threads":[]}` {
		t.Errorf("搜信：%q %v", text, err)
	}
	if err := read(caller, "gmail", "get_thread"); err != nil || check() != nil {
		t.Errorf("读信：%v %v", err, check())
	}
	for _, refused := range [][2]string{{"gmail", "send_message"}, {"gmail", "list_everything"}, {"gmail", "get_message"}, {"gmail", "list_labels"}, {"", "search_threads"}, {"mcp", "search"}, {connector.ID, "search_threads"}} {
		if err := read(caller, refused[0], refused[1]); !errors.Is(err, ErrNotUnattended) {
			t.Errorf("%v 应拒绝：%v", refused, err)
		}
	}
	if err := read("account:b2", "gmail", "search_threads"); !errors.Is(err, ErrNotAttached) {
		t.Errorf("别人的：%v", err)
	}
	if !slices.Equal(called, []string{"search_threads", "get_thread"}) {
		t.Errorf("真的调了：%v", called)
	}
	if listed, err := service.List(ctx, caller); err != nil || listed[0].LastUsed != "get_thread" {
		t.Errorf("连接器页上看得到用过：%+v %v", listed, err)
	}
	if _, err := service.SetTools(ctx, caller, connector.ID, map[string]bool{"search_threads": false}); err != nil {
		t.Fatal(err)
	}
	if err := read(caller, "gmail", "search_threads"); !errors.Is(err, ErrToolOff) || !errors.Is(check(), ErrToolOff) {
		t.Errorf("主人关掉的：%v %v", err, check())
	}
	if _, err := service.SetTools(ctx, caller, connector.ID, map[string]bool{"search_threads": true}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.access, fake.refuseRefresh = "revoked", true
	fake.mu.Unlock()
	var expired *ReauthorizeError
	if err := read(caller, "gmail", "get_thread"); !errors.As(err, &expired) || !errors.As(check(), &expired) {
		t.Errorf("授权过期：%v %v", err, check())
	}
	if err := service.Remove(ctx, caller, connector.ID); err != nil {
		t.Fatal(err)
	}
	if err := read(caller, "gmail", "get_thread"); !errors.Is(err, ErrNotAttached) {
		t.Errorf("断开了：%v", err)
	}
}
