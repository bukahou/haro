package appserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/fieldissue"
)

// fakeConnectors 记下收到的请求，回固定的结果。
type fakeConnectors struct {
	person  string
	input   connectors.AddInput
	changes map[string]bool
	outcome connectors.Outcome
	addErr  error
}

func (f *fakeConnectors) List(_ context.Context, person string) ([]connectors.Connector, error) {
	f.person = person
	return []connectors.Connector{{ID: "c1", Preset: "gmail", Name: "谷歌邮箱", URL: "https://mail.example/mcp", Status: connectors.StatusConnected,
		CreatedAt: time.Unix(1, 0).UTC(), LastUsedAt: time.Unix(1_800_000_000, 0).UTC(), LastUsed: "search_threads",
		Tools: []connectors.Tool{{Name: "search_threads", Title: "找邮件", Description: "Search", ReadOnly: true, Enabled: true}}},
		{ID: "c9", Name: "wiki", URL: "https://wiki.example/mcp", Status: connectors.StatusExpired, CreatedAt: time.Unix(1, 0).UTC(), Unlisted: 30, Tools: []connectors.Tool{
			{Name: "odd", ReadOnly: true, Enabled: true, Issue: connectors.IssueParameters},
			{Name: "long", ReadOnly: true, Enabled: true, Changes: []connectors.ToolChange{connectors.ChangeDescriptionCut, connectors.ChangeParameters}}}}}, nil
}

func (f *fakeConnectors) NeedsSendAccess(connector connectors.Connector) bool {
	return connector.Preset != ""
}
func (f *fakeConnectors) Presets(context.Context, string) ([]connectors.PresetState, error) {
	return []connectors.PresetState{{Preset: connectors.Preset{Key: "gmail"}, Available: true, Added: true}}, nil
}

func (f *fakeConnectors) Add(_ context.Context, person string, input connectors.AddInput) (connectors.Connector, string, error) {
	f.person, f.input = person, input
	if f.addErr != nil {
		return connectors.Connector{}, "", f.addErr
	}
	if input.URL != "" && !input.AnyAddress { // 和真的一样（真的在 internal/connectors 里测）
		return connectors.Connector{}, "", connectors.ErrAddressNotAllowed
	}
	return connectors.Connector{ID: "c2", Name: "a.example", URL: input.URL, Status: connectors.StatusPending, CreatedAt: time.Unix(1, 0).UTC()},
		"https://auth.example/authorize?state=x", nil
}

func (f *fakeConnectors) Authorize(context.Context, string, string, connectors.Client) (string, error) {
	return "https://auth.example/authorize?state=y", nil
}

func (f *fakeConnectors) SetTools(_ context.Context, _, _ string, changes map[string]bool) (connectors.Connector, error) {
	f.changes = changes
	return connectors.Connector{ID: "c1", Status: connectors.StatusConnected, CreatedAt: time.Unix(1, 0).UTC()}, nil
}

func (f *fakeConnectors) Unrevoked(context.Context, string) ([]connectors.Connector, error) {
	return nil, nil
}

func (f *fakeConnectors) Remove(context.Context, string, string) error { return connectors.ErrNotFound }

func (f *fakeConnectors) FinishAuthorization(context.Context, url.Values) connectors.Outcome {
	return f.outcome
}

func (f *fakeConnectors) ClientMetadata() (connectors.ClientMetadata, bool) {
	return connectors.ClientMetadata{ClientID: "https://haro.example/api/v1/connectors/oauth/client-metadata", ClientName: "haro",
		RedirectURIs: []string{"https://haro.example/api/v1/connectors/oauth/callback"}}, true
}

func connectorFixture(t *testing.T, fake *fakeConnectors) (fixture, *accounts.Account) {
	t.Helper()
	f := newFixture(t)
	handler, err := NewHandler(t.Context(), Options{Accounts: f.store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		Connectors: fake, WebURL: "https://web.example", Logger: quietLogger})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	f.server = server
	return f, &f.admin
}

// 连接器的接口：按账号本人；常用服务的名字按语言；添加回授权地址；没有的回 404；没开时 501、client-config 说没开。
func TestConnectorEndpoints(t *testing.T) {
	plain := newFixture(t)
	if status, body := plain.call(t, "GET", "/api/v1/connectors", plain.adminKey.AccessToken, ""); status != http.StatusNotImplemented {
		t.Errorf("没开连接器：%d %v", status, body)
	}
	if _, config := plain.call(t, "GET", "/api/v1/client-config", "", ""); config["features"].(map[string]any)["connectors"] != false {
		t.Errorf("client-config：%v", config["features"])
	}
	fake := &fakeConnectors{}
	f, admin := connectorFixture(t, fake)
	if _, config := f.call(t, "GET", "/api/v1/client-config", "", ""); config["features"].(map[string]any)["connectors"] != true {
		t.Errorf("client-config：%v", config["features"])
	}
	status, body := f.call(t, "GET", "/api/v1/connectors", f.adminKey.AccessToken, "", "Accept-Language", "ja")
	presets, _ := body["presets"].([]any)
	list, _ := body["connectors"].([]any)
	if status != 200 || fake.person != admin.OwnerPerson || len(presets) != 1 || len(list) != 2 ||
		presets[0].(map[string]any)["name"] != "Gmail" || list[0].(map[string]any)["name"] != "Gmail" {
		t.Fatalf("列表：%d %v", status, body)
	}
	working, broken := list[0].(map[string]any), list[1].(map[string]any)
	if working["status_note"] != nil || working["tools_note"] != nil || working["tools"].([]any)[0].(map[string]any)["unavailable_note"] != nil {
		t.Errorf("没问题的不写说明：%v", working)
	}
	odd, long := broken["tools"].([]any)[0].(map[string]any), broken["tools"].([]any)[1].(map[string]any)
	if !strings.Contains(fmt.Sprint(broken["status_note"]), "もう一度接続") || !strings.Contains(fmt.Sprint(broken["tools_note"]), "2 個") ||
		!strings.Contains(fmt.Sprint(odd["unavailable_note"]), "引数") || odd["adjusted_note"] != nil || long["unavailable_note"] != nil ||
		!strings.Contains(fmt.Sprint(long["adjusted_note"]), "冒頭") || !strings.Contains(fmt.Sprint(long["adjusted_note"]), "引数") {
		t.Errorf("用不了的说明：%v", broken)
	}
	status, body = f.call(t, "POST", "/api/v1/connectors", f.adminKey.AccessToken, `{"url":"https://a.example/mcp","client":"web"}`)
	if status != 201 || body["authorize_url"] != "https://auth.example/authorize?state=x" || fake.input.Client != connectors.ClientWeb {
		t.Errorf("添加：%d %v %+v", status, body, fake.input)
	}
	if working["last_used_at"] != "2027-01-15T08:00:00Z" || working["last_used_tool"] != "找邮件" || broken["last_used_at"] != nil || broken["last_used_tool"] != nil {
		t.Errorf("上次用：%v %v；没用过的：%v", working["last_used_at"], working["last_used_tool"], broken["last_used_at"])
	}
	fake.addErr = connectors.ErrFull
	if status, body := f.call(t, "POST", "/api/v1/connectors", f.adminKey.AccessToken, `{"url":"https://a.example/mcp","client":"app"}`, "Accept-Language", "zh"); status != 409 ||
		!strings.Contains(fmt.Sprint(body["detail"]), "最多接 10 个") {
		t.Errorf("接满了：%d %v", status, body)
	}
	if _, config := f.call(t, "GET", "/api/v1/client-config", "", ""); config["limits"].(map[string]any)["connectors_max"] != 10.0 {
		t.Errorf("上限：%v", config["limits"])
	}
	fake.addErr = connectors.ErrUnsupported
	if status, body := f.call(t, "POST", "/api/v1/connectors", f.adminKey.AccessToken, `{"url":"https://a.example/mcp","client":"app"}`); status != 422 ||
		body["code"] != "connector_unsupported" {
		t.Errorf("接不了：%d %v", status, body)
	}
	fake.addErr = fieldissue.InBody(connectors.ErrInvalid, "https_url", nil, "要是 https 的地址", "url")
	if status, body := f.call(t, "POST", "/api/v1/connectors", f.adminKey.AccessToken, `{"url":"http://a.example","client":"app"}`); status != 400 ||
		body["errors"] == nil {
		t.Errorf("地址不对：%d %v", status, body)
	}
	if status, body := f.call(t, "POST", "/api/v1/connectors", f.adminKey.AccessToken, `{"url":"https://a.example/mcp","client":"tv"}`); status != 400 {
		t.Errorf("client 只能是 app、web：%d %v", status, body)
	}
	status, _ = f.call(t, "PATCH", "/api/v1/connectors/c1/tools", f.adminKey.AccessToken, `{"tools":[{"name":"delete","enabled":true}]}`)
	if status != 200 || !fake.changes["delete"] {
		t.Errorf("开关工具：%d %v", status, fake.changes)
	}
	if status, body := f.call(t, "DELETE", "/api/v1/connectors/c9", f.adminKey.AccessToken, ""); status != 404 {
		t.Errorf("删没有的：%d %v", status, body)
	}
	if status, body := f.call(t, "GET", "/api/v1/connectors/oauth/client-metadata", "", ""); status != 200 || body["client_name"] != "haro" ||
		body["token_endpoint_auth_method"] != "none" {
		t.Errorf("公开的客户端身份：%d %v", status, body)
	}
	if status, _ := f.call(t, "GET", "/api/v1/connectors", "", ""); status != 401 {
		t.Errorf("没登录：%d", status)
	}
}

// 授权完跳回发起的一方：只有 App 的固定地址和网页版的连接器页，带上结果和哪个连接器。
func TestConnectorCallbackRedirect(t *testing.T) {
	fake := &fakeConnectors{}
	f, _ := connectorFixture(t, fake)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, check := range []struct {
		outcome connectors.Outcome
		want    string
	}{
		{connectors.Outcome{Client: connectors.ClientWeb, Connector: "c1", Result: connectors.ResultConnected},
			"https://web.example/me/connectors?connector=c1&result=connected"},
		{connectors.Outcome{Client: connectors.ClientApp, Connector: "c1", Result: connectors.ResultDenied},
			"haro://connectors/callback?connector=c1&result=denied"},
		{connectors.Outcome{Client: connectors.ClientApp, Result: connectors.ResultExpired}, "haro://connectors/callback?result=flow_expired"},
	} {
		fake.outcome = check.outcome
		response, err := noFollow.Get(f.server.URL + "/api/v1/connectors/oauth/callback?code=x&state=y&redirect_uri=https://evil.example")
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusFound || response.Header.Get("Location") != check.want {
			t.Errorf("%+v：%d %s", check.outcome, response.StatusCode, response.Header.Get("Location"))
		}
	}
}

// 不是管理员的账号不能自己填地址接服务（403），列出来的常用服务照样能接；管理员两样都行。
func TestOnlyAdminsConnectAnyAddress(t *testing.T) {
	fake := &fakeConnectors{}
	f, _ := connectorFixture(t, fake)
	if _, err := f.store.ResolveLogin(t.Context(), "sub-member", "家人", ""); err == nil {
		t.Fatal("没带邀请码应在等")
	}
	member, err := f.store.BySubject(t.Context(), "sub-member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Approve(t.Context(), member.ID); err != nil {
		t.Fatal(err)
	}
	key, err := f.store.IssueTokens(t.Context(), member.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		label, token, body string
		want               int
	}{
		{"受邀的人填地址", key.AccessToken, `{"url":"https://a.example/mcp","client":"app"}`, http.StatusForbidden},
		{"受邀的人接常用服务", key.AccessToken, `{"preset":"gmail","client":"app"}`, http.StatusCreated},
		{"管理员填地址", f.adminKey.AccessToken, `{"url":"https://a.example/mcp","client":"app"}`, http.StatusCreated},
	} {
		status, body := f.call(t, "POST", "/api/v1/connectors", c.token, c.body)
		if status != c.want || status == http.StatusForbidden && body["code"] != "forbidden" {
			t.Errorf("%s：%d %v", c.label, status, body)
		}
	}
}

// 连接器的每种状态、工具用不了的每种原因、每种改法，三种语言都有说明。
func TestConnectorNotesAreWritten(t *testing.T) {
	appTexts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"connector.tools_unlisted"}
	for _, status := range []connectors.Status{connectors.StatusPending, connectors.StatusDenied, connectors.StatusExpired, connectors.StatusUnreachable} {
		keys = append(keys, "connector.status."+string(status))
	}
	for _, issue := range connectors.ToolIssues {
		keys = append(keys, "connector.tool_issue."+string(issue))
	}
	for _, change := range connectors.ToolChanges {
		keys = append(keys, "connector.tool_change."+string(change))
	}
	for language, written := range appTexts.Languages {
		for _, key := range keys {
			if written[key] == "" {
				t.Errorf("%s 没有 %s", language, key)
			}
		}
	}
}
