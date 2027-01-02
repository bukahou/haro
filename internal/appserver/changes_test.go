package appserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/tools"
)

// changesFixture 是按服务端的样子接好的 App 接口：日历、记忆、记账、打字对话（真的工具，模型照脚本说）。closed 时记账那一块关着。
type changesFixture struct {
	fixture
	model    *scriptedModel
	calendar *calendar.Service
	memory   *memory.Keeper
	expenses *expenses.Service
	todos    *todos.Service
	receipts *scriptedParser // 读小票读出什么
	guest    string          // 另一个账号的令牌
	shift    *atomic.Int64   // 记账那边的钟往后拨多久（time.Duration）
}

// scriptedModel 每一轮照 next 里的回答。
type scriptedModel struct{ *braintest.Model }

func newChangesFixture(t *testing.T, closed bool, replies ...braintest.Reply) *changesFixture {
	t.Helper()
	ctx, path := t.Context(), filepath.Join(t.TempDir(), "notes.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	hung, err := reminders.OpenSQLite(ctx, path)
	must(err)
	t.Cleanup(func() { _ = hung.Close() })
	events, err := calendar.OpenStore(ctx, path)
	must(err)
	t.Cleanup(func() { _ = events.Close() })
	phrases, err := brain.LoadPhrases("")
	must(err)
	scheduler := reminders.NewScheduler(hung, brain.NewNoticeHub(), reminders.SchedulerOptions{Location: time.Local}, quietLogger)
	f := &changesFixture{model: &scriptedModel{braintest.NewModel(t, replies...)}}
	f.calendar = calendar.NewService(events, calendar.Options{Scheduler: scheduler, Location: time.Local, Logger: quietLogger, Phrases: phrases.Say,
		Defaults: calendar.DefaultAlerts{Lead: time.Hour, AllDayDays: 1, AllDayTime: 20 * time.Hour}, Conflicts: calendar.ConflictLimits{Days: 60, Listed: 3}})
	scheduler.UseEvents(f.calendar)
	repository, err := notes.Open(ctx, path, notes.WithHousehold(func(person string) bool { return person == "主人" }))
	must(err)
	t.Cleanup(func() { _ = repository.Close() })
	f.memory = memory.NewKeeper(repository, nil, nil, 50, quietLogger)
	books, err := expenses.OpenStore(ctx, "")
	must(err)
	t.Cleanup(func() { _ = books.Close() })
	images, err := attachments.OpenFiles(t.TempDir())
	must(err)
	f.receipts, f.shift = &scriptedParser{}, &atomic.Int64{}
	f.expenses = expenses.NewService(ctx, expenses.Options{Store: books, Images: images, Parser: f.receipts, Location: time.Local, Logger: quietLogger,
		KeepDeleted: 30 * 24 * time.Hour, Now: func() time.Time { return time.Now().Add(time.Duration(f.shift.Load())) }})
	pictures := func(_ context.Context, _ string, ids []string) (found []attachments.Picture, err error) {
		for _, id := range ids {
			_, _, data := f.raw(t, "GET", "/api/v1/attachments/"+id, "", nil)
			found = append(found, attachments.Picture{JPEG: data})
		}
		return found, nil
	}
	cash := tools.ExpenseMoney{CurrencyOf: func(context.Context, string) string { return "JPY" }, Rates: money.SameCurrencyOnly{}}
	kept, err := todos.OpenStore(ctx, path)
	must(err)
	t.Cleanup(func() { _ = kept.Close() })
	f.todos = todos.NewService(kept, todos.Options{Location: time.Local, Logger: quietLogger, Phrases: phrases.Say, NagTimes: []time.Duration{9 * time.Hour, 20 * time.Hour}})
	box, err := tools.NewToolbox(ctx, quietLogger, tools.CalendarTools(f.calendar, time.Local, quietLogger), tools.MemoryTools(f.memory, nil, time.Local, quietLogger),
		tools.TodoTools(f.todos, f.todos.NagClocks(quiethours.Hours{}), quietLogger), tools.ExpenseTools(f.expenses, pictures, cash, time.Local, quietLogger),
		tools.ReminderTools(calendar.ReminderDesk{Calendar: f.calendar, Scheduler: scheduler}, quietLogger))
	must(err)
	t.Cleanup(box.Close)
	f.fixture = newChatFixtureWith(t, f.model, box, func(options *Options) {
		options.Calendar, options.Memory, options.Todos, options.TimeZone = f.calendar, f.memory, f.todos, "Asia/Tokyo"
		if closed {
			options.Changes, options.Unavailable = changes.NewBook(f.calendar, f.todos, f.memory), []appapi.UnavailableFeature{appapi.UnavailableFeatureExpenses}
		} else {
			options.Changes, options.Expenses, options.FixedCosts = changes.NewBook(f.calendar, f.todos, f.memory, f.expenses), f.expenses, f.expenses
		}
	})
	_, err = f.store.ResolveLogin(ctx, "sub-guest", "客人", "")
	if err == nil {
		t.Fatal("没批准的不该直接是正常账号")
	}
	guest, err := f.store.BySubject(ctx, "sub-guest")
	must(err)
	_, err = f.store.Approve(ctx, guest.ID)
	must(err)
	pair, err := f.store.IssueTokens(ctx, guest.ID)
	must(err)
	f.guest = pair.AccessToken
	return f
}

func (f *changesFixture) owner(t *testing.T, method, path, body string, headers ...string) (int, map[string]any) {
	t.Helper()
	return f.call(t, method, path, f.adminKey.AccessToken, body, headers...)
}

// cards 是语音那条对话最后一轮里 kind 这种块。
func (f *changesFixture) cards(t *testing.T, kind, query string) []map[string]any {
	t.Helper()
	status, page := f.owner(t, "GET", "/api/v1/conversations/voice/turns"+query, "")
	turns, _ := page["turns"].([]any)
	if status != 200 || len(turns) == 0 {
		t.Fatalf("%d %v", status, page)
	}
	var found []map[string]any
	for _, block := range turns[len(turns)-1].(map[string]any)["reply"].([]any) {
		if block := block.(map[string]any); block["type"] == kind {
			found = append(found, block[kind].(map[string]any))
		}
	}
	return found
}

func fieldsOf(change map[string]any) string {
	var lines []string
	for _, field := range change["fields"].([]any) {
		field := field.(map[string]any)
		lines = append(lines, fmt.Sprint(field["label"], " ", field["before"], " → ", field["after"]))
	}
	return strings.Join(lines, "；")
}

// 打字记一条日程：流里、历史里都有写好的改动卡片（没写 blocks 的看不到）；在 App 里改了以后旧卡片跟着变；撤销、找回只成功一次，
// 说清原因；删掉的能从最近的改动里找回来。
func TestChangeCardsUndoAndRedo(t *testing.T) {
	day := time.Now().AddDate(0, 0, 2)
	at := func(hour int) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, time.Local)
	}
	f := newChangesFixture(t, false,
		braintest.Call(tools.AddCalendarEventTool, map[string]any{"title": "看牙医", "start": at(15).Format(time.RFC3339), "end": at(16).Format(time.RFC3339)}), braintest.Say("记下了。"))
	if status, _ := f.owner(t, "POST", "/api/v1/calendar/events", fmt.Sprintf(`{"title":"接孩子","start":%q,"end":%q,"all_day":false,"alerts":[],"alert_terminal":false,"alert_phone":false}`,
		at(15).UTC().Format(time.RFC3339), at(17).UTC().Format(time.RFC3339))); status != 201 {
		t.Fatal(status)
	}
	_, events := f.stream(t, "voice", f.adminKey.AccessToken, `{"text":"后天下午三点看牙医"}`)
	index := slices.IndexFunc(events, func(event map[string]any) bool { return event["type"] == "change" })
	if index < 0 || events[index+1]["type"] != "tool_finished" {
		t.Fatalf("流里要有改动卡片，在工具做完之前：%v", events)
	}
	card := events[index]["change"].(map[string]any)
	date := fmt.Sprintf("%d月%d日", int(day.Month()), day.Day())
	item, conflicts := card["item"].(map[string]any), card["conflicts"].([]any)
	if card["title"] != "记下了日程" || card["state"] != "current" || card["state_note"] != nil || item["label"] != "看牙医" || item["detail"] != date+" 15:00–16:00" || item["alerts"] != "提前 1 小时" ||
		card["undo"].(map[string]any)["available"] != true || card["before"] != nil || card["conflicts_note"] != "和这些安排时间撞了" || len(conflicts) != 1 ||
		conflicts[0].(map[string]any)["text"] != "接孩子，"+date+" 15:00–17:00" {
		t.Errorf("卡片：%v", card)
	}
	if got := f.cards(t, "change", ""); len(got) != 0 {
		t.Errorf("没写 blocks 的不能给新的块：%v", got)
	}
	if got := f.cards(t, "change", "?blocks=todo&blocks=change&blocks=以后的"); len(got) != 1 || got[0]["change_id"] != card["change_id"] {
		t.Fatalf("写了 change 的才给，不认识的值忽略：%v", got)
	}
	english, _ := f.owner(t, "GET", "/api/v1/changes/"+card["change_id"].(string), "", "Accept-Language", "en")
	if _, body := f.owner(t, "GET", "/api/v1/changes/"+card["change_id"].(string), "", "Accept-Language", "en"); english != 200 || body["title"] != "Event added" {
		t.Errorf("按语言写：%v", body)
	}

	eventID := item["occurrence"].(map[string]any)["event"].(map[string]any)["event_id"].(string)
	if status, body := f.owner(t, "PATCH", "/api/v1/calendar/events/"+eventID, fmt.Sprintf(`{"title":"看牙医","location":"车站前","start":%q,"end":%q,"all_day":false,"alerts":[3600],"alert_terminal":true,"alert_phone":true}`,
		at(17).UTC().Format(time.RFC3339), at(18).UTC().Format(time.RFC3339))); status != 200 {
		t.Fatalf("%d %v", status, body)
	}
	old := f.cards(t, "change", "?blocks=change")[0]
	if old["state"] != "changed" || old["state_note"] != "之后又改过" || old["undo"].(map[string]any)["reason"] != "之后又动过，撤不了" ||
		old["item"].(map[string]any)["detail"] != date+" 17:00–18:00" {
		t.Errorf("旧卡片显示现在的样子：%v", old)
	}
	undo := func(id, what string) (int, map[string]any) {
		return f.owner(t, "POST", "/api/v1/changes/"+id+"/"+what, "")
	}
	if status, body := undo(card["change_id"].(string), "undo"); status != 409 || body["code"] != "conflict" || body["detail"] != "之后又动过，撤不了" {
		t.Errorf("%d %v", status, body)
	}
	_, page := f.owner(t, "GET", "/api/v1/changes", "")
	list := page["changes"].([]any)
	latest := list[0].(map[string]any)
	if len(list) != 3 || latest["title"] != "改了日程" || fieldsOf(latest) != "时间 "+date+" 15:00–16:00 → "+date+" 17:00–18:00；地点 <nil> → 车站前" ||
		latest["before"].(map[string]any)["detail"] != date+" 15:00–16:00" || page["next_before"] != nil || len(page["unavailable"].([]any)) != 0 {
		t.Errorf("最近的改动：%v", list)
	}
	id := latest["change_id"].(string)
	for _, step := range []struct {
		do     string
		status int
		state  string // 做成了的：现在的状态；没做成的：原因
		redo   bool
	}{{"redo", 409, "没有撤销过，不用找回", false}, {"undo", 200, "undone", true}, {"undo", 409, "已经撤销了", false}, {"redo", 200, "current", false}, {"undo", 200, "undone", true}} {
		status, body := undo(id, step.do)
		got := body["state"]
		if step.status != 200 {
			got = body["detail"]
		}
		if status != step.status || got != step.state || status == 200 && body["undo"].(map[string]any)["redo_available"] != step.redo {
			t.Errorf("%s：%d %v", step.do, status, body)
		}
	}
	if event := f.cards(t, "change", "?blocks=change")[0]; event["state"] != "current" || event["undo"].(map[string]any)["available"] != true {
		t.Errorf("撤了后一次，前一次又能撤了：%v", event)
	}
	if _, page := f.owner(t, "GET", "/api/v1/changes", ""); len(page["changes"].([]any)) != 3 {
		t.Errorf("撤销、找回本身不单独列：%v", page)
	}

	if status, _ := f.owner(t, "DELETE", "/api/v1/calendar/events/"+eventID, ""); status != 204 {
		t.Fatal(status)
	}
	_, page = f.owner(t, "GET", "/api/v1/changes?action=deleted&kind=event&kind=以后的", "")
	deleted := page["changes"].([]any)[0].(map[string]any)
	if len(page["changes"].([]any)) != 1 || deleted["title"] != "删掉了日程" || deleted["state"] != "current" || deleted["item"].(map[string]any)["label"] != "看牙医" {
		t.Fatalf("删掉的：%v", page)
	}
	for name, try := range map[string]struct {
		token, id string
		status    int
	}{"别人的": {f.guest, deleted["change_id"].(string), 404}, "没登录": {"", deleted["change_id"].(string), 401}, "没有的": {f.adminKey.AccessToken, "nope", 404}} {
		for _, path := range []string{"", "/undo", "/redo"} {
			method := "POST"
			if path == "" {
				method = "GET"
			}
			if status, _ := f.call(t, method, "/api/v1/changes/"+try.id+path, try.token, ""); status != try.status {
				t.Errorf("%s %s：%d", name, path, status)
			}
		}
	}
	if _, page := f.call(t, "GET", "/api/v1/changes", f.guest, ""); len(page["changes"].([]any)) != 0 {
		t.Errorf("别人看不到：%v", page)
	}
	if status, _ := f.call(t, "GET", "/api/v1/changes", "", ""); status != 401 {
		t.Error(status)
	}
	if status, body := undo(deleted["change_id"].(string), "undo"); status != 200 || body["state"] != "undone" || body["state_note"] != "已经撤销了" {
		t.Errorf("找回：%d %v", status, body)
	}
	if status, _ := f.owner(t, "GET", "/api/v1/calendar/events/"+eventID, ""); status != 200 {
		t.Errorf("找回以后日程在：%d", status)
	}
}

// 同时点两下撤销：一个成、一个 409。
func TestUndoAtTheSameTime(t *testing.T) {
	f := newChangesFixture(t, false)
	if _, err := f.memory.Remember(t.Context(), "主人", memory.Input{Content: "不吃香菜", Source: notes.SourceOwner, Carry: memory.CarryNone}); err != nil {
		t.Fatal(err)
	}
	_, page := f.owner(t, "GET", "/api/v1/changes", "")
	id := page["changes"].([]any)[0].(map[string]any)["change_id"].(string)
	results := make(chan int, 2)
	for range 2 {
		go func() {
			status, _ := f.owner(t, "POST", "/api/v1/changes/"+id+"/undo", "")
			results <- status
		}()
	}
	if got := []int{<-results, <-results}; got[0]+got[1] != 200+409 {
		t.Errorf("%v", got)
	}
}

// 重复的日程：整个系列的写接下来的一次；只改一次的写那一次；翻页接得上。
func TestChangesOfSeriesAndPages(t *testing.T) {
	f := newChangesFixture(t, false)
	ctx, start := t.Context(), time.Now().Truncate(time.Hour).Add(-20*24*time.Hour)
	event, err := f.calendar.Create(ctx, "主人", calendar.Input{Title: "吃药", Start: start, End: start, Rule: "FREQ=DAILY"})
	if err != nil {
		t.Fatal(err)
	}
	day := start.AddDate(0, 0, 3)
	if _, err := f.calendar.Edit(ctx, "主人", event.ID, calendar.Patch{When: &calendar.When{Start: day.Add(time.Hour)}}, calendar.Scope{Kind: calendar.ScopeThis, At: day}); err != nil {
		t.Fatal(err)
	}
	_, page := f.owner(t, "GET", "/api/v1/changes", "")
	once, whole := page["changes"].([]any)[0].(map[string]any), page["changes"].([]any)[1].(map[string]any)
	if once["scope"] != "this" || once["item"].(map[string]any)["occurrence"].(map[string]any)["start"] != day.Add(time.Hour).UTC().Format(time.RFC3339) ||
		once["before"].(map[string]any)["occurrence"].(map[string]any)["start"] != day.UTC().Format(time.RFC3339) || len(once["fields"].([]any)) != 1 {
		t.Errorf("只改一次：%v", once)
	}
	occurrence := whole["item"].(map[string]any)["occurrence"].(map[string]any)
	if next, _ := time.Parse(time.RFC3339, occurrence["start"].(string)); whole["scope"] != nil || next.Before(time.Now()) || time.Until(next) > 25*time.Hour ||
		!strings.HasSuffix(whole["item"].(map[string]any)["detail"].(string), "整个系列") || occurrence["recurring"] != true {
		t.Errorf("整个系列写接下来的一次：%v", whole)
	}
	for i := range pageSize {
		if _, err := f.memory.Remember(ctx, "主人", memory.Input{Content: fmt.Sprint("第 ", i, " 件"), Source: notes.SourceOwner, Carry: memory.CarryNone}); err != nil {
			t.Fatal(err)
		}
	}
	seen, before := map[string]bool{}, ""
	for range 3 {
		_, page := f.owner(t, "GET", "/api/v1/changes"+before, "")
		for _, change := range page["changes"].([]any) {
			seen[change.(map[string]any)["change_id"].(string)] = true
		}
		next, more := page["next_before"].(string)
		if !more {
			break
		}
		before = "?before=" + next
	}
	if len(seen) != pageSize+2 {
		t.Errorf("翻完应有 %d 条：%d", pageSize+2, len(seen))
	}
}

// 账目：30 天内能找回，写明期限；改了哪几项。那一块关着时：历史里的卡片说得出改的是什么、写明看不了，别的几块照样列，取、撤回 503；
// 记录没有了的（不是关着）也照实说。
func TestExpenseChangesAndClosedLedger(t *testing.T) {
	f := newChangesFixture(t, false)
	ctx, spent := t.Context(), time.Now()
	coffee, err := f.expenses.Create(ctx, "主人", expenses.Draft{Merchant: "咖啡", SpentAt: &spent, Currency: "JPY", Total: "300", Category: "dining"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.expenses.Amend(ctx, "主人", coffee.ID, func(draft *expenses.Draft) { draft.Total, draft.Category = "500", "daily" }); err != nil {
		t.Fatal(err)
	}
	if err := f.expenses.Delete(ctx, "主人", coffee.ID); err != nil {
		t.Fatal(err)
	}
	_, page := f.owner(t, "GET", "/api/v1/changes?kind=expense", "")
	deleted, updated := page["changes"].([]any)[0].(map[string]any), page["changes"].([]any)[1].(map[string]any)
	undo, item := deleted["undo"].(map[string]any), deleted["item"].(map[string]any)
	if until, _ := time.Parse(time.RFC3339, undo["until"].(string)); undo["available"] != true || time.Until(until).Round(24*time.Hour) != 30*24*time.Hour ||
		!strings.HasSuffix(undo["until_note"].(string), "前能找回") || !strings.HasSuffix(item["detail"].(string), "，500 日元") ||
		item["expense"].(map[string]any)["category"].(map[string]any)["name"] != "日用品" {
		t.Errorf("删掉的账：%v", deleted)
	}
	if got := fieldsOf(updated); got != "金额 300 日元 → 500 日元；分类 餐饮 → 日用品" || updated["state"] != "deleted" || updated["undo"].(map[string]any)["available"] != false {
		t.Errorf("改了哪几项：%q %v", got, updated)
	}

	closed := newChangesFixture(t, true)
	if _, err := closed.memory.Remember(ctx, "主人", memory.Input{Content: "不吃香菜", Source: notes.SourceOwner, Carry: memory.CarryNone}); err != nil {
		t.Fatal(err)
	}
	turn := brain.ConversationTurn{Seq: 1, At: time.Now(), Via: brain.ViaApp, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "记账"},
		{Role: brain.RoleTool, ToolName: "add_expense", Changes: []brain.ChangeRef{{ID: "x1", Kind: "expense", Action: "created"}, {ID: "x2", Kind: "memory", Action: "deleted"}}},
		{Role: brain.RoleAssistant, Text: "好。"}}}
	if err := closed.conversations.SaveConversation(brain.ConversationRecord{Person: "主人", TurnCount: 1, UpdatedAt: time.Now(), History: []brain.ConversationTurn{turn}}); err != nil {
		t.Fatal(err)
	}
	cards := closed.cards(t, "change", "?blocks=change")
	if len(cards) != 2 || cards[0]["title"] != "记了一笔账" || cards[0]["unavailable"] != true || cards[0]["state"] != "unknown" || cards[0]["item"] != nil ||
		cards[1]["unavailable"] != false || cards[1]["state_note"] != "找不到这次改动的记录了" || cards[1]["undo"].(map[string]any)["available"] != false {
		t.Errorf("%v", cards)
	}
	if _, page := closed.owner(t, "GET", "/api/v1/changes", ""); fmt.Sprint(page["unavailable"]) != "[expenses]" || len(page["changes"].([]any)) != 1 {
		t.Errorf("只给读得到的，写明哪一块没有：%v", page)
	}
	if _, page := closed.owner(t, "GET", "/api/v1/changes?kind=memory", ""); len(page["unavailable"].([]any)) != 0 {
		t.Errorf("没问那一块的不用提：%v", page)
	}
	for _, try := range [][2]string{{"GET", ""}, {"POST", "/undo"}, {"POST", "/redo"}} {
		if status, body := closed.owner(t, try[0], "/api/v1/changes/x1"+try[1], ""); status != 503 || body["code"] != "feature_unavailable" {
			t.Errorf("%v：%d %v", try, status, body)
		}
	}
	if status, _ := newChatFixture(t).call(t, "GET", "/api/v1/changes", "", ""); status != 401 {
		t.Error(status)
	}
	bare := newChatFixture(t)
	if status, _ := bare.call(t, "GET", "/api/v1/changes", bare.adminKey.AccessToken, ""); status != 501 {
		t.Errorf("一块都没有：%d", status)
	}
}

// 改记住的事：只动给了的；永远带着的满了 409、写明原因，什么都没改；放不下的写明；自相矛盾的、空的 400；别人的、没有的、忘掉了的 404。
func TestUpdateNote(t *testing.T) {
	f := newChangesFixture(t, false)
	ctx := t.Context()
	saved, err := f.memory.Remember(ctx, "主人", memory.Input{Content: "爱吃牛肉", Source: notes.SourceOwner, Carry: memory.CarryUsual})
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprint("/api/v1/memory/notes/", saved.ID)
	status, note := f.owner(t, "PATCH", path, `{"content":" 不吃牛肉 ","essential":true}`)
	if status != 200 || note["content"] != "不吃牛肉" || note["essential"] != true || note["resident"] != true || note["notice"] != nil {
		t.Fatalf("%d %v", status, note)
	}
	for body, want := range map[string]string{`{"essential":false}`: "false true", `{"resident":false}`: "false false", `{"essential":true}`: "true true"} {
		if status, note := f.owner(t, "PATCH", path, `{"essential":true}`); status != 200 {
			t.Fatalf("%d %v", status, note)
		}
		if status, note := f.owner(t, "PATCH", path, body); status != 200 || fmt.Sprint(note["essential"], " ", note["resident"]) != want {
			t.Errorf("%s：%d %v", body, status, note)
		}
	}
	for body, want := range map[string]int{`{}`: 400, `{"content":""}`: 400, `{"content":"  "}`: 400, `{"essential":true,"resident":false}`: 400,
		`{"content":"` + strings.Repeat("长", 501) + `"}`: 400} {
		if status, problem := f.owner(t, "PATCH", path, body); status != want || len(body) < 100 && body != `{}` && problem["errors"] == nil {
			t.Errorf("%.40s：%d %v", body, status, problem)
		}
	}
	long := strings.Repeat("忌口", 249)
	for range 2 {
		if _, err := f.memory.Remember(ctx, "主人", memory.Input{Content: long, Source: notes.SourceOwner, Carry: memory.CarryEssential}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.memory.Remember(ctx, "主人", memory.Input{Content: "每天早上六点起床", Source: notes.SourceOwner, Carry: memory.CarryUsual}); err != nil {
		t.Fatal(err)
	}
	extra, err := f.memory.Remember(ctx, "主人", memory.Input{Content: long, Source: notes.SourceOwner, Carry: memory.CarryNone})
	if err != nil {
		t.Fatal(err)
	}
	extraPath := fmt.Sprint("/api/v1/memory/notes/", extra.ID)
	if status, problem := f.owner(t, "PATCH", extraPath, `{"essential":true}`); status != 409 || !strings.Contains(problem["detail"].(string), "满了") {
		t.Errorf("%d %v", status, problem)
	}
	if status, note := f.owner(t, "PATCH", extraPath, `{"resident":true}`); status != 200 || note["resident"] != false || note["notice"] == nil {
		t.Errorf("放不下的写明：%d %v", status, note)
	}
	_, list := f.owner(t, "GET", "/api/v1/memory/notes", "")
	if usage := list["resident_usage"].(map[string]any); usage["max_chars"] != float64(1500) || usage["used_chars"].(float64) < 990 || usage["note"] != nil {
		t.Errorf("%v", usage)
	}
	if status, _ := f.call(t, "PATCH", path, f.guest, `{"content":"x"}`); status != 404 {
		t.Errorf("别人的：%d", status)
	}
	if status, _ := f.call(t, "PATCH", path, "", `{"content":"x"}`); status != 401 {
		t.Errorf("没登录：%d", status)
	}
	if _, err := f.memory.Forget(ctx, "主人", saved.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{path, "/api/v1/memory/notes/999"} {
		if status, _ := f.owner(t, "PATCH", path, `{"content":"x"}`); status != 404 {
			t.Errorf("%s：%d", path, status)
		}
	}
}

// 要确认的：卡片写明动哪一条、改成什么、在哪提出的；取消、过期、再来一次、做成；重复点、没过期就重来的 409；
// 家里提出的在这里看得到、点得了；内容清掉以后只剩结果。
func TestConfirmationCardStates(t *testing.T) {
	f := newChangesFixture(t, false, braintest.Call(tools.UpdateMemoryTool, map[string]any{"id": 1, "content": "不吃牛肉"}), braintest.Say("点一下确认。"), braintest.Say("改好了。"),
		braintest.Say("处理过了。"), braintest.Call(tools.ForgetTool, map[string]any{"ids": []any{1}}), braintest.Say("点一下确认。"), braintest.Say("算了。"))
	ctx := t.Context()
	if _, err := f.memory.Remember(ctx, "主人", memory.Input{Content: "爱吃牛肉", Source: notes.SourceOwner, Carry: memory.CarryNone}); err != nil {
		t.Fatal(err)
	}
	seen := brain.ConversationTurn{Seq: 1, At: time.Now(), Via: brain.ViaTerminal, OutsideSeen: brain.OutsideWasSeen, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "查一下"},
		{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "c1", Name: "web_search"}, {ID: "c2", Name: tools.ForgetTool}}},
		{Role: brain.RoleTool, ToolCallID: "c1", ToolName: "web_search", Text: "外面的"}, {Role: brain.RoleTool, ToolCallID: "c2", ToolName: tools.ForgetTool, Card: &brain.Card{Kind: brain.CardConfirmation, ActionID: "act_9", Tool: tools.ForgetTool, ExpiresAt: time.Now()}},
		{Role: brain.RoleAssistant, Text: "嗯。"}}}
	if err := f.conversations.SaveConversation(brain.ConversationRecord{Person: "主人", TurnCount: 1, UpdatedAt: time.Now(), History: []brain.ConversationTurn{seen}}); err != nil {
		t.Fatal(err)
	}
	if got := f.cards(t, "confirmation", ""); len(got) != 0 {
		t.Errorf("旧的客户端看不到家里说的卡片：%v", got)
	}
	if got := f.cards(t, "confirmation", "?blocks=change"); len(got) != 1 || got[0]["state"] != "unknown" || got[0]["open"] != false || got[0]["can_retry"] != false {
		t.Errorf("没有记下结果的：%v", got)
	}
	path := "/api/v1/conversations/voice/confirmations/"
	_, events := f.stream(t, "voice", f.adminKey.AccessToken, `{"text":"我不吃牛肉了"}`)
	index := slices.IndexFunc(events, func(event map[string]any) bool { return event["type"] == "confirmation" })
	if index < 0 {
		t.Fatalf("看过别人写的内容，改之前先问：%v", events)
	}
	card := events[index]["confirmation"].(map[string]any)
	items, id := card["items"].([]any), card["action_id"].(string)
	if card["label"] != "改记下的事" || card["state"] != "open" || card["state_label"] != "等你确认" || card["source"] != "app" || card["open"] != true || len(items) != 2 ||
		items[0].(map[string]any)["label"] != "爱吃牛肉" || fmt.Sprint(items[1]) != "map[after:不吃牛肉 before:爱吃牛肉 detail:<nil> label:内容]" {
		t.Errorf("%v", card)
	}
	if status, problem := f.owner(t, "POST", path+id+"/retry", ""); status != 409 || problem["code"] != "conflict" || !strings.HasPrefix(problem["detail"].(string), "这张卡片不能再来一次") {
		t.Errorf("没过期的不能重来：%d %v", status, problem)
	}
	f.expire(t, id)
	if got := f.cards(t, "confirmation", "")[0]; got["state"] != "expired" || got["can_retry"] != true || got["open"] != false {
		t.Errorf("过期：%v", got)
	}
	for name, try := range map[string]struct {
		token, id string
		status    int
	}{"别人的": {f.guest, id, 404}, "没登录": {"", id, 401}, "没有的": {f.adminKey.AccessToken, "act_77", 404}} {
		if status, _ := f.call(t, "POST", path+try.id+"/retry", try.token, ""); status != try.status {
			t.Errorf("%s：%d", name, status)
		}
	}
	if status, again := f.owner(t, "POST", path+id+"/retry", ""); status != 200 || again["state"] != "open" || again["action_id"] != id || len(again["items"].([]any)) != 2 {
		t.Errorf("再来一次：%d %v", status, again)
	}
	if status, _ := f.owner(t, "POST", path+id+"/retry", ""); status != 409 {
		t.Errorf("重复点：%d", status)
	}
	_, events = f.events(t, path+id, f.adminKey.AccessToken, `{"decision":"confirm"}`)
	if index := slices.IndexFunc(events, func(event map[string]any) bool { return event["type"] == "change" }); index < 0 ||
		fieldsOf(events[index]["change"].(map[string]any)) != "内容 爱吃牛肉 → 不吃牛肉" {
		t.Errorf("确认以后做了的，出改动卡片：%v", events)
	}
	if status, events := f.events(t, path+id, f.adminKey.AccessToken, `{"decision":"confirm"}`); status != 200 ||
		slices.ContainsFunc(events, func(event map[string]any) bool { return event["type"] == "change" }) {
		t.Errorf("再点一次不会再做：%v", events)
	}
	f.stream(t, "voice", f.adminKey.AccessToken, `{"text":"忘掉它"}`)
	forget := f.cards(t, "confirmation", "")[0]
	f.events(t, path+forget["action_id"].(string), f.adminKey.AccessToken, `{"decision":"cancel"}`)
	_, page := f.owner(t, "GET", "/api/v1/conversations/voice/turns", "")
	states := map[any]any{}
	for _, turn := range page["turns"].([]any) {
		for _, block := range turn.(map[string]any)["reply"].([]any) {
			if card, ok := block.(map[string]any)["confirmation"].(map[string]any); ok {
				states[card["action_id"]] = card["state_label"]
			}
		}
	}
	if states[id] != "已确认" || states[forget["action_id"]] != "取消了，没有做" {
		t.Errorf("%v", states)
	}
	if cleared, err := f.conversations.PruneConfirmations(time.Now().Add(time.Hour)); err != nil || cleared != 2 {
		t.Fatalf("%d %v", cleared, err)
	}
	action, found := f.confirmation(t, id)
	written := (&Server{opts: Options{Phrases: phrasesOf(t)}, texts: textsOf(t)}).confirmationCard(ctx, brain.Card{ActionID: id}, action, found)
	if written.State != "confirmed" || len(written.Items) != 0 || written.ItemsNote == nil || *written.ItemsNote != "具体内容只留 30 天，已经清掉了" || written.CanRetry {
		t.Errorf("内容清掉以后：%+v", written)
	}
}

func phrasesOf(t *testing.T) brain.Phrases {
	t.Helper()
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	return phrases
}

// phrasesAt 同 phrasesOf，现在几点由 now 说（是不是今年的日子照它算）。
func phrasesAt(t *testing.T, now func() time.Time) brain.Phrases {
	t.Helper()
	phrases := phrasesOf(t)
	phrases.Now = now
	return phrases
}

func (f *changesFixture) confirmation(t *testing.T, id string) (brain.ConfirmationRecord, bool) {
	t.Helper()
	action, found, err := f.conversations.LoadConfirmation("主人", brain.VoiceThread, id)
	if err != nil {
		t.Fatal(err)
	}
	return action, found
}

// expire 让一次等着确认的操作当场过期（直接改库里的时效）。
func (f *changesFixture) expire(t *testing.T, id string) {
	t.Helper()
	db, err := sql.Open("sqlite", f.conversationsDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE confirmations SET expires_at = proposed_at WHERE action_id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// startAsking 在语音那条对话里说一句，不等回答；ctx 结束时断开。
func (f *changesFixture) startAsking(ctx context.Context, body string) {
	request, _ := http.NewRequestWithContext(ctx, "POST", f.server.URL+"/api/v1/conversations/voice/messages", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+f.adminKey.AccessToken)
	if response, err := http.DefaultClient.Do(request); err == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}
}

// 每种状态、原因、标题在三种语言里都有字；服务端会发的值和契约里开放的清单一样。
func TestOpenEnumsMatchTheContract(t *testing.T) {
	spec, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, known := range contractKinds {
		kinds = append(kinds, string(known.kind))
	}
	standings := []string{string(todos.StandingOverdue), string(todos.StandingToday), string(todos.StandingLater), string(todos.StandingUndated), string(todos.StandingDone)}
	pendingKinds := []string{pendingConfirmation, pendingTerminal, pendingAccount, pendingReceipt, pendingWatch, pendingFixedCost, pendingFixedCostHint, pendingMail}
	actions := []string{string(changes.ActionCreated), string(changes.ActionUpdated), string(changes.ActionDeleted), string(changes.ActionRestored)}
	var endings []string
	for _, ending := range brain.TurnEndings {
		endings = append(endings, string(ending))
	}
	confirmations := []string{string(brain.ConfirmationOpen), string(brain.ConfirmationConfirmed), string(brain.ConfirmationCancelled), string(brain.ConfirmationExpired),
		string(brain.ConfirmationFailed), appapi.ConfirmationStateUnknown}
	var editions []string
	for _, edition := range outreach.Editions() {
		editions = append(editions, string(edition))
	}
	var alertActions []string
	for _, action := range todos.NagActions {
		alertActions = append(alertActions, string(action))
	}
	states := []string{string(changes.StateCurrent), string(changes.StateChanged), string(changes.StateDeleted), string(changes.StateUndone), appapi.ChangeStateUnknown}
	for name, sent := range map[string][]string{"ChangeKind": kinds, "ChangeAction": actions, "ChangeState": states, "TurnEnding": endings, "ConfirmationState": confirmations,
		"BriefingEdition": editions, "TodoAlertAction": alertActions,
		"ChangeScope":  {calendar.ScopeThis, calendar.ScopeFuture, calendar.ScopeAll},
		"TodoStanding": standings, "PhoneAlertKind": phoneAlertKinds, "PendingKind": pendingKinds,
		"PendingScreen": {screenConversation, screenTerminalApprovals, screenAccounts, screenReceipt, screenWatch, screenFixedCost, screenFixedCosts, screenMail}} {
		schema := spec.Components.Schemas[name].Value
		listed, _ := json.Marshal(schema.Extensions["x-extensible-enum"])
		if code, _ := json.Marshal(sent); len(schema.Enum) != 0 || string(listed) != string(code) {
			t.Errorf("%s：契约 %s（封闭的 %v），服务端会发 %s", name, listed, schema.Enum, code)
		}
	}
	var keys []string
	for _, kind := range kinds {
		for _, action := range actions {
			keys = append(keys, "change.title."+kind+"."+action)
		}
	}
	keys = append(keys, "change.title.todo.done", "change.title.todo.reopened", "change.title.todo.postponed")
	for _, standing := range standings {
		keys = append(keys, "todo.group."+standing)
	}
	for _, kind := range pendingKinds {
		keys = append(keys, "pending.unavailable."+kind)
	}
	for _, conflict := range todoConflicts {
		keys = append(keys, conflict.text)
	}
	for _, state := range confirmations {
		keys = append(keys, "confirmation.state."+state)
	}
	for _, reason := range []brain.ConfirmationReason{brain.ReasonExecutionFailed, brain.ReasonOutcomeUnknown, brain.ReasonContentChanged, brain.ReasonUnavailable,
		brain.ReasonNotAsked, brain.ReasonThreadDeleted} {
		keys = append(keys, "confirmation.reason."+string(reason))
	}
	for _, refusal := range undoRefusals {
		keys = append(keys, refusal.text)
	}
	for language, entries := range textsOf(t).Languages {
		for _, key := range append(keys, "change.state.changed", "change.state.deleted", "change.state.undone", "change.state.unknown", "turn.ending.stopped", "turn.ending.failed") {
			if entries[key] == "" {
				t.Errorf("%s 缺 %s", language, key)
			}
		}
	}
}

// 没写 blocks 的客户端（已经装在手机上的 App）看到的和 0.26.0 一模一样：testdata/turns-0.26.json 是那一版的程序对同样的几轮给的。
// 新的程序多记了改动、家里的卡片、怎么结束的，也只多出字段：块一个不多、一个不少，原来的字段一个字不变。
func TestOldClientsSeeTheSameTurns(t *testing.T) {
	data, err := os.ReadFile("testdata/turns-0.26.json")
	if err != nil {
		t.Fatal(err)
	}
	golden := map[string]any{}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	f := newChangesFixture(t, false)
	if _, err := f.conversations.CreateThread(t.Context(), "主人", "typed", false, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	for thread, turns := range goldenTurns() {
		for i := range turns { // 新的程序会多记的
			turns[i].Ending = brain.EndingStopped
			for j := range turns[i].Messages {
				if message := &turns[i].Messages[j]; message.Role == brain.RoleTool {
					message.Changed, message.Changes = true, []brain.ChangeRef{{ID: "c1", Kind: "event", Action: "deleted"}}
					if turns[i].Via == brain.ViaTerminal {
						message.Card = &brain.Card{Kind: brain.CardResearch, TaskID: 7}
					}
				}
			}
			turns[i].Messages[len(turns[i].Messages)-1].StandIn = true
		}
		if err := f.conversations.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: thread, History: turns, TurnCount: 9, UpdatedAt: time.Unix(1, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range golden {
		_, _, answer := f.raw(t, "GET", path, "", nil)
		var got any
		if err := json.Unmarshal(answer, &got); err != nil {
			t.Fatal(err)
		}
		if where := firstDifference(want, got, path); where != "" {
			t.Errorf("旧的客户端看到的变了：%s", where)
		}
	}
}

// firstDifference 找 want 里的哪一处在 got 里不一样（got 多出来的字段不算，多出来的列表项算）；都一样时为空。
func firstDifference(want, got any, path string) string {
	switch want := want.(type) {
	case map[string]any:
		object, _ := got.(map[string]any)
		for key, value := range want {
			if where := firstDifference(value, object[key], path+"/"+key); where != "" {
				return where
			}
		}
		return ""
	case []any:
		list, _ := got.([]any)
		if len(list) != len(want) {
			return fmt.Sprintf("%s：%d 项变成 %d 项", path, len(want), len(list))
		}
		for i := range want {
			if where := firstDifference(want[i], list[i], fmt.Sprint(path, "/", i)); where != "" {
				return where
			}
		}
		return ""
	}
	if want != got {
		return fmt.Sprintf("%s：%v 变成 %v", path, want, got)
	}
	return ""
}

// 停下的、出错的一轮：给一句按语言写好的说明，系统补的那段字标出来；正在答的时候说得出来。没彻底删成的账号给管理员看。
func TestTurnEndingsAnsweringAndErasures(t *testing.T) {
	f := newChangesFixture(t, false, braintest.Reply{Hang: true})
	turn := brain.ConversationTurn{Seq: 1, At: time.Now(), Via: brain.ViaApp, Ending: brain.EndingFailed, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "问"},
		{Role: brain.RoleAssistant, Text: "（这一轮出错了，没有说出回答）", StandIn: true}}}
	if err := f.conversations.SaveConversation(brain.ConversationRecord{Person: "主人", TurnCount: 1, UpdatedAt: time.Now(), History: []brain.ConversationTurn{turn}}); err != nil {
		t.Fatal(err)
	}
	page := func() map[string]any {
		t.Helper()
		_, page := f.owner(t, "GET", "/api/v1/conversations/voice/turns", "", "Accept-Language", "ja")
		return page
	}
	last := page()["turns"].([]any)[0].(map[string]any)
	if last["ending"] != "failed" || last["ending_note"] != "エラーのため、最後まで答えられませんでした" || last["reply"].([]any)[0].(map[string]any)["placeholder"] != true || page()["answering"] != false {
		t.Errorf("%v", last)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go f.startAsking(ctx, `{"text":"慢慢想"}`)
	for deadline := time.Now().Add(5 * time.Second); page()["answering"] != true; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("正在答的时候没说出来")
		}
	}
	for path, body := range map[string]string{"messages": `{"text":"再问一句"}`, "confirmations/act_1": `{"decision":"cancel"}`} {
		for language, want := range map[string]string{"zh": "上一句还在答", "ja": "まだ答えています", "en": "still being answered"} {
			status, problem := f.owner(t, "POST", "/api/v1/conversations/voice/"+path, body, "Accept-Language", language)
			if detail, _ := problem["detail"].(string); status != 409 || problem["code"] != "conflict" || !strings.Contains(detail, want) {
				t.Errorf("%s（%s）：%d %v", path, language, status, problem)
			}
		}
	}

	server := &Server{opts: Options{Phrases: phrasesOf(t), Spending: fakeSpending{}, Registry: f.store}, texts: textsOf(t), logger: quietLogger}
	stuck := accounts.Account{ID: "a", ErasureFailingSince: time.Date(time.Now().Year()-1, 12, 1, 12, 0, 0, 0, time.Local),
		ErasureBlockedBy: []accounts.BlockedPlace{{Place: "expenses", Closed: true}, {Place: "calendar"}}}
	row, err := server.accountSummary(t.Context(), stuck)
	if want := fmt.Sprintf("从 %d年12月1日 起一直没彻底删成，卡在：记账（数据库打不开）、日程。每天会接着试", time.Now().Year()-1); err != nil || row.ErasureNote == nil || *row.ErasureNote != want {
		t.Errorf("%v %v", row.ErasureNote, err)
	}
	if _, overview := f.owner(t, "GET", "/api/v1/me/overview", ""); overview["admin"].(map[string]any)["overdue_erasures"] != float64(0) {
		t.Errorf("%v", overview["admin"])
	}
	if _, config := f.owner(t, "GET", "/api/v1/client-config", ""); fmt.Sprint(config["calendar_defaults"]) !=
		"map[all_day_alerts:[14400] short_notice_alerts:[0] short_notice_seconds:3600 timed_alerts:[3600]]" || config["quiet_hours"] != nil ||
		config["limits"].(map[string]any)["message_max_chars"] != float64(maxMessageRunes) || config["limits"].(map[string]any)["expense_keep_deleted_days"] != float64(30) ||
		config["calendar_important_note"] != "它的提醒说完 5 分钟没人应，会再说一遍；还是没人应，就在 App 标「没确认」" {
		t.Errorf("%v", config)
	}
}

// goldenTurns 是旧版程序存过的几种轮次（时间固定）：App 里打的带工具、调查卡片、确认卡片，停下的，家里说的，最早没有来处的。
func goldenTurns() map[string][]brain.ConversationTurn {
	at := func(minute int) time.Time { return time.Date(2026, 12, 20, 1, minute, 0, 0, time.UTC) }
	tool := func(id, name, result string, card *brain.Card) []brain.ChatMessage {
		return []brain.ChatMessage{{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: id, Name: name, Arguments: map[string]any{"query": "横滨 天气", "question": "哪个好"}}}},
			{Role: brain.RoleTool, ToolCallID: id, ToolName: name, Text: result, Card: card}}
	}
	turn := func(seq, minute int, via, said string, messages ...brain.ChatMessage) brain.ConversationTurn {
		return brain.ConversationTurn{Seq: seq, At: at(minute), Via: via, Messages: append([]brain.ChatMessage{{Role: brain.RoleUser, Text: said}}, messages...)}
	}
	say := func(text string) brain.ChatMessage { return brain.ChatMessage{Role: brain.RoleAssistant, Text: text} }
	return map[string][]brain.ConversationTurn{
		"typed": {
			turn(3, 1, "app", "查一下", append(tool("c1", "web_search", "晴", nil), say("晴。"))...),
			turn(4, 2, "app", "调查一下", append(tool("c2", "start_research", "{}", &brain.Card{Kind: brain.CardResearch, TaskID: 7, Question: "哪个好"}), say("开始查了。"))...),
			turn(5, 3, "app", "删掉日程", append(tool("c3", "delete_calendar_event", "{}", &brain.Card{Kind: brain.CardConfirmation, ActionID: "act_1",
				Tool: "delete_calendar_event", ExpiresAt: at(4)}), say("点一下确认。"))...),
			turn(6, 5, "app", "停", say("（还没开始回答就停止了）")),
		},
		"": {
			{Seq: 1, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "你好"}, say("〔开心〕你好呀。")}},
			turn(2, 0, "terminal", "派个调查", append(tool("c4", "start_research", "{}", nil), say("开始查了。"))...),
		},
	}
}

// 要办的改动卡片只给写明认得的：对话里记了一件，流里、历史里没写 blocks=change_todo 的看不到，别的卡片照给；最近的改动要写 kind=todo。
func TestTodoChangesOnlyForClientsThatKnowThem(t *testing.T) {
	for _, c := range []struct {
		blocks          string
		stream, history []any
	}{
		{"", []any{"memory"}, nil},
		{"?blocks=change", []any{"memory"}, []any{"memory"}},
		{"?blocks=change_todo", []any{"todo", "memory"}, []any{"todo"}},
		{"?blocks=change&blocks=change_todo&blocks=以后的", []any{"todo", "memory"}, []any{"todo", "memory"}},
	} {
		f := newChangesFixture(t, false,
			braintest.Call(tools.AddTodoTool, map[string]any{"title": "交电费"}), braintest.Call(tools.RememberTool, map[string]any{"content": "不吃香菜", "source": "owner"}),
			braintest.Say("记下了。"))
		_, events := f.events(t, "/api/v1/conversations/voice/messages"+c.blocks, f.adminKey.AccessToken, `{"text":"记一下交电费，还有我不吃香菜"}`)
		var streamed, kept []any
		for _, event := range events {
			if event["type"] == "change" {
				streamed = append(streamed, event["change"].(map[string]any)["kind"])
			}
		}
		for _, card := range f.cards(t, "change", c.blocks) {
			kept = append(kept, card["kind"])
		}
		if !slices.Equal(streamed, c.stream) || !slices.Equal(kept, c.history) {
			t.Errorf("%q：流里 %v，历史里 %v", c.blocks, streamed, kept)
		}
		for query, want := range map[string]int{"": 1, "?action=created": 1, "?kind=todo": 1, "?kind=todo&kind=memory": 2} {
			if _, page := f.owner(t, "GET", "/api/v1/changes"+query, ""); len(page["changes"].([]any)) != want {
				t.Errorf("最近的改动 %q：应有 %d 条，%v", query, want, page)
			}
		}
	}
}
