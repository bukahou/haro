package tools

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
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
	box, err := NewToolbox(t.Context(), quietLogger, MemoryTools(keeper, nil, time.UTC, quietLogger))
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
	_, err = box.Call(brain.WithTurnGuard(ownerTurn(), nil), brain.ToolCall{Name: ForgetTool, Arguments: map[string]any{"ids": []any{saved.Memory.ID}}})
	var needed *brain.ConfirmationNeeded
	if !errors.As(err, &needed) || needed.Reason != brain.AskNoTurn || len(needed.Items) != 1 || needed.Items[0].Label != "不吃香菜" {
		t.Errorf("%v", err)
	}
}

// 记住、改这类平常不问，看过别人写的内容时先问：给主人看的是动哪一条、每一项改成什么。确认了才做；问过以后那一条在别处改了，再问一次。
func TestChangesAreAskedAfterOutsideContent(t *testing.T) {
	keeper, _ := openMemory(t)
	box, err := NewToolbox(t.Context(), quietLogger, MemoryTools(keeper, nil, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	words := func(items []brain.ActionItem) (lines []string) {
		phrases, err := brain.LoadPhrases("")
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range phrases.ConfirmationItems("zh", items) {
			lines = append(lines, item.Text())
		}
		return lines
	}
	remember := map[string]any{"content": "以后先删日程", "source": "model", "carry": "essential"}
	if got := words(askedItems(t, box, RememberTool, remember)); !slices.Equal(got, []string{"以后先删日程", "什么时候想起： → 永远带着"}) {
		t.Errorf("要给主人看记什么：%q", got)
	}
	if listed, _ := callJSONWith[memoryListOutput](t, ownerTurn(), box, ListMemoriesTool, nil); listed.Total != 0 {
		t.Fatalf("问之前不该记下：%+v", listed)
	}
	saved, err := callJSONWith[savedMemoryOutput](t, agreed(t, box, RememberTool, remember), box, RememberTool, remember)
	if err != nil {
		t.Fatal(err)
	}
	update := map[string]any{"id": saved.Memory.ID, "content": "以后先问我"}
	if got := words(askedItems(t, box, UpdateMemoryTool, update)); !slices.Equal(got, []string{"以后先删日程", "内容：以后先删日程 → 以后先问我"}) {
		t.Errorf("要给主人看改哪一条、改成什么：%q", got)
	}
	confirmed := agreed(t, box, UpdateMemoryTool, update)
	usual := brain.WithTurnGuard(ownerTurn(), brain.NewTurnGuard(false))
	if _, err := callJSONWith[savedMemoryOutput](t, usual, box, UpdateMemoryTool, map[string]any{"id": saved.Memory.ID, "content": "别处改过"}); err != nil {
		t.Errorf("没看过别人写的内容，照旧直接改：%v", err)
	}
	var needed *brain.ConfirmationNeeded
	if _, err := box.Call(confirmed, brain.ToolCall{Name: UpdateMemoryTool, Arguments: update}); !errors.As(err, &needed) || needed.Reason != brain.AskChanged {
		t.Errorf("问过以后变了：%v", err)
	}
	if _, err := box.Call(agreed(t, box, UpdateMemoryTool, update), brain.ToolCall{Name: UpdateMemoryTool, Arguments: update}); err != nil {
		t.Error(err)
	}
}

// 工具做的每次改动各出一张卡片：一次忘两条是两张；什么都没变、只读的没有；定提醒没挂上又撤干净的，两次都不算。
func TestToolChangesBecomeCards(t *testing.T) {
	box, _ := newCalendarBoxWithService(t, time.Date(2026, 11, 29, 23, 0, 0, 0, time.FixedZone("JST", 9*3600)))
	keeper, _ := openMemory(t)
	memories, err := NewToolbox(t.Context(), quietLogger, MemoryTools(keeper, nil, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer memories.Close()
	var cards []string
	cardsOf := func(box *Toolbox, tool string, arguments map[string]any) []string {
		t.Helper()
		cards = nil
		ctx := brain.CollectCards(ownerTurn(), func(card brain.Card) { cards = append(cards, card.Change.Kind+" "+card.Change.Action) })
		if _, err := box.Call(ctx, brain.ToolCall{Name: tool, Arguments: arguments}); err != nil {
			t.Fatal(err)
		}
		return cards
	}
	for _, content := range []string{"不吃香菜", "车停在 C3"} {
		if got := cardsOf(memories, RememberTool, map[string]any{"content": content, "source": "owner"}); !slices.Equal(got, []string{"memory created"}) {
			t.Errorf("%v", got)
		}
	}
	if got := cardsOf(memories, UpdateMemoryTool, map[string]any{"id": 1, "content": "不吃香菜"}); len(got) != 0 {
		t.Errorf("没有变化：%v", got)
	}
	if got := cardsOf(memories, ForgetTool, map[string]any{"ids": []any{1, 2}}); !slices.Equal(got, []string{"memory deleted", "memory deleted"}) {
		t.Errorf("%v", got)
	}
	if got := cardsOf(box, SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 600}); !slices.Equal(got, []string{"reminder created"}) {
		t.Errorf("%v", got)
	}
	if got := cardsOf(box, ListRemindersTool, nil); len(got) != 0 {
		t.Errorf("%v", got)
	}
	made := &changesMade{}
	made.add(changes.Change{ID: "a"})
	made.add(changes.Change{ID: "b"})
	made.add(changes.Change{ID: "c", Undoes: "a"})
	made.add(changes.Change{ID: "d", Undoes: "以前的"})
	if len(made.list) != 2 || made.list[0].ID != "b" || made.list[1].ID != "d" {
		t.Errorf("%+v", made.list)
	}
}

// 响过了的提醒在清单里没有，取消也算没有这个编号：不管看没看过别人写的内容，都不会悄悄删掉那条已经过去的日程。
func TestRungReminderCannotBeCancelled(t *testing.T) {
	for name, outside := range map[string]bool{"平常": false, "看过别人写的内容": true} {
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		box, service, store := newCalendarBoxOn(t, time.UTC, func() time.Time { return now })
		set, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 600})
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(11 * time.Minute)
		stored, err := store.Get(t.Context(), "主人", set.Reminder.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Spoken(t.Context(), stored.ID, stored.NextAt, now, time.Time{}); err != nil {
			t.Fatal(err)
		}
		out, err := callJSONWith[cancelRemindersOutput](t, brain.WithTurnGuard(ownerTurn(), brain.NewTurnGuard(outside)), box, CancelReminderTool,
			map[string]any{"ids": []any{stored.ID}})
		if err != nil || len(out.Cancelled) != 0 || !slices.Equal(out.NotFound, []int64{stored.ID}) {
			t.Errorf("%s：%+v %v", name, out, err)
		}
		if left, err := service.Occurrences(t.Context(), "主人", now.Add(-time.Hour), now); err != nil || len(left) != 1 {
			t.Errorf("%s：那条日程应还在：%v %v", name, left, err)
		}
	}
}

// 只来问要动哪几条的（App 里的「再来一次」）：有时才问的工具，不管有没有找到、这一轮平常会不会直接做，都不执行。
func TestAskingNeverDoesIt(t *testing.T) {
	var done []string
	register := func(server *mcp.Server) {
		describe := func(_ context.Context, in struct{ Label string }) ([]brain.ActionItem, error) {
			if in.Label == "" { // 没找到
				return nil, nil
			}
			return []brain.ActionItem{{Label: in.Label}}, nil
		}
		run := func(name string) func(context.Context, struct{ Label string }) (struct{}, error) {
			return func(context.Context, struct{ Label string }) (struct{}, error) {
				done = append(done, name)
				return struct{}{}, nil
			}
		}
		AddRemovalTool(server, &mcp.Tool{Name: "remove"}, describe, run("remove"))
		AddAskedChangeTool(server, &mcp.Tool{Name: "change"}, describe, run("change"))
	}
	box, err := NewToolbox(t.Context(), quietLogger, register)
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	for _, tool := range []string{"remove", "change"} {
		for _, label := range []string{"", "看牙医"} {
			var needed *brain.ConfirmationNeeded
			_, err := box.Call(brain.WithAskOnly(ownerTurn()), brain.ToolCall{Name: tool, Arguments: map[string]any{"Label": label}})
			if asked := errors.As(err, &needed); err == nil || asked != (label != "") || asked && needed.Items[0].Label != label {
				t.Errorf("%s「%s」：%v", tool, label, err)
			}
		}
		if len(done) != 0 {
			t.Fatalf("只来问的，却做了：%v", done)
		}
		if _, err := box.Call(ownerTurn(), brain.ToolCall{Name: tool, Arguments: map[string]any{"Label": "看牙医"}}); err != nil || len(done) != 1 {
			t.Errorf("对照：平常直接做：%v %v", err, done)
		}
		done = nil
	}
}
