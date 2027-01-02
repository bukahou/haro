package expenses

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
)

func (l *cashbook) latest(kind changes.Kind) changes.Change {
	l.t.Helper()
	list, err := l.Changes(l.t.Context(), "主人", changes.Query{Limit: 1, Kinds: []changes.Kind{kind}})
	if err != nil || len(list) == 0 {
		l.t.Fatal(list, err)
	}
	return list[0]
}

// nextShown 是改动记录里的那个样子写的下一次。
func (l *cashbook) nextShown(change changes.Change, state json.RawMessage) time.Time {
	l.t.Helper()
	shown, err := FixedInChange(change, change.Items[0], state)
	if err != nil {
		l.t.Fatal(err)
	}
	next, err := l.NextInChange(l.t.Context(), shown)
	if err != nil {
		l.t.Fatal(err)
	}
	return next
}

func (l *cashbook) undo(change changes.Change) {
	l.t.Helper()
	if _, err := l.UndoChange(l.t.Context(), "主人", change.ID); err != nil {
		l.t.Fatal(err)
	}
}

func (l *cashbook) amend(id string, patch FixedPatch) FixedCost {
	l.t.Helper()
	after, err := l.AmendFixed(l.t.Context(), "主人", id, patch)
	if err != nil {
		l.t.Fatal(err)
	}
	return after
}

// 自己记过上一次的，不当成这一次：隔得越密，前后认得越近。
func TestOwnRecordOfThePreviousTimeIsNotThisOne(t *testing.T) {
	for rule, days := range map[string]int{"FREQ=DAILY": 1, "FREQ=WEEKLY": 7, "FREQ=WEEKLY;INTERVAL=2": 14} {
		l := newCashbook(t, on(2026, 12, 20, 20))
		want := []string{}
		for back := 2; back >= 0; back-- { // 前三次都是自己记的
			day := on(2026, 12, 20-back*min(days, 7), 12)
			l.spend("健身", "2000", day)
			want = append(want, day.Format("01-02 ")+"2000")
		}
		first := date(2026, 12, 20).AddDate(0, 0, days)
		l.add("健身", "2000", rule, first)
		for i := range 3 {
			due := first.AddDate(0, 0, i*days)
			l.goTo(at(due, 13))
			want = append(want, due.Format("01-02 ")+"2000")
		}
		l.expect("健身", want...)
	}
	// 同一天的、近几天里最近的那笔认成这一次
	l := newCashbook(t, on(2026, 12, 20, 20))
	l.add("健身", "2000", "FREQ=WEEKLY", date(2026, 12, 27))
	far, near := l.spend("健身", "2000", on(2026, 12, 24, 9)), l.spend("健身", "2000", on(2026, 12, 26, 9))
	l.goTo(on(2026, 12, 29, 9))
	if got, _ := l.Expense(t.Context(), "主人", near.ID); got.FixedDay != "2026-12-27" {
		t.Errorf("最近的那笔：%+v", got)
	}
	if got, _ := l.Expense(t.Context(), "主人", far.ID); got.FixedDay != "" {
		t.Errorf("远的那笔不动：%+v", got)
	}
}

// 换了多久一次、换了日子、停很久再开：同一期不记两遍，下一期不漏。
func TestNextTimeAfterChangingTheSchedule(t *testing.T) {
	on20 := date(2026, 12, 20)
	for name, c := range map[string]struct {
		from  string
		rule  string
		start time.Time
		next  time.Time
	}{
		"每月换成每年":           {"FREQ=MONTHLY", "FREQ=YEARLY", date(2027, 1, 20), date(2027, 1, 20)},
		"每月换成每年，日子也换":      {"FREQ=MONTHLY", "FREQ=YEARLY", date(2027, 1, 5), date(2027, 1, 5)},
		"每月换成每半年":          {"FREQ=MONTHLY", "FREQ=MONTHLY;INTERVAL=6", date(2027, 1, 20), date(2027, 1, 20)},
		"每月换成每三个月":         {"FREQ=MONTHLY", "FREQ=MONTHLY;INTERVAL=3", date(2027, 1, 20), date(2027, 1, 20)},
		"每月换成每两个月":         {"FREQ=MONTHLY", "FREQ=MONTHLY;INTERVAL=2", date(2027, 1, 10), date(2027, 1, 10)},
		"每月换成每周":           {"FREQ=MONTHLY", "FREQ=WEEKLY", date(2026, 12, 27), date(2026, 12, 27)},
		"每年换成每月":           {"FREQ=YEARLY", "FREQ=MONTHLY", date(2027, 1, 20), date(2027, 1, 20)},
		"每周换成每月":           {"FREQ=WEEKLY", "FREQ=MONTHLY", date(2026, 12, 27), date(2026, 12, 27)},
		"每周换一天":            {"FREQ=WEEKLY", "FREQ=WEEKLY", date(2026, 12, 25), date(2026, 12, 25)},
		"每月 20 号换成 22 号":   {"FREQ=MONTHLY", "FREQ=MONTHLY", date(2026, 12, 22), date(2027, 1, 22)},
		"每年 20 号换成 27 号":   {"FREQ=YEARLY", "FREQ=YEARLY", date(2026, 12, 27), date(2027, 12, 27)},
		"每月换成每年，还是同一期里的一天": {"FREQ=MONTHLY", "FREQ=YEARLY", date(2026, 12, 25), date(2027, 12, 25)},
	} {
		l := newCashbook(t, on(2026, 12, 1, 9))
		f := l.add("Netflix", "1490", c.from, on20)
		l.goTo(on(2026, 12, 20, 9))
		l.now = on(2026, 12, 21, 9)
		after := l.amend(f.ID, FixedPatch{Rule: &c.rule, Start: &c.start})
		if !after.Next.Equal(c.next) {
			t.Errorf("%s：下一次成了 %s，应是 %s", name, dayText(after.Next), dayText(c.next))
		}
		// 撤销、重做一遍，还是一样的下一次；原来的规则也回得去
		change := l.latest(changes.KindFixedCost)
		shown, before := l.nextShown(change, change.Items[0].Current), l.nextShown(change, change.Items[0].Before)
		l.undo(change)
		if back := l.fixed(f.ID); !back.Next.Equal(f.nextAfter(t, on20)) {
			t.Errorf("%s：撤销以后下一次是 %s", name, dayText(back.Next))
		} else if !shown.Equal(c.next) || !before.Equal(back.Next) { // 卡片上写的：现在的和那一条的一样，改之前的和撤销以后的一样
			t.Errorf("%s：卡片上写的下一次是 %s，改之前的是 %s", name, dayText(shown), dayText(before))
		}
		if _, err := l.RedoChange(t.Context(), "主人", change.ID); err != nil || !l.fixed(f.ID).Next.Equal(c.next) {
			t.Errorf("%s：重做以后下一次是 %s，%v", name, dayText(l.fixed(f.ID).Next), err)
		}
		l.goTo(at(c.next, 9))
		l.expect("Netflix", "12-20 1490", c.next.Format("01-02 ")+"1490")
	}

	// 接着又挪一天：看的还是上次真的记的那一次
	l := newCashbook(t, on(2026, 12, 1, 9))
	f := l.add("Netflix", "1490", "FREQ=MONTHLY", on20)
	l.goTo(on(2026, 12, 20, 9))
	yearly, monthly := "FREQ=YEARLY", "FREQ=MONTHLY"
	for _, step := range []struct {
		rule        *string
		start, next time.Time
	}{{&yearly, date(2027, 1, 5), date(2027, 1, 5)}, {nil, date(2027, 1, 6), date(2027, 1, 6)}, {&monthly, date(2026, 12, 22), date(2027, 1, 22)}, {nil, date(2026, 12, 23), date(2027, 1, 23)}} {
		if after := l.amend(f.ID, FixedPatch{Rule: step.rule, Start: &step.start}); !after.Next.Equal(step.next) {
			t.Errorf("挪到 %s：下一次成了 %s", dayText(step.start), dayText(after.Next))
		}
	}

	// 停很久再开：停着的不补，重开以后照原来的日子
	l = newCashbook(t, on(2026, 12, 1, 9))
	f = l.add("Netflix", "1490", "FREQ=MONTHLY", on20)
	l.goTo(on(2026, 12, 20, 9))
	yes, no := true, false
	l.amend(f.ID, FixedPatch{Paused: &yes})
	l.goTo(on(2027, 6, 3, 9))
	if after := l.amend(f.ID, FixedPatch{Paused: &no}); !after.Next.Equal(date(2027, 6, 20)) {
		t.Errorf("停了半年再开：%s", dayText(after.Next))
	}
	l.goTo(on(2027, 6, 20, 9))
	l.expect("Netflix", "12-20 1490", "06-20 1490")
}

// 卡片上的下一次：提前答了、跳过了的也跟着往后挪；停了、到头了、删了的没有，找回来又有了；改之前是停着的没有。
func TestNextShownOnTheCard(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 1, 9))
	f := l.add("房租", "80000", "FREQ=MONTHLY;COUNT=3", date(2026, 12, 20))
	created := l.latest(changes.KindFixedCost)
	expect := func(what string, change changes.Change, state json.RawMessage, want time.Time) {
		t.Helper()
		if got := l.nextShown(change, state); !got.Equal(want) {
			t.Errorf("%s：%s，应是 %s", what, dayText(got), dayText(want))
		}
	}
	after := created.Items[0].After
	expect("刚加的", created, after, date(2026, 12, 20))
	if _, err := l.SkipFixed(t.Context(), "主人", f.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	expect("这次没有", created, after, date(2027, 1, 20))
	yes, no := true, false
	l.amend(f.ID, FixedPatch{Paused: &yes})
	stopped := l.latest(changes.KindFixedCost)
	expect("停了", stopped, stopped.Items[0].Current, time.Time{})
	expect("停之前", stopped, stopped.Items[0].Before, date(2027, 1, 20))
	l.amend(f.ID, FixedPatch{Paused: &no})
	resumed := l.latest(changes.KindFixedCost)
	expect("重开", resumed, resumed.Items[0].Current, date(2027, 1, 20))
	expect("重开之前是停着的", resumed, resumed.Items[0].Before, time.Time{})
	if _, err := l.DeleteFixed(t.Context(), "主人", f.ID); err != nil {
		t.Fatal(err)
	}
	deleted := l.latest(changes.KindFixedCost)
	expect("删了", deleted, deleted.Items[0].Before, time.Time{})
	expect("删了以后看加的那张", created, after, time.Time{})
	l.undo(deleted)
	expect("找回来", deleted, deleted.Items[0].Before, date(2027, 1, 20))
	l.goTo(on(2027, 2, 21, 9))
	expect("到头了", created, after, time.Time{})
	if !l.fixed(f.ID).Ended() {
		t.Error("对照：真的到头了")
	}
}

// 停了几个月的，停之前那个样子的下一次从今天往后算；到日子还没记时，和它自己的 Next 一样，不提前跳到下个月。
func TestNextShownOnTheCardLongAfter(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 1, 9))
	f := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 20))
	created := l.latest(changes.KindFixedCost)
	yes := true
	l.amend(f.ID, FixedPatch{Paused: &yes})
	stopped := l.latest(changes.KindFixedCost)
	l.goTo(on(2027, 3, 5, 9))
	if got := l.nextShown(stopped, stopped.Items[0].Before); !got.Equal(date(2027, 3, 20)) {
		t.Errorf("停了三个月，停之前：%s", dayText(got))
	}
	l.undo(stopped)
	if got := l.fixed(f.ID).Next; !got.Equal(date(2027, 3, 20)) {
		t.Errorf("对照：真的撤销以后是 %s", dayText(got))
	}
	l.now = on(2027, 3, 21, 9) // 过了日子，还没跑到自动记
	if got, next := l.nextShown(created, created.Items[0].After), l.fixed(f.ID).Next; !got.Equal(next) || !next.Equal(date(2027, 3, 20)) {
		t.Errorf("过了日子还没记：卡片 %s，它自己 %s", dayText(got), dayText(next))
	}
}

func (f FixedCost) nextAfter(t *testing.T, day time.Time) time.Time {
	t.Helper()
	rule, err := f.rule()
	if err != nil {
		t.Fatal(err)
	}
	return rule.After(day, false)
}

// 「就是同一笔」认错了：撤销那次删除，两笔都回到原来的样子；再重做又是一笔。
func TestSettlingWithTheWrongExpenseIsUndone(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 20, 9))
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	l.goTo(on(2026, 12, 27, 0))
	l.now = on(2026, 12, 27, 11)
	deposit := l.spend("押金", "80000", on(2026, 12, 27, 10))
	if _, err := l.SettleWith(t.Context(), "主人", rent.ID, deposit.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	change := l.latest(changes.KindExpense)
	link := func() string { return must[Expense](t)(l.Expense(t.Context(), "主人", deposit.ID)).FixedDay }
	if !change.Status.CanUndo || link() != "2026-12-27" {
		t.Fatalf("认上以后：%+v %q", change.Status, link())
	}
	for range 2 {
		l.undo(change)
		l.expect("房租", "12-27 80000")
		if link() != "" {
			t.Errorf("押金还算房租那次：%q", link())
		}
		if _, err := l.RedoChange(t.Context(), "主人", change.ID); err != nil {
			t.Fatal(err)
		}
		l.expect("房租")
		if link() != "2026-12-27" {
			t.Errorf("重做以后押金是那次的：%q", link())
		}
	}
	// 认上的那笔删了，再撤销：房租照样回得来
	if err := l.Delete(t.Context(), "主人", deposit.ID); err != nil {
		t.Fatal(err)
	}
	l.undo(change)
	l.expect("房租", "12-27 80000")
	l.undo(l.deletionOf(deposit.ID))
	if l.expect("押金", "12-27 80000"); link() != "" {
		t.Errorf("找回来的押金是平常的一笔：%q", link())
	}
}

func (l *cashbook) deletionOf(id string) changes.Change {
	l.t.Helper()
	list, err := l.Changes(l.t.Context(), "主人", changes.Query{Limit: 50, Kinds: []changes.Kind{changes.KindExpense}})
	at := slices.IndexFunc(list, func(change changes.Change) bool {
		return change.Action == changes.ActionDeleted && change.Items[0].ID == id
	})
	if err != nil || at < 0 {
		l.t.Fatal("没有删掉它的那次改动", err)
	}
	return list[at]
}

// 两处同时答：一处说了多少，另一处照旧的清单选「就是那笔」—— 后来的报那次没在等，先说的不动。自动记的照样认得。
func TestTwoDevicesAnswerTheSameTime(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 1, 9))
	power := l.add("电费", "", "FREQ=MONTHLY", date(2026, 12, 20))
	l.goTo(on(2026, 12, 21, 9))
	other := l.spend("便利店", "8123", on(2026, 12, 21, 9))
	must[Answered](t)(l.AnswerFixed(t.Context(), "主人", power.ID, date(2026, 12, 20), "8123", "JPY"))
	if _, err := l.SettleWith(t.Context(), "主人", power.ID, other.ID, date(2026, 12, 20)); !errors.Is(err, ErrNotDue) {
		t.Errorf("第二处：%v", err)
	}
	l.expect("电费", "12-20 8123")
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	l.goTo(on(2026, 12, 27, 9))
	paid := l.spend("转账", "80000", on(2026, 12, 27, 9))
	if _, err := l.SettleWith(t.Context(), "主人", rent.ID, paid.ID, date(2026, 12, 27)); err != nil {
		t.Errorf("自动记的：%v", err)
	}
}

// 提前付了、认成下一次，那笔又撤销了：那一次进「等你处理」，不会既不记也不问。答过两个多月的，删了那笔旧账不再问。
func TestSettledTimesAreAskedAgainForAWhile(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 20, 9))
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	l.now = on(2026, 12, 24, 9)
	paid := l.spend("转账", "80000", l.now)
	created := l.latest(changes.KindExpense)
	if _, err := l.SettleWith(t.Context(), "主人", rent.ID, paid.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if l.goTo(on(2026, 12, 27, 9)); len(l.fixed(rent.ID).Asks) != 0 {
		t.Error("付过了，不问")
	}
	l.undo(created)
	if asks := l.fixed(rent.ID).Asks; len(asks) != 1 || !asks[0].Equal(date(2026, 12, 27)) {
		t.Errorf("撤销以后在等 %v", asks)
	}

	l = newCashbook(t, on(2025, 1, 1, 9))
	power := l.add("电费", "", "FREQ=MONTHLY", date(2025, 1, 20))
	var answers []string
	for month := time.January; month <= time.December; month++ {
		l.goTo(on(2025, month, 20, 9))
		if month != time.March { // 三月那次一直没说
			answers = append(answers, must[Answered](t)(l.AnswerFixed(t.Context(), "主人", power.ID, date(2025, month, 20), "8000", "JPY")).Expense.ID)
		}
	}
	if err := l.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{answers[0], answers[len(answers)-1]} {
		if err := l.Delete(t.Context(), "主人", id); err != nil {
			t.Fatal(err)
		}
	}
	if asks := l.fixed(power.ID).Asks; !slices.EqualFunc(asks, []time.Time{date(2025, 3, 20), date(2025, 12, 20)}, time.Time.Equal) {
		t.Errorf("在等的：%v", asks)
	}
}

// 前几个月没怎么记账的不拿来比；一直记得不多的照样比。
func TestMonthsBarelyRecordedAreNotCompared(t *testing.T) {
	fill := func(l *cashbook, month time.Month, days int, each string) {
		for day := 1; day <= days; day++ {
			l.spend(fmt.Sprintf("店%d", day), each, on(2026, month, day, 12))
		}
	}
	l := newCashbook(t, on(2026, 12, 31, 9))
	fill(l, time.September, 30, "1500")
	fill(l, time.October, 4, "1500")
	fill(l, time.November, 5, "1500")
	fill(l, time.December, 20, "1500")
	if found, err := l.CompareMonth(t.Context(), "主人", "JPY", money.SameCurrencyOnly{}, date(2026, 12, 20)); err != nil || found != nil {
		t.Errorf("只有一个像样的月：%+v %v", found, err)
	}
	fill(l, time.October, 12, "1500")
	if found, err := l.CompareMonth(t.Context(), "主人", "JPY", money.SameCurrencyOnly{}, date(2026, 12, 20)); err != nil || found == nil || found.Months != 2 {
		t.Errorf("九月、十月能比：%+v %v", found, err)
	}
	l = newCashbook(t, on(2026, 12, 31, 9))
	fill(l, time.October, 6, "1500")
	fill(l, time.November, 6, "1500")
	fill(l, time.December, 8, "1500")
	if found, err := l.CompareMonth(t.Context(), "主人", "JPY", money.SameCurrencyOnly{}, date(2026, 12, 20)); err != nil || found == nil {
		t.Errorf("一直记得不多：%+v %v", found, err)
	}
}

// 看出来的规律：答过以后库里没有店名、金额、日子，也不再问；没答的，账删光了就不要了。
func TestHabitsDoNotOutliveTheExpenses(t *testing.T) {
	for _, answer := range []string{habitDismissed, habitAccepted, ""} {
		l := newCashbook(t, on(2026, 9, 1, 9))
		var ids []string
		record := func() {
			for month := time.September; month <= time.November; month++ {
				ids = append(ids, l.spend("心理诊所", "8000", on(2026, month, 3, 12)).ID)
			}
		}
		record()
		l.now = on(2026, 11, 4, 9)
		found := must[[]Habit](t)(l.FindHabits(t.Context(), "主人"))
		if len(found) != 1 {
			t.Fatal(found)
		}
		switch answer {
		case habitDismissed:
			if err := l.DismissHabit(t.Context(), "主人", found[0].ID); err != nil {
				t.Fatal(err)
			}
		case habitAccepted:
			f := must[FixedCost](t)(l.AcceptHabit(t.Context(), "主人", found[0].ID, "zh"))
			must[FixedCost](t)(l.DeleteFixed(t.Context(), "主人", f.ID))
		}
		if answer != "" { // 问过了，不再问
			if again := must[[]Habit](t)(l.FindHabits(t.Context(), "主人")); len(again) != 0 {
				t.Errorf("%s：又问 %+v", answer, again)
			}
		} else if err := l.Prune(t.Context()); err != nil || len(must[[]Habit](t)(l.Habits(t.Context(), "主人"))) != 1 {
			t.Errorf("账还在，规律留着：%v", err)
		}
		for _, id := range ids {
			if err := l.Delete(t.Context(), "主人", id); err != nil {
				t.Fatal(err)
			}
		}
		l.now = l.now.AddDate(0, 0, 31)
		if err := l.Prune(t.Context()); err != nil {
			t.Fatal(err)
		}
		rows := must[[]string](t)(l.dump("fixed_cost_hints"))
		if left := strings.Join(rows, "\n"); strings.Contains(left, "诊所") || strings.Contains(left, "8000") || strings.Contains(left, "-03") || (answer == "") != (left == "") {
			t.Errorf("%q 以后还留着：%s", answer, left)
		}
	}
}

// dump 是一张表里存着的全部（每行写成 JSON）。
func (l *cashbook) dump(table string) (rows []string, err error) {
	columns, err := l.store.db.QueryContext(l.t.Context(), `SELECT group_concat(name) FROM pragma_table_info('`+table+`')`)
	if err != nil {
		return nil, err
	}
	defer columns.Close()
	var names string
	for columns.Next() {
		if err := columns.Scan(&names); err != nil {
			return nil, err
		}
	}
	found, err := l.store.db.QueryContext(l.t.Context(), `SELECT json_array(`+names+`) FROM `+table)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	for found.Next() {
		var row string
		if err := found.Scan(&row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, found.Err()
}

// 随机交错：到日子、答、没有、认成同一笔、删账、撤销、重做、停开、改金额、换多久一次、删了找回、重启。没有一次记两遍的，到日子不出错，在等的不会越攒越多。
func TestFixedCostsUnderRandomEdits(t *testing.T) {
	rules := []string{"FREQ=MONTHLY", "FREQ=WEEKLY", "FREQ=MONTHLY;BYMONTHDAY=-1", "FREQ=MONTHLY;INTERVAL=2", "FREQ=YEARLY"}
	for seed := range uint64(24) {
		random := rand.New(rand.NewPCG(seed, 34))
		l := newCashbook(t, on(2026, 1, 5, 9))
		ctx := t.Context()
		var ids []string
		for i, amount := range []string{"", "", "500", "800"} {
			start := date(2026, 1, 6+i)
			if i == 2 {
				start = date(2026, 1, 31)
			}
			ids = append(ids, l.add(fmt.Sprintf("固定%d", i), amount, rules[i], start).ID)
		}
		var log []string
		for step := range 160 {
			id := ids[random.IntN(len(ids))]
			f, missing := l.FixedCost(ctx, "主人", id)
			due := time.Time{}
			if missing == nil && len(f.Asks) > 0 && random.IntN(2) == 0 {
				due = f.Asks[random.IntN(len(f.Asks))]
			}
			recent := must[[]Expense](t)(l.Expenses(ctx, "主人", Filter{From: l.now.AddDate(0, -2, 0), To: l.now.AddDate(0, 0, 1)}))
			var err error
			what := random.IntN(14)
			switch {
			case what < 3:
				l.now = l.now.Add(time.Duration(1+random.IntN(20*24)) * time.Hour)
				if _, err := l.RecordDue(ctx, everyone); err != nil {
					t.Fatalf("种子 %d：到日子出错 %v\n%v", seed, err, log)
				}
			case what < 5:
				_, err = l.AnswerFixed(ctx, "主人", id, due, fmt.Sprint(100+random.IntN(5)*100), "JPY")
			case what == 5:
				_, err = l.SkipFixed(ctx, "主人", id, due)
			case what == 6:
				l.spend(fmt.Sprintf("固定%d", random.IntN(4)), []string{"500", "800", "300"}[random.IntN(3)], l.now)
			case what == 7 && len(recent) > 0:
				_, err = l.SettleWith(ctx, "主人", id, recent[random.IntN(len(recent))].ID, due)
			case what == 8 && len(recent) > 0:
				err = l.Delete(ctx, "主人", recent[random.IntN(len(recent))].ID)
			case what == 9 || what == 10:
				list := must[[]changes.Change](t)(l.Changes(ctx, "主人", changes.Query{Limit: 12}))
				if len(list) == 0 {
					break
				}
				if one := list[random.IntN(len(list))]; random.IntN(3) > 0 {
					_, err = l.UndoChange(ctx, "主人", one.ID)
				} else {
					_, err = l.RedoChange(ctx, "主人", one.ID)
				}
			case what == 11 && missing == nil:
				paused, amount, rule := !f.Paused, []string{"", "500", "900"}[random.IntN(3)], rules[random.IntN(len(rules))]
				start := f.Next
				_, err = l.AmendFixed(ctx, "主人", id, []FixedPatch{{Paused: &paused}, {Amount: &amount}, {Rule: &rule, Start: &start}}[random.IntN(3)])
			case what == 12 && random.IntN(3) == 0:
				_, err = l.DeleteFixed(ctx, "主人", id)
			case what == 13:
				err = l.Prune(ctx)
			}
			log = append(log, fmt.Sprintf("%d. %s 第 %d 种 %s %v", step, l.now.In(tokyo).Format("01-02"), what, f.Name, err))
			for _, refused := range []error{ErrNotFound, ErrState, ErrNotDue, ErrNotThisOne, ErrInvalid, changes.ErrChanged, changes.ErrExpired, changes.ErrUndone, changes.ErrNotUndone, changes.ErrNotFound} {
				if errors.Is(err, refused) {
					err = nil
				}
			}
			var twice int
			errTwice := l.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM expenses WHERE fixed_cost_id <> '' AND deleted_at IS NULL GROUP BY fixed_cost_id, fixed_day HAVING COUNT(*) > 1)`).Scan(&twice)
			if err != nil || errTwice != nil || twice > 0 {
				t.Fatalf("种子 %d：%v %v，记了两遍的 %d 次\n%s", seed, err, errTwice, twice, strings.Join(log[max(0, len(log)-14):], "\n"))
			}
			for _, f := range must[[]FixedCost](t)(l.FixedCosts(ctx, "主人")) {
				if len(f.Asks) > MaxAsks+4 || !f.Paused && !f.Ended() && f.Next.Before(l.today()) && f.Next.Before(f.Last) {
					t.Fatalf("种子 %d：%s 在等 %d 次，下一次 %s，上一次 %s\n%s", seed, f.Name, len(f.Asks), dayText(f.Next), dayText(f.Last), strings.Join(log[max(0, len(log)-14):], "\n"))
				}
			}
		}
	}
}
