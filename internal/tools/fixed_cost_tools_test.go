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
	"github.com/bukahou/haro/internal/expenses"
)

// 加、看、改、停、重开、删：结果照实写着多少、下一次哪天；填得不对的叫模型改，什么都没填的不当成改了；没有的编号说清。
func TestFixedCostTools(t *testing.T) {
	box, _ := newExpenseBox(t)
	today := time.Now().UTC()
	day := func(days int) string { return today.AddDate(0, 0, days).Format(time.DateOnly) }
	rent, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, AddFixedCostTool, map[string]any{"name": "房租", "amount": "80000", "start": day(5), "rrule": "FREQ=MONTHLY", "category": "housing"})
	if err != nil || rent.FixedCost.Amount != "80000 JPY" || rent.FixedCost.Next != day(5) || rent.FixedCost.Varies || rent.FixedCost.Category != "housing" {
		t.Fatalf("加：%+v %v", rent, err)
	}
	power, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, AddFixedCostTool, map[string]any{"name": "电费", "start": day(1), "rrule": "FREQ=MONTHLY"})
	if err != nil || !power.FixedCost.Varies || power.FixedCost.Amount != "" {
		t.Fatalf("每次不一样的：%+v %v", power, err)
	}
	if list, err := callJSONWith[listFixedCostsOutput](t, ownerTurn(), box, ListFixedCostsTool, nil); err != nil || len(list.FixedCosts) != 2 {
		t.Errorf("看：%+v %v", list, err)
	}
	id := rent.FixedCost.ID
	change := func(arguments map[string]any) fixedCostView {
		t.Helper()
		arguments["id"] = id
		changed, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, ChangeFixedCostTool, arguments)
		if err != nil {
			t.Fatalf("%v：%v", arguments, err)
		}
		return changed.FixedCost
	}
	if f := change(map[string]any{"amount": "85000"}); f.Amount != "85000 JPY" || f.Next != day(5) {
		t.Errorf("涨价：%+v", f)
	}
	if f := change(map[string]any{"action": "stop"}); f.State != "paused" || f.Next != "" {
		t.Errorf("停：%+v", f)
	}
	if f := change(map[string]any{"action": "resume"}); f.State != "" || f.Next != day(5) {
		t.Errorf("重开：%+v", f)
	}
	if f := change(map[string]any{"varies": true}); !f.Varies || f.Amount != "" {
		t.Errorf("改成每次问：%+v", f)
	}
	for _, wrong := range []map[string]any{{"id": id}, {"id": id, "action": "burn"}, {"id": id, "amount": "1", "varies": true}, {"id": id, "start": "下个月"}, {"id": id, "rrule": "每月"},
		{"id": "没有的", "amount": "1"}, {"id": id, "action": "same_as", "expense_id": "没有的"}, {"id": "没有的", "action": "delete"}} {
		if _, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, ChangeFixedCostTool, wrong); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%v：%v", wrong, err)
		}
	}
	// 按编号没有的，删除由工具说明没找到
	if _, err := callJSONWith[fixedCostOutput](t, brain.WithSpeaker(context.Background(), "主人"), box, AddFixedCostTool, map[string]any{"name": "x", "start": day(1), "rrule": "FREQ=MONTHLY"}); err == nil {
		t.Error("没认出本人时不能加")
	}
}

// 说了这次多少的记一笔、这次没有的不记；都没填、都填了的叫模型改；停了的没有要记的。
func TestRecordFixedCostTool(t *testing.T) {
	box, service := newExpenseBox(t)
	added, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, AddFixedCostTool, map[string]any{"name": "电费", "start": time.Now().UTC().Format(time.DateOnly), "rrule": "FREQ=MONTHLY", "category": "utilities"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RecordDue(t.Context(), func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	id := added.FixedCost.ID
	list, _ := callJSONWith[listFixedCostsOutput](t, ownerTurn(), box, ListFixedCostsTool, nil)
	today := time.Now().UTC().Format(time.DateOnly)
	if !slices.Equal(list.FixedCosts[0].Asking, []string{today}) || list.Monthly == nil || list.Monthly.Varying != 1 {
		t.Errorf("在等他说：%+v", list)
	}
	for _, wrong := range []map[string]any{{"id": id}, {"id": id, "amount": "1", "skip": true}, {"id": id, "amount": "八千"}, {"id": id, "amount": "0"}, {"id": "没有的", "amount": "1"}, {"id": id, "amount": "1", "due_on": "2020-01-01"}, {"id": id, "amount": "1", "due_on": "这次"}} {
		if _, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, RecordFixedCostTool, wrong); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%v：%v", wrong, err)
		}
	}
	recorded, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, RecordFixedCostTool, map[string]any{"id": id, "amount": "8123", "due_on": today})
	if err != nil || recorded.Expense == nil || recorded.Expense.Total != "8123 JPY" || recorded.Expense.Merchant != "电费" || len(recorded.FixedCost.Asking) != 0 || recorded.DueOn != today {
		t.Errorf("记上：%+v %v", recorded, err)
	}
	next := recorded.FixedCost.Next
	// 又说了一遍、没说是哪次的：说的多半还是刚记过的那次，不当成下个月的
	for _, again := range []map[string]any{{"id": id, "amount": "8123"}, {"id": id, "skip": true}} {
		if said, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, RecordFixedCostTool, again); err != nil || !said.AlreadyRecorded || said.DueOn != today || said.Expense == nil ||
			said.Expense.ID != recorded.Expense.ID || said.FixedCost.NextAmount != "" || said.FixedCost.Next != next {
			t.Errorf("%v：%+v %v", again, said, err)
		}
	}
	if early, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, RecordFixedCostTool, map[string]any{"id": id, "amount": "9000", "due_on": next}); err != nil || early.Expense != nil || early.DueOn != next ||
		early.FixedCost.NextAmount != "9000 JPY" || !strings.Contains(early.Note, "还没到日子") {
		t.Errorf("还没到日子就说了：%+v %v", early, err)
	}
	if skipped, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, RecordFixedCostTool, map[string]any{"id": id, "skip": true, "due_on": next}); err != nil || skipped.Expense != nil || skipped.FixedCost.Next <= next {
		t.Errorf("下次没有：%+v %v", skipped, err)
	}
	if _, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, ChangeFixedCostTool, map[string]any{"id": id, "action": "stop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, RecordFixedCostTool, map[string]any{"id": id, "skip": true}); !errors.Is(err, brain.ErrNoRetry) {
		t.Errorf("停了的：%v", err)
	}
	if all, _ := service.Expenses(t.Context(), "主人", expenses.Filter{From: time.Unix(0, 0), To: time.Now().AddDate(0, 0, 2)}); len(all) != 1 {
		t.Errorf("账本里：%d 笔", len(all))
	}
}

// 一样的不加第二条，说明已经有哪一条；只是同名的照加，说一声；每年的摊到每个月合计。
func TestAddingTheSameFixedCostTwice(t *testing.T) {
	box, _ := newExpenseBox(t)
	start := time.Now().UTC().AddDate(0, 0, 3)
	add := func(amount, rule string) fixedCostOutput {
		t.Helper()
		out, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, AddFixedCostTool, map[string]any{"name": "房租", "amount": amount, "start": start.Format(time.DateOnly), "rrule": rule})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := add("80000", "FREQ=MONTHLY")
	if again := add("80000", fmt.Sprintf("FREQ=MONTHLY;BYMONTHDAY=%d", start.Day())); !again.AlreadyExists || again.FixedCost.ID != first.FixedCost.ID {
		t.Errorf("一样的：%+v", again)
	}
	if other := add("12000", "FREQ=YEARLY"); other.AlreadyExists || len(other.SameName) != 1 || other.SameName[0].ID != first.FixedCost.ID {
		t.Errorf("只是同名：%+v", other)
	}
	list, err := callJSONWith[listFixedCostsOutput](t, ownerTurn(), box, ListFixedCostsTool, nil)
	if err != nil || len(list.FixedCosts) != 2 || start.Day() <= 28 && list.Monthly.Total != "81000 JPY" {
		t.Errorf("一共：%+v %v", list, err)
	}
}

// 每月总额：定、改、去掉、只看；什么都没填的不改；别的币种、不是数的叫模型改；看过别人写的内容以后要改的先问，只看的不问。
func TestMonthlyTotalTool(t *testing.T) {
	box, service := newExpenseBox(t)
	call := func(ctx context.Context, arguments map[string]any) (setMonthlyTotalOutput, error) {
		return callJSONWith[setMonthlyTotalOutput](t, ctx, box, SetMonthlyTotalTool, arguments)
	}
	if out, err := call(ownerTurn(), nil); err != nil || out.Now.MonthlyTotal != "" || out.Before != nil {
		t.Errorf("没定：%+v %v", out, err)
	}
	if _, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, map[string]any{"amount": "1200", "what": "午饭"}); err != nil {
		t.Fatal(err)
	}
	if out, err := call(ownerTurn(), map[string]any{"amount": "200000"}); err != nil || out.Now.MonthlyTotal != "200000 JPY" || out.Now.Spent != "1200 JPY" || out.Before == nil || out.Before.MonthlyTotal != "" {
		t.Errorf("定：%+v %v", out, err)
	}
	if out, err := call(ownerTurn(), nil); err != nil || out.Now.MonthlyTotal != "200000 JPY" || out.Before != nil {
		t.Errorf("只看：%+v %v", out, err)
	}
	for _, wrong := range []map[string]any{{"amount": "二十万"}, {"amount": "0"}, {"amount": "1000", "currency": "USD"}, {"amount": "1", "remove": true}} {
		if _, err := call(ownerTurn(), wrong); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%v：%v", wrong, err)
		}
	}
	read := brain.WithTurnGuard(ownerTurn(), brain.NewTurnGuard(true))
	var needed *brain.ConfirmationNeeded
	if _, err := call(read, map[string]any{"remove": true}); !errors.As(err, &needed) || len(needed.Items) != 1 || needed.Items[0].Label != brain.FieldMonthlyTotal {
		t.Errorf("看过别人写的内容：先问 %v", err)
	}
	if _, err := call(read, nil); err != nil {
		t.Errorf("只看的不问：%v", err)
	}
	if out, err := call(ownerTurn(), map[string]any{"remove": true}); err != nil || out.Now.MonthlyTotal != "" || out.Before.MonthlyTotal != "200000 JPY" {
		t.Errorf("去掉：%+v %v", out, err)
	}
	if total, err := service.MonthlyTotal(t.Context(), "主人"); err != nil || total != nil {
		t.Errorf("去掉以后：%v %v", total, err)
	}
}

// 口头又记了一遍自动记过的房租（名字不一样）：结果里提醒像是同一笔；认成同一笔以后只剩主人记的那笔。不像的不提。
func TestSameAsFixedCost(t *testing.T) {
	box, service := newExpenseBox(t)
	added, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, AddFixedCostTool, map[string]any{"name": "房租", "amount": "80000", "start": time.Now().UTC().Format(time.DateOnly), "rrule": "FREQ=MONTHLY"})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := service.RecordDue(t.Context(), func(string) bool { return true }); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	lunch, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, map[string]any{"amount": "1200", "what": "午饭"})
	if err != nil || lunch.MaybeFixedCost != nil {
		t.Errorf("午饭不像：%+v %v", lunch.MaybeFixedCost, err)
	}
	again, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, map[string]any{"amount": "80000", "what": "交房东"})
	if err != nil || again.MaybeFixedCost == nil || again.MaybeFixedCost.ID != added.FixedCost.ID || !again.MaybeFixedCost.AlreadyRecorded || again.MaybeFixedCost.Name != "房租" {
		t.Fatalf("像房租：%+v %v", again.MaybeFixedCost, err)
	}
	if _, err := callJSONWith[fixedCostOutput](t, ownerTurn(), box, ChangeFixedCostTool, map[string]any{"id": added.FixedCost.ID, "action": "same_as", "expense_id": again.Expense.ID}); err != nil {
		t.Fatal(err)
	}
	all, _ := service.Expenses(t.Context(), "主人", expenses.Filter{From: time.Unix(0, 0), To: time.Now().AddDate(0, 0, 2)})
	var names []string
	for _, expense := range all {
		names = append(names, expense.Merchant)
	}
	if len(all) != 2 || strings.Contains(strings.Join(names, " "), "房租") {
		t.Errorf("只剩他自己记的那笔：%q", names)
	}
	if n, err := service.RecordDue(t.Context(), func(string) bool { return true }); n != 0 || err != nil {
		t.Errorf("又记了 %d 笔 %v", n, err)
	}
}
