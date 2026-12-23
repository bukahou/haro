package expenses

import (
	"fmt"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/money"
)

// perDollar 是假的汇率：1 美元 150 日元，别的币种换算不了。
type perDollar struct{}

func (perDollar) Convert(sum money.Sum, to string) (money.Total, error) {
	total := money.Total{Amount: money.Amount{Currency: to}}
	for currency, micros := range sum {
		switch {
		case currency == to:
			total.Amount.Micros += micros
		case currency == "USD" && to == "JPY":
			total.Amount.Micros += micros * 150
		case currency == "JPY" && to == "USD":
			total.Amount.Micros += micros / 150
		default:
			return money.Total{}, fmt.Errorf("没有 %s 的汇率", currency)
		}
	}
	return total, nil
}

// eats 在 month 的 days 这几天各在外面吃一顿。
func (l *cashbook) eats(year int, month time.Month, amount string, days ...int) {
	l.t.Helper()
	for _, day := range days {
		spent := on(year, month, day, 12)
		if _, err := l.Create(l.t.Context(), "主人", Draft{Merchant: "饭店", SpentAt: &spent, Currency: "JPY", Total: amount, Category: "dining"}); err != nil {
			l.t.Fatal(err)
		}
	}
}

func (l *cashbook) compare(through time.Time) *Comparison {
	l.t.Helper()
	found, err := l.CompareMonth(l.t.Context(), "主人", "JPY", perDollar{}, through)
	if err != nil {
		l.t.Fatal(err)
	}
	return found
}

func (c *Comparison) of(category string) Compared {
	for _, row := range c.Categories {
		if row.Category == category {
			return row
		}
	}
	return Compared{}
}

// 满了两个完整的月才比：第一个月是半个月的不算，月初就开始记的算；中间哪个月一笔没记的跳过，不当成花了 0。
func TestCompareNeedsTwoWholeMonths(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 20, 9))
	l.eats(2026, 10, "1000", 15, 20, 25)
	l.eats(2026, 11, "1000", 5, 6, 7, 8, 9)
	l.eats(2026, 12, "1000", 5, 6, 7, 8, 9)
	if got := l.compare(date(2026, 12, 19)); got != nil {
		t.Errorf("十月是半个月：%+v", got)
	}
	l.eats(2026, 10, "1000", 2)
	if got := l.compare(date(2026, 12, 19)); got == nil || got.Months != 2 || got.of("dining").Spent.Decimal() != "5000" || got.of("dining").Usual.Decimal() != "3500" {
		t.Errorf("十月 2 号就开始记：%+v", got)
	}
	l.eats(2026, 8, "1000", 1, 2, 3, 4, 5, 6)
	if got := l.compare(date(2026, 12, 19)); got.Months != 2 {
		t.Errorf("九月一笔没记，不算：%d 个月", got.Months)
	}
	empty := newCashbook(t, on(2026, 12, 20, 9))
	if got := empty.compare(date(2026, 12, 19)); got != nil {
		t.Errorf("一笔都没有：%+v", got)
	}
}

// 花多了：比平常多三成、多出的钱够多、笔数够、连着几天都这样。上个月有一笔特别大的，不影响（按中位数）；固定支出两边都不算；
// 外币换成默认货币，换算不了的写明没算。
func TestOverspending(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 24, 9))
	usual := []int{3, 6, 9, 12, 15, 18, 21}
	for _, month := range []time.Month{9, 10, 11} {
		l.eats(2026, month, "1500", usual...)
	}
	l.eats(2026, 11, "50000", 10) // 上个月一顿很贵的
	l.eats(2026, 12, "2600", usual...)
	row := l.compare(date(2026, 12, 23)).of("dining")
	if row.Spent.Decimal() != "18200" || row.Usual.Decimal() != "10500" || !row.Over || !row.Lasting {
		t.Errorf("外食：%+v", row)
	}
	if len(row.Biggest) != biggestListed || row.Biggest[0].Total.Decimal() != "2600" || row.Biggest[0].SpentAt.Before(on(2026, 12, 1, 0)) {
		t.Errorf("是哪几笔：%+v", row.Biggest)
	}
	if early := l.compare(date(2026, 12, 14)).of("dining"); early.Over { // 10,400 对 6,000，多出 4,400，可是到 12 号才够四笔
		if early.Lasting {
			t.Errorf("才两三天，先不说：%+v", early)
		}
	}
	if start := l.compare(date(2026, 12, 7)).of("dining"); start.Over {
		t.Errorf("月初不看：%+v", start)
	}
	// 房租的日子前后差几天：上个月 27 号，这个月 21 号
	for month, day := range map[time.Month]int{9: 27, 10: 27, 11: 27, 12: 21} {
		spent := on(2026, month, day, 12)
		rent, err := l.Create(t.Context(), "主人", Draft{Merchant: "房租", SpentAt: &spent, Currency: "JPY", Total: "80000", Category: "housing"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.store.db.Exec(`UPDATE expenses SET fixed_cost_id = 'f' WHERE id = ?`, rent.ID); err != nil {
			t.Fatal(err)
		}
	}
	got := l.compare(date(2026, 12, 23))
	if got.of("housing").Category != "" || got.Total.Spent.Decimal() != "18200" {
		t.Errorf("固定支出不算进来：%+v", got)
	}
	for currency, amount := range map[string]string{"USD": "10", "EUR": "10"} {
		spent := on(2026, 12, 22, 12)
		if _, err := l.Create(t.Context(), "主人", Draft{Merchant: "网购", SpentAt: &spent, Currency: currency, Total: amount, Category: "shopping"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := l.compare(date(2026, 12, 23)); got.of("shopping").Spent.Decimal() != "1500" || fmt.Sprint(got.Missing) != "[EUR]" {
		t.Errorf("外币：%+v", got)
	}
	if few := l.compare(date(2026, 12, 23)).of("shopping"); few.Over {
		t.Error("只有一笔的不判断")
	}
	if elsewhere, err := l.CompareMonth(t.Context(), "主人", "EUR", perDollar{}, date(2026, 12, 23)); err != nil || elsewhere == nil || elsewhere.Total.Over || elsewhere.Total.Lasting {
		t.Errorf("门槛换算不了的只给数，不判断：%+v %v", elsewhere, err)
	}
}

// 每月总额：定了才有；固定支出也算；换算不了的写明；去掉就没有了。
func TestMonthlyTotal(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 24, 9))
	l.eats(2026, 12, "20000", 1, 2, 3, 4)
	if got, err := l.BudgetOf(t.Context(), "主人", l.now, perDollar{}); got != nil || err != nil {
		t.Errorf("没定：%+v %v", got, err)
	}
	limit := money.Of(100000, "JPY")
	if err := l.SetMonthlyTotal(t.Context(), "主人", &limit); err != nil {
		t.Fatal(err)
	}
	got, err := l.BudgetOf(t.Context(), "主人", l.now, perDollar{})
	if err != nil || got.Spent.Decimal() != "80000" || got.Share() != 0.8 {
		t.Errorf("%+v %v", got, err)
	}
	if other, _ := l.BudgetOf(t.Context(), "别人", l.now, perDollar{}); other != nil {
		t.Error("别人的不受影响")
	}
	zero := money.Of(0, "JPY")
	if err := l.SetMonthlyTotal(t.Context(), "主人", &zero); err == nil {
		t.Error("要大于 0")
	}
	if err := l.SetMonthlyTotal(t.Context(), "主人", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.BudgetOf(t.Context(), "主人", l.now, perDollar{}); got != nil {
		t.Errorf("去掉了：%+v", got)
	}
}
