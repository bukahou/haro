package expenses

import (
	"errors"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 拍账单来回答「这次多少」：模型说就是这一条、日子也对得准的，自动算答过；对不准是哪次的、拿不准是不是的，等主人选；撤销了又回到在等。
func TestBillAnswersTheFixedCost(t *testing.T) {
	bill := func(day time.Time) Draft {
		draft := clearDraft()
		draft.Merchant, draft.SpentAt, draft.Category, draft.Items = "東京電力", &day, "shopping", []DraftItem{{Name: "電気料金", Amount: "1200"}}
		return draft
	}
	same := func(billings []Billing) Matching { return Matching{Same: billings[0].id()} }
	power := func(l *ledger, now time.Time) FixedCost { // 11-20、12-20 两次在等
		t.Helper()
		l.now = time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)
		f := must[FixedCost](t)(l.CreateFixed(t.Context(), "主人", FixedInput{Name: "电费", Currency: "JPY", Category: "utilities", Rule: "FREQ=MONTHLY", Start: date(2026, 11, 20)}))
		l.now = now
		if _, err := l.RecordDue(t.Context(), everyone); err != nil {
			t.Fatal(err)
		}
		return f
	}
	asks := func(l *ledger, id string) int {
		return len(must[FixedCost](t)(l.FixedCost(t.Context(), "主人", id)).Asks)
	}
	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)

	l, matcher := filingLedger(t, bill(time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)), none)
	matcher.bill = same
	f := power(l, now)
	receipt := waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID)
	if receipt.Status != StatusConfirmed || receipt.FiledBy != FiledAuto || asks(l, f.ID) != 1 {
		t.Fatalf("自动算答过：%+v，还在等 %d 次", receipt, asks(l, f.ID))
	}
	if filed := must[Expense](t)(l.Expense(t.Context(), "主人", receipt.ExpenseID)); filed.FixedCostID != f.ID || filed.FixedDay != "2026-12-20" || filed.Category != "utilities" || filed.FixedAuto {
		t.Errorf("连上的那笔：%+v", filed)
	}
	if _, err := l.UndoChange(t.Context(), "主人", receipt.ChangeID); err != nil || asks(l, f.ID) != 2 {
		t.Fatalf("撤销以后接着等：%v，%d 次", err, asks(l, f.ID))
	}
	back := l.receiptNow(t, receipt.ID)
	matches := must[[]SlotMatch](t)(l.Asked(t.Context(), back))
	if back.Status != StatusReady || len(matches) != 1 || !matches[0].Likely || matches[0].Day != date(2026, 12, 20) { // 11-20 离得超过一个月
		t.Fatalf("撤销以后让他选：%s %+v", back.Status, matches)
	}
	if _, err := l.Confirm(t.Context(), "主人", receipt.ID, *back.Draft, ConfirmOptions{FixedCostID: f.ID, DueOn: date(2026, 12, 19)}); !errors.Is(err, ErrNotDue) {
		t.Errorf("没有那一次：%v", err)
	}
	confirmed := must[Expense](t)(l.Confirm(t.Context(), "主人", receipt.ID, *back.Draft, ConfirmOptions{FixedCostID: f.ID, DueOn: date(2026, 12, 20)}))
	if confirmed.FixedDay != "2026-12-20" || asks(l, f.ID) != 1 {
		t.Errorf("他自己选的：%+v，还在等 %d 次", confirmed, asks(l, f.ID))
	}
	if _, err := l.RedoChange(t.Context(), "主人", receipt.ChangeID); err == nil {
		t.Error("那一次已经另外记了，原来那笔放不回去")
	} else if errors.Is(err, changes.ErrNotFound) {
		t.Error(err)
	}

	// 离哪一次都不近（12-05：离 11-20 十五天、离 12-20 十五天）：等他选，两次都列
	l, matcher = filingLedger(t, bill(time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)), none)
	matcher.bill = same
	f = power(l, now)
	receipt = waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID)
	if matches := must[[]SlotMatch](t)(l.Asked(t.Context(), receipt)); receipt.Status != StatusReady || len(matches) != 2 || !matches[0].Likely || matches[1].Likely || asks(l, f.ID) != 2 {
		t.Errorf("对不准是哪一次：%s %+v", receipt.Status, matches)
	}

	// 模型拿不准：等他选；说不是的（超市的小票）照常入账，不连
	for name, say := range map[string]func([]Billing) Matching{StatusReady: func([]Billing) Matching { return Matching{} }, StatusConfirmed: func(billings []Billing) Matching { return Matching{RuledOut: candidateIDs(nil, billings)} }} {
		l, matcher = filingLedger(t, bill(time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)), none)
		matcher.bill = say
		f = power(l, now)
		receipt = waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID)
		if receipt.Status != name || asks(l, f.ID) != 2 {
			t.Errorf("应是 %s：%+v，还在等 %d 次", name, receipt, asks(l, f.ID))
		}
	}
	// 币种不一样的不拿去认
	dollars := bill(time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC))
	dollars.Currency, dollars.Total, dollars.Items[0].Amount, dollars.Tax = "USD", "12", "12", ""
	l, matcher = filingLedger(t, dollars, none)
	matcher.bill = func([]Billing) Matching { t.Error("币种不一样，不该问"); return Matching{} }
	power(l, now)
	if receipt = waitParsed(t, l.Service, "主人", handIn(t, l.Service, images(t, 1), Hint{}).ID); receipt.Status != StatusConfirmed {
		t.Errorf("照常入账：%+v", receipt)
	}
}
