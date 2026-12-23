package calendar

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 提醒在终端说的话。挂上的时候按准时响存一句；真的开口时按那一刻重新算（AlertText）：终端断过线、晚了补说的，
// 「还有多久」不能照原来的念。句式在 brain 的 phrases.json 里，每种语言一份，按日程建的时候的语言选。

// AlertText 实现 reminders.EventAlerts。
func (s *Service) AlertText(ctx context.Context, eventID string, lead time.Duration, at time.Time) (brain.AnnouncementLine, bool, error) {
	event, err := s.store.get(ctx, eventID)
	if errors.Is(err, ErrNotFound) {
		return brain.AnnouncementLine{}, false, nil
	}
	if err != nil {
		return brain.AnnouncementLine{}, false, err
	}
	return brain.AnnouncementLine{Text: s.alertText(event, lead, at, s.now()), FromOutside: event.FromOutside, Language: event.Language}, true, nil
}

// alertText 是 at 该响的那次提醒（提前 lead）在 now 说的话。有钟点的：还有多久、到点了（只念标题）、已经开始了；
// 全天的：那一天离今天还有几天。语音定的提醒标题就是要说的整句话，晚了也照念。
func (s *Service) alertText(event Event, lead time.Duration, at, now time.Time) string {
	if s.say == nil {
		return event.Title
	}
	start := at.Add(lead) // 全天的是那一天的 alertBase
	if event.AllDay {
		return s.allDayText(event, daysBetween(now.In(s.location), start.In(s.location)))
	}
	left := start.Sub(now).Round(time.Minute)
	switch {
	case left > 0:
		return s.say(event.Language, brain.PhraseCalendarAlertAhead,
			map[string]string{"title": event.Title, "span": brain.SpanText(s.say, event.Language, left)})
	case left < 0 && event.Origin != OriginReminder:
		return s.say(event.Language, brain.PhraseCalendarAlertStarted, map[string]string{"title": event.Title})
	}
	return event.Title
}

func (s *Service) allDayText(event Event, days int) string {
	key := brain.PhraseCalendarAlertInDays
	switch {
	case days <= 0:
		key = brain.PhraseCalendarAlertToday
	case days == 1:
		key = brain.PhraseCalendarAlertTomorrow
	case days == 2:
		key = brain.PhraseCalendarAlertInTwoDays
	}
	return s.say(event.Language, key, map[string]string{"title": event.Title, "days": strconv.Itoa(days)})
}

// daysBetween 是从 from 那天到 to 那天差几天（各按自己时区里的日期）。
func daysBetween(from, to time.Time) int {
	return int(dateOnly(to).Sub(dateOnly(from)).Hours() / 24)
}
