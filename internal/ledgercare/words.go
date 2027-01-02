package ledgercare

import (
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

// Words 把记账提醒、统计里比的那几句写成字；字在 internal/brain 的 phrases.json，按语言。
type Words struct{ Phrases brain.Phrases }

func (w Words) say(language, key string, values map[string]string) string {
	return w.Phrases.Say(language, key, values)
}

// Money 是写好的金额。
func (w Words) Money(language string, amount money.Amount) string {
	return w.Phrases.ValueText(language, brain.ItemValue{Amount: amount})
}

// Day 是写好的一天（00:00 UTC 的日子）。
func (w Words) Day(language string, day time.Time) string {
	return w.Phrases.TimeText(language, day, day.AddDate(0, 0, 1), true)
}

// DayOf 是写好的 at 那一天（按 at 自己的时区）。
func (w Words) DayOf(language string, at time.Time) string {
	return w.Day(language, time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC))
}

// MonthlyFixed 是固定支出一个月合计大约多少，另有几项每次不一样；一条都没有的为空。
func (w Words) MonthlyFixed(language string, monthly expenses.MonthlyFixed) string {
	key, values := brain.PhraseLedgerMonthly, map[string]string{"total": w.Money(language, monthly.Total.Amount), "count": strconv.Itoa(monthly.Varying)}
	switch {
	case monthly.Counted+monthly.Varying == 0:
		return ""
	case monthly.Counted == 0:
		key = brain.PhraseLedgerOnlyVarying
	case monthly.Varying > 0:
		key = brain.PhraseLedgerMonthlyVaries
	}
	return strings.Join(append([]string{w.say(language, key, values)}, w.missing(language, monthly.Total.Missing)...), "\n")
}

// MonthlyRest 是合计另外显示时，合计里没有的：几项每次不一样，哪几种币种没算进来；都算进来了的为空。
func (w Words) MonthlyRest(language string, monthly expenses.MonthlyFixed) string {
	var lines []string
	if monthly.Varying > 0 {
		key := brain.PhraseLedgerMonthlyRest
		if !monthly.Known() { // 没有合计可以「另有」
			key = brain.PhraseLedgerMonthlyVary
		}
		lines = append(lines, w.say(language, key, map[string]string{"count": strconv.Itoa(monthly.Varying)}))
	}
	return strings.Join(append(lines, w.missing(language, monthly.Total.Missing)...), "\n")
}

// missedDays：没记上的一条固定支出最多写几天，再多的只写一共几次。定值
const missedDays = 3

// Unrecorded 是没记上的固定支出。名字是照别人的字写的，写分类（同 Statement）。
func (w Words) Unrecorded(language string, list []expenses.Unrecorded, name func(string) string) string {
	comma := w.say(language, brain.PhraseListComma, nil)
	var items []string
	for _, one := range list {
		var days []string
		for _, day := range one.Days[:min(len(one.Days), missedDays)] {
			days = append(days, w.Day(language, day))
		}
		values := map[string]string{"what": one.Fixed.Name, "days": strings.Join(days, comma), "count": strconv.Itoa(len(one.Days))}
		if one.Fixed.FromOutside {
			values["what"] = name(one.Fixed.Category)
		}
		key := brain.PhraseLedgerMissedDays
		if len(one.Days) > missedDays {
			key = brain.PhraseLedgerMissedMore
		}
		items = append(items, w.say(language, key, values))
	}
	return w.say(language, brain.PhraseLedgerUnrecorded, map[string]string{"items": strings.Join(items, comma)})
}

func (w Words) categoryNamer(language string, list []expenses.Category) func(key string) string {
	names := map[string]string{"": w.say(language, brain.PhraseLedgerUncategorized, nil)}
	for _, category := range list {
		if names[category.Key] = category.Name; category.Builtin {
			names[category.Key] = w.say(language, brain.PhraseExpenseCategory+category.Key, nil)
		}
	}
	return func(key string) string {
		if name, ok := names[key]; ok {
			return name
		}
		return w.say(language, brain.PhraseExpenseCategory+"deleted", nil)
	}
}

func (w Words) compared(language, key string, found expenses.Comparison, row expenses.Compared, what string) string {
	return w.say(language, key, map[string]string{"what": what, "day": strconv.Itoa(found.Through.Day()), "months": strconv.Itoa(found.Months),
		"spent": w.Money(language, row.Spent), "usual": w.Money(language, row.Usual)})
}

// biggest 是最大的几笔。照小票、网页写的店名不写进主对话，写是哪天的：这句留在主对话里，写了的话之后让 haro 做什么都要先确认。统计里点得开、看得到店名。
func (w Words) biggest(language string, row expenses.Compared, location *time.Location) string {
	var items []string
	for _, expense := range row.Biggest {
		amount := w.Money(language, expense.Total)
		if expense.FromOutside {
			items = append(items, w.say(language, brain.PhraseLedgerItemOn, map[string]string{"day": w.DayOf(language, expense.SpentAt.In(location)), "amount": amount}))
		} else {
			items = append(items, w.say(language, brain.PhraseLedgerItem, map[string]string{"what": expense.Merchant, "amount": amount}))
		}
	}
	return w.say(language, brain.PhraseLedgerBiggestFew, map[string]string{"items": strings.Join(items, w.say(language, brain.PhraseListComma, nil))})
}

// OverTotal、OverCategory 是花多了的那句，后面写明最大的几笔；ComparedTotal、ComparedCategory 是统计里写的，多没多都这样写。
func (w Words) OverTotal(language string, found expenses.Comparison, row expenses.Compared, location *time.Location) string {
	return w.compared(language, brain.PhraseLedgerOverTotal, found, row, "") + w.biggest(language, row, location)
}
func (w Words) OverCategory(language string, found expenses.Comparison, row expenses.Compared, what string, location *time.Location) string {
	return w.compared(language, brain.PhraseLedgerOver, found, row, what) + w.biggest(language, row, location)
}
func (w Words) ComparedTotal(language string, found expenses.Comparison) string {
	return strings.Join(append([]string{w.compared(language, brain.PhraseLedgerComparedTotal, found, found.Total, "")}, w.missing(language, found.Missing)...), "\n")
}

// ComparedShort 是比平时多了、少了多少的一句短的；有没算进来的币种，写在长的那句里（ComparedTotal）。一笔都没算进来的没得比，写是哪几种币种。
func (w Words) ComparedShort(language string, found expenses.Comparison) string {
	if found.Total.Spent.Micros == 0 && found.Total.Usual.Micros == 0 && len(found.Missing) > 0 {
		return strings.Join(w.missing(language, found.Missing), "")
	}
	leaning, apart := found.Total.Leaning()
	key := brain.PhraseLedgerAboutUsual
	switch {
	case leaning == expenses.LessThanUsual && found.Ended:
		key = brain.PhraseLedgerLessUsual
	case leaning == expenses.LessThanUsual:
		key = brain.PhraseLedgerLessByNow
	case leaning == expenses.MoreThanUsual && found.Ended:
		key = brain.PhraseLedgerMoreUsual
	case leaning == expenses.MoreThanUsual:
		key = brain.PhraseLedgerMoreByNow
	}
	return w.say(language, key, map[string]string{"difference": w.Money(language, apart)})
}

func (w Words) ComparedCategory(language string, found expenses.Comparison, row expenses.Compared, what string) string {
	return w.compared(language, brain.PhraseLedgerCompared, found, row, what)
}

// missing 写明哪几种币种没有汇率、没算进来；都算进来了的没有这一句。
func (w Words) missing(language string, currencies []string) []string {
	if len(currencies) == 0 {
		return nil
	}
	return []string{w.say(language, brain.PhraseLedgerMissing, map[string]string{"currencies": strings.Join(currencies, w.say(language, brain.PhraseListComma, nil))})}
}

func (w Words) budget(language, near, used string, budget expenses.Budget) string {
	key, left := near, money.Amount{Micros: budget.Limit.Micros - budget.Spent.Micros, Currency: budget.Limit.Currency}
	if left.Micros <= 0 {
		key, left.Micros = used, -left.Micros
	}
	return w.say(language, key, map[string]string{"limit": w.Money(language, budget.Limit), "spent": w.Money(language, budget.Spent), "left": w.Money(language, left)})
}

// BudgetAlert 是每月总额用到八成、用完时说的那句；BudgetNote 是统计里写的。
func (w Words) BudgetAlert(language string, budget expenses.Budget) string {
	return w.budget(language, brain.PhraseLedgerBudgetNear, brain.PhraseLedgerBudgetUsed, budget)
}
func (w Words) BudgetNote(language string, budget expenses.Budget) string {
	return strings.Join(append([]string{w.budget(language, brain.PhraseLedgerBudgetNote, brain.PhraseLedgerBudgetOver, budget)}, w.missing(language, budget.Missing)...), "\n")
}

// Statement 是上月小结：一共多少、比前一个月多还是少、花得最多的几类、最大的一笔、固定支出占多少、固定支出里哪几次没记上。店名是照小票、网页写的时不写店名，写分类：
// 这句留在主对话里，写了的话之后让 haro 做什么都要先确认。
func (w Words) Statement(language string, summary expenses.Summary, unrecorded []expenses.Unrecorded, currency string, rates money.Converter, name func(string) string,
	location *time.Location) (string, error) {
	total, err := money.ConvertWhatCan(rates, summary.Sum, currency)
	if err != nil {
		return "", err
	}
	lines := []string{w.say(language, brain.PhraseLedgerStatement, map[string]string{"month": w.month(language, summary.From.In(location)), "total": w.Money(language, total.Amount),
		"count": strconv.Itoa(summary.Count)})}
	if len(summary.Previous) > 0 {
		previous, err := money.ConvertWhatCan(rates, summary.Previous, currency)
		if err != nil {
			return "", err
		}
		key, difference := brain.PhraseLedgerSame, money.Amount{Micros: total.Amount.Micros - previous.Amount.Micros, Currency: currency}
		switch {
		case difference.Micros > 0:
			key = brain.PhraseLedgerMore
		case difference.Micros < 0:
			key, difference.Micros = brain.PhraseLedgerLess, -difference.Micros
		}
		lines[0] += w.say(language, key, map[string]string{"difference": w.Money(language, difference)})
	}
	var top []string
	for _, group := range summary.Categories[:min(len(summary.Categories), statementTop)] {
		sum, err := money.ConvertWhatCan(rates, group.Sum, currency)
		if err != nil {
			return "", err
		}
		top = append(top, w.say(language, brain.PhraseLedgerItem, map[string]string{"what": name(group.Key), "amount": w.Money(language, sum.Amount)}))
	}
	lines = append(lines, w.say(language, brain.PhraseLedgerTop, map[string]string{"items": strings.Join(top, w.say(language, brain.PhraseListComma, nil))}))
	if biggest := summary.Biggest; biggest != nil {
		what := biggest.Merchant
		if biggest.FromOutside {
			what = name(biggest.Category)
		}
		lines = append(lines, w.say(language, brain.PhraseLedgerBiggest, map[string]string{"day": w.DayOf(language, biggest.SpentAt.In(location)),
			"what": what, "amount": w.Money(language, biggest.Total)}))
	}
	if len(summary.Fixed) > 0 && total.Amount.Micros > 0 {
		fixed, err := money.ConvertWhatCan(rates, summary.Fixed, currency)
		if err != nil {
			return "", err
		}
		lines = append(lines, w.say(language, brain.PhraseLedgerFixed, map[string]string{"fixed": w.Money(language, fixed.Amount),
			"percent": strconv.Itoa(int(100 * float64(fixed.Amount.Micros) / float64(total.Amount.Micros)))}))
	}
	if len(unrecorded) > 0 {
		lines = append(lines, w.Unrecorded(language, unrecorded, name))
	}
	return strings.Join(append(lines, w.missing(language, total.Missing)...), "\n"), nil
}

func (w Words) month(language string, month time.Time) string {
	return w.say(language, brain.PhraseLedgerMonth, map[string]string{"year": strconv.Itoa(month.Year()), "month": strconv.Itoa(int(month.Month()))})
}

// StatementReady 是早上的简报里带的一句：上月小结出来了，不念数字。
func (w Words) StatementReady(language string, month time.Time) string {
	return w.say(language, brain.PhraseLedgerReady, map[string]string{"month": w.month(language, month)})
}

// ExpiringReceipts 是小票快到期了；first 是最早的一张哪天删。
func (w Words) ExpiringReceipts(language string, count int, first time.Time) string {
	return w.say(language, brain.PhraseLedgerReceipts, map[string]string{"count": strconv.Itoa(count), "day": w.Day(language, time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC))})
}

// Habit 是看着像固定支出的规律；店名是照小票写的时不写（理由同 Statement）。
func (w Words) Habit(language string, habit expenses.Habit) string {
	key := brain.PhraseLedgerHabit
	if habit.FromOutside {
		key = brain.PhraseLedgerHabitUnnamed
	}
	return w.say(language, key, map[string]string{"name": habit.Name, "amount": w.Money(language, habit.Amount)})
}

// Habits 是一次认出来的几样；有一样的店名不能写的，都不写。
func (w Words) Habits(language string, habits []expenses.Habit) string {
	if len(habits) == 1 {
		return w.Habit(language, habits[0])
	}
	var names []string
	for _, habit := range habits {
		if !habit.FromOutside {
			names = append(names, habit.Name)
		}
	}
	key := brain.PhraseLedgerHabits
	if len(names) < len(habits) {
		key = brain.PhraseLedgerHabitsUnnamed
	}
	return w.say(language, key, map[string]string{"count": strconv.Itoa(len(habits)), "names": strings.Join(names, w.say(language, brain.PhraseListComma, nil))})
}

// HabitDays 是看到的是哪几天（App 里的说明）。
func (w Words) HabitDays(language string, habit expenses.Habit) string {
	days := make([]string, 0, len(habit.Days))
	for _, day := range habit.Days {
		days = append(days, w.Day(language, day))
	}
	return w.say(language, brain.PhraseLedgerHabitDays, map[string]string{"days": strings.Join(days, w.say(language, brain.PhraseListComma, nil)), "amount": w.Money(language, habit.Amount)})
}
