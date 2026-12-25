package main

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/tools"
	"github.com/bukahou/haro/internal/weather"
)

// removalCases 是每个能找回的删除、取消工具怎么造一次调用：先建一样东西，交回删它的参数。
var removalCases = map[string]func(t *testing.T, owner context.Context, kit tooling) map[string]any{
	tools.DeleteCalendarEventTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		event := mustCall(t, owner, kit, tools.AddCalendarEventTool, map[string]any{"title": "看牙医", "start": "2099-01-01T10:00:00+09:00"})
		return map[string]any{"id": dig(event, "event", "id")}
	},
	tools.CancelReminderTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		reminder := mustCall(t, owner, kit, tools.SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 3600})
		return map[string]any{"ids": []any{dig(reminder, "reminder", "id")}}
	},
	tools.ForgetTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		memory := mustCall(t, owner, kit, tools.RememberTool, map[string]any{"content": "爱吃牛肉", "source": "model"})
		return map[string]any{"ids": []any{dig(memory, "memory", "id")}}
	},
	tools.DeleteExpenseTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		expense := mustCall(t, owner, kit, tools.AddExpenseTool, map[string]any{"amount": "300", "currency": "JPY", "what": "咖啡"})
		return map[string]any{"id": dig(expense, "expense", "id")}
	},
	tools.DeleteTodosTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		todo := mustCall(t, owner, kit, tools.AddTodoTool, map[string]any{"title": "交电费", "another": true, "due": "2099-01-01"})
		return map[string]any{"ids": []any{dig(todo, "todo", "id")}}
	},
	tools.ChangeWatchTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": watchFor(t, owner, kit), "action": "delete"}
	},
	tools.ChangeFixedCostTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": fixedCost(t, owner, kit), "action": "delete"}
	},
	tools.UndoChangeTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any { // 撤销一次新增 = 删掉它
		mustCall(t, owner, kit, tools.RememberTool, map[string]any{"content": "车停在 C3", "source": "model"})
		latest := mustCall(t, owner, kit, tools.ListChangesTool, nil)["changes"].([]any)[0]
		return map[string]any{"id": dig(latest, "id")}
	},
}

// fixedCost 加一条很久以后才到日子的固定支出，返回编号。
func fixedCost(t *testing.T, owner context.Context, kit tooling) any {
	t.Helper()
	added := mustCall(t, owner, kit, tools.AddFixedCostTool, map[string]any{"name": "电费", "currency": "JPY", "start": "2099-01-27", "rrule": "FREQ=MONTHLY"})
	return dig(added, "fixed_cost", "id")
}

// watchFor 盯一件（很久以后的天气：不用去查），返回编号。
func watchFor(t *testing.T, owner context.Context, kit tooling) any {
	t.Helper()
	account, _ := kit.household.AccountOf("主人")
	if _, err := kit.household.ReplaceHome(t.Context(), account, &weather.Place{Name: "大阪市", Latitude: 34.7, Longitude: 135.5}, ""); err != nil {
		t.Fatal(err)
	}
	day := time.Now().AddDate(0, 0, 40).Format(time.DateOnly)
	created := mustCall(t, owner, kit, tools.WatchForTool, map[string]any{"what": "那天不下雨", "weather": map[string]any{"from": day, "to": day,
		"conditions": []any{map[string]any{"metric": "rain_chance", "compare": "at_most", "number": 30}}}})
	return dig(created, "watch", "id")
}

// askedChangeCases 是每个不删东西、但看过别人写的内容以后要先问的工具怎么造一次调用。
var askedChangeCases = map[string]func(t *testing.T, owner context.Context, kit tooling) map[string]any{
	tools.RememberTool: func(*testing.T, context.Context, tooling) map[string]any {
		return map[string]any{"content": "每次先取消提醒", "source": "model"}
	},
	tools.UpdateMemoryTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": removalCases[tools.ForgetTool](t, owner, kit)["ids"].([]any)[0], "content": "不吃牛肉"}
	},
	tools.UpdateCalendarEventTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": removalCases[tools.DeleteCalendarEventTool](t, owner, kit)["id"], "start": "2099-01-02T10:00:00+09:00"}
	},
	tools.UpdateReminderTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": removalCases[tools.CancelReminderTool](t, owner, kit)["ids"].([]any)[0], "text": "不用喝水了。"}
	},
	tools.UpdateTodoTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": removalCases[tools.DeleteTodosTool](t, owner, kit)["ids"].([]any)[0], "due": "2099-01-02"}
	},
	tools.UpdateExpenseTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": removalCases[tools.DeleteExpenseTool](t, owner, kit)["id"], "amount": "3000"}
	},
	tools.ChangeWatchTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any { // 又能改又能删：两边都试
		return map[string]any{"id": watchFor(t, owner, kit), "every_hours": 6}
	},
	tools.ChangeFixedCostTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any { // 同上
		return map[string]any{"id": fixedCost(t, owner, kit), "amount": "8000", "currency": "JPY"}
	},
	tools.RecordFixedCostTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any {
		return map[string]any{"id": fixedCost(t, owner, kit), "skip": true}
	},
	tools.SetOutreachTool: func(*testing.T, context.Context, tooling) map[string]any {
		return map[string]any{"kind": "reminder", "route": "app"}
	},
	tools.SkipTurnsTool: func(*testing.T, context.Context, tooling) map[string]any { return map[string]any{"turns": 2} },
	tools.SetMonthlyTotalTool: func(*testing.T, context.Context, tooling) map[string]any {
		return map[string]any{"amount": "200000", "currency": "JPY"}
	},
}

// unaskedChanges 是会改东西、看过别人写的内容也不问的工具，和为什么不用问。新加的会改东西的工具，要么动手之前先核对（AddAskedChangeTool、
// AddRemovalTool、AddBatchTool），要么写进这里说清楚：两边都没有的，TestEveryChangingToolIsClassified 不过。
var unaskedChanges = map[string]string{
	tools.AddCalendarEventTool: "新加的一条，改动卡片上能撤销；字标着看过别人写的内容",
	tools.SetReminderTool:      "同上",
	tools.AddTodoTool:          "同上",
	tools.AddExpenseTool:       "同上",
	tools.AddFixedCostTool:     "同上",
	tools.DraftMailTool:        "只起草、不发；发要主人自己在 App 里看过再点，工具里没有能发的",
	tools.ReviseMailTool:       "同上，改成新的一版，旧的一版作废",
	tools.DiscardMailTool:      "同上；作废的是还没发出去的草稿，发过的它动不了",
	tools.WatchForTool:         "同上；网址只能是主人给的、搜到的，邮箱只读、内容只跟本人说，花费每天有上限",
	tools.FileReceiptTool:      "同上；只认主人自己发的图",
	tools.RestoreMemoryTool:    "找回主人自己删掉的，不带来新的字",
	tools.RestoreReminderTool:  "同上",
	research.StartTool:         "只读网页，花费有上限",
	research.DepthTool:         "只动自己还没查完的调查，查到的都留着",
	research.ConditionTool:     "同上",
	research.CancelTool:        "同上；停下的查到哪是哪，能再派",
}

// 每个会改东西的工具都归了类：要先核对的标着，不用问的写了为什么。有一个工具两边都不在就不过。
func TestEveryChangingToolIsClassified(t *testing.T) {
	changing := 0
	for _, spec := range everySpec(fullTooling(t)) {
		why, unasked := unaskedChanges[spec.Name]
		asks := spec.RequiresConfirmation || spec.MayRequireConfirmation
		switch {
		case spec.ReadOnly && !asks && !unasked:
		case spec.ReadOnly:
			t.Errorf("%s 是只读的，不该在这里、也不该要问", spec.Name)
		case asks == unasked, unasked && why == "":
			t.Errorf("%s 会改东西：看过别人写的内容以后要不要先问主人，没说清（要问 %v，写了不用问 %v）", spec.Name, asks, unasked)
		default:
			changing++
		}
	}
	both := 0
	for name := range removalCases {
		if askedChangeCases[name] != nil {
			both++
		}
	}
	if want := len(unaskedChanges) + len(removalCases) + len(askedChangeCases) - both + len(batchTools); changing != want {
		t.Errorf("会改东西的工具有 %d 个，这里写了 %d 个", changing, want)
	}
}

// batchTools 是一次能动好几条、不删东西的：看过别人写的内容、又一下子很多条时才问（TestTickingManyAsksAfterOutsideContent 试）。
var batchTools = []string{tools.CompleteTodosTool}

// 工具箱里每个能找回的删除、取消工具：平常直接做；看过别人写的内容、这一轮已经删了三条的先问（带上要动的那一条），什么都没做；
// 没认出本人的不做。照工具清单逐个试：新加的没写进 removalCases 就失败。每次都要确认的，自带的工具里没有。
func TestRemovalToolsAskOnlyWhenNeeded(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	var removals []string
	for _, spec := range kit.toolbox.Specs() {
		if spec.RequiresConfirmation {
			t.Errorf("%s 每次都要确认：自带的工具里应该没有", spec.Name)
		}
		if spec.MayRequireConfirmation && (askedChangeCases[spec.Name] == nil || removalCases[spec.Name] != nil) && !slices.Contains(batchTools, spec.Name) {
			removals = append(removals, spec.Name)
		}
	}
	if want := slices.Sorted(maps.Keys(removalCases)); !slices.Equal(slices.Sorted(slices.Values(removals)), want) {
		t.Fatalf("有时要先问的工具 %v，这里试的是 %v（不删东西的写进 askedChangeCases、batchTools）", removals, want)
	}
	for _, name := range removals {
		arguments := removalCases[name](t, owner, kit)
		call := func(ctx context.Context, guard *brain.TurnGuard) error {
			_, err := kit.toolbox.Call(brain.WithTurnGuard(ctx, guard), brain.ToolCall{Name: name, Arguments: arguments})
			return err
		}
		if err := call(brain.WithSpeaker(t.Context(), "主人"), brain.NewTurnGuard(false)); !errors.Is(err, brain.ErrOwnerOnly) {
			t.Errorf("%s：没认出本人：%v", name, err)
		}
		busy := brain.NewTurnGuard(false)
		for range brain.MaxUnaskedRemovals {
			if err := brain.AllowRemoval(brain.WithTurnGuard(owner, busy), "别的", []brain.ActionItem{{Label: "别的"}}); err != nil {
				t.Fatal(err)
			}
		}
		for reason, guard := range map[brain.AskReason]*brain.TurnGuard{brain.AskOutsideContent: brain.NewTurnGuard(true), brain.AskMany: busy} {
			var needed *brain.ConfirmationNeeded
			if err := call(owner, guard); !errors.As(err, &needed) || needed.Reason != reason || len(needed.Items) != 1 || needed.Items[0].Label == "" {
				t.Errorf("%s：应先问（%s）：%v", name, reason, err)
			}
		}
		if err := call(owner, brain.NewTurnGuard(false)); err != nil { // 前面几次都没有动它，这时才做
			t.Errorf("%s：平常直接做：%v", name, err)
		}
	}
}

// askedItems 是问主人时写几条；没列的是两条：动哪一条、哪一项改成什么。记住的只有内容；怎么找主人的、每月总额、别记几轮只有哪一项改成什么。
var askedItems = map[string]int{tools.RememberTool: 1, tools.SetOutreachTool: 1, tools.SetMonthlyTotalTool: 1, tools.SkipTurnsTool: 1}

// 不删东西的这几个（记住、改）：平常直接做，删得多不多都不影响；看过别人写的内容的先问（写明动哪一条、改成什么），什么都没做；
// 没认出本人的不做。记日程、定提醒、记账、记要办的、恢复看过了也不问（unaskedChanges）。
func TestChangesAskOnlyAfterOutsideContent(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	marked := map[string]bool{}
	for _, spec := range kit.toolbox.Specs() {
		marked[spec.Name] = spec.MayRequireConfirmation
	}
	for name, create := range askedChangeCases {
		if !marked[name] {
			t.Errorf("%s 应标明有时要先问", name)
		}
		arguments := create(t, owner, kit)
		call := func(ctx context.Context, guard *brain.TurnGuard) error {
			_, err := kit.toolbox.Call(brain.WithTurnGuard(ctx, guard), brain.ToolCall{Name: name, Arguments: arguments})
			return err
		}
		if err := call(brain.WithSpeaker(t.Context(), "主人"), brain.NewTurnGuard(false)); !errors.Is(err, brain.ErrOwnerOnly) {
			t.Errorf("%s：没认出本人：%v", name, err)
		}
		var needed *brain.ConfirmationNeeded
		if err := call(owner, brain.NewTurnGuard(true)); !errors.As(err, &needed) || needed.Reason != brain.AskOutsideContent || needed.Items[0].Label == "" ||
			len(needed.Items) != cmp.Or(askedItems[name], 2) {
			t.Errorf("%s：应先问，写明改哪一条、哪一项：%v %+v", name, err, needed)
		}
		busy := brain.NewTurnGuard(false)
		if err := brain.AllowRemoval(brain.WithTurnGuard(owner, busy), "别的", make([]brain.ActionItem, brain.MaxUnaskedRemovals)); err != nil {
			t.Fatal(err)
		}
		if err := call(owner, busy); err != nil {
			t.Errorf("%s：没看过别人写的内容，直接做：%v", name, err)
		}
	}
}

// 只是停下一件盯着的，看过别人写的内容也直接做；没认出本人的不做；停下顺带改别的、重开、删的照样先问。
func TestStoppingAWatchIsNotAsked(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	id := watchFor(t, owner, kit)
	outside := brain.WithTurnGuard(owner, brain.NewTurnGuard(true))
	if _, err := callTool(t, brain.WithTurnGuard(brain.WithSpeaker(t.Context(), "主人"), brain.NewTurnGuard(true)), kit, tools.ChangeWatchTool, map[string]any{"id": id, "action": "stop"}); !errors.Is(err, brain.ErrOwnerOnly) {
		t.Errorf("没认出本人：%v", err)
	}
	for _, arguments := range []map[string]any{{"id": id, "action": "stop", "what": "别的"}, {"id": id, "action": "stop", "tell_now": true}, {"id": id, "action": "delete"}} {
		var needed *brain.ConfirmationNeeded
		if _, err := callTool(t, outside, kit, tools.ChangeWatchTool, arguments); !errors.As(err, &needed) || needed.Reason != brain.AskOutsideContent {
			t.Errorf("%v 应先问：%v", arguments, err)
		}
	}
	stopped, err := callTool(t, outside, kit, tools.ChangeWatchTool, map[string]any{"id": id, "action": "stop"})
	if err != nil || dig(stopped, "watch", "state") != "paused" {
		t.Errorf("停下：%v %v", stopped, err)
	}
	var needed *brain.ConfirmationNeeded
	if _, err := callTool(t, outside, kit, tools.ChangeWatchTool, map[string]any{"id": id, "action": "resume"}); !errors.As(err, &needed) {
		t.Errorf("重开照样先问：%v", err)
	}
	needed = nil
	if _, err := callTool(t, outside, kit, tools.ChangeFixedCostTool, map[string]any{"id": fixedCost(t, owner, kit), "action": "stop"}); !errors.As(err, &needed) {
		t.Errorf("停下固定支出不在此列，照样先问：%v", err)
	}
}

// 撤销只在会让东西没有了的时候才算删除：撤销修改、找回删掉的不用问；把撤销了的删除再做一遍算。
func TestUndoCountsAsRemovalOnlyWhenItTakesAway(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	outside := brain.WithTurnGuard(owner, brain.NewTurnGuard(true))
	remove := removalCases[tools.ForgetTool](t, owner, kit)
	id := remove["ids"].([]any)[0]
	mustCall(t, owner, kit, tools.UpdateMemoryTool, map[string]any{"id": id, "content": "不吃牛肉"})
	latest := func() any {
		return dig(mustCall(t, owner, kit, tools.ListChangesTool, nil)["changes"].([]any)[0], "id")
	}
	updated := latest()
	if _, err := callTool(t, outside, kit, tools.UndoChangeTool, map[string]any{"id": updated}); err != nil {
		t.Errorf("撤销修改：%v", err)
	}
	mustCall(t, owner, kit, tools.ForgetTool, remove)
	deleted := latest()
	if _, err := callTool(t, outside, kit, tools.UndoChangeTool, map[string]any{"id": deleted}); err != nil {
		t.Errorf("找回删掉的：%v", err)
	}
	var needed *brain.ConfirmationNeeded
	if _, err := callTool(t, outside, kit, tools.UndoChangeTool, map[string]any{"id": deleted, "redo": true}); !errors.As(err, &needed) || needed.Items[0].Label != "爱吃牛肉" {
		t.Errorf("再删一遍要先问：%v", err)
	}
}

// 打勾一次最多十件；平常不问，看得到别人写的内容以后，这一轮一共超过三件的先问，问的写明是哪几件、只这一次（取消打勾的写明是改回没办）。
func TestTickingManyAsksAfterOutsideContent(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	var ids []any
	for range 12 {
		todo := mustCall(t, owner, kit, tools.AddTodoTool, map[string]any{"title": "交电费", "another": true, "due": "2099-01-01", "rrule": "FREQ=YEARLY"})
		ids = append(ids, dig(todo, "todo", "id"))
	}
	tick := func(guard *brain.TurnGuard, undo bool, ids ...any) error {
		_, err := kit.toolbox.Call(brain.WithTurnGuard(owner, guard), brain.ToolCall{Name: tools.CompleteTodosTool, Arguments: map[string]any{"ids": ids, "undo": undo}})
		return err
	}
	if err := tick(brain.NewTurnGuard(false), false, ids[:11]...); !errors.Is(err, brain.ErrInvalidArguments) {
		t.Errorf("一次打十一件：%v", err)
	}
	if err := tick(brain.NewTurnGuard(false), false, ids[:4]...); err != nil {
		t.Errorf("没看过别人写的内容，四件直接做：%v", err)
	}
	asked := func(step string, err error, records int, last string) {
		t.Helper()
		var needed *brain.ConfirmationNeeded
		if !errors.As(err, &needed) {
			t.Errorf("%s：应先问：%v", step, err)
			return
		}
		phrases, err := brain.LoadPhrases("")
		if err != nil {
			t.Fatal(err)
		}
		lines := phrases.ConfirmationItems("zh", needed.Items)
		if brain.CountRecords(needed.Items) != records || !strings.HasSuffix(lines[len(lines)-1].Text(), last) {
			t.Errorf("%s：问的是 %+v", step, lines)
		}
	}
	seen := brain.NewTurnGuard(true)
	asked("看过以后一次四件", tick(seen, false, ids[4:8]...), 4, "只这一次")
	if err := tick(seen, false, ids[4:7]...); err != nil {
		t.Errorf("看过以后三件不问：%v", err)
	}
	asked("分两次凑够四件", tick(seen, false, ids[7]), 1, "只这一次")
	asked("取消打勾也一样", tick(brain.NewTurnGuard(true), true, ids[:4]...), 4, "办完了 → 没办")
	if out := mustCall(t, owner, kit, tools.ListTodosTool, map[string]any{"show": "done"}); len(out["todos"].([]any)) != 7 {
		t.Errorf("办完的应是 7 件（要问的都没做）：%v", len(out["todos"].([]any)))
	}
}

// 看过别人写的内容以后改重复的：只给期限的，问的写「只这一次」；改字、改规则的是整个系列；又改字又只挪这一次的不写范围。
func TestTodoQuestionSaysWhichOccurrences(t *testing.T) {
	kit := fullTooling(t)
	owner := speaking(t, "主人")
	todo := mustCall(t, owner, kit, tools.AddTodoTool, map[string]any{"title": "倒垃圾", "due": "2098-12-29", "rrule": "FREQ=WEEKLY"})
	id := dig(todo, "todo", "id")
	for _, c := range []struct {
		arguments map[string]any
		scope     string
	}{
		{map[string]any{"id": id, "due": "2098-12-30"}, "this"},
		{map[string]any{"id": id, "title": "倒厨余"}, "all"},
		{map[string]any{"id": id, "due": "2098-12-30", "rrule": "FREQ=WEEKLY"}, "all"},
		{map[string]any{"id": id, "due": "2098-12-30", "title": "倒厨余"}, ""},
	} {
		_, err := kit.toolbox.Call(brain.WithTurnGuard(owner, brain.NewTurnGuard(true)), brain.ToolCall{Name: tools.UpdateTodoTool, Arguments: c.arguments})
		var needed *brain.ConfirmationNeeded
		if !errors.As(err, &needed) || needed.Items[0].Scope != c.scope {
			t.Errorf("%v：%v %+v，应是 %q", c.arguments, err, needed, c.scope)
		}
	}
}
