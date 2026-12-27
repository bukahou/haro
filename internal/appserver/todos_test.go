package appserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/pdfpages"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/tools"
)

// todosFixture 是只开了要办的（和它的改动记录）的 App 接口，时间拨得动，家在东京。
type todosFixture struct {
	fixture
	todos *todos.Service
	at    time.Time
	guest string // 另一个账号的令牌
}

var tokyo = time.FixedZone("东京", 9*3600)

// 写时间的那几句按进程的时区：测试在哪台机器上跑都是东京。
func TestMain(m *testing.M) {
	pdfpages.RunIfCounter() // 数 PDF 页数的进程就是测试的程序自己
	time.Local = tokyo
	os.Exit(m.Run())
}

func newTodosFixture(t *testing.T, at time.Time) *todosFixture {
	t.Helper()
	kept, err := todos.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kept.Close() })
	f := &todosFixture{at: at}
	f.todos = todos.NewService(kept, todos.Options{Location: tokyo, Logger: quietLogger, Phrases: phrasesOf(t).Say, Now: func() time.Time { return f.at },
		NagTimes: []time.Duration{9 * time.Hour, 20 * time.Hour}})
	f.fixture = newChatFixtureWith(t, echoModel{}, nil, func(options *Options) {
		options.Todos, options.Changes, options.TimeZone = f.todos, changes.NewBook(f.todos), "Asia/Tokyo"
	})
	f.guest = f.member(t, "客人")
	return f
}

// member 加一个批准了的普通账号，返回它的令牌。
func (f fixture) member(t *testing.T, name string) string {
	t.Helper()
	_, _ = f.store.ResolveLogin(t.Context(), "sub-"+name, name, "")
	account, err := f.store.BySubject(t.Context(), "sub-"+name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Approve(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}
	pair, err := f.store.IssueTokens(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	return pair.AccessToken
}

func (f *todosFixture) owner(t *testing.T, method, path, body string, headers ...string) (int, map[string]any) {
	t.Helper()
	return f.call(t, method, path, f.adminKey.AccessToken, body, headers...)
}

// add 记一件，返回它；rest 是请求体里标题以外的几项。
func (f *todosFixture) add(t *testing.T, title, rest string) map[string]any {
	t.Helper()
	status, todo := f.owner(t, "POST", "/api/v1/todos", `{"title":"`+title+`"`+rest+`}`)
	if status != http.StatusCreated {
		t.Fatalf("记「%s」：%d %v", title, status, todo)
	}
	return todo
}

func pathOf(todo map[string]any) string { return fmt.Sprintf("/api/v1/todos/%.0f", todo["todo_id"]) }

// outline 是一页要办的：组的名字、件数、各件的标题。
func outline(page map[string]any) string {
	var groups []string
	for _, group := range page["groups"].([]any) {
		group := group.(map[string]any)
		var titles []string
		for _, todo := range group["todos"].([]any) {
			titles = append(titles, todo.(map[string]any)["title"].(string))
		}
		groups = append(groups, fmt.Sprintf("%s(%v)：%s", group["label"], group["count"], strings.Join(titles, "、")))
	}
	return strings.Join(groups, "；")
}

// wednesday 是今年六月的第二个周三（今年的日期不写年份，写死的话明年就不对了）。
func wednesday(hour, minute int) time.Time {
	at := time.Date(time.Now().Year(), 6, 8, hour, minute, 0, 0, tokyo)
	for at.Weekday() != time.Wednesday {
		at = at.AddDate(0, 0, 1)
	}
	return at
}

// 期限怎么说：过期几天、今天、明天、后天、这周几、下周几、再远的写日期，三种语言；有钟点的带上钟点，过期的不带。「今天」按家里的时区：东京刚过半夜，
// UTC 还是前一天。
func TestDueLabels(t *testing.T) {
	for _, c := range []struct {
		from   time.Time // 现在
		days   int
		clock  bool // 15:00 前
		zh     string
		ja, en string
	}{
		{wednesday(0, 30), -30, false, "过期 30 天", "30日過ぎています", "30 days overdue"},
		{wednesday(0, 30), -1, true, "过期 1 天", "1日過ぎています", "1 day overdue"},
		{wednesday(0, 30), 0, false, "今天", "今日", "Today"},
		{wednesday(18, 0), 0, true, "今天 15:00", "今日 15:00", "Today 15:00"}, // 钟点过了也还算今天
		{wednesday(23, 59), 1, false, "明天", "明日", "Tomorrow"},
		{wednesday(9, 0), 1, true, "明天 15:00", "明日 15:00", "Tomorrow 15:00"},
		{wednesday(9, 0), 2, false, "后天", "明後日", "In 2 days"},
		{wednesday(9, 0), 3, false, "这周六", "今週の土曜日", "Sat this week"},
		{wednesday(9, 0), 4, true, "这周日 15:00", "今週の日曜日 15:00", "Sun this week 15:00"},
		{wednesday(9, 0), 5, false, "下周一", "来週の月曜日", "Mon next week"},
		{wednesday(9, 0), 11, false, "下周日", "来週の日曜日", "Sun next week"},
		{wednesday(9, 0).AddDate(0, 0, 4), 3, false, "下周三", "来週の水曜日", "Wed next week"}, // 周日说
		{wednesday(9, 0).AddDate(0, 0, 5), 3, false, "这周四", "今週の木曜日", "Thu this week"}, // 周一说
		{wednesday(9, 0), 12, false, "", "", ""},
		{wednesday(9, 0), 12, true, "", "", ""},
	} {
		f := newTodosFixture(t, c.from)
		day := c.from.AddDate(0, 0, c.days)
		due, date := `,"due":{"date":"`+day.Format(time.DateOnly)+`"}`, fmt.Sprintf("%d月%d日", day.Month(), day.Day())
		english := fmt.Sprintf("%d/%d", day.Month(), day.Day())
		if c.clock {
			due = `,"due":{"at":"` + time.Date(day.Year(), day.Month(), day.Day(), 15, 0, 0, 0, tokyo).UTC().Format(time.RFC3339) + `"}`
			date, english = date+" 15:00", english+" 15:00"
		}
		if c.zh == "" {
			c.zh, c.ja, c.en = date, date, english
		}
		path := pathOf(f.add(t, "交表", due))
		for language, want := range map[string][2]string{"zh": {c.zh, date}, "ja": {c.ja, date}, "en": {c.en, english}} {
			if _, todo := f.owner(t, "GET", path, "", "Accept-Language", language); todo["due_label"] != want[0] || todo["due_date_label"] != want[1] {
				t.Errorf("离 %s 还有 %d 天（%s）：%v / %v，应是 %v", c.from.Format("Mon"), c.days, language, todo["due_label"], todo["due_date_label"], want)
			}
		}
	}
}

// 记、分组、改、删：每组的先后和件数、空的组不给；只改填了的；清空的几种写法；期限原样交回；写错的各报各的；别人的都是 404。
func TestTodosOverHTTP(t *testing.T) {
	now := wednesday(10, 0)
	f := newTodosFixture(t, now)
	day := func(days int) string {
		return `,"due":{"date":"` + now.AddDate(0, 0, days).Format(time.DateOnly) + `"}`
	}
	f.add(t, "买牛奶", "")
	f.add(t, "交电费", day(0))
	f.add(t, "交表", `,"due":{"at":"`+now.Add(5*time.Hour).UTC().Format(time.RFC3339)+`"}`)
	f.add(t, "还书", day(-3))
	weekly := f.add(t, "倒垃圾", day(1)+`,"rrule":"FREQ=WEEKLY;BYDAY=TH","notes":"可燃的"`)
	if weekly["repeat_label"] != "每周四" || weekly["rrule"] != "FREQ=WEEKLY;BYDAY=TH" || weekly["standing"] != "later" || weekly["can_toggle"] != true ||
		weekly["done_at"] != nil || weekly["due"].(map[string]any)["date"] != now.AddDate(0, 0, 1).Format(time.DateOnly) || weekly["due"].(map[string]any)["at"] != nil {
		t.Errorf("记好的：%v", weekly)
	}
	_, page := f.owner(t, "GET", "/api/v1/todos", "")
	if got := outline(page); got != "过期(1)：还书；今天(2)：交表、交电费；以后(1)：倒垃圾；没有期限(1)：买牛奶" || page["next_before"] != nil ||
		page["today"] != now.Format(time.DateOnly) {
		t.Errorf("分好组的：%s（%v）", got, page["today"])
	}
	if _, overview := f.owner(t, "GET", "/api/v1/me/overview", ""); fmt.Sprint(overview["todos"]) != "map[open:5 overdue:1 today:2]" {
		t.Errorf("概览：%v", overview["todos"])
	}
	if _, theirs := f.call(t, "GET", "/api/v1/todos", f.guest, "", "Accept-Language", "ja"); outline(theirs) != "" {
		t.Errorf("别人看到了：%v", theirs)
	}

	path := pathOf(weekly)
	edit := func(body string) map[string]any {
		t.Helper()
		status, todo := f.owner(t, "PATCH", path, body)
		if status != http.StatusOK {
			t.Fatalf("改成 %s：%d %v", body, status, todo)
		}
		return todo
	}
	if todo := edit(`{"title":"倒可燃垃圾"}`); todo["title"] != "倒可燃垃圾" || todo["notes"] != "可燃的" || todo["due"] == nil || todo["repeat_label"] != "每周四" {
		t.Errorf("没填的动了：%v", todo)
	}
	if todo := edit(`{"due":{"date":"` + now.AddDate(0, 0, 2).Format(time.DateOnly) + `"},"clear_due":false}`); todo["due_label"] != "后天" || todo["repeat_label"] != "每周四" {
		t.Errorf("只挪这一次：%v", todo)
	}
	if todo := edit(`{"notes":""}`); todo["notes"] != "" || todo["title"] != "倒可燃垃圾" || todo["due_label"] != "后天" {
		t.Errorf("清掉备注：%v", todo)
	}
	if todo := edit(`{"rrule":"","clear_due":true}`); todo["due"] != nil || todo["due_label"] != nil || todo["rrule"] != nil || todo["repeat_label"] != nil ||
		todo["standing"] != "undated" {
		t.Errorf("去掉期限和重复：%v", todo)
	}
	edit(`{"rrule":"FREQ=WEEKLY;BYDAY=TH"` + day(1) + `}`)

	for body, want := range map[string]string{
		`{}`:                               "",
		`{"due":null}`:                     "#/due 不能是空值",
		`{"notes":null}`:                   "#/notes 不能是空值",
		`{"title":""}`:                     "#/title 至少 1 个字",
		`{"title":"  "}`:                   "#/title 必须填",
		`{"due":{}}`:                       "#/due 必须填",
		`{"clear_due":true` + day(1) + `}`: "#/clear_due 不能和 due 一起带",
		`{"clear_due":true}`:               "#/due 必须填", // 还在重复，期限去不掉
		`{"due":{"date":"2027-01-01","at":"2027-01-01T00:00:00Z"}}`: "#/due/at 不能和 date 一起带",
		`{"due":{"date":"明天"}}`:                                     "#/due/date 格式不对",
		`{"due":{"date":"0202-01-01"}}`:                             "#/due 不能小于 1900-01-01",
		`{"rrule":"FREQ=WEEKLY;BYDAY=MO"}`:                          "#/due 期限不是重复规则里的一次（例如规则是每周一，期限却是周二）",
		`{"rrule":"每周"}`:                                            "#/rrule 不是合法的重复规则（RFC 5545 的 RRULE，写一行，不带 DTSTART）",
		`{"rrule":"FREQ=MINUTELY"` + day(1) + `}`:                   "#/rrule 重复得太密：两次之间至少 5 分钟",
	} {
		status, problem := f.owner(t, "PATCH", path, body)
		var where []string
		for pointer, detail := range problemErrors(problem) {
			where = append(where, pointer+" "+detail)
		}
		if status != http.StatusBadRequest || problem["code"] != "validation_failed" || (want != "" && !slices.Equal(where, []string{want})) {
			t.Errorf("改成 %s：%d %v（%v），应是 %s", body, status, where, problem["detail"], want)
		}
	}
	if status, problem := f.owner(t, "GET", "/api/v1/todos?before=1-2", ""); status != http.StatusBadRequest {
		t.Errorf("没办的不用翻页：%d %v", status, problem)
	}
	if status, problem := f.owner(t, "GET", "/api/v1/todos?state=done&before=昨天", ""); status != http.StatusBadRequest {
		t.Errorf("翻页的位置写错了：%d %v", status, problem)
	}
	for _, request := range [][2]string{{"GET", ""}, {"PATCH", ""}, {"DELETE", ""}, {"POST", "/complete"}, {"POST", "/reopen"}} {
		body := ""
		if request[0] == "PATCH" {
			body = `{"title":"改别人的"}`
		}
		if status, _ := f.call(t, request[0], path+request[1], f.guest, body); status != http.StatusNotFound {
			t.Errorf("别人的 %s %s：%d", request[0], request[1], status)
		}
		if status, _ := f.owner(t, request[0], "/api/v1/todos/999"+request[1], body); status != http.StatusNotFound {
			t.Errorf("没有的 %s %s：%d", request[0], request[1], status)
		}
	}
	if status, _ := f.owner(t, "DELETE", path, ""); status != http.StatusNoContent {
		t.Fatalf("删：%d", status)
	}
	if status, _ := f.owner(t, "DELETE", path, ""); status != http.StatusNotFound {
		t.Errorf("再删一遍：%d", status)
	}
	_, deleted := f.owner(t, "GET", "/api/v1/changes?kind=todo&action=deleted", "")
	change := deleted["changes"].([]any)[0].(map[string]any)
	if status, undone := f.owner(t, "POST", "/api/v1/changes/"+change["change_id"].(string)+"/undo", ""); status != 200 || undone["state"] != "undone" {
		t.Errorf("找回删掉的：%d %v", status, undone)
	}
	if status, _ := f.owner(t, "GET", path, ""); status != http.StatusOK {
		t.Errorf("找回以后：%d", status)
	}
	kept, err := f.todos.Get(t.Context(), "主人", int64(weekly["todo_id"].(float64)))
	if err != nil || kept.Source != todos.SourceApp || kept.Language != "zh" {
		t.Errorf("从哪记的：%+v %v", kept, err)
	}
}

// 打勾：交回打了勾的和下一次、写好的一句；重复点、同时点只成一次，后到的 409 写明原因；取消以后下一次收回去；下一次动过的取消不了，
// 列表里先写明；最后一次说得出来。
func TestCompleteAndReopen(t *testing.T) {
	now := wednesday(10, 0)
	f := newTodosFixture(t, now)
	once := f.add(t, "买牛奶", "")
	status, done := f.owner(t, "POST", pathOf(once)+"/complete", "")
	ticked := done["todo"].(map[string]any)
	if status != 200 || done["next"] != nil || done["message"] != "办完了" || ticked["standing"] != "done" || ticked["can_toggle"] != true ||
		ticked["done_label"] != fmt.Sprintf("%d月%d日 10:00 办完", now.Month(), now.Day()) || ticked["due_label"] != nil {
		t.Errorf("打勾：%d %v", status, done)
	}
	if status, problem := f.owner(t, "POST", pathOf(once)+"/complete", ""); status != 409 || problem["code"] != "conflict" || problem["detail"] != "这一件已经办完了" {
		t.Errorf("重复点：%d %v", status, problem)
	}
	if status, problem := f.owner(t, "PATCH", pathOf(once), `{"due":{"date":"2099-01-01"}}`); status != 409 || problem["detail"] != "办完了的只能改标题和备注：要改期限、重复，先取消打勾" {
		t.Errorf("办完了改期限：%d %v", status, problem)
	}
	if status, todo := f.owner(t, "PATCH", pathOf(once), `{"notes":"两盒"}`); status != 200 || todo["notes"] != "两盒" || todo["standing"] != "done" {
		t.Errorf("办完了改备注：%d %v", status, todo)
	}
	if status, todo := f.owner(t, "POST", pathOf(once)+"/reopen", ""); status != 200 || todo["standing"] != "undated" || todo["done_at"] != nil {
		t.Errorf("取消打勾：%d %v", status, todo)
	}
	if status, problem := f.owner(t, "POST", pathOf(once)+"/reopen", ""); status != 409 || problem["detail"] != "这一件本来就没办完" {
		t.Errorf("再取消一次：%d %v", status, problem)
	}

	late := now.AddDate(0, 0, -14) // 前两次忘了打勾，今天又轮到：打一次勾是今天这次，下一次是下周三
	weekly := f.add(t, "倒垃圾", `,"due":{"date":"`+late.Format(time.DateOnly)+`"},"rrule":"FREQ=WEEKLY;COUNT=5"`)
	var results sync.Map
	var clicks sync.WaitGroup
	for i := range 8 {
		clicks.Go(func() {
			status, body := f.owner(t, "POST", pathOf(weekly)+"/complete", "")
			results.Store(i, []any{status, body})
		})
	}
	clicks.Wait()
	var next map[string]any
	refused := 0
	results.Range(func(_, result any) bool {
		status, body := result.([]any)[0].(int), result.([]any)[1].(map[string]any)
		switch status {
		case 200:
			if next != nil {
				t.Error("同时点成了两次")
			}
			next = body["next"].(map[string]any)
			if body["message"] != "办完了，下一次是下周三" {
				t.Errorf("写好的一句：%v", body["message"])
			}
		case 409:
			refused++
		default:
			t.Errorf("同时点：%d %v", status, body)
		}
		return true
	})
	if next == nil || refused != 7 || next["due_label"] != "下周三" {
		t.Fatalf("成了 %v，没成 %d 次", next, refused)
	}
	if _, page := f.owner(t, "GET", "/api/v1/todos", ""); outline(page) != "以后(1)：倒垃圾；没有期限(1)：买牛奶" {
		t.Errorf("只出了一次下一次：%s", outline(page))
	}
	if status, _ := f.owner(t, "POST", pathOf(weekly)+"/reopen", ""); status != 200 {
		t.Fatalf("取消打勾：%d", status)
	}
	if _, page := f.owner(t, "GET", "/api/v1/todos", ""); outline(page) != "今天(1)：倒垃圾；没有期限(1)：买牛奶" {
		t.Errorf("下一次收回去了：%s", outline(page))
	}
	if status, _ := f.owner(t, "GET", pathOf(next), ""); status != 404 {
		t.Errorf("收回去的那一次：%d", status)
	}

	if _, done = f.owner(t, "POST", pathOf(weekly)+"/complete", "", "Accept-Language", "ja"); done["message"] != "完了しました。次は来週の水曜日です" {
		t.Errorf("下一次：%v", done)
	}
	_, done = f.owner(t, "POST", pathOf(done["next"].(map[string]any))+"/complete", "")
	if _, last := f.owner(t, "POST", pathOf(done["next"].(map[string]any))+"/complete", ""); last["message"] != "办完了，这是最后一次" || last["next"] != nil {
		t.Errorf("最后一次：%v", last)
	}
	const moved = "打勾以后出来的下一次已经改过或办完了，这一次取消不了"
	_, first := f.owner(t, "GET", pathOf(weekly), "")
	if first["can_toggle"] != false || first["toggle_note"] != moved {
		t.Errorf("下一次办完了的，那个勾点不了：%v", first)
	}
	if status, problem := f.owner(t, "POST", pathOf(weekly)+"/reopen", ""); status != 409 || problem["detail"] != moved {
		t.Errorf("硬要取消：%d %v", status, problem)
	}
	_, history := f.owner(t, "GET", "/api/v1/todos?state=done", "")
	if outline(history) != "办完的(3)：倒垃圾、倒垃圾、倒垃圾" {
		t.Fatalf("办完的：%s", outline(history))
	}
	var toggles []any
	for _, todo := range history["groups"].([]any)[0].(map[string]any)["todos"].([]any) {
		toggles = append(toggles, todo.(map[string]any)["can_toggle"])
	}
	if !slices.Equal(toggles, []any{true, false, false}) {
		t.Errorf("只有最后一次还能取消：%v", toggles)
	}
}

// 办完的翻页：一页一页接得上、总数是全部的；翻到一半把上一页最后那件取消打勾了，照样接着往下翻。
func TestDonePages(t *testing.T) {
	f := newTodosFixture(t, wednesday(8, 0))
	for i := range pageSize + 5 {
		todo := f.add(t, fmt.Sprint("第", i, "件"), "")
		f.at = f.at.Add(time.Minute)
		if status, _ := f.owner(t, "POST", pathOf(todo)+"/complete", ""); status != 200 {
			t.Fatal(status)
		}
	}
	_, page := f.owner(t, "GET", "/api/v1/todos?state=done", "")
	group := page["groups"].([]any)[0].(map[string]any)
	list := group["todos"].([]any)
	if len(list) != pageSize || group["count"] != float64(pageSize+5) || page["next_before"] == nil {
		t.Fatalf("第一页 %d 件，一共 %v，%v", len(list), group["count"], page["next_before"])
	}
	if status, _ := f.owner(t, "POST", pathOf(list[pageSize-1].(map[string]any))+"/reopen", ""); status != 200 {
		t.Fatal(status)
	}
	_, page = f.owner(t, "GET", "/api/v1/todos?state=done&before="+page["next_before"].(string), "")
	if got := outline(page); got != fmt.Sprintf("办完的(%d)：第4件、第3件、第2件、第1件、第0件", pageSize+4) || page["next_before"] != nil {
		t.Errorf("第二页：%s %v", got, page["next_before"])
	}
}

// 要办的改动卡片：加、改、打勾、取消打勾、删各有自己的标题，重复的打勾写出下一次；带着原样的那件（勾不能点）；撤销打勾，下一次跟着收回去。
func TestTodoChangeCards(t *testing.T) {
	now := wednesday(10, 0)
	f := newTodosFixture(t, now)
	latest := func(language string) map[string]any {
		t.Helper()
		_, page := f.owner(t, "GET", "/api/v1/changes?kind=todo", "", "Accept-Language", language)
		return page["changes"].([]any)[0].(map[string]any)
	}
	date := func(days int) string {
		day := now.AddDate(0, 0, days)
		return fmt.Sprintf("%d月%d日", day.Month(), day.Day())
	}
	todo := f.add(t, "倒垃圾", `,"due":{"date":"`+now.Format(time.DateOnly)+`"},"rrule":"FREQ=WEEKLY"`)
	check := func(step, title, detail, fields string) map[string]any {
		t.Helper()
		change := latest("zh")
		item := change["item"].(map[string]any)
		if change["title"] != title || item["label"] != "倒垃圾" || item["detail"] != detail || fieldsOf(change) != fields || item["todo"].(map[string]any)["can_toggle"] != false {
			t.Errorf("%s：%v %v %v「%s」", step, change["title"], item["label"], item["detail"], fieldsOf(change))
		}
		return change
	}
	check("加", "记下了要办的", date(0)+"，每周", "")
	f.owner(t, "PATCH", pathOf(todo), `{"due":{"date":"`+now.AddDate(0, 0, 1).Format(time.DateOnly)+`"}}`)
	check("改", "改了要办的", date(1)+"，每周", "期限 "+date(0)+" → "+date(1))
	_, done := f.owner(t, "POST", pathOf(todo)+"/complete", "")
	change := check("打勾", "办完了", date(1)+"，每周", "状态 没办 → 办完了；下一次 <nil> → "+date(7))
	for language, title := range map[string]string{"ja": "完了しました", "en": "Done"} {
		if got := latest(language)["title"]; got != title {
			t.Errorf("%s 的标题：%v", language, got)
		}
	}
	if status, undone := f.owner(t, "POST", "/api/v1/changes/"+change["change_id"].(string)+"/undo", ""); status != 200 || undone["state"] != "undone" || undone["title"] != "办完了" {
		t.Errorf("撤销打勾：%d %v", status, undone)
	}
	if status, _ := f.owner(t, "GET", pathOf(done["next"].(map[string]any)), ""); status != 404 {
		t.Errorf("下一次也收回去：%d", status)
	}
	f.owner(t, "POST", pathOf(todo)+"/complete", "")
	f.owner(t, "POST", pathOf(todo)+"/reopen", "")
	check("取消打勾", "又变回没办的", date(1)+"，每周", "状态 办完了 → 没办；下一次 "+date(7)+" → <nil>")
	f.owner(t, "DELETE", pathOf(todo), "")
	if change := check("删", "删掉了要办的", date(1)+"，每周", ""); change["state"] != "current" || change["undo"].(map[string]any)["available"] != true {
		t.Errorf("删掉的能找回：%v", change)
	}
	if ref := (brain.ChangeRef{ID: change["change_id"].(string), Kind: "todo", Action: "updated"}); !(knownBlocks{blockTodoChange}).shows(ref) || (knownBlocks{blockChange}).shows(ref) ||
		(knownBlocks{blockChange, blockTodoChange}).shows(brain.ChangeRef{Kind: "以后的"}) {
		t.Error("哪种块给哪一类")
	}
}

// client-config 写明几点催、按哪个时区；没开要办的时没有，接口回 501。手机的提醒清单：写明了才有要办的那几次，几件并成一条，按语言写，
// 办完的不在里面，今天已经过了的那次不给。
func TestTodoSettingsAndPhoneAlerts(t *testing.T) {
	now := wednesday(10, 0)
	f := newChangesFixture(t, false)
	if _, config := f.owner(t, "GET", "/api/v1/client-config", ""); fmt.Sprint(config["todos"]) !=
		"map[nag_note:到期那天 09:00、20:00 还没办，会提醒你；09:00 或更早到期的，前一天 20:00 先提醒 nag_times:[09:00 20:00] time_zone:Asia/Tokyo]" ||
		config["limits"].(map[string]any)["todo_title_max_chars"] != float64(todos.MaxTitleRunes) {
		t.Errorf("client-config：%v", config["todos"])
	}
	off := newFixture(t)
	if _, config := off.call(t, "GET", "/api/v1/client-config", "", ""); config["todos"] != nil {
		t.Errorf("没开：%v", config["todos"])
	}
	for _, path := range []string{"/api/v1/todos", "/api/v1/todos/1"} {
		if status, _ := off.call(t, "GET", path, off.adminKey.AccessToken, ""); status != http.StatusNotImplemented {
			t.Errorf("没开的 %s：%d", path, status)
		}
	}
	if _, overview := off.call(t, "GET", "/api/v1/me/overview", off.adminKey.AccessToken, ""); overview["todos"] != nil {
		t.Errorf("没开：%v", overview["todos"])
	}

	h := newTodosFixture(t, now)
	h.add(t, "交电费", `,"due":{"date":"`+now.Format(time.DateOnly)+`"}`)
	h.add(t, "交表", `,"due":{"at":"`+now.AddDate(0, 0, 1).Add(5*time.Hour).UTC().Format(time.RFC3339)+`"}`)
	h.add(t, "还书", `,"due":{"date":"`+now.AddDate(0, 0, 1).Format(time.DateOnly)+`"}`)
	h.add(t, "过期的", `,"due":{"date":"`+now.AddDate(0, 0, -1).Format(time.DateOnly)+`"}`)
	h.add(t, "没有期限的", "")
	h.add(t, "很久以后的", `,"due":{"date":"`+now.AddDate(0, 0, 9).Format(time.DateOnly)+`"}`)
	server := &Server{opts: Options{Todos: h.todos, Phrases: phrasesOf(t)}, texts: textsOf(t)}
	alerts, err := server.todoAlerts(t.Context(), "主人", now.AddDate(0, 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, alert := range alerts {
		lines = append(lines, fmt.Sprint(alert.At.In(tokyo).Sub(now), " ", alert.Title, "：", *alert.Body))
		if alert.Kind != phoneAlertTodo || alert.EventId != "" || !alert.OccurrenceStart.Equal(alert.At) || alert.LeadSeconds != 0 {
			t.Errorf("%+v", alert)
		}
	}
	if want := []string{"10h0m0s 要办的：交电费，今天到期，还没办。", "23h0m0s 要办的：今天要办的有 2 件：交表（15:00 前）、还书。",
		"34h0m0s 要办的：今天到期的还有 2 件没办：交表（15:00 前）、还书。"}; !slices.Equal(lines, want) {
		t.Errorf("接下来几次：\n%s\n应是\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// 从接口取手机的提醒清单：日程和要办的按时间排在一起；没写 include 的、写了不认识的，和以前一样只有日程。
func TestPhoneAlertsIncludeTodosWhenAsked(t *testing.T) {
	f := newChangesFixture(t, false)
	tomorrow := time.Now().AddDate(0, 0, 1)
	due := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 0, 0, 0, 0, time.UTC)
	kept, err := f.todos.Add(t.Context(), "主人", todos.Input{Title: "还书", Due: todos.OnDate(due)})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 12, 0, 0, 0, time.Local)
	if status, body := f.owner(t, "POST", "/api/v1/calendar/events", fmt.Sprintf(`{"title":"看牙医","start":%q,"end":%q,"all_day":false,"alerts":[0],"alert_terminal":false,"alert_phone":true}`,
		at.Format(time.RFC3339), at.Add(time.Hour).Format(time.RFC3339))); status != 201 {
		t.Fatalf("%d %v", status, body)
	}
	asked := func(query string) []string {
		t.Helper()
		var lines []string
		for _, alert := range f.list(t, "/api/v1/calendar/alerts?until="+tomorrow.AddDate(0, 0, 1).UTC().Format(time.RFC3339)+query, "en") {
			lines = append(lines, fmt.Sprint(alert["kind"], " ", alert["title"], " ", alert["body"]))
			about := mustJSON([]any{alert["todo_ids"], alert["todo_actions"], alert["todo_occurrence"]})
			if want := map[any]string{"event": `[[],[],null]`, "todo": fmt.Sprintf(`[[%d],["complete","postpone"],"once"]`, kept.ID)}[alert["kind"]]; about != want {
				t.Errorf("%v 说的是哪几件、能放哪些按钮：%s，应是 %s", alert["kind"], about, want)
			}
		}
		return lines
	}
	event := "event 看牙医 <nil>"
	for query, want := range map[string][]string{"": {event}, "&include=以后的": {event},
		"&include=todo": {"todo To-dos One thing to do today: 还书.", event, "todo To-dos 还书 is due today and still not done."}} {
		if got := asked(query); !slices.Equal(got, want) {
			t.Errorf("%q：%q", query, got)
		}
	}
	if _, err := f.todos.Complete(t.Context(), "主人", kept.ID); err != nil {
		t.Fatal(err)
	}
	if got := asked("&include=todo"); !slices.Equal(got, []string{event}) {
		t.Errorf("办完以后：%q", got)
	}
}

// 重复的忘了打勾、又轮到了的那天：清单、单件、概览、手机、改动卡片都当成今天的；打一次勾，今天的就没有了，卡片上只写办完了。
func TestMissedRepeatIsTodaysEverywhere(t *testing.T) {
	now := wednesday(10, 0)
	f := newTodosFixture(t, now)
	date := func(days int) string { return now.AddDate(0, 0, days).Format(time.DateOnly) }
	label := func(days int) string {
		day := now.AddDate(0, 0, days)
		return fmt.Sprintf("%d月%d日", day.Month(), day.Day())
	}
	f.at = now.AddDate(0, 0, -8)
	todo := f.add(t, "倒垃圾", `,"due":{"date":"`+date(-7)+`"},"rrule":"FREQ=WEEKLY"`)
	outlines := func(want string) {
		t.Helper()
		_, page := f.owner(t, "GET", "/api/v1/todos", "")
		_, overview := f.owner(t, "GET", "/api/v1/me/overview", "")
		if got := fmt.Sprint(outline(page), " ", overview["todos"]); got != want {
			t.Errorf("清单和概览 %s，应是 %s", got, want)
		}
	}
	f.at = now.AddDate(0, 0, -1)
	outlines("过期(1)：倒垃圾 map[open:1 overdue:1 today:0]")
	f.at = now
	outlines("今天(1)：倒垃圾 map[open:1 overdue:0 today:1]")
	_, page := f.owner(t, "GET", "/api/v1/changes?kind=todo", "")
	card := page["changes"].([]any)[0].(map[string]any)["item"].(map[string]any)
	_, single := f.owner(t, "GET", pathOf(todo), "")
	for where, shown := range map[string]map[string]any{"单件": single, "新增的卡片": card["todo"].(map[string]any)} {
		if fmt.Sprint(shown["due"], shown["due_label"], shown["due_date_label"], shown["standing"]) != fmt.Sprintf("map[date:%s]今天%stoday", date(0), label(0)) {
			t.Errorf("%s：%v", where, shown)
		}
	}
	if status, page := f.owner(t, "GET", "/api/v1/me/overview", ""); status != 200 || page["todos"].(map[string]any)["today"] != 1.0 {
		t.Errorf("概览：%d %v", status, page["todos"])
	}
	if nags, err := f.todos.UpcomingNags(t.Context(), "主人", now.Add(12*time.Hour), "zh"); err != nil || len(nags) != 1 || nags[0].Text != "倒垃圾，今天到期，还没办。" {
		t.Errorf("手机：%+v %v", nags, err)
	}
	_, done := f.owner(t, "POST", pathOf(todo)+"/complete", "")
	if done["message"] != "办完了，下一次是下周三" || done["todo"].(map[string]any)["due_date_label"] != label(0) {
		t.Errorf("打勾：%v", done)
	}
	outlines("以后(1)：倒垃圾 map[open:1 overdue:0 today:0]")
	_, page = f.owner(t, "GET", "/api/v1/changes?kind=todo", "")
	change := page["changes"].([]any)[0].(map[string]any)
	before := change["before"].(map[string]any)
	if got := fieldsOf(change); got != "状态 没办 → 办完了；下一次 <nil> → "+label(7) || before["detail"] != label(0)+"，每周" {
		t.Errorf("打勾的卡片：%s %v", got, before)
	}
	if nags, err := f.todos.UpcomingNags(t.Context(), "主人", now.Add(12*time.Hour), "zh"); err != nil || len(nags) != 0 {
		t.Errorf("打了勾，手机上还有 %+v %v", nags, err)
	}
}

// 在一件要办的页面上问：先替模型查一次那一件，历史里写着带的是哪一条；重新回答时照样带着；办掉、删掉了的照样发、名字是 null；写法不对的回 400。
func TestAskAboutAnItem(t *testing.T) {
	kept, err := todos.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kept.Close() })
	desk := todos.NewService(kept, todos.Options{Location: tokyo, Logger: quietLogger, Phrases: phrasesOf(t).Say, NagTimes: []time.Duration{9 * time.Hour}})
	box, err := tools.NewToolbox(t.Context(), quietLogger, tools.TodoTools(desk, nil, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	model := braintest.NewModel(t, braintest.Say("二十五号前交。"), braintest.Say("二十五号之前。"), braintest.Say("这一件已经没有了。"))
	f := newChatFixtureWith(t, &scriptedModel{model}, box, func(options *Options) { options.Todos = desk })
	key := f.adminKey.AccessToken
	todo, err := desk.Add(t.Context(), "主人", todos.Input{Title: "交电费", Notes: "便利店交"})
	if err != nil {
		t.Fatal(err)
	}
	ask := fmt.Sprintf(`{"text":"哪天之前","about":{"kind":"todo","id":"%d"}}`, todo.ID)
	aboutNow := func() string {
		_, page := f.call(t, "GET", "/api/v1/conversations/voice/turns", key, "")
		turns := page["turns"].([]any)
		return fmt.Sprint(turns[len(turns)-1].(map[string]any)["about"])
	}
	if status, _ := f.stream(t, "voice", key, ask); status != 200 {
		t.Fatal(status)
	}
	if last := model.LastRequest().Last(); last.Role != brain.RoleTool || last.ToolName != tools.ListTodosTool || !strings.Contains(last.Text, "便利店交") {
		t.Errorf("先替模型查一次：%+v", last)
	}
	if got, want := aboutNow(), fmt.Sprintf("map[id:%d kind:todo label:交电费 occurrence_start:<nil>]", todo.ID); got != want {
		t.Errorf("历史里：%s，应是 %s", got, want)
	}
	_, page := f.call(t, "GET", "/api/v1/conversations/voice/turns", key, "")
	seq := page["turns"].([]any)[0].(map[string]any)["seq"].(float64)
	if status, _ := f.events(t, fmt.Sprintf("/api/v1/conversations/voice/turns/%.0f/regenerate", seq), key, `{}`); status != 200 {
		t.Fatal(status)
	}
	if last := model.LastRequest().Last(); last.Role != brain.RoleTool || !strings.Contains(aboutNow(), "交电费") {
		t.Errorf("重新回答：%+v %s", last, aboutNow())
	}
	if _, err := desk.Delete(t.Context(), "主人", todo.ID); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.stream(t, "voice", key, ask); status != 200 {
		t.Fatal(status)
	}
	if last := model.LastRequest().Last(); !strings.Contains(last.Text, "没有这一件了") || !strings.Contains(aboutNow(), "label:<nil>") {
		t.Errorf("删了以后：%+v %s", last, aboutNow())
	}
	for _, bad := range []string{`{"kind":"todo","id":"x"}`, `{"kind":"别的","id":"1"}`, `{"kind":"event","id":""}`} {
		if status, _ := f.call(t, "POST", "/api/v1/conversations/voice/messages", key, `{"text":"x","about":`+bad+`}`); status != 400 {
			t.Errorf("%s：%d", bad, status)
		}
	}
}

// 重复的打了勾又取消，跟着出来的下一次满 30 天彻底删以后：「最近的改动」照样列得出来，那几条写成打勾、取消打勾。
func TestChangesListSurvivesPurgedTodos(t *testing.T) {
	now := wednesday(10, 0)
	f := newTodosFixture(t, now)
	todo := f.add(t, "倒垃圾", `,"due":{"date":"`+now.Format(time.DateOnly)+`"},"rrule":"FREQ=WEEKLY"`)
	f.owner(t, "POST", pathOf(todo)+"/complete", "")
	f.owner(t, "POST", pathOf(todo)+"/reopen", "")
	titles := func() (list []string) {
		status, page := f.owner(t, "GET", "/api/v1/changes?kind=todo", "")
		if status != http.StatusOK {
			t.Fatalf("最近的改动：%d %v", status, page)
		}
		for _, change := range page["changes"].([]any) {
			list = append(list, change.(map[string]any)["title"].(string))
		}
		return list
	}
	before := titles()
	f.at = now.AddDate(0, 0, 31)
	if purged, err := f.todos.Purge(t.Context(), f.at.AddDate(0, 0, -30)); err != nil || purged != 1 {
		t.Fatalf("清了 %d 件：%v", purged, err)
	}
	if after := titles(); !slices.Equal(after, before) {
		t.Errorf("彻底删以前 %q，以后 %q", before, after)
	}
}

// nagged 是手机的提醒清单里要办的那几条（写明了 include=todo 要来的）。清单按进程的时间拦 until，直接问写清单的那一处。
func (f *todosFixture) nagged(t *testing.T, until time.Time) []map[string]any {
	t.Helper()
	server := &Server{opts: Options{Todos: f.todos, Phrases: phrasesOf(t)}, texts: textsOf(t)}
	alerts, err := server.todoAlerts(t.Context(), "主人", until)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, alert := range alerts {
		var plain map[string]any
		if err := json.Unmarshal([]byte(mustJSON(alert)), &plain); err != nil {
			t.Fatal(err)
		}
		out = append(out, plain)
	}
	return out
}

// 每天重复的，昨晚的通知今早才点「办完了」：那一次已经过去，这一件是今天的了，不能把今天的打上勾。通知上写明说的是哪一次，照着交回来，
// 对不上的回 409、什么都不动；不带的照旧打现在的那次。
func TestOldNotificationDoesNotTickTheNewOccurrence(t *testing.T) {
	evening := wednesday(19, 0)
	f := newTodosFixture(t, evening)
	todo := f.add(t, "吃药", `,"due":{"date":"`+evening.Format(time.DateOnly)+`"},"rrule":"FREQ=DAILY"`)
	alerts := f.nagged(t, evening.Add(2*time.Hour))
	if len(alerts) != 1 {
		t.Fatalf("今晚的通知：%v", alerts)
	}
	last := "?todo_occurrence=" + url.QueryEscape(fmt.Sprint(alerts[0]["todo_occurrence"]))
	f.at = evening.Add(12 * time.Hour) // 第二天早上七点
	status, body := f.owner(t, "POST", pathOf(todo)+"/complete"+last, "")
	_, now := f.owner(t, "GET", pathOf(todo), "")
	if status != http.StatusConflict || body["code"] != "conflict" || now["standing"] != "today" || now["done_at"] != nil {
		t.Errorf("昨晚的通知把今天的打上勾了：%d %v；现在 %v %v", status, body, now["standing"], now["done_at"])
	}
	if status, body := f.owner(t, "POST", pathOf(todo)+"/complete", ""); status != 200 || body["message"] != "办完了，下一次是明天" {
		t.Errorf("不带的照旧打现在的这次：%d %v", status, body)
	}
}

// 明天再说：期限挪到明天，回答里写着明天；再点、没到期的 409 写明原因，删了的、别人的 404，说的不是这一次的 409；最近的改动里标题写明是挪到明天、
// 能撤销，主人自己改期限的标题照旧。
func TestPostponeOverHTTP(t *testing.T) {
	now := wednesday(19, 0)
	f := newTodosFixture(t, now)
	due := `,"due":{"date":"` + now.Format(time.DateOnly) + `"}`
	todo := f.add(t, "交电费", due+`,"rrule":"FREQ=DAILY"`)
	alerts := f.nagged(t, now.Add(2*time.Hour))
	if len(alerts) != 1 || mustJSON(alerts[0]["todo_ids"]) != fmt.Sprintf("[%v]", todo["todo_id"]) || mustJSON(alerts[0]["todo_actions"]) != `["complete","postpone"]` {
		t.Fatalf("今晚的通知：%v", alerts)
	}
	from := "?todo_occurrence=" + url.QueryEscape(alerts[0]["todo_occurrence"].(string))
	status, moved := f.owner(t, "POST", pathOf(todo)+"/postpone"+from, "", "Accept-Language", "zh")
	if status != 200 || moved["due_label"] != "明天" || moved["standing"] != "later" || moved["repeat_label"] != "每天" || moved["can_toggle"] != true {
		t.Errorf("挪：%d %v", status, moved)
	}
	card := func(language string) map[string]any {
		t.Helper()
		_, page := f.owner(t, "GET", "/api/v1/changes?kind=todo", "", "Accept-Language", language)
		return page["changes"].([]any)[0].(map[string]any)
	}
	date := func(days int) string {
		day := now.AddDate(0, 0, days)
		return fmt.Sprintf("%d月%d日", day.Month(), day.Day())
	}
	for language, title := range map[string]string{"zh": "挪到明天", "ja": "明日に延ばしました", "en": "Moved to tomorrow"} {
		if change := card(language); change["title"] != title || change["action"] != "updated" || change["undo"].(map[string]any)["available"] != true ||
			(language == "zh" && fieldsOf(change) != "期限 "+date(0)+" → "+date(1)) {
			t.Errorf("%s 的卡片：%v %s", language, change["title"], fieldsOf(change))
		}
	}
	for language, detail := range map[string]string{"zh": "这一件现在没有到期，没有挪", "ja": "まだ期限になっていないため、延ばしていません", "en": "This is not due yet, so it was not moved"} {
		if status, body := f.owner(t, "POST", pathOf(todo)+"/postpone"+from, "", "Accept-Language", language); status != 409 || body["code"] != "conflict" || body["detail"] != detail {
			t.Errorf("再点一次（%s）：%d %v", language, status, body)
		}
	}
	if status, undone := f.owner(t, "POST", "/api/v1/changes/"+card("zh")["change_id"].(string)+"/undo", ""); status != 200 || undone["title"] != "挪到明天" || undone["state"] != "undone" {
		t.Errorf("撤销：%d %v", status, undone)
	}
	if _, back := f.owner(t, "GET", pathOf(todo), "", "Accept-Language", "zh"); back["due_label"] != "今天" {
		t.Errorf("撤销以后：%v", back["due_label"])
	}
	f.at = now.Add(12 * time.Hour)
	if status, body := f.owner(t, "POST", pathOf(todo)+"/postpone"+from, "", "Accept-Language", "zh"); status != 409 || body["detail"] != "这说的是以前的那一次，现在已经轮到新的一次了，没有动" {
		t.Errorf("昨晚的通知今早才点：%d %v", status, body)
	}
	if status, body := f.owner(t, "POST", pathOf(todo)+"/postpone", ""); status != 200 || body["due_label"] != "明天" {
		t.Errorf("不带的挪现在这次：%d %v", status, body)
	}

	other := f.add(t, "交表", due)
	f.owner(t, "PATCH", pathOf(other), `{"due":{"date":"`+now.AddDate(0, 0, 1).Format(time.DateOnly)+`"}}`)
	if title := card("zh")["title"]; title != "改了要办的" {
		t.Errorf("自己改期限的标题照旧：%v", title)
	}
	f.owner(t, "POST", pathOf(other)+"/complete", "")
	if status, body := f.owner(t, "POST", pathOf(other)+"/postpone", "", "Accept-Language", "zh"); status != 409 || body["detail"] != "这一件已经办完了" {
		t.Errorf("办完了的：%d %v", status, body)
	}
	if status, _ := f.call(t, "POST", pathOf(todo)+"/postpone", f.guest, ""); status != 404 {
		t.Errorf("别人的：%d", status)
	}
	f.owner(t, "DELETE", pathOf(other), "")
	if status, body := f.owner(t, "POST", pathOf(other)+"/postpone", ""); status != 404 || body["code"] != "not_found" {
		t.Errorf("删了的：%d %v", status, body)
	}
	if status, body := f.owner(t, "POST", pathOf(todo)+"/postpone?todo_occurrence=", ""); status != 400 || problemErrors(body)["todo_occurrence"] == "" {
		t.Errorf("空的：%d %v", status, body)
	}
	off := newFixture(t)
	if status, _ := off.call(t, "POST", "/api/v1/todos/1/postpone", off.adminKey.AccessToken, ""); status != http.StatusNotImplemented {
		t.Errorf("没开的：%d", status)
	}
}

// 手机上排着明早的通知，今天那次在网页上办完了：明早照通知点，动的是跟着出来的那一件，回来的编号是那一件的；不带是哪一次的照旧说办完了。
func TestNotificationAfterTheTodoWasDoneElsewhere(t *testing.T) {
	now := wednesday(10, 0)
	for _, action := range []string{"complete", "postpone"} {
		f := newTodosFixture(t, now)
		todo := f.add(t, "吃药", `,"due":{"date":"`+now.Format(time.DateOnly)+`"},"rrule":"FREQ=DAILY"`)
		alerts := f.nagged(t, now.Add(24*time.Hour))
		tomorrow := alerts[len(alerts)-1]
		_, done := f.owner(t, "POST", pathOf(todo)+"/complete", "")
		next := done["next"].(map[string]any)["todo_id"]
		f.at = now.Add(23 * time.Hour)
		if status, body := f.owner(t, "POST", pathOf(todo)+"/"+action, "", "Accept-Language", "zh"); status != 409 || body["detail"] != "这一件已经办完了" {
			t.Errorf("%s 不带是哪一次：%d %v", action, status, body)
		}
		status, body := f.owner(t, "POST", pathOf(todo)+"/"+action+"?todo_occurrence="+url.QueryEscape(tomorrow["todo_occurrence"].(string)), "")
		moved := body
		if action == "complete" {
			moved, _ = body["todo"].(map[string]any)
		}
		if status != 200 || tomorrow["todo_ids"].([]any)[0] != todo["todo_id"] || next == todo["todo_id"] || moved["todo_id"] != next {
			t.Errorf("%s：%d %v，应是 %v 那一件", action, status, body, next)
		}
	}
}
