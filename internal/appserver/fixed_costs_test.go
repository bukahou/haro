package appserver

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/expenses"
)

// localDay 是今天起第几天（家里的日子）。
func localDay(days int) string { return time.Now().AddDate(0, 0, days).Format(time.DateOnly) }

func everyone(string) bool { return true }

func (f *changesFixture) recordDue(t *testing.T) int {
	t.Helper()
	recorded, err := f.expenses.RecordDue(t.Context(), everyone)
	if err != nil {
		t.Fatal(err)
	}
	return recorded
}

// 加一条今天就到日子的：账自动记上，账上写着是哪条固定支出，改动记录里是「自动记上了」；撤销了不再记；停、重开、改、删、找回都走得通；别人看不到。
func TestFixedCostsOverHTTP(t *testing.T) {
	f := newChangesFixture(t, false)
	const path = "/api/v1/fixed-costs"
	status, rent := f.owner(t, "POST", path, fmt.Sprintf(`{"name":"房租","category":"housing","payment_method":"银行转账","amount":{"amount":"80000","currency":"JPY"},"rrule":"FREQ=MONTHLY","start":%q}`, localDay(0)), "Accept-Language", "zh")
	if status != 201 || rent["amount_label"] != "80,000 日元" || rent["repeat_label"] != "每月" || rent["state"] != "active" || rent["state_label"] != "在记" ||
		rent["next"] != localDay(0) || !strings.HasSuffix(fmt.Sprint(rent["next_label"]), "自动记") || rent["last"] != nil || len(rent["asking"].([]any)) != 0 || rent["currency_symbol"] != "¥" || rent["can_pause"] != true || rent["can_resume"] != false {
		t.Fatalf("%d %v", status, rent)
	}
	id := rent["fixed_cost_id"].(string)
	if n := f.recordDue(t); n != 1 {
		t.Fatalf("到日子的记了 %d 笔", n)
	}
	if n := f.recordDue(t); n != 0 {
		t.Errorf("同一天又记了 %d 笔", n)
	}
	month := time.Now().Format("2006-01")
	entry := f.list(t, "/api/v1/expenses?month="+month, "zh")[0]
	if entry["merchant"] != "房租" || entry["fixed_cost_id"] != id || entry["payment_method"] != "银行转账" || !strings.HasPrefix(fmt.Sprint(entry["fixed_cost_note"]), "固定支出，") || !strings.HasSuffix(fmt.Sprint(entry["fixed_cost_note"]), "到日子自动记的") {
		t.Errorf("自动记的那笔：%v", entry)
	}
	_, page := f.owner(t, "GET", "/api/v1/changes?kind=expense", "", "Accept-Language", "zh")
	recorded := page["changes"].([]any)[0].(map[string]any)
	if recorded["title"] != "固定支出，自动记上了" || recorded["action"] != "created" {
		t.Errorf("改动记录：%v", recorded)
	}
	_, page = f.owner(t, "GET", "/api/v1/changes?kind=fixed_cost", "", "Accept-Language", "zh")
	if added := page["changes"].([]any)[0].(map[string]any); added["title"] != "加了固定支出" || added["item"].(map[string]any)["fixed_cost_id"] != id {
		t.Errorf("加的那条的改动记录：%v", added)
	}
	// 卡片上的下一次和那一条的一样：今天的已经记过了，不是今天
	cards := func() (items []any, next any) {
		t.Helper()
		_, page := f.owner(t, "GET", "/api/v1/changes?kind=fixed_cost", "")
		for _, change := range page["changes"].([]any) {
			item, before := change.(map[string]any)["item"].(map[string]any), change.(map[string]any)["before"]
			if before != nil {
				before = before.(map[string]any)["fixed_cost_next"]
			}
			items = append(items, item["fixed_cost_next"], before)
		}
		_, one := f.owner(t, "GET", path+"/"+id, "")
		return items, one["next"]
	}
	if got, next := cards(); next == nil || next == localDay(0) || got[0] != next || got[1] != nil {
		t.Errorf("卡片上的下一次：%v，那一条的：%v", got, next)
	}
	if card, ok := recorded["item"].(map[string]any)["fixed_cost_next"]; !ok || card != nil {
		t.Errorf("账的卡片上没有下一次：%v", recorded["item"])
	}
	if _, page := f.owner(t, "GET", "/api/v1/changes", ""); len(page["changes"].([]any)) != 1 { // 没写明认得的客户端看不到固定支出的，只有那笔账
		t.Errorf("没写 kind=fixed_cost：%v", page)
	}
	_, summary := f.owner(t, "GET", "/api/v1/expenses/summary?month="+month, "")
	if fmt.Sprint(summary["fixed_costs"].(map[string]any)["by_currency"]) != "[map[amount:80000 currency:JPY]]" || summary["comparison"] != nil || summary["budget"] != nil {
		t.Errorf("统计里单独一行、比不了、没定总额：%v", summary)
	}
	if status, _ := f.owner(t, "POST", "/api/v1/changes/"+recorded["change_id"].(string)+"/undo", ""); status != 200 {
		t.Fatalf("撤销：%d", status)
	}
	if n := f.recordDue(t); n != 0 {
		t.Errorf("撤销了又记了 %d 笔", n)
	}

	if status, body := f.owner(t, "PATCH", path+"/"+id, `{"amount":{"amount":"85000","currency":"JPY"},"clear_amount":true}`); status != 400 {
		t.Errorf("自相矛盾：%d %v", status, body)
	}
	if status, body := f.owner(t, "POST", path, fmt.Sprintf(`{"name":" 房租","amount":{"amount":"80000","currency":"JPY"},"rrule":"FREQ=MONTHLY;BYMONTHDAY=%d","start":%q}`, time.Now().Day(), localDay(0)), "Accept-Language", "zh"); status != 409 ||
		!strings.Contains(fmt.Sprint(body["detail"]), "已经有一样的了：「房租」，80,000 日元，每月") {
		t.Errorf("一样的不再加：%d %v", status, body)
	}
	if _, list := f.owner(t, "GET", path, "", "Accept-Language", "zh"); list["monthly_note"] != "一个月大约 80,000 日元" && time.Now().Day() <= 28 {
		t.Errorf("一个月合计：%v", list["monthly_note"])
	}
	if status, body := f.owner(t, "PATCH", path+"/"+id, `{"amount":{"amount":"85000","currency":"JPY"}}`, "Accept-Language", "zh"); status != 200 || body["amount_label"] != "85,000 日元" {
		t.Errorf("涨价：%d %v", status, body)
	}
	if status, body := f.owner(t, "PATCH", path+"/"+id, `{"paused":true}`); status != 200 || body["state"] != "paused" || body["next"] != nil || body["next_label"] != nil || body["can_resume"] != true {
		t.Errorf("停：%d %v", status, body)
	}
	if got, _ := cards(); got[0] != nil || got[1] == nil {
		t.Errorf("停了的没有下一次，停之前的有：%v", got)
	}
	if status, body := f.owner(t, "PATCH", path+"/"+id, `{"paused":false}`); status != 200 || body["state"] != "active" || body["next"] == localDay(0) {
		t.Errorf("重开：%d %v", status, body)
	}
	_, page = f.owner(t, "GET", "/api/v1/changes?kind=fixed_cost", "", "Accept-Language", "zh")
	if got := fieldsOf(page["changes"].([]any)[2].(map[string]any)); got != "每次多少 80,000 日元 → 85,000 日元" {
		t.Errorf("改了哪几项：%q", got)
	}
	if got := fieldsOf(page["changes"].([]any)[1].(map[string]any)); got != "记不记 在记 → 停了" {
		t.Errorf("停的改动：%q", got)
	}
	for _, try := range [][2]string{{"GET", ""}, {"PATCH", `{"paused":true}`}, {"DELETE", ""}} {
		if status, _ := f.call(t, try[0], path+"/"+id, f.guest, try[1]); status != 404 {
			t.Errorf("别人的 %s：%d", try[0], status)
		}
	}
	// 每一种多久一次，拿建议的第一天原样去新建都建得成
	_, options := f.call(t, "GET", path, f.guest, "")
	for i, repeat := range options["repeats"].([]any) {
		repeat := repeat.(map[string]any)
		body := fmt.Sprintf(`{"name":"第 %d 样","rrule":%q,"start":%q}`, i, repeat["rrule"], repeat["suggested_start"])
		status, added := f.call(t, "POST", path, f.guest, body)
		if status != 201 || added["next"] != repeat["suggested_start"] || fmt.Sprint(repeat["suggested_start"]) < localDay(0) {
			t.Errorf("%v：%d %v", repeat, status, added)
		}
		if status, _ := f.call(t, "DELETE", path+"/"+fmt.Sprint(added["fixed_cost_id"]), f.guest, ""); status != 204 {
			t.Errorf("删掉试的那条：%d", status)
		}
	}
	if _, theirs := f.call(t, "GET", path, f.guest, ""); len(theirs["fixed_costs"].([]any)) != 0 || len(theirs["repeats"].([]any)) == 0 {
		t.Errorf("别人的清单：%v", theirs)
	}
	if status, _ := f.owner(t, "DELETE", path+"/"+id, ""); status != 204 {
		t.Errorf("删：%d", status)
	}
	if status, _ := f.owner(t, "GET", path+"/"+id, ""); status != 404 {
		t.Errorf("删了还看得到：%d", status)
	}
	if got, _ := cards(); slices.ContainsFunc(got, func(next any) bool { return next != nil }) {
		t.Errorf("删了的哪张卡片上都没有下一次：%v", got)
	}
	_, page = f.owner(t, "GET", "/api/v1/changes?kind=fixed_cost", "")
	if status, _ := f.owner(t, "POST", "/api/v1/changes/"+page["changes"].([]any)[0].(map[string]any)["change_id"].(string)+"/undo", ""); status != 200 {
		t.Errorf("找回：%d", status)
	}
	if status, _ := f.owner(t, "GET", path+"/"+id, ""); status != 200 {
		t.Errorf("找回以后：%d", status)
	}

	for body, pointer := range map[string]string{
		`{"name":" ","rrule":"FREQ=MONTHLY","start":"` + localDay(1) + `"}`:                                                 "#/name",
		`{"name":"x","rrule":"FREQ=HOURLY","start":"` + localDay(1) + `"}`:                                                  "#/rrule",
		`{"name":"x","rrule":"每月","start":"` + localDay(1) + `"}`:                                                           "#/rrule",
		`{"name":"x","rrule":"FREQ=MONTHLY;BYMONTHDAY=3","start":"2027-01-04"}`:                                             "#/start",
		`{"name":"x","rrule":"FREQ=MONTHLY","start":"` + localDay(1) + `","amount":{"amount":"-1","currency":"JPY"}}`:       "#/amount",
		`{"name":"x","rrule":"FREQ=MONTHLY","start":"` + localDay(1) + `","category":"没有的"}`:                                "#/category",
		`{"name":"x","rrule":"FREQ=MONTHLY","start":"` + localDay(1) + `","amount":{"amount":"12.345678","currency":"??"}}`: "",
	} {
		status, problem := f.owner(t, "POST", path, body, "Accept-Language", "zh")
		if status != 400 || pointer != "" && problemErrors(problem)[pointer] == "" {
			t.Errorf("%s：%d %v", body, status, problem)
		}
	}
}

// 每次不一样的：到日子列进「等你处理」；说了多少就记一笔、不再列；这次没有的不记；就是已经记过的某一笔的认成同一笔；没有要记的 409。
func TestAskingHowMuchOverHTTP(t *testing.T) {
	f := newChangesFixture(t, false)
	add := func(name string, days int) string {
		t.Helper()
		status, added := f.owner(t, "POST", "/api/v1/fixed-costs", fmt.Sprintf(`{"name":%q,"rrule":"FREQ=MONTHLY","start":%q}`, name, localDay(days)), "Accept-Language", "zh")
		if status != 201 || added["amount"] != nil || added["amount_label"] != "每次不一样，到时候问你" {
			t.Fatalf("%d %v", status, added)
		}
		return added["fixed_cost_id"].(string)
	}
	pending := func() (kinds []string, first map[string]any) {
		t.Helper()
		_, page := f.owner(t, "GET", "/api/v1/pending", "", "Accept-Language", "zh")
		for _, item := range page["items"].([]any) {
			item := item.(map[string]any)
			kinds = append(kinds, fmt.Sprint(item["kind"], "/", item["detail"]))
			if first == nil {
				first = item
			}
		}
		return kinds, first
	}
	power := add("电费", 0)
	if n := f.recordDue(t); n != 0 {
		t.Errorf("不知道多少的记了 %d 笔", n)
	}
	kinds, item := pending()
	target, _ := item["target"].(map[string]any)
	if fmt.Sprint(kinds) != "[fixed_cost/电费]" || item["title"] != "固定支出：这次多少" || !strings.HasSuffix(fmt.Sprint(item["note"]), "这一次") || target["screen"] != "fixed_cost" || target["fixed_cost_id"] != power ||
		target["due_on"] != localDay(0) || target["currency"] != "JPY" || target["currency_symbol"] != "¥" {
		t.Fatalf("等你处理：%v %v", kinds, item)
	}
	if at, err := time.Parse(time.RFC3339, fmt.Sprint(item["at"])); err != nil || at.After(time.Now()) || at.Before(time.Now().Add(-25*time.Hour)) {
		t.Errorf("今天零点到的日子：%v", item["at"])
	}
	if _, me := f.owner(t, "GET", "/api/v1/me/overview", ""); fmt.Sprint(me["pending"].(map[string]any)["total"]) != "1" {
		t.Errorf("总览里的件数：%v", me["pending"])
	}
	path := "/api/v1/fixed-costs/" + power
	if status, body := f.owner(t, "POST", path+"/record", fmt.Sprintf(`{"amount":{"amount":"8123","currency":"JPY"},"due_on":%q}`, target["due_on"])); status != 200 || len(body["asking"].([]any)) != 0 || body["last"] != localDay(0) {
		t.Errorf("说了多少：%d %v", status, body)
	}
	for _, again := range []string{`{"amount":{"amount":"8123","currency":"JPY"},"due_on":%q}`, `{"skip":true,"due_on":%q}`} { // 清单放久了、连点两下：不记到下一次
		if status, body := f.owner(t, "POST", path+"/record", fmt.Sprintf(again, target["due_on"]), "Accept-Language", "zh"); status != 409 || !strings.Contains(fmt.Sprint(body["detail"]), "已经答过了") {
			t.Errorf("那一次答过了：%d %v", status, body)
		}
	}
	if status, body := f.owner(t, "POST", path+"/record", `{"amount":{"amount":"9000","currency":"JPY"}}`, "Accept-Language", "zh"); status != 200 || body["next_amount"].(map[string]any)["amount"] != "9000" ||
		!strings.HasSuffix(fmt.Sprint(body["next_label"]), "照你说的记 9,000 日元") {
		t.Errorf("还没到日子就说了：%d %v", status, body)
	}
	if kinds, _ := pending(); len(kinds) != 0 {
		t.Errorf("说过了还列着：%v", kinds)
	}
	// 还没到的也能先说；再说一次又往后一次
	if status, body := f.owner(t, "POST", path+"/record", `{"skip":true}`); status != 200 || len(body["asking"].([]any)) != 0 || body["next_amount"] != nil {
		t.Errorf("下次没有：%d %v", status, body)
	}
	for _, wrong := range []string{`{}`, `{"skip":false}`, `{"skip":true,"amount":{"amount":"1","currency":"JPY"}}`, `{"due_on":"2026-01-01"}`, `{"expense_id":"x","amount":{"amount":"1","currency":"JPY"}}`, `{"amount":{"amount":"0","currency":"JPY"}}`} {
		if status, body := f.owner(t, "POST", path+"/record", wrong); status != 400 {
			t.Errorf("%s：%d %v", wrong, status, body)
		}
	}
	if status, body := f.owner(t, "POST", path+"/record", `{"expense_id":"没有的"}`); status != 404 {
		t.Errorf("没有那笔账：%d %v", status, body)
	}

	// 已经记过的那一笔就是这一次
	water := add("水费", 0)
	f.recordDue(t)
	paid := func(at time.Time) string {
		t.Helper()
		status, entry := f.owner(t, "POST", "/api/v1/expenses", fmt.Sprintf(`{"merchant":"水道局","spent_at":%q,"currency":"JPY","total":"3300"}`, at.UTC().Format(time.RFC3339)))
		if status != 201 {
			t.Fatalf("%d %v", status, entry)
		}
		return entry["expense_id"].(string)
	}
	if status, body := f.owner(t, "POST", "/api/v1/fixed-costs/"+water+"/record", fmt.Sprintf(`{"expense_id":%q}`, paid(time.Now().AddDate(0, 0, -20))), "Accept-Language", "zh"); status != 409 ||
		!strings.Contains(fmt.Sprint(body["detail"]), "离得太远") {
		t.Errorf("日子对不上：%d %v", status, body)
	}
	bill := paid(time.Now())
	if status, body := f.owner(t, "POST", "/api/v1/fixed-costs/"+water+"/record", fmt.Sprintf(`{"expense_id":%q}`, bill)); status != 200 || len(body["asking"].([]any)) != 0 {
		t.Errorf("认成同一笔：%d %v", status, body)
	}
	if _, entry := f.owner(t, "GET", "/api/v1/expenses/"+bill, ""); entry["fixed_cost_id"] != water || entry["merchant"] != "水道局" || !strings.HasSuffix(fmt.Sprint(entry["fixed_cost_note"]), "那一次的") {
		t.Errorf("那笔账上：%v", entry)
	}
	if status, _ := f.owner(t, "PATCH", path, `{"paused":true}`); status != 200 {
		t.Fatal(status)
	}
	if status, body := f.owner(t, "POST", path+"/record", `{"skip":true}`, "Accept-Language", "zh"); status != 409 || !strings.Contains(fmt.Sprint(body["detail"]), "没有要记的那次") {
		t.Errorf("停了的：%d %v", status, body)
	}
}

// 没说的一次一条，各带是哪一次；交了账单、拿不准的让他选是哪一次，选了就算答过，撤销以后接着等。
func TestUnansweredFixedCostsOverHTTP(t *testing.T) {
	f := newChangesFixture(t, false)
	earlier := localDay(-14)
	f.shift.Store(int64(-14 * 24 * time.Hour))
	status, power := f.owner(t, "POST", "/api/v1/fixed-costs", fmt.Sprintf(`{"name":"电费","currency":"USD","rrule":"FREQ=WEEKLY;INTERVAL=2","start":%q}`, earlier))
	if status != 201 {
		t.Fatal(status, power)
	}
	id := power["fixed_cost_id"].(string)
	f.recordDue(t)
	f.shift.Store(0)
	f.recordDue(t)
	pending := func() (days []string) {
		t.Helper()
		_, page := f.owner(t, "GET", "/api/v1/pending", "")
		for _, item := range page["items"].([]any) {
			if target := item.(map[string]any)["target"].(map[string]any); target["fixed_cost_id"] == id {
				days = append(days, fmt.Sprint(target["due_on"], target["currency_symbol"]))
			}
		}
		return days
	}
	if got := pending(); fmt.Sprint(got) != fmt.Sprintf("[%s$ %s$]", localDay(0), earlier) {
		t.Errorf("一次一条，最近的在前：%v", got)
	}
	spent := time.Now()
	yes := true
	f.receipts.next.Store(&expenses.Draft{Merchant: "电力公司", SpentAt: &spent, Currency: "USD", Total: "81", ItemsIncludeTax: &yes, Items: []expenses.DraftItem{{Name: "electricity", Amount: "81"}}})
	receipt := f.waitReceipt(t, f.hand(t, pngImage(t))["receipt_id"].(string))
	matches := receipt["fixed_cost_matches"].([]any)
	if receipt["status"] != "ready" || len(matches) != 2 || matches[0].(map[string]any)["due_on"] != localDay(0) || matches[0].(map[string]any)["fixed_cost_id"] != id {
		t.Fatalf("拿不准的让他选：%v", receipt)
	}
	confirm := func(query string) (int, map[string]any) {
		return f.owner(t, "POST", "/api/v1/receipts/"+receipt["receipt_id"].(string)+"/confirm?"+query, fmt.Sprintf(`{"merchant":"电力公司","spent_at":%q,"currency":"USD","total":"81"}`, spent.UTC().Format(time.RFC3339)), "Accept-Language", "zh")
	}
	if status, _ := confirm("merge_into=x&fixed_cost_id=" + id); status != 400 {
		t.Errorf("只能选一样：%d", status)
	}
	if status, _ := confirm("fixed_cost_id=" + id + "&due_on=" + localDay(3)); status != 409 {
		t.Errorf("没有那一次：%d", status)
	}
	status, filed := confirm("fixed_cost_id=" + id + "&due_on=" + localDay(0))
	if status != 201 || filed["fixed_cost_id"] != id || len(pending()) != 1 {
		t.Fatalf("选了就算答过：%d %v，还在等 %v", status, filed, pending())
	}
	_, done := f.owner(t, "GET", "/api/v1/receipts/"+receipt["receipt_id"].(string), "", "Accept-Language", "zh")
	if !strings.HasPrefix(fmt.Sprint(done["title"]), "记上了，是固定支出「电费」") {
		t.Errorf("小票上写着是哪一次的：%v", done["title"])
	}
	change := done["filing"].(map[string]any)["change"].(map[string]any)["change_id"].(string)
	if status, _ := f.owner(t, "POST", "/api/v1/changes/"+change+"/undo", ""); status != 200 || len(pending()) != 2 {
		t.Errorf("撤销以后接着等：%d %v", status, pending())
	}
}

// 像固定支出的规律：进「等你处理」，照着加、或者别再问；答过的不再有。
func TestFixedCostHintsOverHTTP(t *testing.T) {
	f := newChangesFixture(t, false)
	for _, shop := range []struct{ name, total string }{{"Netflix", "1490"}, {"ジム", "7700"}} {
		for months := range 3 {
			at := time.Now().AddDate(0, 0, -3-30*months)
			if _, err := f.expenses.Create(t.Context(), "主人", expenses.Draft{Merchant: shop.name, SpentAt: &at, Currency: "JPY", Total: shop.total, Category: "entertainment"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.expenses.FindHabits(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	_, page := f.owner(t, "GET", "/api/v1/pending", "", "Accept-Language", "zh")
	items := page["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("两条规律：%v", page)
	}
	item := items[0].(map[string]any)
	if target := item["target"].(map[string]any); item["kind"] != "fixed_cost_hint" || item["title"] != "要不要当固定支出" || item["note"] == "" || target["screen"] != "fixed_costs" || target["hint_id"] == nil {
		t.Errorf("%v", item)
	}
	_, list := f.owner(t, "GET", "/api/v1/fixed-costs", "")
	hints := map[string]string{}
	for _, hint := range list["hints"].([]any) {
		hint := hint.(map[string]any)
		hints[hint["name"].(string)] = hint["hint_id"].(string)
	}
	status, added := f.owner(t, "POST", "/api/v1/fixed-cost-hints/"+hints["Netflix"]+"/accept", "")
	if status != 201 || added["name"] != "Netflix" || added["amount"].(map[string]any)["amount"] != "1490" || added["state"] != "active" || added["next"] == nil {
		t.Errorf("照着加：%d %v", status, added)
	}
	if status, _ := f.owner(t, "POST", "/api/v1/fixed-cost-hints/"+hints["ジム"]+"/dismiss", ""); status != 204 {
		t.Errorf("别再问：%d", status)
	}
	if _, err := f.expenses.FindHabits(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	if _, page := f.owner(t, "GET", "/api/v1/pending", ""); len(page["items"].([]any)) != 0 {
		t.Errorf("答过的又来了：%v", page)
	}
	if status, _ := f.owner(t, "POST", "/api/v1/fixed-cost-hints/"+hints["Netflix"]+"/accept", ""); status != 404 {
		t.Errorf("答过的再答：%d", status)
	}
	if status, _ := f.call(t, "POST", "/api/v1/fixed-cost-hints/"+hints["ジム"]+"/accept", f.guest, ""); status != 404 {
		t.Errorf("别人的：%d", status)
	}
}

// 每月总额：定了以后统计里有用到多少，只看这个月；去掉了就没有；币种要是默认货币。统计里和前几个月同期比：三个月里有账才比。
func TestBudgetAndComparisonOverHTTP(t *testing.T) {
	f := newChangesFixture(t, false)
	const path = "/api/v1/expenses/settings"
	if status, body := f.owner(t, "GET", path, ""); status != 200 || body["monthly_total"] != nil {
		t.Fatalf("没定过：%d %v", status, body)
	}
	for body, pointer := range map[string]string{`{"monthly_total":{"amount":"100","currency":"USD"}}`: "#/monthly_total/currency", `{"monthly_total":{"amount":"0","currency":"JPY"}}`: "#/monthly_total",
		`{"monthly_total":{"amount":"1","currency":"JPY"},"clear_monthly_total":true}`: "#/clear_monthly_total", `{}`: ""} {
		if status, problem := f.owner(t, "PATCH", path, body, "Accept-Language", "zh"); status != 400 || pointer != "" && problemErrors(problem)[pointer] == "" {
			t.Errorf("%s：%d %v", body, status, problem)
		}
	}
	if status, body := f.owner(t, "PATCH", path, `{"monthly_total":{"amount":"200000","currency":"JPY"}}`); status != 200 || body["monthly_total"].(map[string]any)["amount"] != "200000" {
		t.Errorf("定了：%d %v", status, body)
	}
	if status, body := f.owner(t, "PATCH", path, `{"clear_monthly_total":false}`); status != 200 || body["monthly_total"] == nil {
		t.Errorf("什么都没要改：%d %v", status, body)
	}
	now := time.Now()
	first := time.Date(now.Year(), now.Month(), 1, 0, 30, 0, 0, time.Local)
	spend := func(at time.Time, total string) {
		t.Helper()
		if _, err := f.expenses.Create(t.Context(), "主人", expenses.Draft{Merchant: "店", SpentAt: &at, Currency: "JPY", Total: total, Category: "dining"}); err != nil {
			t.Fatal(err)
		}
	}
	spend(first, "90000")
	for months := 1; months <= 3; months++ {
		spend(first.AddDate(0, -months, 0), "30000")
	}
	spend(first.AddDate(0, -4, 0), "1") // 从这里起记账：前三个月都是完整的
	month := func(at time.Time) map[string]any {
		t.Helper()
		status, body := f.owner(t, "GET", "/api/v1/expenses/summary?month="+at.Format("2006-01"), "", "Accept-Language", "zh")
		if status != 200 {
			t.Fatalf("%d %v", status, body)
		}
		return body
	}
	this := month(now)
	budget, _ := this["budget"].(map[string]any)
	if budget == nil || budget["spent"].(map[string]any)["amount"] != "90000" || budget["share"] != 0.45 || budget["note"] == "" {
		t.Errorf("用到多少：%v", this["budget"])
	}
	comparison, _ := this["comparison"].(map[string]any)
	if comparison == nil || comparison["months"] != float64(3) || comparison["through"] != now.Format(time.DateOnly) || comparison["total"].(map[string]any)["usual"].(map[string]any)["amount"] != "30000" ||
		!strings.Contains(fmt.Sprint(comparison["note"]), "一般是 30,000 日元") || comparison["short_note"] != "比平时这时候多 60,000 日元" {
		t.Errorf("和前三个月比：%v", this["comparison"])
	}
	if rows := comparison["categories"].([]any); len(rows) != 1 || rows[0].(map[string]any)["category"].(map[string]any)["key"] != "dining" ||
		len(rows[0].(map[string]any)["biggest"].([]any)) == 0 || rows[0].(map[string]any)["biggest"].([]any)[0].(map[string]any)["expense_id"] == nil {
		t.Errorf("按分类：%v", comparison["categories"])
	}
	before := month(first.AddDate(0, 0, -1))
	if before["budget"] != nil || before["comparison"] == nil || before["comparison"].(map[string]any)["through"] != first.AddDate(0, 0, -1).Format(time.DateOnly) {
		t.Errorf("以前的月：没有总额，比到月底：%v %v", before["budget"], before["comparison"])
	}
	if short := before["comparison"].(map[string]any)["short_note"]; short != "和平时差不多" {
		t.Errorf("上个月和平时一样：%v", short)
	}
	spend(first.AddDate(0, 0, -1), "12000")
	if short := month(first.AddDate(0, 0, -1))["comparison"].(map[string]any)["short_note"]; short != "比平时多 12,000 日元" {
		t.Errorf("过完的月份不说「这时候」：%v", short)
	}
	if status, body := f.owner(t, "PATCH", path, `{"clear_monthly_total":true}`); status != 200 || body["monthly_total"] != nil {
		t.Errorf("去掉：%d %v", status, body)
	}
	if this := month(now); this["budget"] != nil {
		t.Errorf("去掉以后：%v", this["budget"])
	}
	if status, body := f.call(t, "GET", path, f.guest, ""); status != 200 || body["monthly_total"] != nil {
		t.Errorf("别人的：%d %v", status, body)
	}
}

// 一个月一共多少单独给：和 monthly_note 是同一个数，没算进去的写在旁边那句里；说不出来的是 null，不是 0。
func TestMonthlyTotalOfFixedCosts(t *testing.T) {
	f, _ := newExpensesFixture(t, func(options *Options) {
		service := options.Expenses.(*expenses.Service)
		options.FixedCosts, options.Rates = service, yenPer{"JPY": 1, "USD": 150}
	})
	key := f.adminKey.AccessToken
	const path = "/api/v1/fixed-costs"
	add := func(name, currency, amount string) string {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"rrule":"FREQ=MONTHLY;BYMONTHDAY=1","start":"2099-01-01","currency":%q}`, name, currency)
		if amount != "" {
			body = fmt.Sprintf(`{"name":%q,"rrule":"FREQ=MONTHLY;BYMONTHDAY=1","start":"2099-01-01","amount":{"amount":%q,"currency":%q}}`, name, amount, currency)
		}
		status, added := f.call(t, "POST", path, key, body)
		if status != 201 {
			t.Fatalf("%s：%d %v", name, status, added)
		}
		return path + "/" + fmt.Sprint(added["fixed_cost_id"])
	}
	expect := func(what, total, byCurrency, note, rest string) {
		t.Helper()
		_, list := f.call(t, "GET", path, key, "", "Accept-Language", "zh")
		got := [4]string{"null", "null", fmt.Sprint(list["monthly_note"]), fmt.Sprint(list["monthly_rest_note"])}
		if monthly, ok := list["monthly_total"].(map[string]any); ok {
			got[0], got[1] = mustJSON(monthly["total"]), mustJSON(monthly["by_currency"])
		}
		if want := [4]string{total, byCurrency, note, rest}; got != want {
			t.Errorf("%s：\n%q\n应是\n%q", what, got, want)
		}
	}
	expect("一条都没有", "null", "null", "<nil>", "<nil>")
	power := add("电费", "JPY", "")
	expect("全是每次不一样的", "null", "null", "有 1 项，每次不一样，到日子才知道多少", "1 项每次不一样")
	cloud := add("云", "EUR", "20")
	expect("算得出的全没有汇率", "null", "null", "一个月大约 0 日元，另有 1 项每次不一样\nEUR 没有汇率，没算进来。", "1 项每次不一样\nEUR 没有汇率，没算进来。")
	add("房租", "JPY", "80000")
	add("会员", "USD", "10")
	expect("都有", `{"amount":"81500","currency":"JPY"}`, `[{"amount":"20.00","currency":"EUR"},{"amount":"80000","currency":"JPY"},{"amount":"10.00","currency":"USD"}]`,
		"一个月大约 81,500 日元，另有 1 项每次不一样\nEUR 没有汇率，没算进来。", "另有 1 项每次不一样\nEUR 没有汇率，没算进来。")
	for _, gone := range []string{power, cloud} {
		if status, _ := f.call(t, "PATCH", gone, key, `{"paused":true}`); status != 200 {
			t.Fatalf("停：%d", status)
		}
	}
	expect("停了的不算", `{"amount":"81500","currency":"JPY"}`, `[{"amount":"80000","currency":"JPY"},{"amount":"10.00","currency":"USD"}]`, "一个月大约 81,500 日元", "<nil>")
}

// 没有记账的：501；库打不开的：503。
func TestFixedCostsWithoutLedger(t *testing.T) {
	bare, closed := newChatFixture(t), newChangesFixture(t, true)
	for _, path := range []string{"/api/v1/fixed-costs", "/api/v1/expenses/settings", "/api/v1/fixed-costs/x"} {
		if status, _ := bare.call(t, "GET", path, bare.adminKey.AccessToken, ""); status != 501 {
			t.Errorf("%s：%d", path, status)
		}
		if status, body := closed.owner(t, "GET", path, ""); status != 503 || body["code"] != "feature_unavailable" {
			t.Errorf("%s：%d %v", path, status, body)
		}
	}
	if _, page := closed.owner(t, "GET", "/api/v1/pending", ""); len(page["items"].([]any)) != 0 {
		t.Errorf("%v", page)
	}
}
