package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/todos"
)

// 按编号只看一条（主人在那一条的页面上点「问 haro」）：看得到它现在的样子和编号；删了的、别人的都说没有，不再试。
func TestLookAtOneItem(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.Local)
	calendarBox, events := newCalendarBoxWithService(t, now)
	todoBox, kept := newTodoBox(t, func() time.Time { return now })
	expenseBox, books := newExpenseBox(t)
	saved, err := events.Add(t.Context(), "主人", calendar.Input{Title: "看牙医", Notes: "带医保卡", Start: now.Add(time.Hour), End: now.Add(2 * time.Hour), Rule: "FREQ=WEEKLY"})
	if err != nil {
		t.Fatal(err)
	}
	todo, err := kept.Add(t.Context(), "主人", todos.Input{Title: "交电费"})
	if err != nil {
		t.Fatal(err)
	}
	at := now
	expense, err := books.Create(t.Context(), "主人", expenses.Draft{Merchant: "甲店", SpentAt: &at, Currency: "JPY", Total: "1200"})
	if err != nil {
		t.Fatal(err)
	}
	next := now.Add(7*24*time.Hour + time.Hour)
	stranger := brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), "别人"), true)
	for name, test := range map[string]struct {
		box       *Toolbox
		tool      string
		arguments map[string]any
		want      []string
		remove    func() error
	}{
		"日程": {calendarBox, ListCalendarTool, map[string]any{"id": saved.Event.ID, "at": next.Format(time.RFC3339)}, []string{saved.Event.ID, "看牙医", "带医保卡", next.Format("2006-01-02T15:04:05")},
			func() error {
				return events.Delete(t.Context(), "主人", saved.Event.ID, calendar.Scope{Kind: calendar.ScopeAll})
			}},
		"要办的": {todoBox, ListTodosTool, map[string]any{"id": todo.ID}, []string{"交电费", `"id":1`}, func() error { _, err := kept.Delete(t.Context(), "主人", todo.ID); return err }},
		"账":   {expenseBox, FindExpensesTool, map[string]any{"id": expense.ID}, []string{expense.ID, "甲店", "1200"}, func() error { return books.Delete(t.Context(), "主人", expense.ID) }},
	} {
		look := func(ctx context.Context) (string, error) {
			return test.box.Call(ctx, brain.ToolCall{Name: test.tool, Arguments: test.arguments})
		}
		text, err := look(ownerTurn())
		for _, want := range test.want {
			if err != nil || !strings.Contains(text, want) {
				t.Errorf("%s：没有 %q：%s %v", name, want, text, err)
			}
		}
		if text, err := look(stranger); !errors.Is(err, brain.ErrNoRetry) || strings.Contains(text, test.want[1]) {
			t.Errorf("%s，别人的：%s %v", name, text, err)
		}
		if err := test.remove(); err != nil {
			t.Fatal(err)
		}
		if _, err := look(ownerTurn()); !errors.Is(err, brain.ErrNoRetry) || !strings.Contains(err.Error(), "照实告诉主人") {
			t.Errorf("%s，删了以后：%v", name, err)
		}
	}
}
