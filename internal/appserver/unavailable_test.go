package appserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/expenses"
)

// 库打不开、被单独关掉的几块：它们的接口回 503 feature_unavailable（没开的照旧是 501），概览说得出是哪几块，别的照常。
func TestClosedFeaturesSayTheyAreUnavailable(t *testing.T) {
	f := newFixture(t)
	closed := appapi.UnavailableFeatures
	handler, err := NewHandler(t.Context(), Options{Accounts: f.store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		Logger: quietLogger, Unavailable: closed})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	open := f
	f.server = server
	for _, request := range []struct{ method, path, body string }{
		{"GET", "/api/v1/connectors", ""},
		{"POST", "/api/v1/connectors", `{"preset":"github","client":"web"}`},
		{"GET", "/api/v1/connectors/oauth/client-metadata", ""},
		{"GET", "/api/v1/connectors/oauth/callback?state=x&code=y", ""},
		{"GET", "/api/v1/research/tasks", ""},
		{"GET", "/api/v1/research/tasks/1", ""},
		{"GET", "/api/v1/receipts", ""},
		{"POST", "/api/v1/receipts", ""},
		{"GET", "/api/v1/receipts/r1/image", ""},
		{"POST", "/api/v1/receipts/r1/images", ""},
		{"GET", "/api/v1/expenses", ""},
		{"GET", "/api/v1/expenses/summary", ""},
		{"GET", "/api/v1/expenses/search?q=milk", ""},
	} {
		status, body := f.call(t, request.method, request.path, f.adminKey.AccessToken, request.body)
		if status != http.StatusServiceUnavailable || body["code"] != string(appapi.ErrorCodeFeatureUnavailable) {
			t.Errorf("%s %s 应回 503 feature_unavailable：%d %v", request.method, request.path, status, body)
		}
		if strings.Contains(request.path, "/oauth/") { // 没开时这两个照旧是 404
			continue
		}
		if status, body := open.call(t, request.method, request.path, f.adminKey.AccessToken, request.body); status != http.StatusNotImplemented {
			t.Errorf("没开的 %s %s 应回 501：%d %v", request.method, request.path, status, body)
		}
	}
	status, overview := f.call(t, "GET", "/api/v1/me/overview", f.adminKey.AccessToken, "")
	listed, _ := overview["unavailable"].([]any)
	for _, feature := range closed {
		if status != http.StatusOK || !slices.Contains(listed, any(string(feature))) {
			t.Errorf("概览应写明 %s 用不了：%d %v", feature, status, overview)
		}
	}
	if overview["watches"] != nil {
		t.Errorf("没开盯着的，首页没有这一块：%v", overview["watches"])
	}
	if _, overview := open.call(t, "GET", "/api/v1/me/overview", f.adminKey.AccessToken, ""); overview["unavailable"] == nil || len(overview["unavailable"].([]any)) != 0 {
		t.Errorf("平常是空的清单：%v", overview["unavailable"])
	}
	if _, config := f.call(t, "GET", "/api/v1/client-config", "", ""); config["features"].(map[string]any)["connectors"] != true {
		t.Errorf("连接器开着、只是现在用不了，入口照样显示：%v", config["features"])
	}
}

type books = Expenses // 换个名字嵌进去：接口里有个方法就叫 Expenses

// brokenBooks 是库开着、里面读不出来的记账。
type brokenBooks struct{ books }

func (brokenBooks) AwaitingReceipts(context.Context, string) (int, error) {
	return 0, errors.New("database disk image is malformed (11)")
}

func (brokenBooks) OpenReceipts(context.Context, string) ([]expenses.Receipt, error) {
	return nil, errors.New("database disk image is malformed (11)")
}

// 库开得了、里面坏了：概览只把那一块标成用不了，别的照常给。
func TestOverviewSurvivesUnreadableFeature(t *testing.T) {
	f := newFixture(t)
	handler, err := NewHandler(t.Context(), Options{Accounts: f.store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		Logger: quietLogger, Expenses: brokenBooks{}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	f.server = server
	status, overview := f.call(t, "GET", "/api/v1/me/overview", f.adminKey.AccessToken, "")
	if listed, _ := overview["unavailable"].([]any); status != http.StatusOK || !slices.Contains(listed, any("expenses")) || overview["expenses"] != nil {
		t.Errorf("概览：%d %v", status, overview)
	}
}
