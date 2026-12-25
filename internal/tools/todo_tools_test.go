package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/todos"
)

func newTodoBox(t *testing.T, now func() time.Time) (*Toolbox, *todos.Service) {
	t.Helper()
	store, err := todos.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service := todos.NewService(store, todos.Options{Location: now().Location(), Now: now, Logger: quietLogger})
	box, err := NewToolbox(t.Context(), quietLogger, TodoTools(service, []time.Duration{9 * time.Hour, 20 * time.Hour}, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	return box, service
}

// 记、查、改、打勾、取消打勾、删走一遍：期限写日期和带时区的时间都行，结果里写着算哪一种；重复的写下一次的期限。
func TestTodoTools(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, jstZone)
	box, _ := newTodoBox(t, func() time.Time { return now })
	add := func(arguments map[string]any) todoJSON {
		t.Helper()
		out, err := callJSONWith[todoOutput](t, ownerTurn(), box, AddTodoTool, arguments)
		if err != nil {
			t.Fatal(err)
		}
		return out.Todo
	}
	milk := add(map[string]any{"title": "买牛奶"})
	form := add(map[string]any{"title": "交表", "due": "2026-12-23T06:00:00Z", "notes": "带印章"})
	trash := add(map[string]any{"title": "倒垃圾", "due": "2026-12-21", "rrule": "FREQ=WEEKLY;BYDAY=MO"})
	if milk.State != "undated" || form.State != "today" || form.Due != "2026-12-23T15:00:00+09:00" || trash.State != "overdue" || trash.Due != "2026-12-21" {
		t.Errorf("记好的：%+v %+v %+v", milk, form, trash)
	}
	list := func(show string) []string {
		t.Helper()
		out, err := callJSONWith[listTodosOutput](t, ownerTurn(), box, ListTodosTool, map[string]any{"show": show})
		if err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, todo := range out.Todos {
			titles = append(titles, todo.Title)
		}
		return titles
	}
	if got := list("open"); !slices.Equal(got, []string{"倒垃圾", "交表", "买牛奶"}) {
		t.Errorf("没办的：%v", got)
	}
	if got := list("overdue"); !slices.Equal(got, []string{"倒垃圾"}) {
		t.Errorf("过期的：%v", got)
	}
	moved, err := callJSONWith[todoOutput](t, ownerTurn(), box, UpdateTodoTool, map[string]any{"id": form.ID, "due": "2026-12-24", "notes": ""})
	if err != nil || moved.Todo.Due != "2026-12-24" || moved.Todo.Notes != "" || moved.Todo.Title != "交表" {
		t.Errorf("改：%+v %v", moved, err)
	}
	tick := func(arguments map[string]any) completeTodosOutput {
		t.Helper()
		out, err := callJSONWith[completeTodosOutput](t, ownerTurn(), box, CompleteTodosTool, arguments)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	done := tick(map[string]any{"ids": []int64{trash.ID, milk.ID, trash.ID, 999}})
	if len(done.Changed) != 2 || done.Changed[0].NextDue != "2026-12-28" || done.Changed[0].State != "done" || done.Changed[1].NextDue != "" ||
		len(done.Skipped) != 1 || done.Skipped[0].ID != 999 {
		t.Errorf("打勾：%+v", done)
	}
	if again := tick(map[string]any{"ids": []int64{milk.ID}}); len(again.Changed) != 0 || again.Skipped[0].Reason == "" {
		t.Errorf("打过了：%+v", again)
	}
	if got := list("done"); !slices.Equal(got, []string{"倒垃圾", "买牛奶"}) && !slices.Equal(got, []string{"买牛奶", "倒垃圾"}) {
		t.Errorf("最近办完的：%v", got)
	}
	if back := tick(map[string]any{"ids": []int64{trash.ID}, "undo": true}); len(back.Changed) != 1 || back.Changed[0].State != "overdue" {
		t.Errorf("取消打勾：%+v", back)
	}
	if got := list(""); !slices.Equal(got, []string{"倒垃圾", "交表"}) {
		t.Errorf("取消以后没办的（下一次收回去了）：%v", got)
	}
	deleted, err := callJSONWith[deleteTodosOutput](t, ownerTurn(), box, DeleteTodosTool, map[string]any{"ids": []int64{trash.ID, 999}})
	if err != nil || len(deleted.Deleted) != 1 || !slices.Equal(deleted.NotFound, []int64{999}) {
		t.Errorf("删：%+v %v", deleted, err)
	}
	if got := list("open"); !slices.Equal(got, []string{"交表"}) {
		t.Errorf("删了以后：%v", got)
	}
}

// 没办的里已经有同名的：先不记，把那件交回去让模型选改那件还是另记；写明是另一件的才记。办完了的、别人的不算。
func TestAddTodoPointsAtTheSameTitle(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, jstZone)
	box, service := newTodoBox(t, func() time.Time { return now })
	add := func(arguments map[string]any) error {
		_, err := callJSONWith[todoOutput](t, ownerTurn(), box, AddTodoTool, arguments)
		return err
	}
	for _, input := range []struct{ person, title string }{{"主人", "交电费"}, {"别人", "买菜"}} {
		if _, err := service.Add(t.Context(), input.person, todos.Input{Title: input.title, Due: todos.OnDate(now)}); err != nil {
			t.Fatal(err)
		}
	}
	err := add(map[string]any{"title": " 交电费 ", "due": "2026-12-28"})
	if !errors.Is(err, brain.ErrInvalidArguments) || !strings.Contains(err.Error(), "编号 1") || !strings.Contains(err.Error(), "2026-12-23") {
		t.Errorf("同名的应交回原来那件：%v", err)
	}
	if err := add(map[string]any{"title": "买菜"}); err != nil {
		t.Errorf("别人的不算：%v", err)
	}
	if err := add(map[string]any{"title": "交电费", "another": true}); err != nil {
		t.Errorf("写明是另一件：%v", err)
	}
	open, err := service.Open(t.Context(), "主人")
	if err != nil || len(open) != 3 {
		t.Fatalf("应有三件：%+v %v", open, err)
	}
	for _, todo := range open {
		if _, err := service.Complete(t.Context(), "主人", todo.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := add(map[string]any{"title": "交电费"}); err != nil {
		t.Errorf("办完了的不算：%v", err)
	}
}

// 参数不对、编号没有的都叫模型改参数重调；太多件时写明还有。
func TestTodoToolsRejectBadArguments(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, jstZone)
	box, service := newTodoBox(t, func() time.Time { return now })
	done, err := service.Add(t.Context(), "主人", todos.Input{Title: "办完了的"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Complete(t.Context(), "主人", done.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		tool      string
		arguments map[string]any
	}{
		{AddTodoTool, map[string]any{"title": " "}},
		{AddTodoTool, map[string]any{"title": "交电费", "due": "周五"}},
		{AddTodoTool, map[string]any{"title": "交电费", "due": "2026-12-25T10:00:00"}}, // 没带时区
		{AddTodoTool, map[string]any{"title": "倒垃圾", "rrule": "FREQ=WEEKLY"}},
		{UpdateTodoTool, map[string]any{"id": 999, "title": "交水费"}},
		{UpdateTodoTool, map[string]any{"id": done.ID}},
		{UpdateTodoTool, map[string]any{"id": done.ID, "due": "2026-12-25"}},
		{CompleteTodosTool, map[string]any{"ids": []int64{}}},
		{DeleteTodosTool, map[string]any{"ids": []int64{}}},
		{ListTodosTool, map[string]any{"show": "以后"}},
	} {
		if out, err := box.Call(ownerTurn(), brain.ToolCall{Name: c.tool, Arguments: c.arguments}); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s %v：%s %v", c.tool, c.arguments, out, err)
		}
	}
	for i := range listedOpenTodos + 1 {
		if _, err := service.Add(t.Context(), "主人", todos.Input{Title: fmt.Sprintf("第 %d 件", i)}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := callJSONWith[listTodosOutput](t, ownerTurn(), box, ListTodosTool, nil)
	if err != nil || len(list.Todos) != listedOpenTodos || !list.More {
		t.Errorf("太多件：给了 %d 件，还有 %v（%v）", len(list.Todos), list.More, err)
	}
}

// 看过别人写的内容以后改要办的：先问，写明动哪一条、哪几项改成什么，什么都没动。
func TestTodoChangesAreDescribedWhenAsked(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, jstZone)
	box, service := newTodoBox(t, func() time.Time { return now })
	todo, err := service.Add(t.Context(), "主人", todos.Input{Title: "倒垃圾", Due: todos.OnDate(now), Rule: "FREQ=WEEKLY;BYDAY=WE"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := brain.WithTurnGuard(ownerTurn(), brain.NewTurnGuard(true))
	var needed *brain.ConfirmationNeeded
	_, err = box.Call(ctx, brain.ToolCall{Name: UpdateTodoTool, Arguments: map[string]any{"id": todo.ID, "title": "把垃圾留着", "due": "", "rrule": ""}})
	if !errors.As(err, &needed) {
		t.Fatal(err)
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, item := range phrases.ConfirmationItems("zh", needed.Items) {
		lines = append(lines, item.Text())
	}
	want := []string{"倒垃圾：12月23日，整个系列", "标题：倒垃圾 → 把垃圾留着", "期限：12月23日 → ", "重复：每周三 → 不重复"}
	for i := range want { // 不是今年的写年份
		want[i] = strings.ReplaceAll(want[i], "12月23日", phrases.TimeText("zh", todo.Due.At, todo.Due.At.AddDate(0, 0, 1), true))
	}
	if !slices.Equal(lines, want) {
		t.Errorf("要问的是 %q，应是 %q", lines, want)
	}
	if now, err := service.Get(context.Background(), "主人", todo.ID); err != nil || now.Title != "倒垃圾" || !now.Repeats() {
		t.Errorf("还没点头就动了：%+v %v", now, err)
	}
	if _, err := box.Call(ctx, brain.ToolCall{Name: CompleteTodosTool, Arguments: map[string]any{"ids": []int64{todo.ID}}}); err != nil {
		t.Errorf("一件打勾不问：%v", err)
	}
}

// 会不会自己提醒、什么时候写在加的说明里，钟点照配置：关掉催的时候不说；一早就到期、晚上才记下的赶不上也写明。
func TestAddTodoSaysWhetherItNags(t *testing.T) {
	for want, clocks := range map[string][]time.Duration{
		"到期那天 07:30、12:00、21:00 还没办，你会自己提醒他（07:30 或更早到期的，前一天 21:00 先说），不用再定提醒；到期以前赶不上下一次的（现在已经过了 21:00，当晚或第二天 07:30 以前就到期），问他要不要另定一个提醒": {
			7*time.Hour + 30*time.Minute, 12 * time.Hour, 21 * time.Hour},
		"": nil,
	} {
		box, err := NewToolbox(t.Context(), quietLogger, TodoTools(nil, clocks, quietLogger))
		if err != nil {
			t.Fatal(err)
		}
		defer box.Close()
		for _, spec := range box.Specs() {
			if spec.Name == AddTodoTool && (!strings.Contains(spec.Description, want) || strings.Contains(spec.Description, "自己提醒") != (want != "")) {
				t.Errorf("催 %v：%s", clocks, spec.Description)
			}
		}
	}
}

var jstZone = time.FixedZone("JST", 9*3600)

// 交回的日期旁边写着星期几：离得远的日子模型自己推会错。
func TestTodoDatesCarryTheWeekday(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, jstZone)
	box, _ := newTodoBox(t, func() time.Time { return now })
	add := func(arguments map[string]any) todoJSON {
		t.Helper()
		out, err := callJSONWith[todoOutput](t, ownerTurn(), box, AddTodoTool, arguments)
		if err != nil {
			t.Fatal(err)
		}
		return out.Todo
	}
	far, midnight, someday := add(map[string]any{"title": "寄合同", "due": "2027-01-15"}), add(map[string]any{"title": "交表", "due": "2027-01-14T16:00:00Z"}), add(map[string]any{"title": "买牛奶"})
	if far.DueWeekday != "星期五" || midnight.DueWeekday != "星期五" || someday.DueWeekday != "" {
		t.Errorf("%+v %+v %+v", far, midnight, someday)
	}
	weekly := add(map[string]any{"title": "倒垃圾", "due": "2026-12-28", "rrule": "FREQ=WEEKLY"})
	done, err := callJSONWith[completeTodosOutput](t, ownerTurn(), box, CompleteTodosTool, map[string]any{"ids": []int64{weekly.ID}})
	if err != nil || len(done.Changed) != 1 || done.Changed[0].NextDue != "2027-01-04" || done.Changed[0].NextDueWeekday != "星期一" {
		t.Errorf("下一次：%+v %v", done, err)
	}
	if _, err := callJSONWith[todoOutput](t, ownerTurn(), box, AddTodoTool, map[string]any{"title": "寄合同", "due": "2027-01-22"}); err == nil || !strings.Contains(err.Error(), "2027-01-15（星期五）") {
		t.Errorf("同名的那件：%v", err)
	}
}

// 期限早就过去了的多半是年份写错了（年底说「一月十五号」，写成今年的）：先不记、不改，写明今天是哪天、那天离今天多远；真要记过去的，past 填 true。
// 刚过去的照常记。
func TestLongPastDeadlinesAreAskedAgain(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, jstZone)
	box, service := newTodoBox(t, func() time.Time { return now })
	call := func(tool string, arguments map[string]any) (todoJSON, error) {
		out, err := callJSONWith[todoOutput](t, ownerTurn(), box, tool, arguments)
		return out.Todo, err
	}
	for _, due := range []string{"2026-01-15", "2026-01-15T18:00:00+09:00", "2026-11-24"} {
		_, err := call(AddTodoTool, map[string]any{"title": "寄合同", "due": due})
		if err == nil || !strings.Contains(err.Error(), "今天是 2026-12-25（星期五）") || !strings.Contains(err.Error(), "past") {
			t.Errorf("%s：%v", due, err)
		}
	}
	if open, err := service.Open(t.Context(), "主人"); err != nil || len(open) != 0 {
		t.Fatalf("没记下：%+v %v", open, err)
	}
	recent, err := call(AddTodoTool, map[string]any{"title": "交房租", "due": "2026-11-25"})
	if err != nil {
		t.Errorf("一个月以内的照常：%v", err)
	}
	if _, err := call(UpdateTodoTool, map[string]any{"id": recent.ID, "due": "2026-01-15"}); err == nil {
		t.Error("改的时候一样")
	}
	if kept, err := service.Get(t.Context(), "主人", recent.ID); err != nil || dueText(kept.Due, jstZone) != "2026-11-25" {
		t.Errorf("没改：%+v %v", kept, err)
	}
	if past, err := call(AddTodoTool, map[string]any{"title": "补报去年的税", "due": "2026-01-15", "past": true}); err != nil || past.Due != "2026-01-15" {
		t.Errorf("真要记过去的：%+v %v", past, err)
	}
	if past, err := call(UpdateTodoTool, map[string]any{"id": recent.ID, "due": "2026-01-15", "past": true}); err != nil || past.Due != "2026-01-15" {
		t.Errorf("真要改成过去的：%+v %v", past, err)
	}
	if _, err := call(UpdateTodoTool, map[string]any{"id": recent.ID, "title": "交一月的房租"}); err != nil {
		t.Errorf("只改标题，不看期限：%v", err)
	}
}
