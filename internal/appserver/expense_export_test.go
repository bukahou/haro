package appserver

import (
	"encoding/csv"
	"io"
	"net/http"
	"strings"
	"testing"
)

// 导出：BOM 开头、一笔一行；店名、明细、备注里像公式的前面加 '，负数的金额不加；按月的只有那个月的；表头跟着语言。
func TestExportExpenses(t *testing.T) {
	f, _ := newExpensesFixture(t)
	key := f.adminKey.AccessToken
	for _, body := range []string{
		`{"merchant":"=HYPERLINK(\"https://x.example\")","spent_at":"2026-11-12T03:00:00Z","currency":"JPY","total":"1280","category":"groceries","note":"+81 的，\n带\"引号\"","items":[{"name":"@牛乳","amount":"280"},{"name":"米","amount":"1000"}]}`,
		`{"merchant":"甲店","spent_at":"2026-12-01T03:00:00Z","currency":"USD","total":"35.5"}`} {
		if status, made := f.call(t, "POST", "/api/v1/expenses", key, body); status != 201 {
			t.Fatalf("%d %v", status, made)
		}
	}
	export := func(query, language string) (*http.Response, string) {
		t.Helper()
		request, _ := http.NewRequest("GET", f.server.URL+"/api/v1/expenses/export"+query, nil)
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Accept-Language", language)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response, string(body)
	}
	response, all := export("", "zh")
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/csv" || response.Header.Get("Content-Disposition") != `attachment; filename="expenses.csv"` {
		t.Errorf("%d %v", response.StatusCode, response.Header)
	}
	if !strings.HasPrefix(all, "\ufeff日期,时间,店,明细,分类,金额,币种,付款方式,备注\r\n") {
		t.Errorf("开头 = %q", all[:min(len(all), 80)])
	}
	rows, err := csv.NewReader(strings.NewReader(all)).ReadAll()
	if err != nil || len(rows) != 3 {
		t.Fatalf("%v %q", err, all)
	}
	if got := strings.Join(rows[2], "|"); !strings.HasPrefix(got, "2026-11-12|") || !strings.HasSuffix(got, `|'=HYPERLINK("https://x.example")|'@牛乳、米|食品杂货|1280|JPY||'+81 的， 带"引号"`) {
		t.Errorf("像公式的 = %s", got)
	}
	response, month := export("?month=2026-12", "en")
	if response.Header.Get("Content-Disposition") != `attachment; filename="expenses-2026-12.csv"` || !strings.HasPrefix(month, "\ufeffDate,Time,Merchant,") ||
		strings.Count(month, "\r\n") != 2 || !strings.Contains(month, "35.5") {
		t.Errorf("按月 = %q", month)
	}
	if response, _ := export("?month=2026-13", "zh"); response.StatusCode != 400 {
		t.Errorf("月份不对：%d", response.StatusCode)
	}
	for text, want := range map[string]string{"-120": "-120", "-1.5": "-1.5", "-1+cmd": "'-1+cmd", "＝1": "'＝1", "\t=1": "'=1", "": "", "甲=乙": "甲=乙"} {
		if got := plainCell(text); got != want {
			t.Errorf("%q → %q，应是 %q", text, got, want)
		}
	}
}
