// Package changeview 把一次改动（internal/changes 记的）写成给主人看的内容：动到的是哪一条、改了哪几项、每一项改之前和改之后。
// 只交回数据，写成字由 brain.Phrases 按语言做。App 的卡片、对话里要主人先点头的修改用的是同一套。
package changeview

import (
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/recurrence"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/watches"
)

// EventItem 是给主人看的一条日程：重复的写明动到哪，只动某一次、某一次和以后的写那一次的时间。
func EventItem(event calendar.Event, scope calendar.Scope) brain.ActionItem {
	item := brain.ActionItem{Label: event.Title, At: event.Start, AllDay: event.AllDay, FromOutside: event.FromOutside}
	if event.Rule == "" {
		return item
	}
	item.Scope = scope.Kind
	if item.Scope == "" {
		item.Scope = calendar.ScopeAll
	}
	if item.Scope != calendar.ScopeAll && !scope.At.IsZero() {
		item.At = scope.At
	}
	return item
}

// NoteItem 是给主人看的一条记住的事。
func NoteItem(note notes.Note) brain.ActionItem { return brain.ActionItem{Label: note.Content} }

// ExpenseItem 是给主人看的一笔账。
func ExpenseItem(expense expenses.Expense) brain.ActionItem {
	return brain.ActionItem{Label: expense.Merchant, At: expense.SpentAt, Amount: expense.Total, FromOutside: expense.FromOutside}
}

// FixedCostItem 是给主人看的一条固定支出。
func FixedCostItem(f expenses.FixedCost) brain.ActionItem {
	item := brain.ActionItem{Label: f.Name, FromOutside: f.FromOutside}
	if f.Amount != nil {
		item.Amount = *f.Amount
	}
	return item
}

// FixedCostFields 是一条固定支出从 before 改成 after 改了哪几项。
func FixedCostFields(before, after expenses.FixedCost, category CategoryNamer) []brain.ActionItem {
	var fields fieldList
	fields.add(brain.FieldFixedOn, before.Paused != after.Paused, fixedValue(before), fixedValue(after))
	fields.text(brain.FieldFixedName, before.Name, after.Name)
	fields.add(brain.FieldFixedAmount, !sameAmount(before, after), fixedAmount(before), fixedAmount(after))
	fields.add(brain.FieldRepeat, before.Rule != after.Rule, FixedRepeat(before.Rule), FixedRepeat(after.Rule))
	fields.add(brain.FieldFixedStart, !before.Start.Equal(after.Start), dayValue(before.Start), dayValue(after.Start))
	if category != nil {
		fields.add(brain.FieldCategory, before.Category != after.Category, category(before.Category), category(after.Category))
	}
	fields.text(brain.FieldPayment, before.PaymentMethod, after.PaymentMethod)
	fields.text(brain.FieldNotes, before.Note, after.Note)
	return fields
}

func fixedValue(f expenses.FixedCost) brain.ItemValue {
	if f.Paused {
		return brain.ItemValue{Phrase: brain.PhraseWatchOff}
	}
	return brain.ItemValue{Phrase: brain.PhraseFixedOn}
}

func sameAmount(a, b expenses.FixedCost) bool {
	return (a.Amount == nil) == (b.Amount == nil) && (a.Amount == nil || *a.Amount == *b.Amount)
}

func fixedAmount(f expenses.FixedCost) brain.ItemValue {
	if f.Amount == nil {
		return brain.ItemValue{Phrase: brain.PhraseFixedVaries}
	}
	return brain.ItemValue{Amount: *f.Amount}
}

func dayValue(day time.Time) brain.ItemValue {
	return brain.ItemValue{Time: &brain.TimeSpan{Start: day, End: day.AddDate(0, 0, 1), AllDay: true}}
}

// fixedRepeats 是固定支出常用的几种多久一次、写不成平常那几句的怎么说；表单里能选的也是这些。
var fixedRepeats = []struct{ rule, phrase string }{{"FREQ=MONTHLY", ""}, {"FREQ=MONTHLY;BYMONTHDAY=-1", brain.PhraseFixedMonthEnd}, {"FREQ=MONTHLY;INTERVAL=2", brain.PhraseFixedTwoMonths},
	{"FREQ=MONTHLY;INTERVAL=3", brain.PhraseFixedThreeMonths}, {"FREQ=MONTHLY;INTERVAL=6", brain.PhraseFixedHalfYear}, {"FREQ=YEARLY", ""}, {"FREQ=WEEKLY", ""},
	{"FREQ=WEEKLY;INTERVAL=2", brain.PhraseFixedTwoWeeks}}

// FixedRules 是新建、改固定支出时能选的多久一次（RRULE 一行）。
func FixedRules() []string {
	rules := make([]string, 0, len(fixedRepeats))
	for _, known := range fixedRepeats {
		rules = append(rules, known.rule)
	}
	return rules
}

// FixedRepeat 是一条固定支出多久一次。
func FixedRepeat(rule string) brain.ItemValue {
	for _, known := range fixedRepeats {
		if known.phrase != "" && strings.EqualFold(known.rule, rule) {
			return brain.ItemValue{Phrase: known.phrase}
		}
	}
	return repeatValue(recurrence.Describe(rule, time.UTC))
}

// TodoItem 是给主人看的一件要办的；scope 是重复的动到哪（calendar.ScopeAll 整个系列、ScopeThis 只这一次，空 = 不写），办完了的、
// 不重复的都不写。
func TodoItem(todo todos.Todo, scope string) brain.ActionItem {
	item := brain.ActionItem{Label: todo.Title, At: todo.Due.At, AllDay: todo.Due.DateOnly, FromOutside: todo.FromOutside}
	if todo.Repeats() && !todo.Done() {
		item.Scope = scope
	}
	return item
}

// WatchItem 是给主人看的盯着的一件。
func WatchItem(watch watches.Watch) brain.ActionItem {
	return brain.ActionItem{Label: watch.What, FromOutside: watch.FromOutside}
}

// WatchFields 是盯着的一件从 before 改成 after 改了哪几项。
func WatchFields(before, after watches.Watch) []brain.ActionItem {
	var fields fieldList
	fields.add(brain.FieldWatching, before.Paused != after.Paused, watchingValue(before), watchingValue(after))
	fields.text(brain.FieldWhat, before.What, after.What)
	switch {
	case before.Kind == watches.KindPage:
		fields.text(brain.FieldTarget, before.Target.URL, after.Target.URL)
	case before.Target.Topic != nil && after.Target.Topic != nil:
		fields.text(brain.FieldTarget, before.Target.Topic.Search, after.Target.Topic.Search)
	default:
		fields.add(brain.FieldTarget, before.TargetChanged(after), brain.ItemValue{}, brain.ItemValue{Phrase: brain.PhraseItemEdited})
	}
	fields.add(brain.FieldEvery, before.Every != after.Every, everyValue(before), everyValue(after))
	fields.add(brain.FieldUntil, !before.Until.Equal(after.Until), brain.ItemValue{Time: &brain.TimeSpan{Start: before.Until}}, brain.ItemValue{Time: &brain.TimeSpan{Start: after.Until}})
	fields.add(brain.FieldTellNow, before.TellNow != after.TellNow, tellNowValue(before), tellNowValue(after))
	fields.add(brain.FieldOnce, before.Once != after.Once, onceValue(before), onceValue(after))
	return fields
}

func watchingValue(watch watches.Watch) brain.ItemValue {
	if watch.Paused {
		return brain.ItemValue{Phrase: brain.PhraseWatchOff}
	}
	return brain.ItemValue{Phrase: brain.PhraseWatchOn}
}

func everyValue(watch watches.Watch) brain.ItemValue {
	return brain.ItemValue{EveryHours: int(watch.Every / time.Hour)}
}

func tellNowValue(watch watches.Watch) brain.ItemValue {
	if watch.TellNow {
		return brain.ItemValue{Phrase: brain.PhraseWatchTellNow}
	}
	return brain.ItemValue{Phrase: brain.PhraseWatchTellDaily}
}

func onceValue(watch watches.Watch) brain.ItemValue {
	if watch.Once {
		return brain.ItemValue{Phrase: brain.PhraseWatchOnce}
	}
	return brain.ItemValue{Phrase: brain.PhraseWatchOngoing}
}

// CategoryNamer 给账目的分类起名字：固定的给固定的话里的键，自己加的照原样。
type CategoryNamer func(key string) brain.ItemValue

// CategoryValue 是一个分类的名字；custom 是主人自己加的（键 → 名字）。
func CategoryValue(key string, custom map[string]string) brain.ItemValue {
	switch {
	case key == "":
		return brain.ItemValue{}
	case custom[key] != "":
		return brain.ItemValue{Text: custom[key]}
	case slices.Contains(expenses.BuiltinCategories, key):
		return brain.ItemValue{Phrase: brain.PhraseExpenseCategory + key}
	}
	return brain.ItemValue{Phrase: brain.PhraseExpenseCategory + "deleted"}
}

// Fields 是一次修改改了哪几项。不是修改、内容清掉了的没有。
func Fields(change changes.Change, location *time.Location, categories CategoryNamer) ([]brain.ActionItem, error) {
	main := change.Items[0]
	if change.Action != changes.ActionUpdated || main.Cleared {
		return nil, nil
	}
	switch change.Kind {
	case changes.KindMemory:
		before, err := notes.NoteInChange(change, main, main.Before)
		if err != nil {
			return nil, err
		}
		after, err := notes.NoteInChange(change, main, main.After)
		return NoteFields(before, after), err
	case changes.KindExpense:
		before, err := expenses.ExpenseInChange(change, main, main.Before)
		if err != nil {
			return nil, err
		}
		after, err := expenses.ExpenseInChange(change, main, main.After)
		return ExpenseFields(before, after, categories), err
	case changes.KindTodo:
		before, err := todos.TodoInChange(change, main, main.Before, location)
		if err != nil {
			return nil, err
		}
		after, err := todos.TodoInChange(change, main, main.After, location)
		return TodoFields(before, after, location), err
	case changes.KindFixedCost:
		before, err := expenses.FixedInChange(change, main, main.Before)
		if err != nil {
			return nil, err
		}
		after, err := expenses.FixedInChange(change, main, main.After)
		return FixedCostFields(before, after, categories), err
	case changes.KindWatch:
		before, err := watches.WatchInChange(change, main, main.Before)
		if err != nil {
			return nil, err
		}
		after, err := watches.WatchInChange(change, main, main.After)
		return WatchFields(before, after), err
	}
	sides, err := calendar.SidesOfChange(change)
	if err != nil || sides.Before == nil || sides.After == nil {
		return nil, err
	}
	return EventFields(*sides.Before, *sides.After, calendar.Scope{Kind: change.Scope, At: change.Occurrence}, location), nil
}

// fieldList 收集改了的几项；前后一样的不算。
type fieldList []brain.ActionItem

func (l *fieldList) add(name string, changed bool, was, now brain.ItemValue) {
	if changed {
		*l = append(*l, brain.ActionItem{Kind: brain.ItemField, Label: name, Was: was, Now: now})
	}
}

func (l *fieldList) text(name, was, now string) {
	l.add(name, was != now, brain.ItemValue{Text: was}, brain.ItemValue{Text: now})
}

// count 是一组东西（明细、图片）：多了、少了的写从几项到几项，一样多的只说改过了。
func (l *fieldList) count(name string, changed bool, was, now int) {
	if was == now {
		l.add(name, changed, brain.ItemValue{}, brain.ItemValue{Phrase: brain.PhraseItemEdited})
		return
	}
	l.add(name, changed, brain.ItemValue{Count: was}, brain.ItemValue{Count: now})
}

// EventFields 是一条日程从 before 改成 after 改了哪几项；scope 是管到哪。
func EventFields(before, after calendar.Event, scope calendar.Scope, location *time.Location) []brain.ActionItem {
	var fields fieldList
	title := brain.FieldTitle
	if after.Origin == calendar.OriginReminder {
		title = brain.FieldSays
	}
	fields.text(title, before.Title, after.Title)
	clockOnly := before.Rule != "" && after.Rule != "" && scope.Kind == calendar.ScopeAll && !before.AllDay && !after.AllDay &&
		sameDay(before.Start.In(location), after.Start.In(location))
	fields.add(brain.FieldTime, !before.Start.Equal(after.Start) || !before.End.Equal(after.End) || before.AllDay != after.AllDay,
		timeValue(before, clockOnly), timeValue(after, clockOnly))
	was, now := calendar.RepetitionOf(before, location), calendar.RepetitionOf(after, location)
	if !before.Start.Equal(after.Start) || scope.Kind == calendar.ScopeFuture { // 截止、剩下几次跟着时间、跟着从哪次起变的：不算主人改了重复
		if was.Freq == now.Freq && slices.Equal(was.Days, now.Days) {
			now = was
		}
	}
	repeats := scope.Kind != calendar.ScopeThis && before.Rule != after.Rule && !was.Same(now)
	fields.add(brain.FieldRepeat, repeats, repeatValue(was), repeatValue(now))
	fields.add(brain.FieldAlerts, before.AllDay != after.AllDay && len(before.Alerts)+len(after.Alerts) > 0 || !sameAlerts(before.Alerts, after.Alerts),
		AlertsValue(before), AlertsValue(after))
	fields.add(brain.FieldImportant, before.Important != after.Important, importantValue(before), importantValue(after))
	fields.text(brain.FieldLocation, before.Location, after.Location)
	fields.text(brain.FieldNotes, before.Notes, after.Notes)
	return fields
}

func importantValue(event calendar.Event) brain.ItemValue {
	if event.Important {
		return brain.ItemValue{Phrase: brain.PhraseImportant}
	}
	return brain.ItemValue{Phrase: brain.PhraseNotImportant}
}

func sameDay(a, b time.Time) bool { return a.Format(time.DateOnly) == b.Format(time.DateOnly) }

func timeValue(event calendar.Event, clockOnly bool) brain.ItemValue {
	return brain.ItemValue{Time: &brain.TimeSpan{Start: event.Start, End: event.End, AllDay: event.AllDay, ClockOnly: clockOnly}}
}

func repeatValue(repeats calendar.Repetition) brain.ItemValue {
	return brain.ItemValue{Repeat: &brain.Repeat{Unit: brain.RepeatUnit(repeats.Freq), Days: repeats.Days, Count: repeats.Count, Until: repeats.Until}}
}

func sameAlerts(a, b []time.Duration) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// AlertsValue 是一条日程提醒哪几次：早的在前。
func AlertsValue(event calendar.Event) brain.ItemValue {
	value := &brain.ItemAlerts{}
	for _, lead := range slices.Backward(slices.Sorted(slices.Values(event.Alerts))) {
		alert := brain.ItemAlert{Lead: lead}
		if event.AllDay {
			days, clock := calendar.AllDayAlertAt(lead)
			alert = brain.ItemAlert{AllDay: true, Days: days, Clock: clock}
		}
		value.Alerts = append(value.Alerts, alert)
	}
	return brain.ItemValue{Alerts: value}
}

// carryPhrases 是记住的事要不要每次都带着的说法。
var carryPhrases = map[memory.Carry]string{memory.CarryEssential: brain.PhraseCarryEssential, memory.CarryUsual: brain.PhraseCarryUsual,
	memory.CarryNone: brain.PhraseCarryNone}

// CarryValue 是要不要每次都带着。
func CarryValue(carry memory.Carry) brain.ItemValue {
	return brain.ItemValue{Phrase: carryPhrases[carry]}
}

// NoteFields 是一条记住的事从 before 改成 after 改了哪几项。
func NoteFields(before, after notes.Note) []brain.ActionItem {
	var fields fieldList
	fields.text(brain.FieldContent, before.Content, after.Content)
	was, now := memory.CarryOf(before), memory.CarryOf(after)
	fields.add(brain.FieldCarry, was != now, CarryValue(was), CarryValue(now))
	return fields
}

// TodoFields 是一件要办的从 before 改成 after 改了哪几项。
func TodoFields(before, after todos.Todo, location *time.Location) []brain.ActionItem {
	var fields fieldList
	fields.text(brain.FieldTitle, before.Title, after.Title)
	fields.add(brain.FieldDone, before.Done() != after.Done(), doneValue(before), doneValue(after))
	fields.add(brain.FieldDue, !before.Due.Equal(after.Due), dueValue(before.Due), dueValue(after.Due))
	was, now := repetitionOf(before.Repeat, location), repetitionOf(after.Repeat, location)
	fields.add(brain.FieldRepeat, before.Repeat.Rule != after.Repeat.Rule && !was.Same(now), repeatValue(was), repeatValue(now))
	fields.text(brain.FieldNotes, before.Notes, after.Notes)
	return fields
}

// TodoReopened 是要动的几件都改成没办的那一项（取消打勾时接在后面，写明不是打勾）。
func TodoReopened() brain.ActionItem {
	return brain.ActionItem{Kind: brain.ItemField, Label: brain.FieldDone, Was: brain.ItemValue{Phrase: brain.PhraseTodoDone},
		Now: brain.ItemValue{Phrase: brain.PhraseTodoOpen}}
}

// OutreachFields 是怎么找主人从 before 改成 after 改了哪几项：每一类走哪条路、安静时段、临时安静、早晚的简报。
func OutreachFields(before, after outreach.View) []brain.ActionItem {
	var fields fieldList
	routes := map[outreach.Kind]outreach.Route{}
	for _, kind := range before.Kinds {
		routes[kind.Kind] = kind.Route
	}
	for _, kind := range after.Kinds {
		was := routes[kind.Kind]
		fields.add(brain.FieldReach+string(kind.Kind), was != kind.Route, routeValue(was), routeValue(kind.Route))
	}
	was, now := before.Quiet, after.Quiet
	fields.add(brain.FieldQuietHours, was.Enabled != now.Enabled || now.Enabled && (was.Start != now.Start || was.End != now.End), quietValue(was), quietValue(now))
	fields.add(brain.FieldQuietUntil, !before.QuietUntil.Equal(after.QuietUntil), quietUntilValue(before.QuietUntil), quietUntilValue(after.QuietUntil))
	briefings := map[outreach.Edition]outreach.BriefingView{}
	for _, briefing := range before.Briefings {
		briefings[briefing.Edition] = briefing
	}
	for _, briefing := range after.Briefings {
		was := briefings[briefing.Edition]
		fields.add(brain.FieldBriefing+string(briefing.Edition), was.Enabled != briefing.Enabled || briefing.Enabled && was.At != briefing.At,
			briefingValue(was), briefingValue(briefing))
	}
	return fields
}

func quietUntilValue(until time.Time) brain.ItemValue {
	if until.IsZero() {
		return brain.ItemValue{Phrase: brain.PhraseQuietNone}
	}
	return brain.ItemValue{Time: &brain.TimeSpan{Start: until}}
}

func briefingValue(briefing outreach.BriefingView) brain.ItemValue {
	if !briefing.Enabled {
		return brain.ItemValue{Phrase: brain.PhraseBriefingOff}
	}
	return brain.ItemValue{Time: &brain.TimeSpan{Start: clockOn(1, briefing.At), ClockOnly: true}}
}

// clockOn 是第 day 天的那个钟点（从 0 点起 since）：只拿来写钟点，是哪一天不要紧。
func clockOn(day int, since time.Duration) time.Time {
	return time.Date(2000, time.January, day, int(since/time.Hour), int(since%time.Hour/time.Minute), 0, 0, time.Local)
}

func routeValue(route outreach.Route) brain.ItemValue {
	return brain.ItemValue{Phrase: brain.PhraseReachRoute + string(route)}
}

// quietValue 是安静时段几点到几点（只有钟点，跨过半夜的结束在第二天）。
func quietValue(quiet outreach.QuietView) brain.ItemValue {
	if !quiet.Enabled {
		return brain.ItemValue{Phrase: brain.PhraseQuietNone}
	}
	ends := 1
	if quiet.End < quiet.Start {
		ends = 2
	}
	return brain.ItemValue{Time: &brain.TimeSpan{Start: clockOn(1, quiet.Start), End: clockOn(ends, quiet.End), ClockOnly: true}}
}

func doneValue(todo todos.Todo) brain.ItemValue {
	if todo.Done() {
		return brain.ItemValue{Phrase: brain.PhraseTodoDone}
	}
	return brain.ItemValue{Phrase: brain.PhraseTodoOpen}
}

func dueValue(due todos.Deadline) brain.ItemValue {
	switch {
	case due.IsZero():
		return brain.ItemValue{}
	case due.DateOnly: // 全天的写法：到第二天（不含）
		return brain.ItemValue{Time: &brain.TimeSpan{Start: due.At, End: due.At.AddDate(0, 0, 1), AllDay: true}}
	}
	return brain.ItemValue{Time: &brain.TimeSpan{Start: due.At}}
}

// TodoRepeat 是一件要办的怎么重复。
func TodoRepeat(todo todos.Todo, location *time.Location) brain.ItemValue {
	return repeatValue(repetitionOf(todo.Repeat, location))
}

func repetitionOf(repeat todos.Repeat, location *time.Location) recurrence.Repetition {
	if repeat.DateOnly {
		location = time.UTC
	}
	return recurrence.Describe(repeat.Rule, location)
}

// ExpenseFields 是一笔账从 before 改成 after 改了哪几项。
func ExpenseFields(before, after expenses.Expense, categories CategoryNamer) []brain.ActionItem {
	var fields fieldList
	fields.text(brain.FieldMerchant, before.Merchant, after.Merchant)
	fields.add(brain.FieldTotal, before.Total != after.Total, brain.ItemValue{Amount: before.Total}, brain.ItemValue{Amount: after.Total})
	fields.add(brain.FieldTime, !before.SpentAt.Equal(after.SpentAt), brain.ItemValue{Time: &brain.TimeSpan{Start: before.SpentAt}},
		brain.ItemValue{Time: &brain.TimeSpan{Start: after.SpentAt}})
	fields.add(brain.FieldCategory, before.Category != after.Category, categories(before.Category), categories(after.Category))
	fields.text(brain.FieldPayment, before.PaymentMethod, after.PaymentMethod)
	fields.text(brain.FieldNotes, before.Note, after.Note)
	fields.add(brain.FieldTax, !sameTax(before, after), taxValue(before), taxValue(after))
	fields.count(brain.FieldItems, !slices.EqualFunc(before.Items, after.Items, sameLine) && !onlyTheTotal(before, after), len(before.Items), len(after.Items))
	fields.count(brain.FieldImages, !slices.Equal(before.Images, after.Images), len(before.Images), len(after.Images))
	return fields
}

func taxValue(expense expenses.Expense) brain.ItemValue {
	if expense.Tax == nil {
		return brain.ItemValue{}
	}
	return brain.ItemValue{Amount: *expense.Tax}
}

func sameTax(before, after expenses.Expense) bool {
	return (before.Tax == nil) == (after.Tax == nil) && (before.Tax == nil || *before.Tax == *after.Tax)
}

func sameLine(a, b expenses.Item) bool {
	if (a.DiscountOf == nil) != (b.DiscountOf == nil) || a.DiscountOf != nil && *a.DiscountOf != *b.DiscountOf {
		return false
	}
	a.DiscountOf, b.DiscountOf = nil, nil
	return a == b
}

// onlyTheTotal：只有一行明细、它就是合计的（语音记的那种），改金额时这一行跟着变，不另说明细改了。
func onlyTheTotal(before, after expenses.Expense) bool {
	return len(before.Items) == 1 && len(after.Items) == 1 && before.Items[0].Amount == before.Total && after.Items[0].Amount == after.Total &&
		before.Items[0].Name == after.Items[0].Name
}
