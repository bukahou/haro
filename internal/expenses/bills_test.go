package expenses

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 每次该付的，不管是谁先记的、先说还是先拍，账上恰好一笔。

// papers 是交什么就读成什么的解析：下一张读成 next。
type papers struct {
	*ledger
	t       *testing.T
	matcher *matching
	next    *drafting
}

func newPapers(t *testing.T, now time.Time) *papers {
	matcher, next := &matching{say: none}, &drafting{}
	matcher.bill = func(billings []Billing) Matching { return Matching{Same: billings[0].id()} }
	l := newLedger(t, func(options *Options) {
		options.Parser, options.Matcher, options.Location = next, matcher, tokyo
	})
	l.now = now
	return &papers{ledger: l, t: t, matcher: matcher, next: next}
}

// sheet 是一张读得清楚的单据；spent 零值 = 上面没有日子。
func sheet(shop, total string, spent time.Time, bill bool) Draft {
	draft := Draft{Merchant: shop, SpentAt: &spent, Currency: "JPY", Total: total, Items: []DraftItem{{Name: "料金", Amount: total}}, Bill: bill}
	if spent.IsZero() {
		draft.SpentAt, draft.Uncertain = nil, []string{"spent_at"}
	}
	return draft
}

func (p *papers) hand(draft Draft) Receipt {
	p.t.Helper()
	p.next.draft = draft
	return waitParsed(p.t, p.Service, "主人", handIn(p.t, p.Service, images(p.t, 1), Hint{}).ID)
}

func (p *papers) goTo(now time.Time) {
	p.t.Helper()
	p.now = now
	if _, err := p.RecordDue(p.t.Context(), everyone); err != nil {
		p.t.Fatal(err)
	}
}

func (p *papers) add(name, amount, rule string, start time.Time) FixedCost {
	p.t.Helper()
	return must[FixedCost](p.t)(p.CreateFixed(p.t.Context(), "主人", FixedInput{Name: name, Amount: amount, Currency: "JPY", Rule: rule, Start: start}))
}

func (p *papers) spend(name, amount string, at time.Time) Expense {
	p.t.Helper()
	return must[Expense](p.t)(p.Create(p.t.Context(), "主人", Draft{Merchant: name, SpentAt: &at, Currency: "JPY", Total: amount}))
}

// live 是在用的账：哪天、多少、是哪一次的，早的在前。
func (p *papers) live() (lines []string) {
	p.t.Helper()
	list := must[[]Expense](p.t)(p.Expenses(p.t.Context(), "主人", Filter{From: on(2020, 1, 1, 0), To: on(2030, 1, 1, 0)}))
	for _, expense := range slices.Backward(list) {
		line := expense.SpentAt.In(tokyo).Format("01-02 ") + expense.Total.Decimal()
		if expense.FixedDay != "" {
			line += " =" + expense.FixedDay[5:]
		}
		lines = append(lines, line)
	}
	return lines
}

func (p *papers) expect(what string, want ...string) {
	p.t.Helper()
	if got := p.live(); !slices.Equal(got, want) {
		p.t.Errorf("%s：账上 %q，应是 %q", what, got, want)
	}
}

func (p *papers) asks(id string) (days []string) {
	p.t.Helper()
	for _, day := range must[FixedCost](p.t)(p.FixedCost(p.t.Context(), "主人", id)).Asks {
		days = append(days, dayText(day)[5:])
	}
	return days
}

func (p *papers) answer(id, amount string, due time.Time) {
	p.t.Helper()
	must[Answered](p.t)(p.AnswerFixed(p.t.Context(), "主人", id, due, amount, "JPY"))
}

// 多久一次 × 怎么记的：每一期恰好一笔。
func TestEveryPeriodIsRecordedOnce(t *testing.T) {
	const periods = 4
	for _, c := range []struct {
		rule  string
		start time.Time
		next  func(day time.Time) time.Time
		early int // 付款、单据比写明的日子早几天（不超过这一种认得出的）
	}{
		{"FREQ=DAILY", date(2026, 12, 20), func(day time.Time) time.Time { return day.AddDate(0, 0, 1) }, 0},
		{"FREQ=WEEKLY", date(2026, 12, 20), func(day time.Time) time.Time { return day.AddDate(0, 0, 7) }, 3},
		{"FREQ=WEEKLY;INTERVAL=2", date(2026, 12, 20), func(day time.Time) time.Time { return day.AddDate(0, 0, 14) }, 6},
		{"FREQ=MONTHLY", date(2026, 12, 20), func(day time.Time) time.Time { return day.AddDate(0, 1, 0) }, 6},
		{"FREQ=MONTHLY;INTERVAL=2", date(2026, 12, 20), func(day time.Time) time.Time { return day.AddDate(0, 2, 0) }, 6},
		{"FREQ=YEARLY", date(2026, 12, 20), func(day time.Time) time.Time { return day.AddDate(1, 0, 0) }, 6},
	} {
		for _, varies := range []bool{false, true} {
			amount := map[bool]string{false: "2000", true: ""}[varies]
			for how, period := range map[string]func(p *papers, id string, day time.Time){
				"到日子以后自己记的同名一笔，改天才起来": func(p *papers, id string, day time.Time) {
					p.now = at(day, 10)
					if varies {
						p.goTo(at(day, 11))
						p.answer(id, "2000", day)
						return
					}
					p.spend("健身", "2000", at(day.AddDate(0, 0, -c.early), 10))
					p.goTo(at(day, 11))
				},
				"到日子，再交单据": func(p *papers, id string, day time.Time) {
					p.goTo(at(day, 0))
					p.now = at(day, 20)
					if r := p.hand(sheet("ジム", "2000", at(day, 19), false)); r.Status != StatusConfirmed {
						p.t.Errorf("%s：没自动入账 %+v", dayText(day), r)
					}
				},
				"早交单据，再到日子": func(p *papers, id string, day time.Time) {
					p.now = at(day.AddDate(0, 0, -c.early), 9)
					if r := p.hand(sheet("ジム", "2000", at(day.AddDate(0, 0, -c.early), 8), false)); r.Status != StatusConfirmed {
						p.t.Errorf("%s：没自动入账 %+v", dayText(day), r)
					}
					p.goTo(at(day, 12))
				},
				"交两遍单据": func(p *papers, id string, day time.Time) {
					p.goTo(at(day, 0))
					p.now = at(day, 20)
					p.hand(sheet("ジム", "2000", at(day, 19), false))
					if again := p.hand(sheet("ジム", "2000", at(day, 19), false)); again.Status != StatusReady {
						p.t.Errorf("%s：第二张应等主人看 %+v", dayText(day), again)
					}
				},
				"说了多少，再交账单": func(p *papers, id string, day time.Time) {
					p.goTo(at(day, 0))
					p.now = at(day, 9)
					if varies {
						p.answer(id, "2000", day)
					}
					if r := p.hand(sheet("ジム", "2000", at(day.AddDate(0, 0, -c.early), 12), true)); r.Status != StatusConfirmed || !r.Merged {
						p.t.Errorf("%s：没合进去 %+v", dayText(day), r)
					}
				},
				"自己先记，认成这一次": func(p *papers, id string, day time.Time) {
					p.now = at(day.AddDate(0, 0, -c.early), 9)
					paid := p.spend("转账", "2000", p.now)
					if _, err := p.SettleWith(p.t.Context(), "主人", id, paid.ID, time.Time{}); err != nil {
						p.t.Errorf("%s：%v", dayText(day), err)
					}
					p.goTo(at(day, 12))
				},
				"停几天才起来": func(p *papers, id string, day time.Time) {
					p.goTo(at(day, 23))
					if varies {
						p.answer(id, "2000", time.Time{})
					}
				},
			} {
				t.Run(fmt.Sprintf("%s/%v/%s", c.rule, varies, how), func(t *testing.T) {
					p := newPapers(t, on(2026, 12, 10, 9))
					id := p.add("健身", amount, c.rule, c.start).ID
					day := c.start
					for range periods {
						period(p, id, day)
						day = c.next(day)
					}
					settled := map[string]int{}
					for _, line := range p.live() {
						settled[line[len(line)-5:]]++
					}
					day = c.start
					for range periods {
						if settled[dayText(day)[5:]] != 1 && c.rule != "FREQ=YEARLY" {
							t.Errorf("%s 那次有 %d 笔", dayText(day), settled[dayText(day)[5:]])
						}
						day = c.next(day)
					}
					if len(p.live()) != periods || len(p.asks(id)) != 0 {
						t.Errorf("账上 %q，还在等 %q", p.live(), p.asks(id))
					}
				})
			}
		}
	}
}

func at(day time.Time, hour int) time.Time { return on(day.Year(), day.Month(), day.Day(), hour) }

// 账单的日子和扣款日差得远：认得出是哪一次的不记两遍，认不准的让主人选。
func TestBillsAwayFromTheDueDay(t *testing.T) {
	due := date(2026, 12, 20)
	for name, c := range map[string]struct {
		now    time.Time
		before func(p *papers, id string)
		paper  Draft
		status string
		live   []string // 交完以后账上的
		later  []string // 再到 1 月 21 日，账上的
	}{
		"答过，再交 12 天前出的账单": {now: on(2026, 12, 21, 9), before: func(p *papers, id string) { p.answer(id, "8123", due) },
			paper: sheet("東京電力", "8123", on(2026, 12, 8, 10), true), status: StatusConfirmed, live: []string{"12-20 8123 =12-20"}, later: []string{"12-20 8123 =12-20"}},
		"答过，再交一样的收据（没标成账单）": {now: on(2026, 12, 21, 9), before: func(p *papers, id string) { p.answer(id, "8123", due) },
			paper: sheet("東京電力", "8123", on(2026, 12, 8, 10), false), status: StatusConfirmed, live: []string{"12-08 8123 =12-20"}, later: []string{"12-08 8123 =12-20"}},
		"说了个大概，账单上是准数：让主人选": {now: on(2026, 12, 21, 9), before: func(p *papers, id string) { p.answer(id, "8000", due) },
			paper: sheet("東京電力", "8123", on(2026, 12, 20, 12), true), status: StatusReady, live: []string{"12-20 8000 =12-20"}, later: []string{"12-20 8000 =12-20"}},
		"账单早到，写着扣款日": {now: on(2026, 12, 18, 9), paper: sheet("東京電力", "8123", on(2026, 12, 20, 12), true), status: StatusConfirmed,
			live: []string{"12-20 8123 =12-20"}, later: []string{"12-20 8123 =12-20"}},
		"账单早十二天到，写着扣款日": {now: on(2026, 12, 8, 9), paper: sheet("東京電力", "8123", on(2026, 12, 20, 12), true), status: StatusConfirmed,
			live: []string{"12-20 8123 =12-20"}, later: []string{"12-20 8123 =12-20"}},
		"账单早十二天到，只有发行日：让主人选": {now: on(2026, 12, 8, 9), paper: sheet("東京電力", "8123", on(2026, 12, 8, 12), true), status: StatusReady},
		"先说好了这次多少，账单再到": {now: on(2026, 12, 17, 9), before: func(p *papers, id string) { p.answer(id, "8000", due) },
			paper: sheet("東京電力", "8123", on(2026, 12, 20, 12), true), status: StatusConfirmed, live: []string{"12-20 8123 =12-20"}, later: []string{"12-20 8123 =12-20"}},
		"没有日子，只有一次在等": {now: on(2026, 12, 30, 9), paper: sheet("東京電力", "8123", time.Time{}, true), status: StatusConfirmed,
			live: []string{"12-20 8123 =12-20"}, later: []string{"12-20 8123 =12-20"}},
		"没有日子，马上就到那天": {now: on(2026, 12, 15, 9), paper: sheet("東京電力", "8123", time.Time{}, true), status: StatusConfirmed,
			live: []string{"12-20 8123 =12-20"}, later: []string{"12-20 8123 =12-20"}},
		"没有日子的收据，马上就到那天：是今天付的": {now: on(2026, 12, 15, 9), paper: sheet("セブン", "8123", time.Time{}, false), status: StatusConfirmed,
			live: []string{"12-15 8123 =12-20"}, later: []string{"12-15 8123 =12-20"}},
		"没有日子，答过一样的数": {now: on(2026, 12, 22, 9), before: func(p *papers, id string) { p.answer(id, "8123", due) },
			paper: sheet("東京電力", "8123", time.Time{}, true), status: StatusConfirmed, live: []string{"12-20 8123 =12-20"}, later: []string{"12-20 8123 =12-20"}},
		"没有日子，两次都说得通：让主人选":  {now: on(2027, 1, 15, 9), paper: sheet("東京電力", "8123", time.Time{}, true), status: StatusReady},
		"没有日子，离哪次都远：让主人选":   {now: on(2026, 12, 3, 9), paper: sheet("東京電力", "8123", time.Time{}, true), status: StatusReady},
		"年份读错了，只有一次在等，照那一次": {now: on(2026, 12, 22, 9), paper: sheet("東京電力", "8123", on(2036, 12, 20, 9), true), status: StatusConfirmed, live: []string{"12-20 8123 =12-20"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPapers(t, on(2026, 12, 1, 9))
			id := p.add("电费", "", "FREQ=MONTHLY", due).ID
			p.goTo(c.now)
			if c.before != nil {
				c.before(p, id)
			}
			r := p.hand(c.paper)
			if r.Status != c.status {
				t.Fatalf("应是 %s：%+v", c.status, r)
			}
			p.expect("交完", c.live...)
			if r.Status == StatusReady {
				if len(must[[]SlotMatch](t)(p.Asked(t.Context(), r)))+len(must[[]Match](t)(p.Matches(t.Context(), r))) == 0 {
					t.Error("没有给主人选的")
				}
			}
			if c.later != nil {
				p.goTo(on(2027, 1, 19, 9))
				if len(p.asks(id)) != 0 {
					t.Errorf("到那天又问：%q", p.asks(id))
				}
				p.expect("之后", c.later...)
			}
		})
	}
}

// 金额固定的也一样：早到的单据算那一次，到那天不再自动记；涨了价的单据，没记过的照单据，记过的让主人选。
func TestBillsForAFixedAmount(t *testing.T) {
	due := date(2026, 12, 27)
	for name, c := range map[string]struct {
		now    time.Time
		paper  Draft
		status string
		live   []string // 到 12 月 28 日账上的
	}{
		"早两天交收据":         {on(2026, 12, 25, 9), sheet("〇〇不動産", "80000", on(2026, 12, 25, 8), false), StatusConfirmed, []string{"12-25 80000 =12-27"}},
		"早到的账单涨了价":       {on(2026, 12, 25, 9), sheet("〇〇不動産", "82000", on(2026, 12, 27, 12), true), StatusConfirmed, []string{"12-27 82000 =12-27"}},
		"自动记过了，账单涨了价":    {on(2026, 12, 28, 9), sheet("〇〇不動産", "82000", on(2026, 12, 27, 12), true), StatusReady, []string{"12-27 80000 =12-27"}},
		"自动记过了，半个月前出的账单": {on(2026, 12, 28, 9), sheet("〇〇不動産", "80000", on(2026, 12, 13, 12), true), StatusConfirmed, []string{"12-27 80000 =12-27"}},
		"金额不一样的收据不拿去认":   {on(2026, 12, 25, 9), sheet("ヤマダ", "6760", on(2026, 12, 25, 8), false), StatusConfirmed, []string{"12-25 6760", "12-27 80000 =12-27"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPapers(t, on(2026, 12, 1, 9))
			p.add("房租", "80000", "FREQ=MONTHLY", due)
			p.goTo(c.now)
			if r := p.hand(c.paper); r.Status != c.status {
				t.Errorf("应是 %s：%+v", c.status, r)
			}
			p.goTo(on(2026, 12, 28, 10))
			p.expect("之后", c.live...)
		})
	}
}

// 先交账单、付完再交收据：没设成固定支出的也认得出是同一笔；平常的小票照旧只看前后一天。
func TestBillThenItsReceipt(t *testing.T) {
	p := newPapers(t, on(2026, 12, 8, 9))
	p.matcher.say = first
	if r := p.hand(sheet("NHK", "4400", on(2026, 12, 28, 12), true)); r.Status != StatusConfirmed { // 付款期限在二十天以后
		t.Fatalf("账单：%+v", r)
	}
	p.now = on(2026, 12, 15, 9)
	r := p.hand(sheet("ローソン", "4400", on(2026, 12, 15, 8), false))
	if matches := must[[]Match](t)(p.Matches(t.Context(), r)); r.Status != StatusReady || len(matches) != 1 || !matches[0].Likely {
		t.Fatalf("收据应等主人看，像的是账单那笔：%+v %+v", r, matches)
	}
	p.expect("只有一笔", "12-28 4400")
	calls := p.matcher.calls.Load()
	if r := p.hand(sheet("昼ごはん", "1200", on(2026, 12, 15, 8), false)); r.Status != StatusConfirmed || p.matcher.calls.Load() != calls {
		t.Errorf("平常的小票：%+v", r)
	}
	if r := p.hand(sheet("NHK", "4400", on(2027, 12, 28, 12), true)); r.Status != StatusReady || r.HeldBecause(p.now) != HeldTime {
		t.Errorf("一年以后的账单多半是读错了：%+v", r)
	}
}

// 留给主人核对的也先问过模型：认出来的在第一个，明确不是的不列。
func TestHeldBillsListTheLikelyOneFirst(t *testing.T) {
	p := newPapers(t, on(2026, 12, 1, 9))
	water, power, gas := p.add("水费", "", "FREQ=MONTHLY", date(2026, 12, 20)), p.add("电费", "", "FREQ=MONTHLY", date(2026, 12, 19)), p.add("煤气", "", "FREQ=MONTHLY", date(2026, 12, 20))
	p.goTo(on(2026, 12, 21, 9))
	p.matcher.bill = func(billings []Billing) Matching {
		if len(billings) != 3 {
			t.Errorf("拿去认的 %d 条", len(billings))
		}
		return Matching{Same: "fixed:" + power.ID, RuledOut: []string{"fixed:" + water.ID}}
	}
	draft := sheet("東京電力", "8123", on(2026, 12, 20, 12), true)
	draft.Remarks = []string{"有一行被挡住了"}
	r := p.hand(draft)
	matches := must[[]SlotMatch](t)(p.Asked(t.Context(), r))
	if r.Status != StatusReady || len(matches) != 2 || matches[0].Fixed.ID != power.ID || !matches[0].Likely || matches[1].Fixed.ID != gas.ID || matches[1].Likely {
		t.Fatalf("%+v %+v", r, matches)
	}
	must[Expense](t)(p.Confirm(t.Context(), "主人", r.ID, *r.Draft, ConfirmOptions{FixedCostID: power.ID, DueOn: matches[0].Day}))
	if len(p.asks(power.ID)) != 0 || len(p.asks(water.ID)) != 1 {
		t.Errorf("电费 %q 水费 %q", p.asks(power.ID), p.asks(water.ID))
	}
	// 还没到日子的那次也选得了，到那天不再问
	p.matcher.bill = func([]Billing) Matching { return Matching{} }
	p.now = on(2027, 1, 15, 9)
	r = p.hand(sheet("東京電力", "9000", on(2027, 1, 19, 12), true))
	must[Expense](t)(p.Confirm(t.Context(), "主人", r.ID, *r.Draft, ConfirmOptions{FixedCostID: power.ID, DueOn: date(2027, 1, 19)}))
	p.goTo(on(2027, 1, 19, 9))
	if len(p.asks(power.ID)) != 0 {
		t.Errorf("到那天又问了：%q", p.asks(power.ID))
	}
	// 撤销以后那一次接着等
	filed := p.receiptNow(t, r.ID)
	must[changes.Change](t)(p.UndoChange(t.Context(), "主人", filed.ChangeID))
	if got := p.asks(power.ID); !slices.Equal(got, []string{"01-19"}) {
		t.Errorf("撤销以后在等 %q", got)
	}
}
