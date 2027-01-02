package appserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

// scriptedParser 交回测试指定的结果（unreadable 为 true 时报看不清；next 不为空时交回它）。
type scriptedParser struct {
	unreadable atomic.Bool
	next       atomic.Pointer[expenses.Draft]
	language   atomic.Value                            // 最后一次收到的主人的语言
	before     func(context.Context, []expenses.Photo) // 读之前先做的（nil = 没有）：要定谁先读完时用
}

func (p *scriptedParser) Parse(ctx context.Context, photos []expenses.Photo, _ []expenses.Category, hint expenses.Hint) (expenses.Draft, error) {
	if p.before != nil {
		p.before(ctx, photos)
	}
	p.language.Store(hint.Language)
	if p.unreadable.Load() {
		return expenses.Draft{}, expenses.ErrUnreadable
	}
	if next := p.next.Load(); next != nil {
		draft := *next
		draft.Note = cmp.Or(draft.Note, hint.Note)
		return draft, nil
	}
	spent := time.Date(2026, 11, 10, 3, 0, 0, 0, time.UTC)
	return expenses.Draft{Merchant: "ロピア", SpentAt: &spent, Currency: "JPY", Total: "198", Category: hint.Category,
		Items: []expenses.DraftItem{{Name: "白菜", Amount: "198"}}, Uncertain: []string{"payment_method", "不是字段名"}}, nil
}

func newExpensesFixture(t *testing.T, adjust ...func(*Options)) (fixture, *scriptedParser) {
	t.Helper()
	ctx := t.Context()
	store, err := accounts.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	admin, _ := store.EnsureAdmin(ctx, accounts.Admin{Subject: "sub-owner", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson})
	pair, _ := store.IssueTokens(ctx, admin.ID)
	books, err := expenses.OpenStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = books.Close() })
	images, err := attachments.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parser := &scriptedParser{}
	service := expenses.NewService(ctx, expenses.Options{Store: books, Images: images, Parser: parser, Location: time.UTC, Logger: quietLogger})
	options := Options{Accounts: store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		ProfileMaxChars: 10000, Expenses: service, Logger: quietLogger}
	for _, change := range adjust {
		change(&options)
	}
	handler, err := NewHandler(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return fixture{server: server, store: store, admin: admin, adminKey: pair}, parser
}

// raw 发一个请求体是图片（或什么都没有）的请求，返回状态、Content-Type 和响应体。
func (f fixture) raw(t *testing.T, method, path, contentType string, data []byte) (int, string, []byte) {
	t.Helper()
	request, _ := http.NewRequest(method, f.server.URL+path, bytes.NewReader(data))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("Authorization", "Bearer "+f.adminKey.AccessToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body bytes.Buffer
	_, _ = body.ReadFrom(response.Body)
	return response.StatusCode, response.Header.Get("Content-Type"), body.Bytes()
}

func (f fixture) waitReceipt(t *testing.T, id string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, receipt := f.call(t, "GET", "/api/v1/receipts/"+id, f.adminKey.AccessToken, ""); receipt["status"] != "parsing" {
			return receipt
		}
	}
	t.Fatal("一直在解析")
	return nil
}

// 记账：分类（固定的按语言、自己加的）→ 交小票（202 在解析）→ 草稿（不是字段名的不往外给）→ 原图 → 确认入账（分类带名字、有原图）
// → 再确认 409 → 手记一笔别的币种 → 删自己的分类后显示「已删的分类」→ 按月列、按分类列 → 汇总（没有汇率的币种单独注明）
// → 删账目以后原图 404；看不清的小票：失败原因 + 说明，可以丢掉。
func TestExpensesOverHTTP(t *testing.T) {
	f, parser := newExpensesFixture(t)
	key := f.adminKey.AccessToken
	categories := f.list(t, "/api/v1/expense-categories", "zh")
	if len(categories) != len(expenses.BuiltinCategories) || categories[0]["name"] != "食品杂货" || categories[0]["builtin"] != true {
		t.Fatalf("分类：%v", categories)
	}
	status, pets := f.call(t, "POST", "/api/v1/expense-categories", key, `{"name":"猫"}`)
	if status != 201 || pets["name"] != "猫" || pets["builtin"] != false {
		t.Fatalf("加分类：%d %v", status, pets)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 30, 60))); err != nil {
		t.Fatal(err)
	}
	status, _, body := f.raw(t, "POST", "/api/v1/receipts?category=groceries&note=%E4%B9%B0%E8%8F%9C", "image/png", encoded.Bytes())
	var uploaded map[string]any
	_ = json.Unmarshal(body, &uploaded)
	if status != 202 || uploaded["status"] != "parsing" {
		t.Fatalf("交小票：%d %s", status, body)
	}
	receiptID := uploaded["receipt_id"].(string)
	receipt := f.waitReceipt(t, receiptID)
	if status, overview := f.call(t, "GET", "/api/v1/me/overview", key, ""); status != 200 ||
		overview["expenses"].(map[string]any)["pending_receipts"] != float64(1) {
		t.Errorf("首页的摘要：等确认的小票：%d %v", status, overview)
	}
	if open := f.list(t, "/api/v1/receipts", "zh"); len(open) != 1 || open[0]["receipt_id"] != receiptID || open[0]["status"] != "ready" {
		t.Errorf("还没入账的小票：%v", open)
	}
	draft, _ := receipt["draft"].(map[string]any)
	if receipt["status"] != "ready" || draft["merchant"] != "ロピア" || draft["category"] != "groceries" || len(draft["uncertain"].([]any)) != 1 {
		t.Fatalf("草稿：%v", receipt)
	}
	if status, media, data := f.raw(t, "GET", "/api/v1/receipts/"+receiptID+"/image", "", nil); status != 200 || media != "image/jpeg" {
		t.Errorf("小票的原图：%d %s", status, media)
	} else if _, err := jpeg.DecodeConfig(bytes.NewReader(data)); err != nil {
		t.Errorf("原图不是 JPEG：%v", err)
	}
	confirm := `{"merchant":"ロピア","spent_at":"2026-11-10T03:00:00Z","currency":"JPY","total":"2310","payment_method":"PayPay",
		"category":"groceries","items":[{"name":"白菜","amount":"198"},{"name":"豚肉","quantity":"2","unit_price":"551","amount":"1102","tax_rate":"8"}]}`
	status, expense := f.call(t, "POST", "/api/v1/receipts/"+receiptID+"/confirm", key, confirm)
	if status != 201 || expense["has_image"] != true || expense["category"].(map[string]any)["name"] != "食品杂货" ||
		expense["total"].(map[string]any)["amount"] != "2310" || expense["items"].([]any)[1].(map[string]any)["unit_price"].(map[string]any)["amount"] != "551" {
		t.Fatalf("入账：%d %v", status, expense)
	}
	expenseID := expense["expense_id"].(string)
	if _, overview := f.call(t, "GET", "/api/v1/me/overview", key, ""); overview["expenses"].(map[string]any)["pending_receipts"] != float64(0) {
		t.Errorf("入账以后不用再处理：%v", overview)
	}
	if status, _ := f.call(t, "POST", "/api/v1/receipts/"+receiptID+"/confirm", key, confirm); status != 409 {
		t.Errorf("确认两次：%d", status)
	}
	if open := f.list(t, "/api/v1/receipts", "zh"); len(open) != 0 {
		t.Errorf("入账以后不再列：%v", open)
	}
	manual := `{"merchant":"淘宝","spent_at":"2026-11-12T03:00:00Z","currency":"CNY","total":"35.5","category":"` + pets["key"].(string) + `"}`
	status, other := f.call(t, "POST", "/api/v1/expenses", key, manual)
	if status != 201 || other["has_image"] != false {
		t.Fatalf("手记：%d %v", status, other)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/expense-categories/"+pets["key"].(string), key, ""); status != 204 {
		t.Errorf("删分类：%d", status)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/expense-categories/groceries", key, ""); status != 404 {
		t.Errorf("固定的分类删不了：%d", status)
	}
	if _, again := f.call(t, "GET", "/api/v1/expenses/"+other["expense_id"].(string), key, ""); again["category"].(map[string]any)["name"] != "已删的分类" {
		t.Errorf("删了的分类：%v", again)
	}
	if list := f.list(t, "/api/v1/expenses?month=2026-11", "zh"); len(list) != 2 || list[0]["merchant"] != "淘宝" {
		t.Errorf("按月列：%v", list)
	}
	if list := f.list(t, "/api/v1/expenses?month=2026-11&category=groceries", "zh"); len(list) != 1 {
		t.Errorf("按分类列：%v", list)
	}
	if status, body := f.call(t, "GET", "/api/v1/expenses?month=2026-13", key, ""); status != 400 || problemErrors(body)["month"] != "格式不对" {
		t.Errorf("月份不对（errors 指出 month）：%d %v", status, body)
	}
	if found := f.list(t, "/api/v1/expenses/search?q=%E6%B7%98", "zh"); len(found) != 1 || found[0]["expense_id"] != other["expense_id"] ||
		found[0]["category"].(map[string]any)["name"] != "已删的分类" {
		t.Errorf("搜账目（形状和按月列的一样）：%v", found)
	}
	if found := f.list(t, "/api/v1/expenses/search?q=nothing", "zh"); len(found) != 0 {
		t.Errorf("搜不到：%v", found)
	}
	status, summary := f.call(t, "GET", "/api/v1/expenses/summary?month=2026-11", key, "")
	total, _ := summary["total"].(map[string]any)
	if status != 200 || summary["count"] != float64(2) || total["total"].(map[string]any)["amount"] != "2310" ||
		len(total["by_currency"].([]any)) != 2 || total["conversion_note"] == nil {
		t.Fatalf("汇总：%d %v", status, summary)
	}
	groups := summary["categories"].([]any)
	if len(groups) != 2 || groups[0].(map[string]any)["name"] != "食品杂货" {
		t.Errorf("按分类：%v", groups)
	}
	if shares := groups[0].(map[string]any)["share"].(float64) + groups[1].(map[string]any)["share"].(float64); shares < 0.99 || shares > 1.01 {
		t.Errorf("各组占的比例加起来应是 1：%v", groups)
	}
	if status, body := f.call(t, "POST", "/api/v1/expenses", key, `{"merchant":"店","spent_at":"2026-11-12T03:00:00Z","currency":"JPY","total":"一百"}`); status != 400 ||
		problemErrors(body)["#/total"] == "" {
		t.Errorf("合计不是数（errors 指出 total）：%d %v", status, body)
	}
	unknown := `{"merchant":"店","spent_at":"2026-11-12T03:00:00Z","currency":"JPY","total":"100","category":"custom-nope"}`
	if status, body := f.call(t, "POST", "/api/v1/expenses", key, unknown); status != 400 || problemErrors(body)["#/category"] != "没有这个分类" {
		t.Errorf("分类不存在（errors 指出 category）：%d %v", status, body)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/expenses/"+expenseID, key, ""); status != 204 {
		t.Errorf("删账目：%d", status)
	}
	if status, _, _ := f.raw(t, "GET", "/api/v1/expenses/"+expenseID+"/image", "", nil); status != 404 {
		t.Errorf("删了以后的原图：%d", status)
	}

	parser.unreadable.Store(true)
	_, _, body = f.raw(t, "POST", "/api/v1/receipts", "image/png", pngImage(t))
	_ = json.Unmarshal(body, &uploaded)
	failed := f.waitReceipt(t, uploaded["receipt_id"].(string))
	if failed["status"] != "failed" || failed["failure"] != "unreadable" || failed["failure_message"] == nil {
		t.Errorf("看不清：%v", failed)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/receipts/"+uploaded["receipt_id"].(string), key, ""); status != 204 {
		t.Errorf("丢掉：%d", status)
	}
	if status, _, _ := f.raw(t, "POST", "/api/v1/receipts", "text/plain", []byte("x")); status != 400 {
		t.Errorf("格式不对：%d", status)
	}

	contract, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// 交一笔另收 multipart（几张图）；加一张图的两个接口和聊天的图片同样几种格式
	for path, extra := range map[string][]string{"/api/v1/receipts": {"multipart/form-data"}, "/api/v1/receipts/{receiptId}/images": nil,
		"/api/v1/expenses/{expenseId}/images": nil} {
		var types []string
		for media := range contract.Paths.Find(path).Post.RequestBody.Value.Content {
			types = append(types, media)
		}
		slices.Sort(types)
		if want := slices.Sorted(slices.Values(append(slices.Clone(uploadedTypes), extra...))); !slices.Equal(types, want) {
			t.Errorf("契约里 %s 收的格式 %v，代码里 %v", path, types, want)
		}
	}
	if limit := contract.Paths.Find("/api/v1/receipts").Post.RequestBody.Value.Content["multipart/form-data"].Schema.Value.
		Properties[receiptImagesPart].Value.MaxItems; limit == nil || *limit != uint64(expenses.MaxImages) {
		t.Errorf("契约里一笔最多几张图要和 expenses.MaxImages 一致：%v", limit)
	}
}

// yenPer 是一个单位换多少日元；没列的币种没有汇率。
type yenPer map[string]float64

func (rates yenPer) Convert(sum money.Sum, to string) (money.Total, error) {
	total := money.Total{Amount: money.Amount{Currency: to}, RateDate: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)}
	for _, code := range sum.Currencies() {
		rate, ok := rates[code]
		if !ok {
			return money.Total{}, money.ErrNoRate
		}
		total.Amount.Micros += int64(math.Round(float64(sum[code]) * rate))
		if code != to {
			total.Converted = append(total.Converted, code)
		}
	}
	return total, nil
}

// 每天一共多少：一天按家里的时区算（不看服务端、手机的），和每笔账的 spent_on 对得上；当天几种币种先按原币加起来再换算，换不了的写明；只有有账的几天，新的在前。
func TestDailyTotals(t *testing.T) {
	home := time.FixedZone("家里", 5*3600+45*60)
	f, _ := newExpensesFixture(t, func(options *Options) {
		books, err := expenses.OpenStore(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = books.Close() })
		options.Rates, options.Expenses = yenPer{"JPY": 1, "USD": 1.5}, expenses.NewService(t.Context(), expenses.Options{Store: books, Location: home, Logger: quietLogger})
	})
	key := f.adminKey.AccessToken
	get := func(path string) map[string]any {
		t.Helper()
		status, body := f.call(t, "GET", "/api/v1/expenses"+path, key, "", "Accept-Language", "zh")
		if status != 200 {
			t.Fatalf("%s：%d %v", path, status, body)
		}
		return body
	}
	if days := get("/summary?month=2026-11")["days"]; mustJSON(days) != "[]" {
		t.Errorf("一笔都没有：%v", days)
	}
	for _, one := range []struct{ spentAt, currency, total, day string }{
		{"2026-10-31T18:14:00Z", "JPY", "1", "2026-10-31"}, // 家里 23:59
		{"2026-10-31T18:16:00Z", "JPY", "20", "2026-11-01"},
		{"2026-11-12T03:00:00Z", "JPY", "1000", "2026-11-12"},
		{"2026-11-12T04:00:00Z", "USD", "0.30", "2026-11-12"}, // 换算后是 0.45 日元，两笔各自四舍五入都是 0
		{"2026-11-12T05:00:00Z", "USD", "0.30", "2026-11-12"},
		{"2026-11-12T06:00:00Z", "CNY", "3", "2026-11-12"}, // 没有汇率
		{"2026-11-12T18:14:00Z", "JPY", "5", "2026-11-12"}, // 半夜前后两笔
		{"2026-11-12T18:16:00Z", "JPY", "7", "2026-11-13"},
		{"2026-11-30T18:14:00Z", "JPY", "300", "2026-11-30"},
		{"2026-11-30T18:16:00Z", "JPY", "4000", "2026-12-01"},
	} {
		status, added := f.call(t, "POST", "/api/v1/expenses", key, fmt.Sprintf(`{"merchant":"店","spent_at":%q,"currency":%q,"total":%q}`, one.spentAt, one.currency, one.total))
		if status != 201 || added["spent_on"] != one.day {
			t.Errorf("%s：%d，算在 %v，应是 %s", one.spentAt, status, added["spent_on"], one.day)
		}
		if got := get("/" + fmt.Sprint(added["expense_id"])); got["spent_on"] != one.day {
			t.Errorf("%s 单独取：%v", one.spentAt, got["spent_on"])
		}
	}
	summary := get("/summary?month=2026-11")
	var lines []string
	byDay := map[string]money.Sum{}
	for _, day := range asList(summary["days"]) {
		day := day.(map[string]any)
		total := day["total"].(map[string]any)
		lines = append(lines, fmt.Sprint(day["date"], " ", total["total"].(map[string]any)["amount"]))
		sum := money.Sum{}
		for _, one := range asList(total["by_currency"]) {
			amount, err := money.ParseAmount(one.(map[string]any)["amount"].(string), one.(map[string]any)["currency"].(string))
			if err != nil {
				t.Fatal(err)
			}
			sum.Add(amount)
		}
		byDay[fmt.Sprint(day["date"])] = sum
		if noted := strings.Contains(fmt.Sprint(total["conversion_note"]), "CNY"); noted != (day["date"] == "2026-11-12") {
			t.Errorf("%v 有没有写明 CNY 没算：%v", day["date"], total["conversion_note"])
		}
	}
	if want := []string{"2026-11-30 300", "2026-11-13 7", "2026-11-12 1006", "2026-11-01 20"}; !slices.Equal(lines, want) {
		t.Errorf("每天：%q，应是 %q", lines, want)
	}
	// 清单里的按 spent_on 加起来，和每天的一样（换算前）
	_, _, answer := f.raw(t, "GET", "/api/v1/expenses?month=2026-11", "", nil)
	var list []appapi.Expense
	if err := json.Unmarshal(answer, &list); err != nil {
		t.Fatal(err)
	}
	listed := map[string]money.Sum{}
	for _, one := range list {
		amount, err := money.ParseAmount(one.Total.Amount, one.Total.Currency)
		if err != nil {
			t.Fatal(err)
		}
		if listed[one.SpentOn.String()] == nil {
			listed[one.SpentOn.String()] = money.Sum{}
		}
		listed[one.SpentOn.String()].Add(amount)
	}
	if fmt.Sprint(listed) != fmt.Sprint(byDay) {
		t.Errorf("清单：%v\n每天：%v", listed, byDay)
	}
}

// 只列前几类时，没列的一共多少由服务端给：先按原币加起来再换算（一类一类换算、四舍五入以后加起来会少），换不了的币种照样写明；
// 只剩一类没列时没有这一行；不带 category_limit 时除了这一栏是 null，别的一样。
func TestSummaryAddsUpTheOtherCategories(t *testing.T) {
	f, _ := newExpensesFixture(t, func(options *Options) { options.Rates = yenPer{"JPY": 1, "USD": 1.5} })
	key := f.adminKey.AccessToken
	summary := func(query string) map[string]any {
		t.Helper()
		status, body := f.call(t, "GET", "/api/v1/expenses/summary?month=2026-11"+query, key, "", "Accept-Language", "zh")
		if status != 200 {
			t.Fatalf("%s：%d %v", query, status, body)
		}
		return body
	}
	add := func(category, currency, total string) {
		t.Helper()
		if status, body := f.call(t, "POST", "/api/v1/expenses", key, fmt.Sprintf(`{"merchant":"店","spent_at":"2026-11-12T03:00:00Z","currency":%q,"total":%q,"category":%q}`,
			currency, total, category)); status != 201 {
			t.Fatalf("记一笔：%d %v", status, body)
		}
	}
	if empty := summary("&category_limit=1"); empty["other_categories"] != nil || len(asList(empty["categories"])) != 0 {
		t.Errorf("一笔都没有：%v", empty)
	}
	add("groceries", "JPY", "1000")
	add("dining", "JPY", "500")
	add("transport", "USD", "0.30") // 换算后是 0.45 日元，三类各自四舍五入都是 0
	add("medical", "USD", "0.30")
	add("daily", "USD", "0.30")

	plain := summary("")
	if plain["other_categories"] != nil || len(asList(plain["categories"])) != 5 {
		t.Fatalf("不带的和以前一样：%v", plain)
	}
	limited := summary("&category_limit=2")
	other, _ := limited["other_categories"].(map[string]any)
	if other == nil || other["count"] != 3.0 || mustJSON(other["total"].(map[string]any)["total"]) != `{"amount":"1","currency":"JPY"}` ||
		mustJSON(other["total"].(map[string]any)["by_currency"]) != `[{"amount":"0.90","currency":"USD"}]` || other["total"].(map[string]any)["conversion_note"] == nil {
		t.Errorf("其余三类：%v", mustJSON(other))
	}
	delete(limited, "other_categories")
	delete(plain, "other_categories")
	if mustJSON(limited) != mustJSON(plain) {
		t.Errorf("别的都不变（分类照旧全给）：\n%s\n%s", mustJSON(limited), mustJSON(plain))
	}
	if three := summary("&category_limit=3")["other_categories"]; mustJSON(three) == "null" || three.(map[string]any)["count"] != 2.0 {
		t.Errorf("还剩两类：%v", three)
	}
	for _, limit := range []string{"4", "5", "100", "9223372036854775807"} { // 剩一类就把它列出来，没有「其余 1 类」
		if got := summary("&category_limit=" + limit)["other_categories"]; got != nil {
			t.Errorf("只剩一类或者都列得下（%s）：%v", limit, got)
		}
	}
	add("education", "CNY", "3") // 没有汇率：不算进合计，写明
	if other, _ := summary("&category_limit=4")["other_categories"].(map[string]any); other == nil || other["count"] != 2.0 ||
		!strings.Contains(mustJSON(other["total"]), "CNY") || other["total"].(map[string]any)["total"].(map[string]any)["amount"] != "0" ||
		!strings.Contains(fmt.Sprint(other["total"].(map[string]any)["conversion_note"]), "CNY") {
		t.Errorf("里面有换不了的：%s", mustJSON(other))
	}
	for _, limit := range []string{"0", "-1", "x"} {
		if status, body := f.call(t, "GET", "/api/v1/expenses/summary?month=2026-11&category_limit="+limit, key, ""); status != 400 || problemErrors(body)["category_limit"] == "" {
			t.Errorf("category_limit=%s：%d %v", limit, status, body)
		}
	}
}

// multipart 交一笔：几张图按顺序。
func (f fixture) uploadImages(t *testing.T, images ...[]byte) (int, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for i, data := range images {
		part, err := writer.CreateFormFile(receiptImagesPart, fmt.Sprintf("%d.png", i))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(data)
	}
	_ = writer.Close()
	status, _, raw := f.raw(t, "POST", "/api/v1/receipts", writer.FormDataContentType(), body.Bytes())
	var reply map[string]any
	_ = json.Unmarshal(raw, &reply)
	return status, reply
}

func ids(list any) []string {
	var out []string
	for _, item := range list.([]any) {
		out = append(out, item.(string))
	}
	return out
}

// 一笔几张图：multipart 交 2 张 → 按编号取图 → 加一张（重新读）→ 调顺序（不对的 400 指出 image_ids）→ 去掉一张
// → 入账后图跟着账目（小票那边空了）→ 账目加图、去掉、调顺序；超过张数的 400；client-config 下发最多几张。
func TestExpenseImagesOverHTTP(t *testing.T) {
	f, _ := newExpensesFixture(t)
	key := f.adminKey.AccessToken
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 30, 60))); err != nil {
		t.Fatal(err)
	}
	picture := encoded.Bytes()
	status, uploaded := f.uploadImages(t, picture, picture)
	if status != 202 || len(ids(uploaded["images"])) != 2 {
		t.Fatalf("交 2 张：%d %v", status, uploaded)
	}
	receiptID := uploaded["receipt_id"].(string)
	first := ids(uploaded["images"])[0]
	if status, kind, _ := f.raw(t, "GET", "/api/v1/receipts/"+receiptID+"/images/"+first, "", nil); status != 200 || kind != "image/jpeg" {
		t.Errorf("按编号取图：%d %s", status, kind)
	}
	f.waitReceipt(t, receiptID)
	status, _, raw := f.raw(t, "POST", "/api/v1/receipts/"+receiptID+"/images", "image/png", picture)
	var added map[string]any
	_ = json.Unmarshal(raw, &added)
	if status != 202 || added["status"] != "parsing" || len(ids(added["images"])) != 3 {
		t.Fatalf("加一张（重新读）：%d %s", status, raw)
	}
	f.waitReceipt(t, receiptID)
	order := ids(added["images"])
	slices.Reverse(order)
	body, _ := json.Marshal(map[string]any{"image_ids": order})
	if status, reordered := f.call(t, "PUT", "/api/v1/receipts/"+receiptID+"/images/order", key, string(body)); status != 202 ||
		!slices.Equal(ids(reordered["images"]), order) {
		t.Errorf("调顺序：%d %v", status, reordered)
	}
	f.waitReceipt(t, receiptID)
	bad, _ := json.Marshal(map[string]any{"image_ids": []string{order[0], order[0], order[1]}})
	if status, problem := f.call(t, "PUT", "/api/v1/receipts/"+receiptID+"/images/order", key, string(bad)); status != 400 ||
		problemErrors(problem)["#/image_ids"] == "" {
		t.Errorf("顺序不对（errors 指出 image_ids）：%d %v", status, problem)
	}
	if status, removed := f.call(t, "DELETE", "/api/v1/receipts/"+receiptID+"/images/"+order[2], key, ""); status != 202 ||
		len(ids(removed["images"])) != 2 {
		t.Errorf("去掉一张：%d %v", status, removed)
	}
	f.waitReceipt(t, receiptID)
	confirm := `{"merchant":"ロピア","spent_at":"2026-11-10T03:00:00Z","currency":"JPY","total":"2300","items":[{"name":"白菜","amount":"198"}]}`
	status, expense := f.call(t, "POST", "/api/v1/receipts/"+receiptID+"/confirm", key, confirm)
	if status != 201 || len(ids(expense["images"])) != 2 || expense["has_image"] != true {
		t.Fatalf("入账后图跟着账目：%d %v", status, expense)
	}
	if _, confirmed := f.call(t, "GET", "/api/v1/receipts/"+receiptID, key, ""); len(ids(confirmed["images"])) != 0 {
		t.Errorf("入账了的小票不再记图：%v", confirmed)
	}
	expenseID := expense["expense_id"].(string)
	if status, _, _ := f.raw(t, "POST", "/api/v1/receipts/"+receiptID+"/images", "image/png", picture); status != 409 {
		t.Errorf("入账了的小票不能再加：%d", status)
	}
	status, _, raw = f.raw(t, "POST", "/api/v1/expenses/"+expenseID+"/images", "image/png", picture)
	var withMore map[string]any
	_ = json.Unmarshal(raw, &withMore)
	if status != 200 || len(ids(withMore["images"])) != 3 {
		t.Fatalf("账目加一张：%d %s", status, raw)
	}
	images := ids(withMore["images"])
	if status, kind, _ := f.raw(t, "GET", "/api/v1/expenses/"+expenseID+"/images/"+images[2], "", nil); status != 200 || kind != "image/jpeg" {
		t.Errorf("账目按编号取图：%d %s", status, kind)
	}
	swapped, _ := json.Marshal(map[string]any{"image_ids": []string{images[2], images[0], images[1]}})
	if status, reordered := f.call(t, "PUT", "/api/v1/expenses/"+expenseID+"/images/order", key, string(swapped)); status != 200 ||
		ids(reordered["images"])[0] != images[2] {
		t.Errorf("账目调顺序：%d %v", status, reordered)
	}
	if status, left := f.call(t, "DELETE", "/api/v1/expenses/"+expenseID+"/images/"+images[0], key, ""); status != 200 ||
		len(ids(left["images"])) != 2 {
		t.Errorf("账目去掉一张：%d %v", status, left)
	}
	if status, _, _ := f.raw(t, "GET", "/api/v1/expenses/"+expenseID+"/images/"+images[0], "", nil); status != 404 {
		t.Errorf("去掉的图：%d", status)
	}
	var tooMany [][]byte
	for range expenses.MaxImages + 1 {
		tooMany = append(tooMany, picture)
	}
	if status, problem := f.uploadImages(t, tooMany...); status != 400 || problemErrors(problem)["#/images"] == "" {
		t.Errorf("超过张数（errors 指出 images）：%d %v", status, problem)
	}
	if status, config := f.call(t, "GET", "/api/v1/client-config", key, ""); status != 200 ||
		config["limits"].(map[string]any)["receipt_max_images"] != float64(expenses.MaxImages) {
		t.Errorf("client-config 下发一笔最多几张：%d %v", status, config["limits"])
	}
}

// 每个固定的分类、每种失败原因都有文字（分类的名字只在大脑那份固定的话里，三种语言都要有；loadTexts 守着每种语言都有默认语言的每一项）。
func TestBuiltinCategoryNames(t *testing.T) {
	loaded, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range append([]string{"deleted", "none"}, expenses.BuiltinCategories...) {
		for language := range phrases.Languages {
			if phrases.Say(language, brain.PhraseExpenseCategory+key, nil) == "" {
				t.Errorf("%s 没有分类 %s 的名字", language, key)
			}
		}
	}
	keys := []string{"conversion_missing"}
	for _, failure := range []string{expenses.FailureUnreadable, expenses.FailureUnavailable} {
		keys = append(keys, "receipt_failure."+failure)
	}
	for _, key := range keys {
		if loaded.Languages[loaded.Default][key] == "" {
			t.Errorf("没有 %s 的文字", key)
		}
	}
}

// 草稿给主人核对的：每一行的通俗名、折扣对哪一行、这一行哪项拿不准、明细含不含税；说明里按请求的语言接着留意的几条
// （模型说的情况、建议的分类、第一次用的分类、对账对不上差多少）；主人的语言交给了模型。确认时折扣指着自己的 400，
// 对的入账（通俗名、折扣、含不含税、说明都存下）；用过的分类不再提「第一次」；按通俗名搜得到。
func TestReceiptDraftForReview(t *testing.T) {
	f, parser := newExpensesFixture(t)
	key := f.adminKey.AccessToken
	spent := time.Date(2026, 11, 27, 10, 2, 0, 0, time.UTC)
	no, zero := false, 0
	draft := expenses.Draft{Merchant: "ロピア 横浜店", SpentAt: &spent, Currency: "JPY", Subtotal: "561", Tax: "44", Total: "605",
		ItemsIncludeTax: &no, Category: "groceries", Note: "买菜", Remarks: []string{"第二张图下面被手指挡住了"}, SuggestedCategory: "宠物",
		Items: []expenses.DraftItem{{Name: "ﾊｸｻｲ", PlainName: "ハクサイ", Amount: "159", TaxRate: "8", Uncertain: []string{"name"}},
			{Name: "割引 30%", Amount: "-48", DiscountOf: &zero}, {Name: "トマト", Amount: "450"}}}
	parser.next.Store(&draft)

	upload := func(language string) map[string]any {
		t.Helper()
		request, _ := http.NewRequest("POST", f.server.URL+"/api/v1/receipts", bytes.NewReader(pngImage(t)))
		request.Header.Set("Content-Type", "image/png")
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Accept-Language", language)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var uploaded map[string]any
		_ = json.NewDecoder(response.Body).Decode(&uploaded)
		return f.waitReceipt(t, uploaded["receipt_id"].(string))
	}
	receipt := upload("zh")
	if language, _ := parser.language.Load().(string); language != "zh" {
		t.Errorf("主人的语言没交给模型：%q", language)
	}
	got := receipt["draft"].(map[string]any)
	items := got["items"].([]any)
	first, discount := items[0].(map[string]any), items[1].(map[string]any)
	if first["plain_name"] != "ハクサイ" || fmt.Sprint(first["uncertain"]) != "[name]" || discount["discount_of"] != float64(0) ||
		items[2].(map[string]any)["uncertain"] != nil || got["items_include_tax"] != false || len(got["uncertain"].([]any)) != 0 {
		t.Fatalf("草稿：%v", got)
	}
	wantNote := "买菜\n※ 第二张图下面被手指挡住了\n※ 现有的分类都不太合适，可以加一个「宠物」\n※ 第一次用「食品杂货」这个分类，请看一下对不对"
	if got["note"] != wantNote {
		t.Fatalf("说明：%q", got["note"])
	}
	receiptID := receipt["receipt_id"].(string)
	if _, again := f.call(t, "GET", "/api/v1/receipts/"+receiptID, key, "", "Accept-Language", "ja"); !strings.Contains(
		again["draft"].(map[string]any)["note"].(string), "「食料品」の分類を使うのは初めて") {
		t.Errorf("说明按请求的语言写：%v", again["draft"])
	}

	confirm := `{"merchant":"ロピア 横浜店","spent_at":"2026-11-27T10:02:00Z","currency":"JPY","subtotal":"561","tax":"44","total":"605",
		"items_include_tax":false,"category":"groceries","note":"买菜",
		"items":[{"name":"ﾊｸｻｲ","plain_name":"ハクサイ","amount":"159"},{"name":"割引 30%","amount":"-48","discount_of":DISCOUNT},
		{"name":"トマト","plain_name":"トマト","amount":"450"}]}`
	status, body := f.call(t, "POST", "/api/v1/receipts/"+receiptID+"/confirm", key, strings.Replace(confirm, "DISCOUNT", "1", 1))
	if status != 400 || problemErrors(body)["#/items/1/discount_of"] == "" {
		t.Fatalf("折扣指着自己：%d %v", status, body)
	}
	status, expense := f.call(t, "POST", "/api/v1/receipts/"+receiptID+"/confirm", key, strings.Replace(confirm, "DISCOUNT", "0", 1))
	if status != 201 {
		t.Fatalf("入账：%d %v", status, expense)
	}
	rows := expense["items"].([]any)
	if rows[0].(map[string]any)["plain_name"] != "ハクサイ" || rows[1].(map[string]any)["discount_of"] != float64(0) ||
		rows[2].(map[string]any)["plain_name"] != nil || expense["items_include_tax"] != false || expense["note"] != "买菜" {
		t.Fatalf("入账的（和原文一样的通俗名不存）：%v", expense)
	}
	if _, again := f.call(t, "GET", "/api/v1/expenses/"+expense["expense_id"].(string), key, ""); again["items_include_tax"] != false ||
		again["items"].([]any)[1].(map[string]any)["discount_of"] != float64(0) {
		t.Errorf("存下的：%v", again)
	}
	if found := f.list(t, "/api/v1/expenses/search?q=%E3%83%8F%E3%82%AF%E3%82%B5%E3%82%A4", "zh"); len(found) != 1 {
		t.Errorf("按通俗名搜：%v", found)
	}

	draft.Items = append(draft.Items, draft.Items[2]) // 几段拍重叠的一行算了两次
	draft.Remarks, draft.SuggestedCategory, draft.Note = nil, "", ""
	parser.next.Store(&draft)
	got = upload("ja")["draft"].(map[string]any)
	if language, _ := parser.language.Load().(string); language != "ja" {
		t.Errorf("主人的语言（上传时的）：%q", language)
	}
	note, _ := got["note"].(string)
	if fmt.Sprint(got["uncertain"]) != "[items]" || !strings.HasPrefix(note, "※ 对账：明细加起来是") || strings.Contains(note, "第一次") ||
		strings.Count(note, "\n") != 0 {
		t.Errorf("对不上的：%v", got)
	}
}

// drawnImages 数画过几张：每张都不一样（同样的图再交，给的是原来那张小票）。
var drawnImages atomic.Int64

// pngImage 是一张小的 PNG（交小票用），每次不一样。
func pngImage(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 30+int(drawnImages.Add(1)), 60))); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}
