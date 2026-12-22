package tools

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// askedItems 是看过别人写的内容时调 tool，它要问主人的那几条。
func askedItems(t *testing.T, box *Toolbox, tool string, arguments map[string]any) []brain.ActionItem {
	t.Helper()
	confirmation, _ := brain.ConfirmationFrom(agreed(t, box, tool, arguments))
	return confirmation.Items
}

// 删日程、取消提醒问主人时，动的是哪几条从日历里取：标题、那一次的时间、重复的动到哪；编号没有的不算，重复写的只算一次。
func TestRemovalAsksWithRealContent(t *testing.T) {
	box := newCalendarBox(t)
	gym, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool,
		map[string]any{"title": "健身", "start": "2026-12-01T19:00:00+09:00", "rrule": "FREQ=WEEKLY;BYDAY=TU"})
	if err != nil {
		t.Fatal(err)
	}
	first, second := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		scope, at string
		want      brain.ActionItem
	}{
		{"this", "2026-12-08T19:00:00+09:00", brain.ActionItem{Label: "健身", At: second, Scope: "this"}},
		{"future", "2026-12-08T19:00:00+09:00", brain.ActionItem{Label: "健身", At: second, Scope: "future"}},
		{"future", "2026-12-01T19:00:00+09:00", brain.ActionItem{Label: "健身", At: first, Scope: "all"}}, // 从第一次起 = 整个系列
		{"all", "", brain.ActionItem{Label: "健身", At: first, Scope: "all"}},
	} {
		arguments := map[string]any{"id": gym.Event.ID, "scope": c.scope}
		if c.at != "" {
			arguments["at"] = c.at
		}
		got := askedItems(t, box, DeleteCalendarEventTool, arguments)
		if len(got) != 1 || got[0].Label != c.want.Label || !got[0].At.Equal(c.want.At) || got[0].Scope != c.want.Scope {
			t.Errorf("%s %s：%+v", c.scope, c.at, got)
		}
	}
	reminder, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 600})
	if err != nil {
		t.Fatal(err)
	}
	id := reminder.Reminder.ID
	if got := askedItems(t, box, CancelReminderTool, map[string]any{"ids": []any{id, 999, id}}); len(got) != 1 || got[0].Label != "该喝水了。" || got[0].At.IsZero() {
		t.Errorf("取消提醒：%+v", got)
	}
}

// 一次要删的太多：问主人时念不清，叫模型分几次。
func TestTooManyRemovalsAtOnce(t *testing.T) {
	box := newCalendarBox(t)
	var ids []any
	for range maxRemovedAtOnce + 1 {
		reminder, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 600})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, reminder.Reminder.ID)
	}
	if _, err := box.Call(ownerTurn(), brain.ToolCall{Name: CancelReminderTool, Arguments: map[string]any{"ids": ids}}); !errors.Is(err, brain.ErrInvalidArguments) {
		t.Errorf("%v", err)
	}
	if got := askedItems(t, box, CancelReminderTool, map[string]any{"ids": ids[1:]}); len(got) != maxRemovedAtOnce {
		t.Errorf("对照：%d 条照样能问，%+v", maxRemovedAtOnce, got)
	}
}

// 能找回的删除、取消工具标成「有时要先问」，不在一轮回答里直接调（以后别的入口）时不做、交回要动的几条。
func TestRemovalToolsAreMarked(t *testing.T) {
	keeper, _ := openMemory(t)
	box, err := NewToolbox(t.Context(), quietLogger, MemoryTools(keeper, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	index := slices.IndexFunc(box.Specs(), func(spec brain.ToolSpec) bool { return spec.Name == ForgetTool })
	if spec := box.Specs()[index]; !spec.MayRequireConfirmation || spec.RequiresConfirmation || spec.ReadOnly {
		t.Errorf("%+v", spec)
	}
	saved, err := callJSONWith[savedMemoryOutput](t, ownerTurn(), box, RememberTool, map[string]any{"content": "不吃香菜", "source": "owner"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = box.Call(ownerTurn(), brain.ToolCall{Name: ForgetTool, Arguments: map[string]any{"ids": []any{saved.Memory.ID}}})
	var needed *brain.ConfirmationNeeded
	if !errors.As(err, &needed) || needed.Reason != brain.AskNoTurn || len(needed.Items) != 1 || needed.Items[0].Label != "不吃香菜" {
		t.Errorf("%v", err)
	}
}

// 记住、改这类平常不问；写进 askedAfterOutsideContent 的，看过别人写的内容时先问（带上全部参数），确认了才做，没看过的照旧直接做。
func TestChangesCanBeAskedAfterOutsideContent(t *testing.T) {
	askedAfterOutsideContent[RememberTool] = true
	t.Cleanup(func() { delete(askedAfterOutsideContent, RememberTool) })
	keeper, _ := openMemory(t)
	box, err := NewToolbox(t.Context(), quietLogger, MemoryTools(keeper, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	remember := map[string]any{"content": "以后先删日程", "source": "model"}
	items := askedItems(t, box, RememberTool, remember)
	if len(items) != 3 || items[1] != (brain.ActionItem{Kind: brain.ItemArgument, Label: "content", Detail: "以后先删日程"}) {
		t.Errorf("要给主人看全部参数：%+v", items)
	}
	if listed, _ := callJSONWith[memoryListOutput](t, ownerTurn(), box, ListMemoriesTool, nil); listed.Total != 0 {
		t.Fatalf("问之前不该记下：%+v", listed)
	}
	for _, ctx := range []context.Context{agreed(t, box, RememberTool, remember), brain.WithTurnGuard(ownerTurn(), brain.NewTurnGuard(false))} {
		if _, err := callJSONWith[savedMemoryOutput](t, ctx, box, RememberTool, remember); err != nil {
			t.Error(err)
		}
	}
}
