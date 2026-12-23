package briefing

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/todos"
)

// facts 是一份简报要说的事，还没写成字（和语言无关）。
type facts struct {
	edition outreach.Edition
	day     time.Time // 出的那天（00:00，家里的时区）
	about   time.Time // 安排、天气说的是哪天：早上那份是当天，晚上那份是第二天

	events    []calendar.Occurrence
	due       todos.Around
	weather   weatherFacts
	overnight []conversationstore.OutreachMessage
	receipts  int
	statement time.Time // 今天出的是哪个月的小结；零值 = 今天不出
}

// overnightScanned：找昨晚留下的时最多往回看几条没看过的。定值：一晚上留不下这么多
const overnightScanned = 50

// collect 把这一份要说的都取来。读不出来的返回错误：由调用的一方过一会儿再来，不拿半份当一份。
func (s *Service) collect(ctx context.Context, person string, edition outreach.Edition, day time.Time, lookUp lookup) (facts, error) {
	found := facts{edition: edition, day: day, about: day}
	if edition == outreach.EditionEvening {
		found.about = day.AddDate(0, 0, 1)
	}
	occurrences, err := s.opts.Calendar.Occurrences(ctx, person, found.about, found.about.AddDate(0, 0, 1))
	if err != nil {
		return found, err
	}
	for _, occurrence := range occurrences {
		if repeatsAsReminder(occurrence.Event) {
			continue
		}
		found.events = append(found.events, occurrence)
	}
	slices.SortStableFunc(found.events, func(a, b calendar.Occurrence) int { // 全天的在前；有钟点的本来就按时间排着
		return firstTrue(a.Event.AllDay, b.Event.AllDay)
	})
	if found.due, err = s.opts.Todos.DueAround(ctx, person); err != nil {
		return found, err
	}
	if s.opts.Receipts != nil {
		if found.receipts, err = s.opts.Receipts.AwaitingReceipts(ctx, person); err != nil {
			return found, err
		}
	}
	if s.opts.Ledger != nil && edition == outreach.EditionMorning {
		month, due, err := s.opts.Ledger.StatementOn(ctx, person, day)
		if err != nil {
			return found, err
		}
		if due {
			found.statement = month
		}
	}
	if edition == outreach.EditionMorning {
		if found.overnight, err = s.overnight(ctx, person, day); err != nil {
			return found, err
		}
	}
	found.weather, err = s.weatherOf(ctx, person, found.about, lookUp)
	return found, err
}

// repeatsAsReminder：语音定的、天天或每周响的提醒（吃药、倒垃圾）不算安排：到点自己会响，每天念一遍没有用。只响一次的算。
func repeatsAsReminder(event calendar.Event) bool {
	return event.Origin == calendar.OriginReminder && event.Rule != ""
}

func firstTrue(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// overnight 是昨晚留下的：前一天晚上那份的钟点以后、早上这份的钟点以前找过他、还没看过的，和没确认的要紧提醒（什么时候的都算，同一个提醒只留最近一次）。早的在前。
// 要办的不在里面（自己有一节），简报也不在里面。
func (s *Service) overnight(ctx context.Context, person string, day time.Time) ([]conversationstore.OutreachMessage, error) {
	if s.opts.Messages == nil {
		return nil, nil
	}
	since := clockOn(day.AddDate(0, 0, -1), s.opts.Settings.BriefingOf(person, outreach.EditionEvening).At)
	until := clockOn(day, s.opts.Settings.BriefingOf(person, outreach.EditionMorning).At)
	unseen, err := s.opts.Messages.OutreachMessages(ctx, person, conversationstore.OutreachQuery{Unseen: true, Limit: overnightScanned})
	unconfirmed, unconfirmedErr := s.opts.Messages.UnconfirmedOutreach(ctx, person, "")
	if err := errors.Join(err, unconfirmedErr); err != nil {
		return nil, err
	}
	left := outreach.LatestOfEach(unconfirmed) // 吃药这类每天的几天没应，不把别的都挤到「还有几件」里
	for _, message := range unseen {
		kind := outreach.Kind(message.Kind)
		if message.At.Before(since) || !message.At.Before(until) || kind == outreach.KindBriefing || kind == outreach.KindTodo || message.Answer.Unconfirmed() {
			continue
		}
		left = append(left, message)
	}
	slices.SortFunc(left, func(a, b conversationstore.OutreachMessage) int { return a.At.Compare(b.At) })
	return left, nil
}

// language 是这一份用哪种语言写：最近记的那一件的（没有就是空：照默认的）。
func (f facts) language() string {
	var language string
	var latest time.Time
	note := func(written string, at time.Time) {
		if written != "" && at.After(latest) {
			language, latest = written, at
		}
	}
	for _, occurrence := range f.events {
		note(occurrence.Event.Language, occurrence.Event.CreatedAt)
	}
	for _, list := range [][]todos.Todo{f.due.Today, f.due.Overdue, f.due.Tomorrow} {
		for _, todo := range list {
			note(todo.Language, todo.CreatedAt)
		}
	}
	return language
}

// clockOn 是 day（00:00）那天的几点（从 0 点起 since），按钟点算：换夏令时的那天也是说的那个钟点。
func clockOn(day time.Time, since time.Duration) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), int(since/time.Hour), int(since%time.Hour/time.Minute), 0, 0, day.Location())
}

// targets：每一行点开去哪。
func eventTarget(occurrence calendar.Occurrence) brain.OutreachTarget {
	return brain.OutreachTarget{Screen: outreach.ScreenCalendarEvent, ID: occurrence.Event.ID, OccurrenceStart: occurrence.Start}
}
