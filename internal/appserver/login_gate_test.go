package appserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/notes"
)

// countingBody 记下请求体被读了多少。
type countingBody struct {
	io.Reader
	read int
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}

// 没登录的请求在读请求体之前就回 401；登录了的照样按契约校验（对照：读了请求体、说得出哪里不对）。
func TestLoginIsCheckedBeforeTheBody(t *testing.T) {
	f := newFixture(t)
	send := func(token string) (int, int) {
		body := &countingBody{Reader: strings.NewReader(`{"name":"家里","events":[{},{},{}]}`)}
		request := httptest.NewRequest("PUT", "/api/v1/calendar/syncs/x", body)
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		recorder := httptest.NewRecorder()
		f.server.Config.Handler.ServeHTTP(recorder, request)
		return recorder.Code, body.read
	}
	for _, token := range []string{"", "不认得的令牌"} {
		if status, read := send(token); status != http.StatusUnauthorized || read != 0 {
			t.Errorf("令牌 %q：%d，读了 %d 字节请求体（应 401、一个字节都不读）", token, status, read)
		}
	}
	if status, read := send(f.adminKey.AccessToken); status != http.StatusBadRequest || read == 0 {
		t.Errorf("登录了的：%d，读了 %d 字节（应按契约校验、回 400）", status, read)
	}
}

// 同步日历遇到第一处不对就停：条数再多，也不把每一处都攒着。别的接口照旧一次说全。
func TestSyncStopsAtTheFirstIssue(t *testing.T) {
	f := newFixture(t)
	status, body := f.call(t, "PUT", "/api/v1/calendar/syncs/x", f.adminKey.AccessToken, `{"name":"家里","events":[{},{},{}]}`)
	if issues, _ := body["errors"].([]any); status != http.StatusBadRequest || len(issues) != 1 {
		t.Errorf("同步：%d，列了 %d 处（应 400、1 处）", status, len(issues))
	}
	status, body = f.call(t, "POST", "/api/v1/calendar/events", f.adminKey.AccessToken, `{}`)
	if issues, _ := body["errors"].([]any); status != http.StatusBadRequest || len(issues) < 2 {
		t.Errorf("新建日程：%d，列了 %d 处（应 400、一次说全）", status, len(issues))
	}
}

// 分账号之前记的（全家共用）只有管理员家看得到、忘得掉；别的账号列不出、搜不到、删不掉。
func TestHouseholdNotesStayWithTheAdmin(t *testing.T) {
	f := newFixture(t)
	store, err := notes.OpenSQLite(t.Context(), "", notes.WithHousehold(func(person string) bool {
		return accounts.BillingAccountOf(person) == ""
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	shared, err := store.Save(t.Context(), notes.NewNote{Content: "备用钥匙在鞋柜", Source: notes.SourceOwner})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(t.Context(), Options{Accounts: f.store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		ProfileMaxChars: 10000, Memory: memory.NewKeeper(store, nil, nil, 20, quietLogger), Logger: quietLogger})
	if err != nil {
		t.Fatal(err)
	}
	f.server = httptest.NewServer(handler)
	t.Cleanup(f.server.Close)
	_, code, err := f.store.CreateInvite(t.Context(), f.admin.ID, "", accounts.DeletionGrace)
	if err != nil {
		t.Fatal(err)
	}
	member, err := f.store.ResolveLogin(t.Context(), "sub-member", "客人", code)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := f.store.IssueTokens(t.Context(), member.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := func(token, path string) int {
		_, body := f.call(t, "GET", path, token, "")
		list, _ := body["notes"].([]any)
		return len(list)
	}
	if n := seen(pair.AccessToken, "/api/v1/memory/notes"); n != 0 {
		t.Errorf("别的账号列出了 %d 条管理员家的记忆", n)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/memory/notes/1", pair.AccessToken, ""); status != http.StatusNotFound {
		t.Errorf("别的账号忘掉管理员家的第 %d 条：%d（应 404）", shared.ID, status)
	}
	if n := seen(f.adminKey.AccessToken, "/api/v1/memory/notes"); n != 1 {
		t.Errorf("管理员自己应看得到 1 条，现在 %d 条", n)
	}
}
