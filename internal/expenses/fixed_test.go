package expenses

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
)

// 固定支出从头到尾：库是真的，钟由测试拨，家里的时区是东京。

type cashbook struct {
	*Service
	t    *testing.T
	path string
	now  time.Time
}

var tokyo = time.FixedZone("JST", 9*3600)

func on(year int, month time.Month, day, hour int) time.Time {
	return time.Date(year, month, day, hour, 0, 0, 0, tokyo)
}

func date(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func newCashbook(t *testing.T, now time.Time) *cashbook {
	l := &cashbook{t: t, path: filepath.Join(t.TempDir(), "expenses.db"), now: now}
	l.open()
	return l
}

func (l *cashbook) open() {
	l.t.Helper()
	store, err := OpenStore(l.t.Context(), l.path)
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = store.Close() })
	l.Service = NewService(l.t.Context(), Options{Store: store, Location: tokyo, Now: func() time.Time { return l.now }, Logger: slog.New(slog.DiscardHandler), KeepDeleted: 30 * 24 * time.Hour})
}

func everyone(string) bool { return true }

// goTo 拨到 now，把到日子的都记上。
func (l *cashbook) goTo(now time.Time) int {
	l.t.Helper()
	l.now = now
	recorded, err := l.RecordDue(l.t.Context(), everyone)
	if err != nil {
		l.t.Fatal(err)
	}
	return recorded
}

func (l *cashbook) add(name, amount, rule string, start time.Time) FixedCost {
	l.t.Helper()
	f, err := l.CreateFixed(l.t.Context(), "主人", FixedInput{Name: name, Amount: amount, Currency: "JPY", Category: "housing", Rule: rule, Start: start, Source: SourceChat})
	if err != nil {
		l.t.Fatal(err)
	}
	return f
}

// spend 手记一笔。
func (l *cashbook) spend(name, amount string, spent time.Time) Expense {
	l.t.Helper()
	expense, err := l.Create(l.t.Context(), "主人", Draft{Merchant: name, SpentAt: &spent, Currency: "JPY", Total: amount})
	if err != nil {
		l.t.Fatal(err)
	}
	return expense
}

// book 是账本上 name 的几笔：哪天、多少，早的在前。
func (l *cashbook) book(name string) (lines []string) {
	l.t.Helper()
	list, err := l.Expenses(l.t.Context(), "主人", Filter{From: on(2020, 1, 1, 0), To: on(2030, 1, 1, 0)})
	if err != nil {
		l.t.Fatal(err)
	}
	for _, expense := range slices.Backward(list) {
		if expense.Merchant == name {
			lines = append(lines, expense.SpentAt.In(tokyo).Format("01-02 ")+expense.Total.Decimal())
		}
	}
	return lines
}

func (l *cashbook) expect(name string, want ...string) {
	l.t.Helper()
	if got := l.book(name); !slices.Equal(got, want) {
		l.t.Errorf("%s 记了 %q，应是 %q", name, got, want)
	}
}

func (l *cashbook) fixed(id string) FixedCost {
	l.t.Helper()
	f, err := l.FixedCost(l.t.Context(), "主人", id)
	if err != nil {
		l.t.Fatal(err)
	}
	return f
}

// 到日子记一笔，标明是哪条的、能撤销；一天里看几次、重启几次都只有一笔；撤销只撤那一次，下个月照记。
func TestFixedCostIsRecordedOnTheDay(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 20, 9))
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	if l.goTo(on(2026, 12, 26, 23)); rent.Next != date(2026, 12, 27) {
		t.Errorf("下一次：%s", rent.Next)
	}
	l.expect("房租")
	for range 3 {
		l.goTo(on(2026, 12, 27, 0))
		l.open()
	}
	l.expect("房租", "12-27 80000")
	list, err := l.Changes(t.Context(), "主人", changes.Query{Limit: 10, Kinds: []changes.Kind{changes.KindExpense}})
	if err != nil || len(list) != 1 || !strings.Contains(string(list[0].Extra), FiledFixed) {
		t.Fatalf("改动记录：%+v %v", list, err)
	}
	expense, err := l.Expense(t.Context(), "主人", list[0].Items[0].ID)
	if err != nil || expense.FixedCostID != rent.ID || expense.FixedDay != "2026-12-27" || expense.Category != "housing" {
		t.Errorf("标明是哪条的：%+v %v", expense, err)
	}
	if _, err := l.UndoChange(t.Context(), "主人", list[0].ID); err != nil {
		t.Fatal(err)
	}
	l.goTo(on(2026, 12, 27, 20))
	l.goTo(on(2026, 12, 30, 9))
	l.expect("房租")
	l.goTo(on(2027, 1, 27, 1))
	l.expect("房租", "01-27 80000")
	if _, err := l.RedoChange(t.Context(), "主人", list[0].ID); err != nil {
		t.Fatal(err)
	}
	l.expect("房租", "12-27 80000", "01-27 80000")
	if summary, err := l.Summarize(t.Context(), "主人", date(2026, 12, 15), "JPY", perDollar{}); err != nil || len(summary.Days) != 1 || !summary.Days[0].Day.Equal(date(2026, 12, 27)) ||
		summary.Days[0].Sum.Amount("JPY").Decimal() != "80000" {
		t.Errorf("固定支出也算在那天里：%+v %v", summary.Days, err)
	}
}

// 日子怎么算：停机跨过几个月的照日子补；31 号的跳过没有 31 号的月份，月底的每月都有；跨年、闰年；从今天起记，以前的不补；到头了就不再记。
func TestFixedCostDays(t *testing.T) {
	l := newCashbook(t, on(2027, 10, 1, 9))
	l.add("三十一号", "100", "FREQ=MONTHLY", date(2027, 10, 31))
	l.add("月底", "200", "FREQ=MONTHLY;BYMONTHDAY=-1", date(2027, 10, 31))
	l.add("每年", "300", "FREQ=YEARLY", date(2024, 2, 29))
	l.add("每两周", "400", "FREQ=WEEKLY;INTERVAL=2;COUNT=3", date(2027, 10, 4))
	old := l.add("以前开始的", "500", "FREQ=MONTHLY", date(2027, 3, 15))
	if old.Next != date(2027, 10, 15) {
		t.Errorf("以前的不补：下一次 %s", old.Next)
	}
	l.goTo(on(2028, 3, 1, 8)) // 停了五个月才起来
	l.expect("三十一号", "10-31 100", "12-31 100", "01-31 100")
	l.expect("月底", "10-31 200", "11-30 200", "12-31 200", "01-31 200", "02-29 200")
	l.expect("每年", "02-29 300")
	l.expect("每两周", "10-04 400", "10-18 400", "11-01 400")
	l.expect("以前开始的", "10-15 500", "11-15 500", "12-15 500", "01-15 500", "02-15 500")
	list, err := l.FixedCosts(t.Context(), "主人")
	if err != nil || !list[len(list)-1].Ended() || list[len(list)-1].Name != "每两周" {
		t.Errorf("到头了的在最后：%+v %v", list, err)
	}
}

// 每次不一样的：到日子问，没说的一次一次留着，各说各的；说了数记在那一次的日子；这次没有的不再等；说过的、没有的那次再说是 ErrNotDue。
func TestVaryingFixedCost(t *testing.T) {
	l := newCashbook(t, on(2026, 10, 1, 9))
	power := l.add("电费", "", "FREQ=MONTHLY", date(2026, 10, 25))
	asks := func(want ...string) {
		t.Helper()
		var got []string
		for _, day := range l.fixed(power.ID).Asks {
			got = append(got, dayText(day))
		}
		if !slices.Equal(got, want) {
			t.Errorf("在等的是 %v，应是 %v", got, want)
		}
	}
	answer := func(dueOn time.Time, amount string) Answered {
		t.Helper()
		answered, err := l.AnswerFixed(t.Context(), "主人", power.ID, dueOn, amount, "")
		if err != nil {
			t.Fatal(err)
		}
		return answered
	}
	for month := time.October; month <= time.December; month++ {
		l.goTo(on(2026, month, 25, 1))
	}
	l.now = on(2026, 12, 26, 20)
	asks("2026-10-25", "2026-11-25", "2026-12-25")
	if answered := answer(time.Time{}, "8123"); answered.Day != date(2026, 12, 25) || answered.Expense == nil || answered.Expense.FixedAuto {
		t.Errorf("没说哪次的，记最近的：%+v", answered)
	}
	answer(date(2026, 10, 25), "7000")
	if _, err := l.SkipFixed(t.Context(), "主人", power.ID, date(2026, 11, 25)); err != nil {
		t.Fatal(err)
	}
	asks()
	l.expect("电费", "10-25 7000", "12-25 8123")
	for name, gone := range map[string]time.Time{"答过的": date(2026, 10, 25), "说过没有的": date(2026, 11, 25), "没有这一天": date(2026, 12, 1)} {
		if _, err := l.AnswerFixed(t.Context(), "主人", power.ID, gone, "1", ""); !errors.Is(err, ErrNotDue) {
			t.Errorf("%s：%v", name, err)
		}
		if _, err := l.SkipFixed(t.Context(), "主人", power.ID, gone); !errors.Is(err, ErrNotDue) {
			t.Errorf("%s，说没有：%v", name, err)
		}
	}
	for _, wrong := range []string{"0", "-5", "八千", ""} {
		if _, err := l.AnswerFixed(t.Context(), "主人", power.ID, time.Time{}, wrong, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q：%v", wrong, err)
		}
	}
	// 答过的那笔删了、撤销了：又回到在等；另外答过以后，原来那笔放不回去（不然记两遍）
	latest := func() changes.Change {
		t.Helper()
		list, err := l.Changes(t.Context(), "主人", changes.Query{Limit: 1, Kinds: []changes.Kind{changes.KindExpense}})
		if err != nil {
			t.Fatal(err)
		}
		return list[0]
	}
	wrong := latest()
	if _, err := l.UndoChange(t.Context(), "主人", wrong.ID); err != nil {
		t.Fatal(err)
	}
	asks("2026-10-25")
	answer(date(2026, 10, 25), "7100")
	if _, err := l.RedoChange(t.Context(), "主人", wrong.ID); !errors.Is(err, changes.ErrChanged) {
		t.Errorf("那一次另外记过了，放不回去：%v", err)
	}
	l.expect("电费", "10-25 7100", "12-25 8123")
	// 停了的先不问，重开以后还在；改成固定金额的，以前没说的照样等
	l.goTo(on(2027, 1, 25, 1))
	for _, patch := range []FixedPatch{{Paused: new(true)}, {Paused: new(false)}, {Amount: new("9000")}} {
		if _, err := l.AmendFixed(t.Context(), "主人", power.ID, patch); err != nil {
			t.Fatal(err)
		}
		asking, err := l.AskingFixed(t.Context(), "主人")
		if paused := patch.Paused != nil && *patch.Paused; err != nil || (len(asking) == 0) != paused {
			t.Errorf("在问的：%v %v（停了 %v）", asking, err, paused)
		}
	}
	asks("2027-01-25")
	if recorded := l.goTo(on(2027, 2, 25, 1)); recorded != 1 {
		t.Errorf("改成固定金额以后自动记：%d", recorded)
	}
	asks("2027-01-25")
}

// 没说的最多留 MaxAsks 次，最早的去掉；没记上的写得出来：那个月没说的，和那个月里去掉的。
func TestUnansweredFixedCostsPileUp(t *testing.T) {
	l := newCashbook(t, on(2026, 1, 1, 9))
	power := l.add("电费", "", "FREQ=MONTHLY", date(2026, 1, 25))
	l.goTo(on(2027, 2, 26, 1)) // 停机一年多，一次补上：十四次，去掉最早的两次
	f := l.fixed(power.ID)
	if len(f.Asks) != MaxAsks || f.Asks[0] != date(2026, 3, 25) || f.Next != date(2027, 3, 25) {
		t.Errorf("留着的：%v，下一次 %s", f.Asks, dayText(f.Next))
	}
	missed := func(month time.Time) (days []string) {
		list, err := l.Unrecorded(t.Context(), "主人", month)
		if err != nil {
			t.Fatal(err)
		}
		for _, one := range list {
			for _, day := range one.Days {
				days = append(days, one.Fixed.Name+dayText(day))
			}
		}
		return days
	}
	if got := missed(on(2027, 2, 1, 0)); !slices.Equal(got, []string{"电费2026-01-25", "电费2026-02-25", "电费2027-02-25"}) {
		t.Errorf("2 月没记上的：%v", got)
	}
	if got := missed(on(2027, 1, 1, 0)); !slices.Equal(got, []string{"电费2027-01-25"}) {
		t.Errorf("1 月没记上的：%v", got)
	}
	if _, err := l.AnswerFixed(t.Context(), "主人", power.ID, date(2027, 1, 25), "5000", ""); err != nil {
		t.Fatal(err)
	}
	if got := missed(on(2027, 1, 1, 0)); len(got) != 0 {
		t.Errorf("说了就不算：%v", got)
	}
}

// 没到日子先说了这次多少：现在不记账，到那天照它记、日子写那天；再说一次以后面的为准；改了金额照新的；换了日子还是那个数；停过一阵的不算数。
func TestSayingHowMuchBeforeTheDay(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 24, 10))
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	power := l.add("电费", "", "FREQ=MONTHLY", date(2026, 12, 27))
	say := func(f FixedCost, amount string) {
		t.Helper()
		if answered, err := l.AnswerFixed(t.Context(), "主人", f.ID, time.Time{}, amount, ""); err != nil || answered.Expense != nil || answered.Day != l.fixed(f.ID).Next || answered.Fixed.Said.Decimal() != amount {
			t.Fatalf("还没到日子：%+v %v", answered, err)
		}
	}
	say(rent, "79000")
	say(rent, "78000")
	say(power, "8123")
	l.expect("房租")
	l.open() // 重启也记得
	if _, err := l.AmendFixed(t.Context(), "主人", power.ID, FixedPatch{Start: new(date(2026, 12, 28))}); err != nil {
		t.Fatal(err)
	}
	l.goTo(on(2026, 12, 28, 1))
	l.expect("房租", "12-27 78000")
	l.expect("电费", "12-28 8123")
	if f := l.fixed(power.ID); len(f.Asks) != 0 || f.Said != nil {
		t.Errorf("记上了，不用再问：%+v", f)
	}
	list, _ := l.Changes(t.Context(), "主人", changes.Query{Limit: 1, Kinds: []changes.Kind{changes.KindExpense}})
	if _, err := l.UndoChange(t.Context(), "主人", list[0].ID); err != nil {
		t.Fatal(err)
	}
	if f := l.fixed(power.ID); len(f.Asks) != 1 {
		t.Errorf("照先说的记的撤销了：接着等 %+v", f)
	}
	say(rent, "70000")
	if f, err := l.AmendFixed(t.Context(), "主人", rent.ID, FixedPatch{Amount: new("85000")}); err != nil || f.Said != nil {
		t.Errorf("之后又改了金额，照新的：%+v %v", f, err)
	}
	say(rent, "70000")
	for _, paused := range []bool{true, false} {
		l.now = l.now.AddDate(0, 2, 0)
		if _, err := l.AmendFixed(t.Context(), "主人", rent.ID, FixedPatch{Paused: &paused}); err != nil {
			t.Fatal(err)
		}
	}
	if f := l.fixed(rent.ID); f.Said != nil {
		t.Errorf("停过一阵：%+v", f)
	}
}

// 一个月合计：每年、每两个月、每周的摊到每个月，每月 31 号的只算有 31 号的月份；每次不一样的只数几条；停了的不算；没有汇率的写明。
func TestMonthlyFixed(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 1, 9))
	l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	l.add("会费", "12000", "FREQ=YEARLY;COUNT=2", date(2026, 12, 27))
	l.add("水费", "6000", "FREQ=MONTHLY;INTERVAL=2", date(2026, 12, 27))
	l.add("月底的", "1200", "FREQ=MONTHLY", date(2026, 12, 31))
	l.add("保洁", "1000", "FREQ=WEEKLY", date(2026, 12, 7))
	l.add("电费", "", "FREQ=MONTHLY", date(2026, 12, 27))
	stopped := l.add("健身房", "9999", "FREQ=MONTHLY", date(2026, 12, 27))
	if _, err := l.AmendFixed(t.Context(), "主人", stopped.ID, FixedPatch{Paused: new(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.CreateFixed(t.Context(), "主人", FixedInput{Name: "云", Amount: "20", Currency: "USD", Rule: "FREQ=MONTHLY", Start: date(2026, 12, 5)}); err != nil {
		t.Fatal(err)
	}
	got, err := l.MonthlyFixed(t.Context(), "主人", "JPY", money.SameCurrencyOnly{})
	if err != nil || got.Counted != 6 || got.Varying != 1 || !slices.Equal(got.Total.Missing, []string{"USD"}) {
		t.Fatalf("合计：%+v %v", got, err)
	}
	if yen := got.Total.Amount.Value(); yen < 80000+1000+3000+700+4340 || yen > 80000+1000+3000+700+4355 { // 每周的一个月 4.35 次上下
		t.Errorf("合计 %v 日元", yen)
	}
}

// 改金额、改日子只管以后的；这一期记过了又改日子，这一期不再记一次；停下期间的不补；删了找得回来。
func TestAmendingFixedCosts(t *testing.T) {
	l := newCashbook(t, on(2026, 11, 1, 9))
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 11, 25))
	l.goTo(on(2026, 11, 26, 9))
	amend := func(patch FixedPatch) FixedCost {
		t.Helper()
		f, err := l.AmendFixed(t.Context(), "主人", rent.ID, patch)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	moved := date(2026, 11, 27)
	if f := amend(FixedPatch{Start: &moved, Rule: new("FREQ=MONTHLY"), Amount: new("82000")}); f.Next != date(2026, 12, 27) {
		t.Errorf("25 号记过了，改成 27 号：下一次 %s", f.Next)
	}
	l.goTo(on(2026, 12, 28, 9))
	l.expect("房租", "11-25 80000", "12-27 82000")
	amend(FixedPatch{Paused: new(true)})
	l.goTo(on(2027, 2, 28, 9))
	if f := amend(FixedPatch{Paused: new(false)}); f.Next != date(2027, 3, 27) {
		t.Errorf("停的那段不补：下一次 %s", f.Next)
	}
	// 说了下次没有，再停、重开：那次照样没有
	if _, err := l.SkipFixed(t.Context(), "主人", rent.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	amend(FixedPatch{Paused: new(true)})
	if f := amend(FixedPatch{Paused: new(false)}); f.Next != date(2027, 4, 27) {
		t.Errorf("说过没有的那次，重开以后：下一次 %s", f.Next)
	}
	if _, err := l.DeleteFixed(t.Context(), "主人", rent.ID); err != nil {
		t.Fatal(err)
	}
	l.goTo(on(2027, 3, 28, 9))
	list, _ := l.Changes(t.Context(), "主人", changes.Query{Limit: 1, Kinds: []changes.Kind{changes.KindFixedCost}})
	if _, err := l.UndoChange(t.Context(), "主人", list[0].ID); err != nil {
		t.Fatal(err)
	}
	if f := l.fixed(rent.ID); f.Next != date(2027, 4, 27) || *f.Amount != money.Of(82000, "JPY") {
		t.Errorf("找回来：%+v", f)
	}
	l.expect("房租", "11-25 80000", "12-27 82000")
	for name, input := range map[string]FixedInput{
		"没有名字": {Currency: "JPY", Rule: "FREQ=MONTHLY", Start: date(2027, 4, 1)}, "没有规则": {Name: "x", Currency: "JPY", Start: date(2027, 4, 1)},
		"不是那一天": {Name: "x", Currency: "JPY", Rule: "FREQ=WEEKLY;BYDAY=MO", Start: date(2027, 4, 1)}, "一天几次": {Name: "x", Currency: "JPY", Rule: "FREQ=HOURLY;INTERVAL=6", Start: date(2027, 4, 1)},
		"没有这个分类": {Name: "x", Currency: "JPY", Category: "没有", Rule: "FREQ=MONTHLY", Start: date(2027, 4, 1)}, "不是币种": {Name: "x", Currency: "日元", Rule: "FREQ=MONTHLY", Start: date(2027, 4, 1)},
		"金额是零": {Name: "x", Currency: "JPY", Amount: "0", Rule: "FREQ=MONTHLY", Start: date(2027, 4, 1)},
	} {
		if _, err := l.CreateFixed(t.Context(), "主人", input); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s：%v", name, err)
		}
	}
	if _, err := l.FixedCost(t.Context(), "别人", rent.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的看不到：%v", err)
	}
}

// 和主人自己记的对上：先记过同样名字、同样金额的不另记；名字不一样的照记，工具提醒是哪条的哪次，说了是同一笔就只留主人记的；远的对不上。
func TestFixedCostMeetsTheOwnersEntry(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 1, 9))
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	early := l.spend("房租 ", "80000", on(2026, 12, 25, 10))
	if likely, ok, err := l.MaybeFixed(t.Context(), "主人", early); err != nil || !ok || likely.Fixed.ID != rent.ID || likely.Recorded || likely.Day != date(2026, 12, 27) {
		t.Errorf("还没到日子：%+v %v %v", likely, ok, err)
	}
	if l.goTo(on(2026, 12, 27, 1)) != 0 {
		t.Error("记过了，不另记")
	}
	l.expect("房租", "12-25 80000")
	l.goTo(on(2027, 1, 27, 1))
	said := l.spend("交给房东", "80000", on(2027, 1, 28, 10))
	likely, ok, err := l.MaybeFixed(t.Context(), "主人", said)
	if err != nil || !ok || !likely.Recorded {
		t.Fatalf("自动记过了：%+v %v %v", likely, ok, err)
	}
	if _, err := l.SettleWith(t.Context(), "主人", rent.ID, said.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	l.expect("房租", "12-25 80000")
	l.expect("交给房东", "01-28 80000")
	l.goTo(on(2027, 2, 27, 1))
	l.expect("房租", "12-25 80000", "02-27 80000")
	if likely, ok, _ := l.MaybeFixed(t.Context(), "主人", l.spend("午饭", "1200", on(2027, 2, 27, 12))); ok {
		t.Errorf("不像的不提：%+v", likely)
	}
	if _, err := l.SettleWith(t.Context(), "主人", rent.ID, l.spend("别的", "80000", on(2027, 3, 10, 12)).ID, time.Time{}); !errors.Is(err, ErrNotThisOne) {
		t.Errorf("离得太远：%v", err)
	}
	// 小票找像的那笔时，固定支出的多看几天
	paid := on(2027, 2, 23, 12)
	found, err := l.billings(t.Context(), Receipt{Person: "主人", Draft: &Draft{SpentAt: &paid, Currency: "JPY", Total: "80000"}})
	if err != nil || len(found) != 1 || !found[0].Sure || found[0].Slots[0].Recorded == nil || found[0].Slots[0].Recorded.FixedDay != "2027-02-27" {
		t.Errorf("四天前付的，认得出是自动记的那笔：%+v %v", found, err)
	}
}

// 随机的先后：到日子记账的事务中间随时断（服务端被强行结束），起来再来；每条每个该记的日子恰好一笔，问的恰好停在最新的一次。
func TestFixedCostsSurviveCrashes(t *testing.T) {
	for seed := range uint64(12) {
		random := rand.New(rand.NewPCG(seed, 1))
		l := newCashbook(t, on(2026, 1, 5, 9))
		rent, power := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 1, 27)), l.add("电费", "", "FREQ=MONTHLY", date(2026, 1, 20))
		weekly := l.add("会费", "500", "FREQ=WEEKLY", date(2026, 1, 6))
		undone, dropped := map[string]bool{}, 0
		for day := on(2026, 1, 5, 3); day.Before(on(2026, 7, 1, 0)); day = day.AddDate(0, 0, 1+random.IntN(9)) { // 有时停几天才起来
			l.now = day
			for range 1 + random.IntN(3) {
				ctx, cancel := context.WithCancel(t.Context())
				after := time.Duration(random.IntN(1500)) * time.Microsecond
				timer := time.AfterFunc(after, cancel) // 中间断掉：没提交的事务都退回去
				if _, err := l.RecordDue(ctx, everyone); err != nil {
					dropped++
				}
				timer.Stop()
				cancel()
				if random.IntN(3) == 0 {
					l.open()
				}
			}
			l.goTo(day)
			if list, err := l.Changes(t.Context(), "主人", changes.Query{Limit: 1, Kinds: []changes.Kind{changes.KindExpense}}); err == nil && len(list) == 1 && list[0].Status.CanUndo && random.IntN(6) == 0 {
				if _, err := l.UndoChange(t.Context(), "主人", list[0].ID); err != nil {
					t.Fatal(err)
				}
				undone[list[0].Items[0].ID] = !undone[list[0].Items[0].ID] // 最近那条可能就是上次的撤销：再撤一次是找回来
			}
		}
		l.goTo(on(2026, 6, 30, 23))
		rows, err := l.store.db.QueryContext(t.Context(), `SELECT id, fixed_cost_id, fixed_day, deleted_at IS NOT NULL FROM expenses WHERE fixed_cost_id <> '' ORDER BY fixed_day`)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for rows.Next() {
			var id, fixed, day string
			var deleted bool
			if err := rows.Scan(&id, &fixed, &day, &deleted); err != nil {
				t.Fatal(err)
			}
			if deleted != undone[id] {
				t.Errorf("种子 %d：%s 撤销了没有对不上", seed, day)
			}
			got[fixed] = append(got[fixed], day)
		}
		rows.Close()
		var months, weeks []string
		for month := time.January; month <= time.June; month++ {
			months = append(months, dayText(date(2026, month, 27)))
		}
		for day := date(2026, 1, 6); day.Before(date(2026, 7, 1)); day = day.AddDate(0, 0, 7) {
			weeks = append(weeks, dayText(day))
		}
		if !slices.Equal(got[rent.ID], months) || !slices.Equal(got[weekly.ID], weeks) || len(got[power.ID]) != 0 || len(l.fixed(power.ID).Asks) != 6 {
			t.Errorf("种子 %d（断了 %d 次）：房租 %q\n会费 %q\n在问 %v", seed, dropped, got[rent.ID], got[weekly.ID], l.fixed(power.ID).Asks)
		}
	}
}

// 连着三个月同一家店同样金额的问一次；答过不要的不再问；照着加的每月记；多买过几次的、断了的、已经是固定支出的不问。
func TestHabits(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 10, 9))
	for _, month := range []time.Month{10, 11, 12} {
		l.spend("Netflix", "1490", on(2026, month, 3, 8))
		l.spend("健身房", "7000", on(2026, month, 5, 8))
		l.spend("咖啡店", "450", on(2026, month, 1, 8))
		l.spend("咖啡店", "450", on(2026, month, 8, 8))
		l.spend("电费", fmt.Sprint(8000+int(month)), on(2026, month, 2, 8))
	}
	for _, month := range []time.Month{7, 8, 9} {
		l.spend("停了的", "300", on(2026, month, 3, 8))
	}
	found, err := l.FindHabits(t.Context(), "主人")
	if err != nil || len(found) != 2 || found[0].Name != "Netflix" || found[1].Name != "健身房" || dayText(found[0].Days[0]) != "2026-10-03" {
		t.Fatalf("%+v %v", found, err)
	}
	if again, err := l.FindHabits(t.Context(), "主人"); len(again) != 0 || err != nil {
		t.Errorf("只问一次：%+v %v", again, err)
	}
	if err := l.DismissHabit(t.Context(), "主人", found[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := l.AcceptHabit(t.Context(), "别人", found[0].ID, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的：%v", err)
	}
	f, err := l.AcceptHabit(t.Context(), "主人", found[0].ID, "zh")
	if err != nil || f.Next != date(2027, 1, 3) || f.Source != SourceHint {
		t.Fatalf("加成固定支出：%+v %v", f, err)
	}
	if left, _ := l.Habits(t.Context(), "主人"); len(left) != 0 {
		t.Errorf("都答过了：%+v", left)
	}
	l.goTo(on(2027, 1, 3, 1))
	l.spend("健身房", "7000", on(2027, 1, 5, 8))
	l.now = on(2027, 1, 6, 9)
	if again, _ := l.FindHabits(t.Context(), "主人"); len(again) != 0 {
		t.Errorf("说过不要的、已经加了的不再问：%+v", again)
	}
	l.expect("Netflix", "10-03 1490", "11-03 1490", "12-03 1490", "01-03 1490")
}

// 停用的账号先不记，恢复以后照日子补；彻底删账号时一起删，别人的不动；满了不再加。
func TestFixedCostsPerPerson(t *testing.T) {
	l := newCashbook(t, on(2026, 11, 1, 9))
	l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 11, 27))
	l.add("电费", "", "FREQ=MONTHLY", date(2026, 11, 27))
	if err := l.SetMonthlyTotal(t.Context(), "主人", new(money.Of(200000, "JPY"))); err != nil {
		t.Fatal(err)
	}
	if _, err := l.CreateFixed(t.Context(), "别人", FixedInput{Name: "房租", Amount: "500", Currency: "USD", Rule: "FREQ=MONTHLY", Start: date(2026, 11, 27)}); err != nil {
		t.Fatal(err)
	}
	l.now = on(2026, 11, 28, 9)
	if n, err := l.RecordDue(t.Context(), func(person string) bool { return person != "主人" }); n != 1 || err != nil {
		t.Errorf("只记别人的：%d %v", n, err)
	}
	l.expect("房租")
	l.goTo(on(2026, 12, 28, 9))
	l.expect("房租", "11-27 80000", "12-27 80000")
	if err := l.ErasePerson(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"fixed_costs", "fixed_cost_slots", "fixed_cost_hints", "expense_settings", "expenses"} {
		var left int
		if err := l.store.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE person = '主人'`).Scan(&left); err != nil || left != 0 {
			t.Errorf("彻底删账号以后 %s 里还有 %d 行 %v", table, left, err)
		}
	}
	mine, _ := l.FixedCosts(t.Context(), "主人")
	theirs, err := l.FixedCosts(t.Context(), "别人")
	if len(mine) != 0 || len(theirs) != 1 || err != nil {
		t.Errorf("删了 %d，留着 %d，%v", len(mine), len(theirs), err)
	}
	for i := range MaxFixedCosts {
		l.add(fmt.Sprint("第", i), "1", "FREQ=MONTHLY", date(2027, 1, 1))
	}
	if _, err := l.CreateFixed(t.Context(), "主人", FixedInput{Name: "多一条", Currency: "JPY", Rule: "FREQ=MONTHLY", Start: date(2027, 1, 1)}); !errors.Is(err, ErrFixedCostsFull) {
		t.Errorf("满了：%v", err)
	}
}
