package appserver

import (
	"encoding/json"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/watches"
)

// oldLedgerGolden 是 0.41.0 那一版的程序对同样的问法给的（编号、时刻换成了占位）。
const oldLedgerGolden = "testdata/old-clients-0.41.json"

// 账目、汇总、固定支出、改动卡片、盯着的：和 0.41.0 那一版的程序给的一样，只许多出字段。
func TestOldClientsReadLedgerAndWatches(t *testing.T) {
	data, err := os.ReadFile(oldLedgerGolden)
	if err != nil {
		t.Fatal(err)
	}
	var golden, got map[string]any
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(mustJSON(oldLedgerAnswers(t))), &got)
	if where := firstDifference(golden, got, ""); where != "" {
		t.Errorf("旧的客户端看到的变了：%s", where)
	}
}

// oldLedgerAnswers 记几个月的账、几条固定支出（改过、停过、删过），盯几件（在盯的、停了的、到期的），再照 0.41.0 的写法问一遍。日子都写死，哪天跑都一样。
func oldLedgerAnswers(t *testing.T) map[string]any {
	t.Helper()
	var now atomic.Int64
	now.Store(time.Date(2099, 12, 1, 10, 0, 0, 0, tokyo).Unix())
	clock := func() time.Time { return time.Unix(now.Load(), 0).In(tokyo) }
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	store, err := watches.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	reader := &shopReader{}
	watching := watches.NewService(store, watches.Options{Reader: &shopWindow{text: "12,800円"}, Judge: reader, Reach: unreached{}, Phrases: phrases, Location: tokyo, Now: clock,
		SiteGap: -1, Logger: quietLogger})
	f, _ := newExpensesFixture(t, func(options *Options) {
		service := options.Expenses.(*expenses.Service)
		options.FixedCosts, options.Rates, options.Watches, options.Changes = service, yenPer{"JPY": 1, "USD": 150}, watching, changes.NewBook(service, watching)
	})
	key := f.adminKey.AccessToken
	call := func(method, path, body string) map[string]any {
		t.Helper()
		status, answer := f.call(t, method, "/api/v1/"+path, key, body, "Accept-Language", "zh")
		if status >= 300 {
			t.Fatalf("%s %s：%d %v", method, path, status, answer)
		}
		return answer
	}
	first := ""
	spend := func(at, currency, total, category string) {
		t.Helper()
		added := call("POST", "expenses", fmt.Sprintf(`{"merchant":"店","spent_at":%q,"currency":%q,"total":%q,"category":%q,"items":[{"name":"一样","amount":%q}]}`, at, currency, total, category, total))
		if first == "" {
			first = "expenses/" + fmt.Sprint(added["expense_id"])
		}
	}
	for _, month := range [][2]string{{"2026-08", "900"}, {"2026-09", "1000"}, {"2026-10", "1100"}, {"2026-11", "1500"}} {
		for _, day := range []string{"01", "09", "17"} {
			spend(month[0]+"-"+day+"T03:00:00Z", "JPY", month[1], "dining")
		}
	}
	spend("2026-11-17T05:00:00Z", "USD", "10", "shopping")
	spend("2026-11-20T05:00:00Z", "CNY", "30", "daily") // 没有汇率
	fixed := func(name, amount string) string {
		t.Helper()
		return "fixed-costs/" + fmt.Sprint(call("POST", "fixed-costs", fmt.Sprintf(`{"name":%q,"rrule":"FREQ=MONTHLY;BYMONTHDAY=27","start":"2099-01-27"%s}`, name, amount))["fixed_cost_id"])
	}
	rent, gym, gone := fixed("房租", `,"amount":{"amount":"80000","currency":"JPY"}`), fixed("健身房", `,"amount":{"amount":"20","currency":"USD"}`), fixed("会员", `,"amount":{"amount":"5","currency":"CNY"}`)
	fixed("电费", "")
	call("PATCH", rent, `{"amount":{"amount":"85000","currency":"JPY"}}`)
	call("PATCH", gym, `{"paused":true}`)
	call("DELETE", gone, "")

	const page = `"once":false,"page":{"url":"https://shop.example.com/"}`
	call("POST", "watches", `{"what":"在盯的","days":30,`+page+`}`)
	call("POST", "watches", `{"what":"到期的","days":7,`+page+`}`)
	call("PATCH", fmt.Sprintf("watches/%.0f", call("POST", "watches", `{"what":"停了的","days":30,`+page+`}`)["watch_id"]), `{"paused":true}`)
	go watching.Run(t.Context())
	now.Add(int64(8 * 24 * time.Hour / time.Second))
	watching.Wake()
	for deadline := time.Now().Add(3 * time.Second); call("GET", "watches/2", "")["state"] != "expired"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("一直没到期")
		}
	}

	answers := map[string]any{}
	for _, path := range []string{"expenses/summary?month=2026-11", "expenses/summary?month=2026-11&category_limit=1", "expenses/summary?month=2026-01", "fixed-costs", rent,
		"changes?kind=fixed_cost&kind=expense", "changes?kind=watch", "watches", "watches/2", "pending", first} {
		name := path
		switch path {
		case rent:
			name = "fixed-costs/<编号>"
		case first:
			name = "expenses/<编号>"
		}
		answers[name] = steady(call("GET", path, ""))
	}
	_, _, list := f.raw(t, "GET", "/api/v1/expenses?month=2026-11", "", nil)
	var listed any
	_ = json.Unmarshal(list, &listed)
	answers["expenses?month=2026-11"] = steady(listed)
	return answers
}
