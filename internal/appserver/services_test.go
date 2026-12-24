package appserver

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/dataexport"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/servicealerts"
)

// 谁能找你：管理员发令牌（明文只在发的那次）、作废、看最近一次用；服务说的事一页一页看、看一件。别的账号都是 403，没开入口的是 501。
// 哪里都不说「一切正常」。
func TestServicesOverHTTP(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	var alerts *servicealerts.Service
	told := make(chan accounts.DataExport, 1)
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) {
		registered := options.Accounts.(*accounts.Store)
		store, err := servicealerts.OpenStore(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		alerts = servicealerts.NewService(servicealerts.Options{Store: store, Sources: registered, Owner: "主人", Phrases: phrases, Logger: quietLogger})
		options.Services, options.ServiceAlerts, options.Admin = registered, alerts, registered
		settings := outreachSettingsOf(t, registered)
		admin, err := registered.BySubject(t.Context(), "sub-owner")
		if err != nil {
			t.Fatal(err)
		}
		settings.OfferTo(outreach.KindService, func(account string) bool { return account == admin.ID })
		options.OutreachSettings = settings
		exports := dataexport.Open(t.Context(), dataexport.Options{Dir: filepath.Join(t.TempDir(), "exports"), Records: registered, Logger: quietLogger, Tell: func(export accounts.DataExport) { told <- export }})
		t.Cleanup(func() { _ = exports.Close() })
		options.Exports = exports
	})
	other := f.member(t, "妈妈")
	call := func(method, path, token, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/"+path, token, body, "Accept-Language", "zh")
	}
	admin := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		return call(method, path, f.adminKey.AccessToken, body)
	}
	if _, config := call("GET", "client-config", "", ""); config["features"].(map[string]any)["services"] != true {
		t.Errorf("开关：%s", mustJSON(config["features"]))
	}
	if status, page := admin("GET", "admin/services", ""); status != 200 || mustJSON(page["services"]) != "[]" || page["can_create"] != true || !strings.Contains(fmt.Sprint(page["note"]), "haro 分不出来") {
		t.Fatalf("还没有：%d %s", status, mustJSON(page))
	}
	status, created := admin("POST", "admin/services", `{"name":" 监控 "}`)
	if status != 201 {
		t.Fatalf("发令牌：%d %s", status, mustJSON(created))
	}
	secret, service := created["token"].(string), created["service"].(map[string]any)
	if !strings.HasPrefix(secret, accounts.ServiceTokenPrefix) || service["name"] != "监控" || service["last_used_label"] != "还没用过" || service["last_used_at"] != nil || !strings.Contains(created["note"].(string), "只显示这一次") {
		t.Errorf("%s", mustJSON(created))
	}
	for body, want := range map[string]int{`{"name":"监控"}`: 409, `{"name":" "}`: 400, `{"name":"两\n行"}`: 400, `{"name":"` + strings.Repeat("长", 31) + `"}`: 400, `{}`: 400} {
		if status, refused := admin("POST", "admin/services", body); status != want || status == 409 && !strings.Contains(fmt.Sprint(refused["detail"]), "先作废它") || status == 400 && !strings.Contains(mustJSON(refused["errors"]), "/name") {
			t.Errorf("%s：%d %s", body, status, mustJSON(refused))
		}
	}
	if _, err := f.store.AuthenticateService(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	_, page := admin("GET", "admin/services", "")
	if listed := mustJSON(page); strings.Contains(listed, secret) || !strings.Contains(listed, "最近一次用：") {
		t.Errorf("清单：%s", listed)
	}

	at := time.Now().Add(-time.Hour)
	for i := range pageSize + 3 {
		notice := servicealerts.Notice{Source: "监控", EventID: fmt.Sprint(i), Severity: servicealerts.SeverityWarning, Title: fmt.Sprintf("第 %d 件", i), At: at.Add(time.Duration(i) * time.Second)}
		if i == 0 {
			notice.Severity, notice.Body, notice.URL = servicealerts.SeverityCritical, "<b>详细</b>\n第二行", "https://ops.example.com/a?b=1"
		}
		if _, _, err := alerts.Receive(t.Context(), notice); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := alerts.Receive(t.Context(), servicealerts.Notice{Source: "监控", EventID: "1", Recovered: true, Severity: servicealerts.SeverityWarning, Title: "第 1 件", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	seen, last := map[string]bool{}, ""
	for path := "admin/service-alerts"; ; {
		status, page := admin("GET", path, "")
		if status != 200 {
			t.Fatalf("%d %s", status, mustJSON(page))
		}
		for _, item := range page["items"].([]any) {
			title := item.(map[string]any)["title"].(string)
			if len(seen) == 0 && title != "第 0 件" {
				t.Errorf("还没恢复的里严重的在最上面：%s", title)
			}
			if seen[title] {
				t.Errorf("%s 列了两次", title)
			}
			seen[title], last = true, title
		}
		if page["next_before"] == nil {
			break
		}
		path = "admin/service-alerts?before=" + page["next_before"].(string)
	}
	if last != "第 1 件" {
		t.Errorf("恢复了的在后：%s", last)
	}
	if len(seen) != pageSize+3 {
		t.Errorf("翻到底一共 %d 件", len(seen))
	}
	if _, page := admin("GET", "admin/service-alerts?state=recovered", ""); len(page["items"].([]any)) != 1 || !strings.Contains(mustJSON(page), "恢复了") {
		t.Errorf("恢复了的：%s", mustJSON(page))
	}
	status, one := admin("GET", "admin/service-alerts/1", "")
	if status != 200 || one["severity_label"] != "严重" || one["state_label"] != "还没恢复" || one["body"] != "<b>详细</b>\n第二行" || one["url_host"] != "ops.example.com" || one["recovered_at"] != nil ||
		one["note"] != nil || !strings.Contains(one["last_received_label"].(string), "最近一次收到：") {
		t.Errorf("一件：%d %s", status, mustJSON(one))
	}
	for path, want := range map[string]int{"admin/service-alerts/999": 404, "admin/service-alerts/0": 400, "admin/service-alerts?before=x": 400, "admin/service-alerts?state=x": 400} {
		if status, _ := admin("GET", path, ""); status != want {
			t.Errorf("%s：%d", path, status)
		}
	}
	for _, request := range [][2]string{{"GET", "admin/services"}, {"POST", "admin/services"}, {"DELETE", "admin/services/" + service["service_id"].(string)}, {"GET", "admin/service-alerts"}, {"GET", "admin/service-alerts/1"}} {
		body := map[bool]string{true: `{"name":"x"}`}[request[0] == "POST"]
		if status, denied := call(request[0], request[1], other, body); status != 403 || strings.Contains(mustJSON(denied), "第") {
			t.Errorf("别的账号 %v：%d %s", request, status, mustJSON(denied))
		}
		if status, _ := call(request[0], request[1], "", body); status != 401 {
			t.Errorf("没登录 %v：%d", request, status)
		}
	}
	// 设置里这一类只有管理员有，别人改不了
	kinds := func(settings map[string]any) string { return mustJSON(settings["kinds"]) }
	if _, settings := admin("GET", "me/outreach-settings", ""); !strings.Contains(kinds(settings), `"kind":"service"`) || !strings.Contains(kinds(settings), "不严重的总是只放在 App") {
		t.Errorf("管理员：%s", kinds(settings))
	}
	if _, settings := call("GET", "me/outreach-settings", other, ""); strings.Contains(kinds(settings), `"kind":"service"`) {
		t.Errorf("别人：%s", kinds(settings))
	}
	for token, want := range map[string]int{f.adminKey.AccessToken: 200, other: 400} {
		if status, answer := call("PATCH", "me/outreach-settings", token, `{"kinds":[{"kind":"service","route":"app"}]}`); status != want {
			t.Errorf("改：%d %s", status, mustJSON(answer))
		}
	}
	// 作废：马上用不了；那几件写明不会再更新
	if status, _ := admin("DELETE", "admin/services/"+service["service_id"].(string), ""); status != 204 {
		t.Fatal(status)
	}
	if status, _ := admin("DELETE", "admin/services/"+service["service_id"].(string), ""); status != 404 {
		t.Errorf("作废两次：%d", status)
	}
	if _, page := admin("GET", "admin/services", ""); !strings.Contains(mustJSON(page), "作废了") {
		t.Errorf("%s", mustJSON(page))
	}
	if _, one := admin("GET", "admin/service-alerts/1", ""); !strings.Contains(fmt.Sprint(one["note"]), "不会再更新") {
		t.Errorf("来源作废了的：%s", mustJSON(one))
	}
	// 导出：管理员的里面有，别人的没有，说明里也只有管理员写着
	for token, want := range map[string]bool{f.adminKey.AccessToken: true, other: false} {
		if _, page := call("GET", "me/export", token, ""); strings.Contains(mustJSON(page["sections"]), "集群里的服务说的事") != want {
			t.Errorf("说明：%s", mustJSON(page["sections"]))
		}
		if status, _ := call("POST", "me/export", token, ""); status != 202 {
			t.Fatal(status)
		}
		if done := <-told; done.State != accounts.ExportReady {
			t.Fatalf("%+v", done)
		}
		listed := exportedFile(t, f, token, "service-alerts.json")
		if (listed != "") != want || want && strings.Count(listed, "alert_id") != pageSize+3 || strings.Contains(listed, secret) {
			t.Errorf("压缩包里：%d 件", strings.Count(listed, "alert_id"))
		}
	}
}

// exportedFile 是下载下来的压缩包里的一个文件；没有的是空的。
func exportedFile(t *testing.T, f fixture, token, name string) string {
	t.Helper()
	request, _ := http.NewRequestWithContext(t.Context(), "GET", f.server.URL+"/api/v1/me/export/file", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("下载：%d %v", response.StatusCode, err)
	}
	reader, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range reader.File {
		if entry.Name != name {
			continue
		}
		opened, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(opened)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return ""
}
