package calendar

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// 日程写成一份 iCalendar（RFC 5545），苹果、谷歌的日历都导得进。重复的按家里的时区写（换成 UTC 的话「每周一」会差一天），时区的规则也写在里面。

// farFuture 是「全部」的终点。
var farFuture = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// All 是这个人的全部日程（haro 自己的和手机日历同步进来的；删了的没有），重复的一条就是一条。
func (s *Service) All(ctx context.Context, person string) ([]Event, error) {
	return s.store.live(ctx, person, time.Unix(0, 0).AddDate(-100, 0, 0), farFuture)
}

const (
	icsLocalTime = "20060102T150405"
	icsUTC       = "20060102T150405Z"
	icsDate      = "20060102"
	// icsLineBytes 是一行最多几个字节，再长的折到下一行
	icsLineBytes = 75
	// icsZoneYears：时区的规则往后写几年
	icsZoneYears = 10
)

// icsWriter 一行一行写；出错以后不再写。
type icsWriter struct {
	into io.Writer
	err  error
}

func (w *icsWriter) line(text string) {
	for prefix := ""; w.err == nil; prefix = " " {
		cut := len(text)
		if limit := icsLineBytes - len(prefix); cut > limit {
			for cut = limit; !utf8.RuneStart(text[cut]); cut-- { // 不切断一个字
			}
		}
		_, w.err = io.WriteString(w.into, prefix+text[:cut]+"\r\n")
		if text = text[cut:]; text == "" {
			return
		}
	}
}

func (w *icsWriter) text(name, value string) {
	if value != "" {
		w.line(name + ":" + icsText(value))
	}
}

// icsText 转义一段字。
func icsText(value string) string {
	value = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(value)
	return strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\n", `\n`).Replace(value)
}

// WriteICS 把 events 写成一份 iCalendar；location 是家里的时区。
func WriteICS(into io.Writer, events []Event, location *time.Location, now time.Time) error {
	w := &icsWriter{into: into}
	w.line("BEGIN:VCALENDAR")
	w.line("VERSION:2.0")
	w.line("PRODID:-//haro//export//ZH")
	w.line("CALSCALE:GREGORIAN")
	first := now
	for _, event := range events {
		if !event.AllDay && event.Start.Before(first) {
			first = event.Start
		}
	}
	w.zone(location, first, now.AddDate(icsZoneYears, 0, 0))
	for _, event := range events {
		w.event(event, location, now)
	}
	w.line("END:VCALENDAR")
	return w.err
}

// zone 写出 location 在这段时间里每次换偏移的时候。
func (w *icsWriter) zone(location *time.Location, from, to time.Time) {
	w.line("BEGIN:VTIMEZONE")
	w.line("TZID:" + location.String())
	for at := from.In(location); at.Before(to); {
		start, end := at.ZoneBounds()
		name, offset := at.Zone()
		before := offset
		if start.IsZero() { // 从来没换过
			start = time.Unix(0, 0).In(location)
		} else {
			_, before = start.Add(-time.Second).In(location).Zone()
		}
		kind := map[bool]string{true: "DAYLIGHT", false: "STANDARD"}[at.IsDST()]
		w.line("BEGIN:" + kind)
		w.line("DTSTART:" + start.Add(time.Duration(before)*time.Second).UTC().Format(icsLocalTime)) // 换之前那边的钟点
		w.line("TZOFFSETFROM:" + icsOffset(before))
		w.line("TZOFFSETTO:" + icsOffset(offset))
		w.line("TZNAME:" + name)
		w.line("END:" + kind)
		if end.IsZero() {
			break
		}
		at = end.In(location)
	}
	w.line("END:VTIMEZONE")
}

func icsOffset(seconds int) string {
	sign := "+"
	if seconds < 0 {
		sign, seconds = "-", -seconds
	}
	return fmt.Sprintf("%s%02d%02d", sign, seconds/3600, seconds%3600/60)
}

func (w *icsWriter) event(event Event, location *time.Location, now time.Time) {
	at := func(name string, moment time.Time) string {
		if event.AllDay {
			return name + ";VALUE=DATE:" + moment.UTC().Format(icsDate)
		}
		return name + ";TZID=" + location.String() + ":" + moment.In(location).Format(icsLocalTime)
	}
	w.line("BEGIN:VEVENT")
	w.line("UID:" + event.ID + "@haro")
	w.line("DTSTAMP:" + now.UTC().Format(icsUTC))
	if !event.CreatedAt.IsZero() {
		w.line("CREATED:" + event.CreatedAt.UTC().Format(icsUTC))
	}
	w.line(at("DTSTART", event.Start))
	if event.End.After(event.Start) {
		w.line(at("DTEND", event.End))
	}
	if event.Rule != "" {
		w.line("RRULE:" + strings.Join(strings.Fields(strings.TrimPrefix(event.Rule, "RRULE:")), ""))
	}
	for _, excluded := range event.Exdates {
		w.line(at("EXDATE", excluded))
	}
	w.text("SUMMARY", event.Title)
	w.text("LOCATION", event.Location)
	w.text("DESCRIPTION", event.Notes)
	w.text("CATEGORIES", event.CalendarName)
	leads := slices.Clone(event.Alerts)
	slices.Sort(leads)
	for _, lead := range slices.Compact(leads) {
		w.line("BEGIN:VALARM")
		w.line("ACTION:DISPLAY")
		w.text("DESCRIPTION", event.Title)
		w.line(fmt.Sprintf("TRIGGER:-PT%dM", int(lead/time.Minute)))
		w.line("END:VALARM")
	}
	w.line("END:VEVENT")
}
