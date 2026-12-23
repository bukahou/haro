package brain

import (
	"context"
	"sync"

	"github.com/bukahou/haro/internal/money"
)

// TurnSpending 记一轮花了多少：记账的那一层每记一笔（模型、搜索）就加上。派到后台的事（调查、写摘要）不算在这一轮里，它们不带着它。
type TurnSpending struct {
	mu   sync.Mutex
	sum  money.Sum
	last string // 最近一笔的币种
}

// Add 加上一笔。
func (t *TurnSpending) Add(amount money.Amount) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sum == nil {
		t.sum = money.Sum{}
	}
	t.sum.Add(amount)
	t.last = amount.Currency
}

// total 是合计；一笔都没有、或者不止一种币种（加不到一起）时是 nil：不知道。
func (t *TurnSpending) total() *money.Amount {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.sum) != 1 {
		return nil
	}
	amount := t.sum.Amount(t.last)
	return &amount
}

// addCost 把两份花费加起来；有一份不知道就不知道。
func addCost(a, b *money.Amount) *money.Amount {
	if a == nil || b == nil || a.Currency != b.Currency {
		return nil
	}
	return &money.Amount{Micros: a.Micros + b.Micros, Currency: a.Currency}
}

type turnSpendingKey struct{}

// WithTurnSpending 让 ctx 下面记的账都加进 spending。
func WithTurnSpending(ctx context.Context, spending *TurnSpending) context.Context {
	return context.WithValue(ctx, turnSpendingKey{}, spending)
}

// SpendOnTurn 由记账的那一层调用：这一笔算进这一轮。不在一轮回答里时什么都不做。
func SpendOnTurn(ctx context.Context, amount money.Amount) {
	if spending, _ := ctx.Value(turnSpendingKey{}).(*TurnSpending); spending != nil {
		spending.Add(amount)
	}
}
