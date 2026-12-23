package changeview

import (
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/todos"
)

// 从改动记录里还原一次改要办的改了哪几项：只挪这一次的不算改了重复；打勾、取消打勾写成办没办；不是修改的没有。
func TestFieldsOfTodoChanges(t *testing.T) {
	local := time.Local
	time.Local = tokyo
	t.Cleanup(func() { time.Local = local })
	year := time.Now().Year() // 今年的不写年份
	date := func(day int) todos.Deadline {
		return todos.OnDate(time.Date(year, 1, day, 0, 0, 0, 0, time.UTC))
	}
	store, err := todos.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service := todos.NewService(store, todos.Options{Location: tokyo, Now: func() time.Time { return time.Date(year, 1, 1, 9, 0, 0, 0, tokyo) },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx := t.Context()
	todo, err := service.Add(ctx, "主人", todos.Input{Title: "倒垃圾", Due: date(5), Rule: "FREQ=DAILY"})
	if err != nil {
		t.Fatal(err)
	}
	title, notes, weekly := "倒可燃垃圾", "带上袋子", "FREQ=WEEKLY;COUNT=4"
	afternoon := todos.At(time.Date(year, 1, 6, 15, 0, 0, 0, tokyo))
	for _, step := range []struct {
		name string
		do   func() error
		want []string
	}{
		{"加", func() error { return nil }, nil},
		{"只挪这一次", func() error { _, err := service.Edit(ctx, "主人", todo.ID, todos.Patch{Due: &afternoon}); return err }, []string{"期限：1月5日 → 1月6日 15:00"}},
		{"改字、改规则", func() error {
			due := date(7)
			_, err := service.Edit(ctx, "主人", todo.ID, todos.Patch{Title: &title, Notes: &notes, Due: &due, Rule: &weekly})
			return err
		}, []string{"标题：倒垃圾 → 倒可燃垃圾", "期限：1月6日 15:00 → 1月7日", "重复：每天 → 每周，共 4 次", "备注： → 带上袋子"}},
		{"打勾", func() error { _, err := service.Complete(ctx, "主人", todo.ID); return err }, []string{"状态：没办 → 办完了"}},
		{"取消打勾", func() error { _, err := service.Reopen(ctx, "主人", todo.ID); return err }, []string{"状态：办完了 → 没办"}},
		{"删", func() error { _, err := service.Delete(ctx, "主人", todo.ID); return err }, nil},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s：%v", step.name, err)
		}
		list, err := service.Changes(ctx, "主人", changes.Query{Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		fields, err := Fields(list[0], tokyo, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := words(t, fields); !slices.Equal(got, step.want) {
			t.Errorf("%s：%q，应是 %q", step.name, got, step.want)
		}
	}
	for want, item := range map[string]brain.ActionItem{
		"倒垃圾：1月5日，整个系列": TodoItem(todo, calendar.ScopeAll),
		"倒垃圾：1月5日，只这一次": TodoItem(todo, calendar.ScopeThis),
		"倒垃圾：1月5日":      TodoItem(todo, ""),
		"买牛奶":           TodoItem(todos.Todo{Title: "买牛奶"}, calendar.ScopeAll),
	} {
		if got := words(t, []brain.ActionItem{item}); got[0] != want {
			t.Errorf("给主人看的是 %q，应是 %q", got[0], want)
		}
	}
}
