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
func (s *Service) AlertText(ctx context.Context, eventID string, lead time.Duration, at time.Time) (string, bool, error) {
	event, err := s.store.get(ctx, eventID)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return s.alertText(event, lead, at, s.now()), true, nil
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
			map[string]string{"title": event.Title, "span": s.spanText(event.Language, left)})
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

// spanText 是一段时间的念法（整分钟）：天、小时、分钟里最大的两个单位，满一天的不念分钟。
func (s *Service) spanText(language string, span time.Duration) string {
	if span >= 24*time.Hour {
		span = span.Round(time.Hour)
	}
	minutes := int(span / time.Minute)
	var parts []string
	for _, unit := range []struct {
		count     int
		one, many string
	}{
		{minutes / (24 * 60), brain.PhraseSpanDay, brain.PhraseSpanDays},
		{minutes / 60 % 24, brain.PhraseSpanHour, brain.PhraseSpanHours},
		{minutes % 60, brain.PhraseSpanMinute, brain.PhraseSpanMinutes},
	} {
		switch unit.count {
		case 0:
		case 1:
			parts = append(parts, s.say(language, unit.one, nil))
		default:
			parts = append(parts, s.say(language, unit.many, map[string]string{"count": strconv.Itoa(unit.count)}))
		}
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return s.say(language, brain.PhraseSpanPair, map[string]string{"first": parts[0], "second": parts[1]})
}

// daysBetween 是从 from 那天到 to 那天差几天（各按自己时区里的日期）。
func daysBetween(from, to time.Time) int {
	return int(dateOnly(to).Sub(dateOnly(from)).Hours() / 24)
}
