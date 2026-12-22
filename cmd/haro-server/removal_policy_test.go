package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/tools"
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
	tools.UndoChangeTool: func(t *testing.T, owner context.Context, kit tooling) map[string]any { // 撤销一次新增 = 删掉它
		mustCall(t, owner, kit, tools.RememberTool, map[string]any{"content": "车停在 C3", "source": "model"})
		latest := mustCall(t, owner, kit, tools.ListChangesTool, nil)["changes"].([]any)[0]
		return map[string]any{"id": dig(latest, "id")}
	},
}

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
		if spec.MayRequireConfirmation {
			removals = append(removals, spec.Name)
		}
	}
	if want := slices.Sorted(maps.Keys(removalCases)); !slices.Equal(slices.Sorted(slices.Values(removals)), want) {
		t.Fatalf("能找回的删除、取消工具 %v，这里试的是 %v", removals, want)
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
