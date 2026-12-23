package changeview

import (
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/reminders"
)

var tokyo = time.FixedZone("JST", 9*3600)

func words(t *testing.T, items []brain.ActionItem) []string {
	t.Helper()
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, item := range phrases.ConfirmationItems("zh", items) {
		lines = append(lines, item.Text())
	}
	return lines
}

// 从改动记录里还原一次改日程改了哪几项：整个系列只挪钟点的不写日期；只改一次、这一次和以后的，自己跟着变的次数、截止不算改了重复；
// 全天的提醒写前几天的几点。时间照当地的。
func TestFieldsOfCalendarChanges(t *testing.T) {
	local := time.Local
	time.Local = tokyo
	t.Cleanup(func() { time.Local = local })
	now := time.Date(time.Now().Year(), 1, 1, 9, 0, 0, 0, tokyo)
	at := func(day, hour int) time.Time { return time.Date(now.Year(), 1, day, hour, 0, 0, 0, tokyo) }
	date := func(day int) time.Time { return time.Date(now.Year(), 1, day, 0, 0, 0, 0, time.UTC) }
	ctx, quiet := t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "notes.db")
	hung, err := reminders.OpenSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hung.Close() })
	store, err := calendar.OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	clock := func() time.Time { return now }
	service := calendar.NewService(store, calendar.Options{Location: tokyo, Now: clock, Logger: quiet,
		Scheduler: reminders.NewScheduler(hung, nil, reminders.SchedulerOptions{Location: tokyo, Now: clock}, quiet)})
	text := func(value string) *string { return &value }
	hour := []time.Duration{time.Hour}
	weekly := calendar.Input{Title: "例会", Start: at(7, 10), End: at(7, 11), Rule: "FREQ=WEEKLY;COUNT=5", Alerts: hour, AlertPhone: true}
	single := calendar.Input{Title: "看牙医", Start: at(8, 15), End: at(8, 16), Location: "车站前"}
	for name, c := range map[string]struct {
		input calendar.Input
		patch calendar.Patch
		scope calendar.Scope
		want  []string
	}{
		"改成要紧": {calendar.Input{Title: "赶车", Start: at(20, 8), End: at(20, 8)}, calendar.Patch{Important: new(true)}, calendar.Scope{},
			[]string{"重要程度：一般 → 要紧"}},
		"一条的": {single, calendar.Patch{Title: text("看医生"), When: &calendar.When{Start: at(9, 17)}, Location: text(""), Notes: text("带医保卡"), Alerts: &hour}, calendar.Scope{},
			[]string{"标题：看牙医 → 看医生", "时间：1月8日 15:00–16:00 → 1月9日 17:00–18:00", "提醒：不提醒 → 提前 1 小时", "地点：车站前 → ", "备注： → 带医保卡"}},
		"换成全天的": {single, calendar.Patch{When: &calendar.When{Start: date(9), AllDay: true}, Alerts: &[]time.Duration{4 * time.Hour}}, calendar.Scope{},
			[]string{"时间：1月8日 15:00–16:00 → 1月9日", "提醒：不提醒 → 前一天 20:00"}},
		"整个系列挪钟点": {weekly, calendar.Patch{When: &calendar.When{Start: at(14, 16)}}, calendar.Scope{Kind: calendar.ScopeAll, At: at(14, 10)}, []string{"时间：10:00–11:00 → 16:00–17:00"}},
		"只改这一次":   {weekly, calendar.Patch{When: &calendar.When{Start: at(14, 16)}}, calendar.Scope{Kind: calendar.ScopeThis, At: at(14, 10)}, []string{"时间：1月14日 10:00–11:00 → 1月14日 16:00–17:00"}},
		"这一次和以后":  {weekly, calendar.Patch{Title: text("晨会")}, calendar.Scope{Kind: calendar.ScopeFuture, At: at(21, 10)}, []string{"标题：例会 → 晨会"}},
		"换重复":     {weekly, calendar.Patch{Rule: text("FREQ=DAILY")}, calendar.Scope{Kind: calendar.ScopeAll}, []string{"重复：每周，共 5 次 → 每天"}},
		"隔两周的":    {weekly, calendar.Patch{Rule: text("FREQ=WEEKLY;INTERVAL=2")}, calendar.Scope{Kind: calendar.ScopeAll}, []string{"重复：每周，共 5 次 → 自定义的重复"}},
	} {
		t.Run(name, func(t *testing.T) {
			event, err := service.Create(ctx, "主人", c.input)
			if err != nil {
				t.Fatal(err)
			}
			before, after, scope, err := service.Preview(ctx, "主人", event.ID, c.patch, c.scope)
			if err != nil {
				t.Fatal(err)
			}
			if got := words(t, EventFields(before, after, scope, tokyo)); !slices.Equal(got, c.want) {
				t.Errorf("改之前预先看的：%q\n应为 %q", got, c.want)
			}
			if _, err := service.Edit(ctx, "主人", event.ID, c.patch, c.scope); err != nil {
				t.Fatal(err)
			}
			list, err := service.Changes(ctx, "主人", changes.Query{Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			fields, err := Fields(list[0], tokyo, nil)
			if got := words(t, fields); err != nil || !slices.Equal(got, c.want) {
				t.Errorf("改动记录里的：%q %v\n应为 %q", got, err, c.want)
			}
		})
	}
}

// 记住的事、账目改了哪几项：没变的不列；语音记的账改金额不另说明细；明细、图片只说几项。
func TestFieldsOfNotesAndExpenses(t *testing.T) {
	before := notes.Note{Content: "爱吃牛肉", Resident: true, Judged: true}
	after := notes.Note{Content: "不吃牛肉", Resident: true, Essential: true, Judged: true}
	if got := words(t, NoteFields(before, after)); !slices.Equal(got, []string{"内容：爱吃牛肉 → 不吃牛肉", "什么时候想起：每次说话都带着 → 永远带着"}) {
		t.Errorf("%q", got)
	}
	if got := memory.CarryOf(after); got != memory.CarryEssential {
		t.Errorf("%v", got)
	}
	names := func(key string) brain.ItemValue { return CategoryValue(key, map[string]string{"c1": "猫"}) }
	yen := func(value float64) money.Amount { return money.Of(value, "JPY") }
	coffee := expenses.Expense{Merchant: "咖啡", Total: yen(300), Category: "dining", Items: []expenses.Item{{Name: "咖啡", Amount: yen(300)}}}
	more := coffee
	more.Total, more.Items, more.Category, more.Note = yen(500), []expenses.Item{{Name: "咖啡", Amount: yen(500)}}, "c1", "请客"
	if got := words(t, ExpenseFields(coffee, more, names)); !slices.Equal(got, []string{"金额：300 日元 → 500 日元", "分类：餐饮 → 猫", "备注： → 请客"}) {
		t.Errorf("%q", got)
	}
	receipt := more
	receipt.Category, receipt.Items, receipt.Images = "gone", append([]expenses.Item{{Name: "水"}}, more.Items...), []string{"a", "b"}
	tax := yen(20)
	receipt.Tax = &tax
	if got := words(t, ExpenseFields(more, receipt, names)); !slices.Equal(got, []string{"分类：猫 → 已删的分类", "税： → 20 日元", "明细：1 项 → 2 项", "图片： → 2 项"}) {
		t.Errorf("%q", got)
	}
	swapped := receipt
	swapped.Images = []string{"b", "a"}
	if got := words(t, ExpenseFields(receipt, swapped, names)); !slices.Equal(got, []string{"图片： → 改过了"}) {
		t.Errorf("%q", got)
	}
}
