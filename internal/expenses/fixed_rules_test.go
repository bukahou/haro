package expenses

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/fieldissue"
)

// 同一个意思的规则存成同一种写法：模型写「每月 27 号」和表单选「每月」、从 27 号起是一回事。真的不一样的照原样。
func TestFixedCostRuleIsStoredInItsSimplestForm(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 24, 10))
	for i, c := range []struct {
		written string
		start   time.Time
		want    string
	}{
		{"FREQ=MONTHLY;BYMONTHDAY=27", date(2026, 12, 27), "FREQ=MONTHLY"},
		{"freq=monthly;interval=1;bymonthday=27", date(2026, 12, 27), "FREQ=MONTHLY"},
		{"FREQ=MONTHLY;BYMONTHDAY=31", date(2027, 1, 31), "FREQ=MONTHLY"},
		{"FREQ=MONTHLY;BYMONTHDAY=-1", date(2027, 1, 31), "FREQ=MONTHLY;BYMONTHDAY=-1"},
		{"FREQ=MONTHLY;BYMONTHDAY=28,29,30,31;BYSETPOS=-1", date(2027, 1, 31), "FREQ=MONTHLY;BYMONTHDAY=-1"},
		{"FREQ=MONTHLY;INTERVAL=2;BYMONTHDAY=27", date(2026, 12, 27), "FREQ=MONTHLY;INTERVAL=2"},
		{"FREQ=MONTHLY;INTERVAL=12", date(2026, 12, 27), "FREQ=YEARLY"},
		{"FREQ=YEARLY;BYMONTH=12;BYMONTHDAY=27", date(2026, 12, 27), "FREQ=YEARLY"},
		{"FREQ=WEEKLY;BYDAY=MO;WKST=MO", date(2026, 12, 28), "FREQ=WEEKLY"},
		{"FREQ=WEEKLY;INTERVAL=2;BYDAY=MO", date(2026, 12, 28), "FREQ=WEEKLY;INTERVAL=2"},
		{"FREQ=MONTHLY;BYMONTHDAY=27;COUNT=12", date(2026, 12, 27), "FREQ=MONTHLY;COUNT=12"},
		{"FREQ=MONTHLY;BYMONTHDAY=27;UNTIL=20271231", date(2026, 12, 27), "FREQ=MONTHLY;UNTIL=20271231"},
		{"FREQ=MONTHLY;INTERVAL=4;BYMONTHDAY=27", date(2026, 12, 27), "FREQ=MONTHLY;INTERVAL=4"},
		{"FREQ=MONTHLY;BYMONTHDAY=15,25", date(2027, 1, 15), "FREQ=MONTHLY;BYMONTHDAY=15,25"},
		{"FREQ=MONTHLY;BYDAY=2FR", date(2027, 1, 8), "FREQ=MONTHLY;BYDAY=2FR"},
		{"FREQ=WEEKLY;BYDAY=MO,TH", date(2026, 12, 28), "FREQ=WEEKLY;BYDAY=MO,TH"},
	} {
		f, err := l.CreateFixed(t.Context(), "主人", FixedInput{Name: string(rune('甲' + i)), Amount: "100", Currency: "JPY", Rule: c.written, Start: c.start, Source: SourceApp})
		if err != nil {
			t.Fatalf("%s: %v", c.written, err)
		}
		if f.Rule != c.want {
			t.Errorf("%s 存成了 %s，应是 %s", c.written, f.Rule, c.want)
		}
	}
	// 改日子时也一样：存着「每月」，改成 25 号起，不会说对不上
	f := l.add("房租", "80000", "FREQ=MONTHLY;BYMONTHDAY=27", date(2026, 12, 27))
	if moved, err := l.AmendFixed(t.Context(), "主人", f.ID, FixedPatch{Start: new(date(2026, 12, 25))}); err != nil || moved.Next != date(2026, 12, 25) || moved.Rule != "FREQ=MONTHLY" {
		t.Errorf("改成 25 号：%+v %v", moved, err)
	}
}

// 一样的不再加一条：不然每个月记两遍。写法、大小写、标点不一样的算一样；停了的、日子以外有一项不一样的照加。
func TestFixedCostIsNotAddedTwice(t *testing.T) {
	l := newCashbook(t, on(2026, 12, 24, 10))
	rent := l.add("房租", "80000", "FREQ=MONTHLY", date(2026, 12, 27))
	power := l.add("电费", "", "FREQ=MONTHLY", date(2026, 12, 27))
	add := func(name, amount, currency, rule string, start time.Time) (FixedCost, error) {
		return l.CreateFixed(t.Context(), "主人", FixedInput{Name: name, Amount: amount, Currency: currency, Rule: rule, Start: start, Source: SourceChat})
	}
	for _, again := range []struct {
		name, amount, rule string
		start              time.Time
		have               FixedCost
	}{{" 房租 ", "80000.00", "FREQ=MONTHLY;BYMONTHDAY=27", date(2026, 12, 27), rent}, {"房租", "80000", "FREQ=MONTHLY", date(2027, 1, 1), rent}, {"电费！", "", "FREQ=MONTHLY", date(2026, 12, 27), power}} {
		_, err := add(again.name, again.amount, "JPY", again.rule, again.start)
		if have, ok := AlreadyFixed(err); !ok || have.ID != again.have.ID {
			t.Errorf("%q %s：应说明已经有 %s：%v", again.name, again.amount, again.have.Name, err)
		}
	}
	for _, other := range [][4]string{{"房租", "85000", "JPY", "FREQ=MONTHLY"}, {"房租", "80000", "CNY", "FREQ=MONTHLY"}, {"房租", "80000", "JPY", "FREQ=MONTHLY;INTERVAL=2"}, {"房租", "", "JPY", "FREQ=MONTHLY"}} {
		if _, err := add(other[0], other[1], other[2], other[3], date(2026, 12, 27)); err != nil {
			t.Errorf("%v 不一样，照加：%v", other, err)
		}
	}
	if _, err := l.CreateFixed(t.Context(), "别人", FixedInput{Name: "房租", Amount: "80000", Currency: "JPY", Rule: "FREQ=MONTHLY", Start: date(2026, 12, 27)}); err != nil {
		t.Errorf("别人的不算：%v", err)
	}
	if _, err := l.AmendFixed(t.Context(), "主人", power.ID, FixedPatch{Paused: new(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := add("电费", "", "JPY", "FREQ=MONTHLY", date(2026, 12, 27)); err != nil {
		t.Errorf("停了的那条不算：%v", err)
	}
	list, err := l.FixedCosts(t.Context(), "主人")
	if rents := len(slices.DeleteFunc(list, func(f FixedCost) bool { return f.Name != "房租" })); err != nil || rents != 5 {
		t.Errorf("房租一共 %d 条 %v", rents, err)
	}
	if named, err := l.SameNamed(t.Context(), rent); err != nil || len(named) != 4 {
		t.Errorf("同名的另外几条：%d %v", len(named), err)
	}
}

// 每一种多久一次，拿建议的第一天去新建都建得成；再早的日子不在规则里，或者从那天起会跳过月份。哪天都一样：月初、月底、2 月底、闰年、年底。
func TestSuggestedStartIsAccepted(t *testing.T) {
	offRule := func(err error) bool {
		issue, ok := errors.AsType[*fieldissue.Issue](err)
		return ok && issue.Rule == "fixed_start"
	}
	for _, today := range []time.Time{on(2027, 1, 1, 9), on(2027, 1, 15, 0), on(2027, 1, 31, 23), on(2027, 2, 28, 9), on(2028, 2, 28, 9), on(2028, 2, 29, 9), on(2027, 4, 30, 9), on(2027, 12, 31, 23)} {
		l := newCashbook(t, today)
		for i, rule := range FixedRules {
			start, err := l.SuggestedStart(rule)
			if err != nil {
				t.Fatal(err)
			}
			if f := l.add(fmt.Sprintf("第 %d 样", i), "100", rule, start); !f.Next.Equal(start) || start.Before(l.today()) {
				t.Errorf("%s 的 %s：建议 %s，下一次是 %s", dayText(l.today()), rule, dayText(start), dayText(f.Next))
			}
			for day := l.today(); day.Before(start); day = day.AddDate(0, 0, 1) {
				if skips(t, rule, day) {
					continue
				}
				if _, err := l.CreateFixed(t.Context(), "主人", FixedInput{Name: "早几天", Amount: "100", Currency: "JPY", Rule: rule, Start: day, Source: SourceApp}); !offRule(err) {
					t.Errorf("%s 的 %s：%s 也行（%v），建议的是 %s", dayText(l.today()), rule, dayText(day), err, dayText(start))
				}
			}
		}
	}
}

// longestGap 是每种多久一次，两次最多隔几天：再多就是中间跳过了。
var longestGap = map[string]int{"FREQ=MONTHLY": 31, "FREQ=MONTHLY;BYMONTHDAY=-1": 31, "FREQ=MONTHLY;INTERVAL=2": 62, "FREQ=MONTHLY;INTERVAL=3": 92, "FREQ=MONTHLY;INTERVAL=6": 184,
	"FREQ=YEARLY": 366, "FREQ=WEEKLY": 7, "FREQ=WEEKLY;INTERVAL=2": 14}

// skips 判断从 first 起按 rule 记，中间有没有跳过的。
func skips(t *testing.T, rule string, first time.Time) bool {
	t.Helper()
	parsed, err := FixedCost{Rule: rule, Start: first}.rule()
	if err != nil || longestGap[rule] == 0 {
		t.Fatal(rule, err)
	}
	at := first
	for _, next := range parsed.Between(first, first.AddDate(5, 0, 0), true) { // 五年：闰年、平年的 2 月都有
		if next.After(at.AddDate(0, 0, longestGap[rule])) {
			return true
		}
		at = next
	}
	return false
}

// 建议的第一天，四年里每个月底、每一种都不会跳过；只有从今天起会跳过的才往后挪到下个月 1 号，别的照今天（「每月最后一天」照月底）。
func TestSuggestedStartNeverSkips(t *testing.T) {
	l := newCashbook(t, on(2027, 1, 1, 9))
	for day := date(2027, 1, 1); day.Before(date(2031, 1, 1)); day = day.AddDate(0, 0, 1) {
		if day.Day() > 1 && day.Day() < 27 { // 每个月都有的日子，头尾各看一两天就够
			continue
		}
		l.now = on(day.Year(), day.Month(), day.Day(), 9)
		for _, rule := range FixedRules {
			start, err := l.SuggestedStart(rule)
			if err != nil {
				t.Fatal(err)
			}
			want := day
			switch {
			case rule == "FREQ=MONTHLY;BYMONTHDAY=-1":
				want = date(day.Year(), day.Month()+1, 0)
			case skips(t, rule, day):
				want = date(day.Year(), day.Month()+1, 1)
			}
			if !start.Equal(want) || skips(t, rule, start) {
				t.Errorf("%s 的 %s：建议 %s，应是 %s", dayText(day), rule, dayText(start), dayText(want))
			}
		}
	}
	for _, c := range []struct { // 对照：写死的几个
		today, want time.Time
		rule        string
	}{
		{date(2027, 1, 31), date(2027, 2, 1), "FREQ=MONTHLY"}, {date(2027, 1, 29), date(2027, 2, 1), "FREQ=MONTHLY"}, {date(2027, 1, 28), date(2027, 1, 28), "FREQ=MONTHLY"},
		{date(2027, 12, 31), date(2028, 1, 1), "FREQ=MONTHLY;INTERVAL=6"}, {date(2027, 12, 30), date(2027, 12, 30), "FREQ=MONTHLY;INTERVAL=6"},
		{date(2028, 2, 29), date(2028, 3, 1), "FREQ=YEARLY"}, {date(2027, 12, 31), date(2027, 12, 31), "FREQ=YEARLY"}, {date(2027, 1, 31), date(2027, 1, 31), "FREQ=WEEKLY"},
	} {
		l.now = on(c.today.Year(), c.today.Month(), c.today.Day(), 9)
		if start, err := l.SuggestedStart(c.rule); err != nil || !start.Equal(c.want) {
			t.Errorf("%s 的 %s：%s %v，应是 %s", dayText(c.today), c.rule, dayText(start), err, dayText(c.want))
		}
	}
}
