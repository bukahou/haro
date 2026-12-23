package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/tools"
)

// speaking 是 person（声纹认出的本人）在说话的一轮。
func speaking(t *testing.T, person string) context.Context {
	return brain.WithTurnGuard(brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), person), true), brain.NewTurnGuard(false))
}

// callTool 调一个工具，结果解成 JSON。
func callTool(t *testing.T, ctx context.Context, kit tooling, name string, arguments map[string]any) (map[string]any, error) {
	t.Helper()
	text, err := kit.toolbox.Call(ctx, brain.ToolCall{Name: name, Arguments: arguments})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s 的结果 %q：%v", name, text, err)
	}
	return out, nil
}

// mustCall 调一个工具；它说要先问主人时，照要动的几条点头再调一次。
func mustCall(t *testing.T, ctx context.Context, kit tooling, name string, arguments map[string]any) map[string]any {
	t.Helper()
	out, err := callTool(t, ctx, kit, name, arguments)
	var needed *brain.ConfirmationNeeded
	if errors.As(err, &needed) {
		out, err = callTool(t, brain.WithConfirmation(ctx, brain.Confirmation{ActionID: "act_1", Tool: name, Person: brain.SpeakerFrom(ctx),
			Items: needed.Items}), kit, name, arguments)
	}
	if err != nil {
		t.Fatalf("%s：%v", name, err)
	}
	return out
}

// dig 顺着键往里取。
func dig(value any, keys ...string) any {
	for _, key := range keys {
		object, _ := value.(map[string]any)
		value = object[key]
	}
	return value
}

// localClock 是这一刻在跑测试的机器上的钟点（工具按服务端的时区写时间，CI 是 UTC）。
func localClock(t *testing.T, at string) string {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Local().Format(time.TimeOnly)
}

// 按服务端的装配：日程、提醒、记忆、账目的改动合在一起列（新的在前），按编号撤销、再找回；撤不了的说明原因；别人看不到、撤不了。
func TestChangeToolsAcrossModules(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	mustCall(t, owner, kit, tools.RememberTool, map[string]any{"content": "不吃香菜", "source": "model", "carry": "essential"})
	mustCall(t, owner, kit, tools.AddExpenseTool, map[string]any{"amount": "300", "currency": "JPY", "what": "咖啡", "merchant": "全家"})
	mustCall(t, owner, kit, tools.SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 3600})
	event := mustCall(t, owner, kit, tools.AddCalendarEventTool, map[string]any{"title": "例会", "start": "2099-01-01T10:00:00+09:00", "rrule": "FREQ=WEEKLY"})
	id := dig(event, "event", "id")
	mustCall(t, owner, kit, tools.UpdateCalendarEventTool, map[string]any{"id": id, "scope": "this", "at": "2099-01-08T10:00:00+09:00", "start": "2099-01-08T16:00:00+09:00"})

	list := mustCall(t, owner, kit, tools.ListChangesTool, nil)["changes"].([]any)
	if len(list) != 5 {
		t.Fatalf("应有 5 次改动：%v", list)
	}
	for i, want := range []struct {
		kind, action  string
		before, after string // 各取一项看看
	}{{"event", "updated", localClock(t, "2099-01-08T10:00:00+09:00"), localClock(t, "2099-01-08T16:00:00+09:00")}, {"event", "created", "", "例会"}, {"reminder", "created", "", "该喝水了。"},
		{"expense", "created", "", "300 JPY"}, {"memory", "created", "", "不吃香菜"}} {
		before, _ := json.Marshal(dig(list[i], "before"))
		after, _ := json.Marshal(dig(list[i], "after"))
		if dig(list[i], "kind") != want.kind || dig(list[i], "action") != want.action || (dig(list[i], "can_undo") == true) != (i != 1) ||
			!strings.Contains(string(after), want.after) || (want.before == "") != (string(before) == "null") || !strings.Contains(string(before), want.before) {
			t.Errorf("第 %d 次应是 %+v：%v", i+1, want, list[i])
		}
	}
	if memory := mustCall(t, owner, kit, tools.ListChangesTool, map[string]any{"kind": "memory"})["changes"].([]any); len(memory) != 1 {
		t.Errorf("只看记忆：%v", memory)
	}
	if older := mustCall(t, owner, kit, tools.ListChangesTool, map[string]any{"before": dig(list[3], "id")})["changes"].([]any); len(older) != 1 {
		t.Errorf("往前翻：%v", older)
	}

	other := speaking(t, "老大")
	if theirs := mustCall(t, other, kit, tools.ListChangesTool, nil)["changes"].([]any); len(theirs) != 0 {
		t.Errorf("别人看不到：%v", theirs)
	}
	for _, i := range []int{0, 2, 3, 4} { // 每一类都撤一次、再找回来
		undo := map[string]any{"id": dig(list[i], "id")}
		if _, err := callTool(t, other, kit, tools.UndoChangeTool, undo); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("别人撤不了：%v", err)
		}
		if out := mustCall(t, owner, kit, tools.UndoChangeTool, undo); out["done"] != true || dig(out, "change", "state") != "undone" || dig(out, "change", "can_redo") != true {
			t.Errorf("撤销第 %d 次：%v", i+1, out)
		}
		if out := mustCall(t, owner, kit, tools.UndoChangeTool, undo); out["done"] != false || out["reason"] == "" {
			t.Errorf("撤过了要说明原因：%v", out)
		}
		undo["redo"] = true
		if out := mustCall(t, owner, kit, tools.UndoChangeTool, undo); out["done"] != true || dig(out, "change", "state") != "current" {
			t.Errorf("再找回来：%v", out)
		}
	}
	if out := mustCall(t, owner, kit, tools.UndoChangeTool, map[string]any{"id": dig(list[1], "id")}); out["done"] != false || out["reason"] == "" {
		t.Errorf("之后又改过的撤不了：%v", out)
	}
}

// 只删掉重复的某一次：改动里看得出删的是哪一次、找得回来；删掉的那条的样子也在。
func TestDeletedOccurrenceCanBeFoundAndRestored(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	id := dig(mustCall(t, owner, kit, tools.AddCalendarEventTool, map[string]any{"title": "例会", "start": "2099-01-01T10:00:00+09:00", "rrule": "FREQ=WEEKLY"}), "event", "id")
	mustCall(t, owner, kit, tools.DeleteCalendarEventTool, map[string]any{"id": id, "scope": "this", "at": "2099-01-08T10:00:00+09:00"})
	deleted := mustCall(t, owner, kit, tools.ListChangesTool, nil)["changes"].([]any)[0]
	if before, _ := dig(deleted, "before", "start").(string); !strings.Contains(before, "2099-01-0") || strings.Contains(before, "2099-01-01") || dig(deleted, "after") != nil {
		t.Errorf("删的是 8 号那次：%v", deleted)
	}
	mustCall(t, owner, kit, tools.UndoChangeTool, map[string]any{"id": dig(deleted, "id")})
	week := mustCall(t, owner, kit, tools.ListCalendarTool, map[string]any{"from": "2099-01-01T00:00:00+09:00", "to": "2099-01-09T00:00:00+09:00"})
	if entries := week["entries"].([]any); len(entries) != 2 {
		t.Errorf("找回来以后两次都在：%v", entries)
	}
}

// 只开天气时没有改动记录的工具；关掉语音记账、账目只给 App 用时，对话里看不到、撤不了账目的改动。
func TestChangeToolsFollowToolGroups(t *testing.T) {
	kit := toolingWith(t, func(s *config.ServerSettings) { s.ToolGroups = []string{config.ToolGroupMemory} })
	if kit.expenses == nil {
		t.Fatal("对照：记账是开着的")
	}
	owner := speaking(t, "主人")
	if _, err := callTool(t, owner, kit, tools.ListChangesTool, map[string]any{"kind": "expense"}); err != nil {
		t.Error(err)
	}
	if sources := kit.changeSources(config.ServerSettings{ToolGroups: []string{config.ToolGroupMemory}}); len(sources) != 1 {
		t.Errorf("只该有记忆：%d 块", len(sources))
	}
}

// 会改东西的工具，没认出是本人时都不做（同样的参数，认出本人时能做）。
func TestOnlyTheOwnerChangesThings(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	stranger := brain.WithSpeaker(t.Context(), "主人") // 声纹没认出来，沿用上一句的人
	event := dig(mustCall(t, owner, kit, tools.AddCalendarEventTool, map[string]any{"title": "看牙医", "start": "2099-01-01T10:00:00+09:00"}), "event", "id")
	reminder := dig(mustCall(t, owner, kit, tools.SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 3600}), "reminder", "id")
	memory := dig(mustCall(t, owner, kit, tools.RememberTool, map[string]any{"content": "爱吃牛肉", "source": "model"}), "memory", "id")
	change := dig(mustCall(t, owner, kit, tools.ListChangesTool, map[string]any{"kind": "event"})["changes"].([]any)[0], "id")
	for _, c := range []struct {
		tool      string
		arguments map[string]any
	}{
		{tools.UndoChangeTool, map[string]any{"id": change}},
		{tools.UndoChangeTool, map[string]any{"id": change, "redo": true}},
		{tools.UpdateCalendarEventTool, map[string]any{"id": event, "title": "看牙医（改期）"}},
		{tools.UpdateReminderTool, map[string]any{"id": reminder, "text": "该喝药了。"}},
		{tools.UpdateMemoryTool, map[string]any{"id": memory, "content": "不吃牛肉"}},
	} {
		if out, err := callTool(t, stranger, kit, c.tool, c.arguments); !errors.Is(err, brain.ErrOwnerOnly) {
			t.Errorf("%s：没认出本人也做了：%v %v", c.tool, out, err)
		}
		mustCall(t, owner, kit, c.tool, c.arguments) // 对照：本人能做
	}
}

// 工具箱里每个会改东西的工具都只听本人的：照工具清单逐个试，新加的自动算进来。只读的写在 readOnlyTools 里（把会改东西的
// 错标成只读，这里会失败）；对照：本人调同一个工具不会因为「没认出本人」被拒。
func TestEveryChangingToolListensOnlyToTheOwner(t *testing.T) {
	kit := fullTooling(t)
	readOnlyTools := []string{tools.ListCalendarTool, tools.ListRemindersTool, tools.ListTodosTool, tools.RecallTool, tools.ListMemoriesTool, tools.FindExpensesTool,
		tools.ListChangesTool, tools.ListWatchesTool, tools.ListFixedCostsTool, tools.WeatherTool, tools.WebSearchTool, tools.ReadWebPagesTool, research.StatusTool, tools.ShowMemoryTool}
	for label, ctx := range map[string]context.Context{
		"算不出声纹，沿用上一句的人": brain.WithSpeaker(t.Context(), "主人"),
		"全家共用":  brain.WithVoiceVerified(t.Context(), false),
		"不在会话里": t.Context(),
	} {
		changing := 0
		for _, spec := range kit.toolbox.Specs() {
			if spec.ReadOnly != slices.Contains(readOnlyTools, spec.Name) {
				t.Errorf("%s 标的只读是 %v：和这里列的不一样", spec.Name, spec.ReadOnly)
			}
			if spec.ReadOnly {
				continue
			}
			changing++
			if _, err := kit.toolbox.Call(ctx, brain.ToolCall{Name: spec.Name}); !errors.Is(err, brain.ErrOwnerOnly) {
				t.Errorf("%s：%s 没有因为没认出本人被拒：%v", label, spec.Name, err)
			}
			if _, err := kit.toolbox.Call(speaking(t, "主人"), brain.ToolCall{Name: spec.Name}); errors.Is(err, brain.ErrOwnerOnly) {
				t.Errorf("对照：本人调 %s 不该被拒", spec.Name)
			}
		}
		if changing < 15 {
			t.Fatalf("只查到 %d 个会改东西的工具：检查装置没生效", changing)
		}
	}
}

// 搬过来的一次记了好几条：列改动时写明一共几条；对话里撤销，等于一次去掉好几条，先把每一条都列给主人看；太多了的请他到 App 里撤。
func TestUndoingAnImportAsksAboutEveryNote(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	bring := func(id string, count int) map[string]any {
		t.Helper()
		var incoming []memory.Incoming
		for i := range count {
			incoming = append(incoming, memory.Incoming{Content: fmt.Sprintf("搬过来的第 %d 条", i+1), Carry: memory.CarryNone})
		}
		started, err := kit.memoryImports.StartImport(t.Context(), "主人", id, 1, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if err := kit.memoryImports.FinishImport(t.Context(), started); err != nil {
			t.Fatal(err)
		}
		if _, err := kit.memory.SaveImport(t.Context(), "主人", id, 0, incoming); err != nil {
			t.Fatal(err)
		}
		change := mustCall(t, owner, kit, tools.ListChangesTool, map[string]any{"kind": "memory"})["changes"].([]any)[0]
		if dig(change, "items") != float64(count) || dig(change, "after", "content") != "搬过来的第 1 条" {
			t.Errorf("列出来的：%v", change)
		}
		return map[string]any{"id": dig(change, "id")}
	}
	undo := bring("few", 6)
	_, err := callTool(t, owner, kit, tools.UndoChangeTool, undo)
	var needed *brain.ConfirmationNeeded
	if !errors.As(err, &needed) || len(needed.Items) != 6 || needed.Items[5].Label != "搬过来的第 6 条" {
		t.Fatalf("应先问、每条都列：%+v %v", needed, err)
	}
	if out := mustCall(t, owner, kit, tools.UndoChangeTool, undo); out["done"] != true {
		t.Errorf("点头以后一次撤掉：%v", out)
	}
	if left, err := kit.memory.All(t.Context(), "主人", 100); err != nil || len(left) != 0 {
		t.Errorf("还剩 %d 条：%v", len(left), err)
	}
	if _, err := callTool(t, owner, kit, tools.UndoChangeTool, bring("many", 40)); !errors.Is(err, brain.ErrInvalidArguments) || !strings.Contains(err.Error(), "最近的改动") {
		t.Errorf("太多了的请他到 App 里撤：%v", err)
	}
}
