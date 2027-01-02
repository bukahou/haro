package expenses

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/money"
)

// 一张单据可能是哪条固定支出的哪一次。
//
//   - 是哪一条由模型说（Matcher）：「电费」和一张电力公司的单子，名字对不上。
//   - 是哪一次由代码按日子、金额对：在等主人说多少的几次、快到日子的下一次、已经记过的（主人先说了多少、到日子自动记的，之后才拍单据）。
//   - 对得准（Sure）才自动入账：没记过的算答过那一次，记过的合进那笔。对不准的、那次已经交过单据的、记过的金额不一样的，都让主人选。
//   - 账单（Draft.Bill）的日子和扣款日常差半个月，前后各看 billWindowDays 天；别的小票多半不是，日子、金额都说得通才拿去问，不为每张小票都问一遍。

// 前后看多远（定值）。
const (
	// billWindowDays：单据上的日子和该付的日子最多差几天还拿去认。账单早出、晚付，差不出一个月
	billWindowDays = 31
	// slotsPerFixed：让主人自己选时，一条固定支出最多列几次
	slotsPerFixed = 3
)

// Billing 是一张单据可能是的一条固定支出，和可能的几次。
type Billing struct {
	Fixed FixedCost
	Slots []BillSlot // 离单据的日子近的在前
	Sure  bool       // 对得准，是 Slots[0]
}

// BillSlot 是固定支出的一次。
type BillSlot struct {
	Day      time.Time
	Recorded *Expense // 那次已经记过的那笔；nil = 还没有
	away     int      // 离单据的日子几天
}

// id 是交给模型认的时候的编号：认的是哪一条固定支出。
func (b Billing) id() string { return "fixed:" + b.Fixed.ID }

// settles 判断合计是 total 的单据能不能就是这一次：没记过，或者记的金额一样、还没有单据。
func (slot BillSlot) settles(total money.Amount) bool {
	return slot.Recorded == nil || slot.Recorded.Total == total && slot.Recorded.ReceiptID == ""
}

// billings 是可能的几条，离单据的日子近的在前。单据上的日子不能用的，照交上来的那天找。
func (s *Service) billings(ctx context.Context, receipt Receipt) ([]Billing, error) {
	total, err := money.ParseAmount(receipt.Draft.Total, receipt.Draft.Currency)
	if err != nil || total.Micros <= 0 {
		return nil, nil
	}
	paper := bill{Draft: *receipt.Draft, total: total, dated: receipt.dated(s.now()), on: s.dayOn(receipt)}
	list, err := s.FixedCosts(ctx, receipt.Person)
	if err != nil {
		return nil, err
	}
	from, to := paper.on.AddDate(0, 0, -billWindowDays), paper.on.AddDate(0, 0, billWindowDays)
	recorded, err := s.store.expenses(ctx, liveExpenses+` AND person = ? AND currency = ? AND fixed_cost_id <> '' AND (fixed_day >= ? AND fixed_day <= ? OR spent_at >= ? AND spent_at < ?)
		ORDER BY fixed_day, id`, receipt.Person, total.Currency, dayText(from), dayText(to), s.startOf(from).Unix(), s.startOf(to.AddDate(0, 0, 1)).Unix())
	if err != nil {
		return nil, err
	}
	var found []Billing
	for _, f := range list {
		var mine []BillSlot
		for i := range recorded {
			if recorded[i].FixedCostID != f.ID {
				continue
			}
			day, err := parseDay(recorded[i].FixedDay)
			if err != nil {
				return nil, err
			}
			mine = append(mine, BillSlot{Day: day, Recorded: &recorded[i], away: min(daysBetween(paper.on, day), daysBetween(paper.on, s.SpentOn(recorded[i])))})
		}
		if billing := paper.of(f, mine); len(billing.Slots) > 0 {
			found = append(found, billing)
		}
	}
	slices.SortStableFunc(found, func(a, b Billing) int { return cmp.Compare(a.Slots[0].away, b.Slots[0].away) })
	return found, nil
}

// bill 是拿去对的一张单据。
type bill struct {
	Draft
	total money.Amount
	dated bool      // 单据上的日子能用
	on    time.Time // 照哪天对
}

// of 看这张可能是 f 的哪几次；recorded 是 f 在前后 billWindowDays 天里记过的几次。
func (b bill) of(f FixedCost, recorded []BillSlot) Billing {
	out := Billing{Fixed: f}
	near := func(slot BillSlot) bool { return slot.away <= f.nearDays(slot.Day) }
	usable := !f.Paused && f.Currency == b.total.Currency
	possible := 0 // 单据上没有日子时看：到了日子、快到日子还没记的，记过、金额一样还没有单据的，一共几次
	if usable {
		for _, day := range f.Asks {
			possible++
			if slot := (BillSlot{Day: day, away: daysBetween(b.on, day)}); slot.away <= billWindowDays || !b.dated {
				out.Slots = append(out.Slots, slot)
			}
		}
	}
	for _, slot := range recorded {
		// 金额一样的：每次不一样的多半就是它；金额固定的次次都一样，平常的小票日子也要近。金额不一样的（只说了个大概、涨了价）只看账单
		same := slot.Recorded.Total == b.total
		if same && (f.Amount == nil || b.Bill || near(slot) || !b.dated) || b.Bill && slot.Recorded.ReceiptID == "" {
			out.Slots = append(out.Slots, slot)
			if slot.settles(b.total) {
				possible++
			}
		}
	}
	// 还没到日子的下一次：账单早到。金额固定的，平常的小票要金额一样才算；离得远的，没有别的几次离得近才算
	if next := (BillSlot{Day: f.Next, away: daysBetween(b.on, f.Next)}); usable && !f.Next.IsZero() && (b.Bill || f.Amount == nil || *f.Amount == b.total) {
		if near(next) {
			possible++
		}
		if near(next) || b.Bill && next.away <= billWindowDays && !slices.ContainsFunc(out.Slots, near) {
			out.Slots = append(out.Slots, next)
		}
	}
	if len(out.Slots) == 0 {
		return out
	}
	settles := func(slot BillSlot) bool { return slot.settles(b.total) }
	slices.SortStableFunc(out.Slots, func(x, y BillSlot) int {
		if !b.dated && settles(x) != settles(y) { // 日子说明不了什么：说得通的在前
			if settles(x) {
				return -1
			}
			return 1
		}
		return cmp.Compare(x.away, y.away)
	})
	first, rest := out.Slots[0], out.Slots[1:]
	switch {
	case !b.dated:
		out.Sure = possible == 1 && settles(first) && (first.Recorded != nil || !first.Day.Equal(f.Next) || near(first))
	case len(rest) > 0 && rest[0].away == first.away: // 两次一样近
	default:
		// 离得远的，只有它说得通也算：账单月初出、20 号扣，20 号主人已经说过这个数了
		out.Sure = near(first) || first.Recorded != nil && settles(first) && !slices.ContainsFunc(rest, settles)
	}
	return out
}
