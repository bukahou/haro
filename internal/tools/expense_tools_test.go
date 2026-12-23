package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

// noReceipts 是语音记账的测试用不上的读小票。
type noReceipts struct{}

func (noReceipts) Parse(context.Context, []expenses.Photo, []expenses.Category, expenses.Hint) (expenses.Draft, error) {
	return expenses.Draft{}, expenses.ErrUnreadable
}

// fixedRates 是 1 USD = 150 JPY。
type fixedRates struct{}

func (fixedRates) Convert(sum money.Sum, to string) (money.Total, error) {
	total := money.Total{Amount: money.Amount{Currency: to}}
	for _, code := range sum.Currencies() {
		switch {
		case code == to:
			total.Amount.Micros += sum[code]
		case code == "USD" && to == "JPY":
			total.Amount.Micros += sum[code] * 150
			total.Converted = append(total.Converted, code)
		default:
			return money.Total{}, money.ErrNoRate
		}
	}
	return total, nil
}

func newExpenseBox(t *testing.T) (*Toolbox, *expenses.Service) {
	t.Helper()
	ctx := t.Context()
	store, err := expenses.OpenStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	images, err := attachments.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := expenses.NewService(ctx, expenses.Options{Store: store, Images: images, Parser: noReceipts{}, Location: time.UTC, Logger: quietLogger})
	cash := ExpenseMoney{CurrencyOf: func(context.Context, string) string { return "JPY" }, Rates: fixedRates{}}
	box, err := NewToolbox(ctx, quietLogger, ExpenseTools(service, nil, cash, time.FixedZone("JST", 9*3600), quietLogger), FixedCostTools(service, cash, time.UTC, time.Now, func() {}, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	note := ExpenseCategoryNote(service)
	for _, tool := range []string{AddExpenseTool, FindExpensesTool, UpdateExpenseTool} {
		if err := box.Personalize(tool, note); err != nil {
			t.Fatal(err)
		}
	}
	return box, service
}

// 记一笔：只认本人；没说币种用默认货币、没说店名用花在什么上；说了店名时花在什么上记成明细；第一次用的分类标出来；
// 没填分类按这家店以前的补；认不出的分类也按店补；建议的新分类原样交回；金额不对叫模型改。
func TestAddExpense(t *testing.T) {
	box, service := newExpenseBox(t)
	if _, err := callJSONWith[addExpenseOutput](t, brain.WithSpeaker(context.Background(), "主人"), box, AddExpenseTool,
		map[string]any{"amount": "1200", "what": "午饭"}); err == nil || !strings.Contains(err.Error(), "没认出") {
		t.Fatalf("没认出本人时不能记：%v", err)
	}
	lunch, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, map[string]any{"amount": "1200", "what": "午饭", "category": "dining"})
	if err != nil {
		t.Fatal(err)
	}
	if lunch.Expense.Merchant != "午饭" || lunch.Expense.Total != "1200 JPY" || lunch.Expense.Category != "dining" || !lunch.FirstUseOfCategory ||
		len(lunch.Expense.Items) != 0 {
		t.Errorf("午饭：%+v", lunch)
	}
	coffee, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, map[string]any{"amount": "3.5", "currency": "usd",
		"what": "咖啡", "merchant": "全家", "category": "dining", "spent_at": "2026-12-01T08:30:00+09:00"})
	if err != nil {
		t.Fatal(err)
	}
	if coffee.Expense.Merchant != "全家" || coffee.Expense.Total != "3.50 USD" || coffee.FirstUseOfCategory || len(coffee.Expense.Items) != 1 ||
		coffee.Expense.SpentAt != "2026-12-01T08:30:00+09:00" {
		t.Errorf("咖啡：%+v", coffee)
	}
	again, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, map[string]any{"amount": "200", "what": "饭团",
		"merchant": "全家", "category": "不存在的分类", "suggested_category": "便利店"})
	if err != nil {
		t.Fatal(err)
	}
	if again.Expense.Category != "dining" || !again.CategoryFromMerchant || again.SuggestedCategory != "便利店" {
		t.Errorf("按这家店以前的分类补：%+v", again)
	}
	if _, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, map[string]any{"amount": "一千", "what": "x"}); !errors.Is(err,
		brain.ErrInvalidArguments) {
		t.Errorf("金额不对：%v", err)
	}
	if all, _ := service.Expenses(t.Context(), "主人", expenses.Filter{From: time.Unix(0, 0), To: time.Now().Add(time.Hour)}); len(all) != 3 {
		t.Errorf("记进账本的：%d 笔", len(all))
	}
}

// 查：按时间段汇总（换成默认货币、按分类分组）、按内容找；from、to 和 query 至少一样；最多一年。
// 改：只改给了的几项，语音记的那种一行明细跟着金额改；删：过确认闸，删了查不到。
// 主人自己加的分类按人补进说明（别人看不到；没加过时说明和共用的一样）。
func TestFindUpdateDeleteExpense(t *testing.T) {
	box, service := newExpenseBox(t)
	for _, arguments := range []map[string]any{
		{"amount": "1200", "what": "午饭", "category": "dining", "spent_at": "2026-11-10T12:00:00+09:00"},
		{"amount": "3.5", "currency": "USD", "what": "咖啡", "merchant": "全家", "category": "dining", "spent_at": "2026-11-11T08:00:00+09:00"},
		{"amount": "8000", "what": "电费", "category": "utilities", "spent_at": "2026-11-20T09:00:00+09:00"},
		{"amount": "500", "what": "早饭", "category": "dining", "spent_at": "2026-10-31T08:00:00+09:00"},
	} {
		if _, err := callJSONWith[addExpenseOutput](t, ownerTurn(), box, AddExpenseTool, arguments); err != nil {
			t.Fatal(err)
		}
	}
	month, err := callJSONWith[findExpensesOutput](t, ownerTurn(), box, FindExpensesTool,
		map[string]any{"from": "2026-11-01T00:00:00+09:00", "to": "2026-12-01T00:00:00+09:00"})
	if err != nil {
		t.Fatal(err)
	}
	if month.Count != 3 || month.Total != "9725 JPY" || len(month.ByCategory) != 2 || month.ByCategory[0].Category != "utilities" ||
		month.ByCategory[1].Total != "1725 JPY" || len(month.ByCurrency) != 2 || len(month.Expenses) != 3 {
		t.Errorf("这个月：%+v", month)
	}
	found, err := callJSONWith[findExpensesOutput](t, ownerTurn(), box, FindExpensesTool, map[string]any{"query": "咖啡"})
	if err != nil || found.Count != 1 || found.Expenses[0].Merchant != "全家" {
		t.Fatalf("按内容找：%+v %v", found, err)
	}
	for name, arguments := range map[string]map[string]any{
		"什么都没给":    {},
		"只给了 from": {"from": "2026-11-01T00:00:00+09:00"},
		"超过一年":     {"from": "2025-01-01T00:00:00+09:00", "to": "2026-12-01T00:00:00+09:00"},
	} {
		if _, err := callJSONWith[findExpensesOutput](t, ownerTurn(), box, FindExpensesTool, arguments); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}

	lunch := month.Expenses[len(month.Expenses)-1]
	updated, err := callJSONWith[expenseOutput](t, ownerTurn(), box, UpdateExpenseTool, map[string]any{"id": lunch.ID, "amount": "1500"})
	if err != nil || updated.Expense.Total != "1500 JPY" || updated.Expense.Category != "dining" || updated.Expense.Merchant != "午饭" {
		t.Fatalf("改金额：%+v %v", updated, err)
	}
	coffee := found.Expenses[0]
	if updated, err = callJSONWith[expenseOutput](t, ownerTurn(), box, UpdateExpenseTool, map[string]any{"id": coffee.ID, "amount": "4"}); err != nil {
		t.Fatal(err)
	}
	if stored, _ := service.Expense(t.Context(), "主人", coffee.ID); stored.Items[0].Amount.Decimal() != "4" || stored.Total.Decimal() != "4" {
		t.Errorf("一行明细跟着金额改：%+v", stored)
	}
	if _, err := callJSONWith[expenseOutput](t, ownerTurn(), box, UpdateExpenseTool, map[string]any{"id": lunch.ID, "category": "猫"}); !errors.Is(err,
		brain.ErrInvalidArguments) {
		t.Errorf("没有的分类：%v", err)
	}
	if _, err := callJSONWith[expenseOutput](t, ownerTurn(), box, UpdateExpenseTool, map[string]any{"id": "nope", "amount": "1"}); !errors.Is(err,
		brain.ErrInvalidArguments) {
		t.Errorf("没有的编号：%v", err)
	}

	if _, err := callJSONWith[deleteExpenseOutput](t, brain.WithTurnGuard(ownerTurn(), nil), box, DeleteExpenseTool, map[string]any{"id": lunch.ID}); !errors.Is(err,
		brain.ErrNotConfirmed) {
		t.Fatalf("没确认不能删：%v", err)
	}
	remove := map[string]any{"id": lunch.ID}
	deleted, err := callJSONWith[deleteExpenseOutput](t, agreed(t, box, DeleteExpenseTool, remove), box, DeleteExpenseTool, remove)
	if err != nil || deleted.Deleted.Merchant != "午饭" {
		t.Fatalf("删：%+v %v", deleted, err)
	}
	if _, err := service.Expense(t.Context(), "主人", lunch.ID); !errors.Is(err, expenses.ErrNotFound) {
		t.Errorf("删了还在：%v", err)
	}

	description := func(person string) string {
		for _, spec := range box.SpecsFor(person) {
			if spec.Name == AddExpenseTool {
				return spec.Description
			}
		}
		return ""
	}
	shared := description("主人")
	pets, err := service.AddCategory(t.Context(), "主人", "猫")
	if err != nil {
		t.Fatal(err)
	}
	if mine := description("主人"); !strings.Contains(mine, pets.Key+"（猫）") || !strings.HasPrefix(mine, shared) {
		t.Errorf("自己加的分类补进说明：%q", mine)
	}
	if other := description("别人"); other != shared {
		t.Errorf("别人看不到主人的分类：%q", other)
	}
}

// 按内容查：合计只算写着这几个字的，一笔不漏（不止最新的 50 笔），时间段在查库时就管着；意思相近的另列、不算进合计。
func TestFindTotalsOnlyMatched(t *testing.T) {
	box, service := newExpenseBox(t)
	ctx := brain.WithSpeaker(t.Context(), "主人")
	add := func(what, amount string, at time.Time) {
		t.Helper()
		if _, err := service.Create(ctx, "主人", expenses.Draft{Merchant: what, Currency: "JPY", Total: amount, SpentAt: &at}); err != nil {
			t.Fatal(err)
		}
	}
	june := time.Date(2026, 6, 10, 3, 0, 0, 0, time.UTC)
	for i := range 5 {
		add("全家", "500", june.AddDate(0, 0, i))
	}
	for i := range 60 {
		add("全家", "500", june.AddDate(0, 4, i))
	}
	add("房租", "98000", june)
	find := func(arguments map[string]any) findExpensesOutput {
		t.Helper()
		text, err := box.Call(ctx, brain.ToolCall{Name: FindExpensesTool, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		var out findExpensesOutput
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("%v：%s", err, text)
		}
		return out
	}
	if out := find(map[string]any{"query": "全家"}); out.Count != 65 || out.Total != "32500 JPY" {
		t.Errorf("全部：%d 笔 %s，应为 65 笔 32500 JPY", out.Count, out.Total)
	}
	if out := find(map[string]any{"query": "全家", "from": "2026-06-01T00:00:00+09:00", "to": "2026-07-01T00:00:00+09:00"}); out.Count != 5 || out.Total != "2500 JPY" {
		t.Errorf("半年前那个月：%d 笔 %s，应为 5 笔 2500 JPY", out.Count, out.Total)
	}
}

// 工具里做的改动，调用方从 ctx 知道（changes.Observe）：查的不算；做的人是说话的人。
func TestToolCallsReportTheirChanges(t *testing.T) {
	box, _ := newExpenseBox(t)
	var seen []changes.Change
	ctx := changes.Observe(ownerTurn(), func(change changes.Change) { seen = append(seen, change) })
	added, err := callJSONWith[addExpenseOutput](t, ctx, box, AddExpenseTool, map[string]any{"amount": "1200", "what": "午饭"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callJSONWith[findExpensesOutput](t, ctx, box, FindExpensesTool, map[string]any{"query": "午饭"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Action != changes.ActionCreated || seen[0].Items[0].ID != added.Expense.ID || seen[0].Actor != "主人" || !seen[0].Status.CanUndo {
		t.Errorf("应收到一次「记了一笔」：%+v", seen)
	}
}
