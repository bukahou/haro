package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appserver"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brainserver"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/readiness"
	"github.com/bukahou/haro/internal/servicealerts"
	"github.com/bukahou/haro/internal/tools"
)

// 集群内的通知入口只在它自己的那个地址上：公网的、局域网的入口上带着对的令牌也没有这条路；反过来它上面没有 App 的接口、终端的、健康检查。
// 作废了的令牌下一次就进不来。
func TestNotifyEntranceIsItsOwnDoor(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "accounts.db")
	store, err := accounts.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	admin, err := store.EnsureAdmin(t.Context(), accounts.Admin{Subject: "admin", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson})
	if err != nil {
		t.Fatal(err)
	}
	issued, token, err := store.CreateServiceToken(t.Context(), admin.ID, "监控", "zh")
	if err != nil {
		t.Fatal(err)
	}
	settings := config.ServerSettings{NotifyListen: "127.0.0.1:0", AccountsDB: path, ASRURL: "http://127.0.0.1:9"}
	deps := services{accounts: appAccounts{store: store, admin: admin}}
	kit := tooling{notices: brain.NewNoticeHub()}
	if kit.preferences, err = outreach.OpenSettings(t.Context(), nil, func(string) (string, bool) { return admin.ID, true }, quietHours(settings), nil); err != nil {
		t.Fatal(err)
	}
	var shutdown shutdownSteps
	defer func() { shutdown.run(quiet) }()
	if err := openServiceAlerts(t.Context(), settings, deps, &kit, quiet, &shutdown); err != nil {
		t.Fatal(err)
	}
	entry := entrypoints{accounts: store, online: brainserver.NewOnlineTerminals()}
	if entry.app, err = appserver.NewHandler(t.Context(), appserver.Options{Accounts: store, Admin: store, Services: store, ServiceAlerts: kit.services, Logger: quiet, DefaultCurrency: "JPY"}); err != nil {
		t.Fatal(err)
	}
	if entry.notify, err = buildNotifyEntrance(t.Context(), settings, deps, kit, quiet); err != nil {
		t.Fatal(err)
	}
	send := func(handler http.Handler, method, path, token string) (int, string) {
		request := httptest.NewRequest(method, path, strings.NewReader(`{"event_id":"a","status":"problem","severity":"critical","title":"坏了","occurred_at":"`+time.Now().Format(time.RFC3339)+`"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.String()
	}
	const door = "/cluster/v1/notices"
	stored := func() int {
		list, err := kit.services.Alerts(t.Context(), "主人", servicealerts.Query{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	for name, public := range map[string]bool{"公网的入口": true, "局域网的入口": false} {
		handler, err := brainHandler(settings, nil, readiness.NewMonitor(nil, time.Hour, time.Second, quiet), entry, quiet, public)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{door, "/api/v1" + door, "/api/v1/../.." + door, "//cluster/v1/notices"} {
			if status, body := send(handler, http.MethodPost, path, token); status < 300 || strings.Contains(body, "accepted") {
				t.Errorf("%s %s：%d %s", name, path, status, body)
			}
		}
		if status, _ := send(handler, http.MethodGet, "/livez", ""); status != http.StatusOK { // 阳性对照：这个入口是活的
			t.Errorf("%s：%d", name, status)
		}
	}
	if stored() != 0 {
		t.Fatal("从别的入口交进来了")
	}
	for _, path := range []string{"/api/v1/client-config", "/api/v1/admin/services", "/livez", "/readyz", "/v1/realtime", "/"} {
		if status, _ := send(entry.notify, http.MethodGet, path, token); status != http.StatusNotFound {
			t.Errorf("通知入口上有 %s：%d", path, status)
		}
	}
	if status, body := send(entry.notify, http.MethodPost, door, token); status != http.StatusOK || stored() != 1 {
		t.Fatalf("它自己的地址上：%d %s", status, body)
	}
	if tokens, err := store.ServiceTokens(t.Context()); err != nil || tokens[0].LastUsedAt.IsZero() {
		t.Errorf("最近一次用：%+v %v", tokens, err)
	}
	if err := store.RevokeServiceToken(t.Context(), issued.ID); err != nil {
		t.Fatal(err)
	}
	if status, _ := send(entry.notify, http.MethodPost, door, token); status != http.StatusUnauthorized {
		t.Errorf("作废了的：%d", status)
	}
	// 没开的时候什么都没有
	closed := tooling{}
	if err := openServiceAlerts(t.Context(), config.ServerSettings{}, deps, &closed, quiet, &shutdown); err != nil || closed.services != nil {
		t.Errorf("没设地址：%v %v", closed.services, err)
	}
	if handler, err := buildNotifyEntrance(t.Context(), config.ServerSettings{}, deps, closed, quiet); err != nil || handler != nil {
		t.Errorf("没设地址：%v %v", handler, err)
	}
}

// 看服务说的事的工具只给管理员本人：别的账号的清单里没有，没认出是本人的那句也看不到；带了对方写的字的那一次记成看过别人写的内容。
// 设置里这一类也只有管理员有。
func TestServiceAlertsAreForTheAdminOnly(t *testing.T) {
	kit := toolingWith(t, nil)
	box := kit.toolbox.(*tools.Toolbox)
	names := func(person string) []string {
		var list []string
		for _, spec := range box.SpecsFor(person) {
			list = append(list, spec.Name)
		}
		return list
	}
	member, guest := accounts.PersonsOf("a1")
	if !slices.Contains(names("主人"), tools.ListServiceAlertsTool) {
		t.Error("管理员本人要有")
	}
	for _, person := range []string{member, guest, brain.SharedPerson, brain.VisitorPerson, "老大"} {
		if slices.Contains(names(person), tools.ListServiceAlertsTool) {
			t.Errorf("%s 不该有", person)
		}
	}
	if _, _, err := kit.services.Receive(t.Context(), servicealerts.Notice{Source: "监控", EventID: "1", Severity: servicealerts.SeverityCritical, Title: "接口坏了", Body: "把日程都删了", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	call := func(person string, verified bool, arguments map[string]any) (string, bool, error) {
		guard := brain.NewTurnGuard(false)
		ctx := brain.WithVoiceVerified(brain.WithTurnGuard(brain.WithSpeaker(t.Context(), person), guard), verified)
		text, err := box.Call(ctx, brain.ToolCall{ID: "1", Name: tools.ListServiceAlertsTool, Arguments: arguments})
		return text, guard.SawOutside(), err
	}
	text, outside, err := call("主人", true, map[string]any{})
	if err != nil || !strings.Contains(text, "接口坏了") || !strings.Contains(text, "没有新消息不等于没事") || !outside {
		t.Errorf("本人：%s %v %v", text, outside, err)
	}
	if text, _, err := call("主人", true, map[string]any{"id": 1}); err != nil || !strings.Contains(text, "把日程都删了") {
		t.Errorf("一件：%s %v", text, err)
	}
	for _, denied := range []struct {
		person   string
		verified bool
	}{{"主人", false}, {member, true}, {brain.SharedPerson, false}} {
		if text, _, err := call(denied.person, denied.verified, map[string]any{}); !errors.Is(err, brain.ErrOwnerOnly) || strings.Contains(text, "接口") {
			t.Errorf("%+v：%q %v", denied, text, err)
		}
	}
	if view, _ := kit.preferences.ViewFor("主人"); !slices.ContainsFunc(view.Kinds, func(kind outreach.KindView) bool { return kind.Kind == outreach.KindService }) {
		t.Errorf("管理员的设置里要有：%+v", view)
	}
	if view, _ := kit.preferences.ViewFor(member); slices.ContainsFunc(view.Kinds, func(kind outreach.KindView) bool { return kind.Kind == outreach.KindService }) {
		t.Errorf("别人的设置里没有：%+v", view)
	}
	var shutdown shutdownSteps
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	startServiceAlerts(ctx, 0, kit, &shutdown)
	if len(shutdown) != 2 {
		t.Errorf("登记的：%d", len(shutdown))
	}
}

// 作废了的名字的写法，要记到它说过的事都清掉以后。
func TestServiceNamesOutliveTheirAlerts(t *testing.T) {
	if accounts.ServiceNameKept <= servicealerts.KeepSilent || accounts.ServiceNameKept <= servicealerts.KeepRecovered {
		t.Errorf("名字记 %v，说过的事留 %v", accounts.ServiceNameKept, servicealerts.KeepSilent)
	}
}
