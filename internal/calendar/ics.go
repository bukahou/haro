package calendar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/recurrence"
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
	// icsRefresh 是订阅里写的「多久来取一次」：只是建议，来不来取由订阅的那边定
	icsRefresh = "PT1H"
	// icsUIDSuffix 接在日程的编号后面，合起来是写出去的 UID
	icsUIDSuffix = "@haro"
)

// writtenUID 认得出写出去的 UID：别的日历交回来时，编号前后可能还有它自己加的字。
var writtenUID = regexp.MustCompile(`([0-9a-f]{32})` + icsUIDSuffix)

// writtenByHaro 判断系统日历交来的一条是不是 person 自己在 haro 里的（删了的也算）：他把订阅、导出的文件加进了手机的日历，又同步回来了。
func (s *Service) writtenByHaro(ctx context.Context, person, externalID string) (bool, error) {
	found := writtenUID.FindStringSubmatch(externalID)
	if found == nil {
		return false, nil
	}
	event, err := s.store.get(ctx, found[1])
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && event.Person == person, err
}

// icsWriter 一行一行写；出错以后不再写。
type icsWriter struct {
	into io.Writer
	err  error
	// subscribed：订阅用的，知道地址的人都看得到。只写标题、时间、地点（和标准要求的 DTSTAMP）；不写提醒（App 已经在响，不响两遍）、备注、
	// 哪个系统日历、什么时候记的。不是订阅的（导出数据）全写
	subscribed bool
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

// icsText 转义一段字。标准不许的控制字符去掉（制表符可以留）：标题里夹了一个（从 Word 贴进来的换行就是），有的日历会整份不收。
func icsText(value string) string {
	value = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(value)
	value = strings.Map(func(char rune) rune {
		if (char < 0x20 && char != '\n' && char != '\t') || char == 0x7f {
			return -1
		}
		return char
	}, value)
	return strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\n", `\n`).Replace(value)
}

// WriteICS 把 events 写成一份 iCalendar；location 是家里的时区。
func WriteICS(into io.Writer, events []Event, location *time.Location, now time.Time) error {
	return (&icsWriter{into: into}).calendar(events, location, now)
}

// WriteSubscriptionICS 同 WriteICS，写成订阅用的（见 icsWriter.subscribed）。events 没变时每次写的一样（时区换偏移的那几天除外）。
func WriteSubscriptionICS(into io.Writer, events []Event, location *time.Location, now time.Time) error {
	return (&icsWriter{into: into, subscribed: true}).calendar(events, location, now)
}

func (w *icsWriter) calendar(events []Event, location *time.Location, now time.Time) error {
	w.line("BEGIN:VCALENDAR")
	w.line("VERSION:2.0")
	if w.subscribed {
		w.line("PRODID:-//haro//subscription//ZH")
	} else {
		w.line("PRODID:-//haro//export//ZH")
	}
	w.line("CALSCALE:GREGORIAN")
	if w.subscribed { // 名字、多久来取一次：正式的写法（RFC 7986）和苹果、微软认的旧写法各写一遍
		w.line("NAME:haro")
		w.line("X-WR-CALNAME:haro")
		w.line("REFRESH-INTERVAL;VALUE=DURATION:" + icsRefresh)
		w.line("X-PUBLISHED-TTL:" + icsRefresh)
	}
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
	w.line("UID:" + event.ID + icsUIDSuffix)
	stamp := now
	if w.subscribed { // 没改过的每次一样：来取的那边才看得出没变
		stamp = event.UpdatedAt
	}
	w.line("DTSTAMP:" + stamp.UTC().Format(icsUTC))
	if !event.CreatedAt.IsZero() && !w.subscribed {
		w.line("CREATED:" + event.CreatedAt.UTC().Format(icsUTC))
	}
	w.line(at("DTSTART", event.Start))
	if event.End.After(event.Start) {
		w.line(at("DTEND", event.End))
	}
	if event.Rule != "" {
		rule := strings.Join(strings.Fields(strings.TrimPrefix(event.Rule, "RRULE:")), "")
		w.line("RRULE:" + icsUntil(rule, event.AllDay, location))
	}
	for _, excluded := range event.Exdates {
		w.line(at("EXDATE", excluded))
	}
	w.text("SUMMARY", event.Title)
	w.text("LOCATION", event.Location)
	if w.subscribed {
		if event.Origin == OriginReminder { // 提醒不占着时间
			w.line("TRANSP:TRANSPARENT")
		}
		w.line("END:VEVENT")
		return
	}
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

// icsUntil 把规则里的截止写成和开始同一种：有钟点的写 UTC 的时刻，全天的写日期（RFC 5545 要求一样，不一样的有的日历整条不认、少最后一次）。
func icsUntil(rule string, allDay bool, location *time.Location) string {
	if allDay {
		location = time.UTC
	}
	option, err := recurrence.ParseOption(rule, location)
	if err != nil || option.Until.IsZero() {
		return rule
	}
	until := "UNTIL=" + option.Until.UTC().Format(icsUTC)
	if allDay {
		until = "UNTIL=" + option.Until.UTC().Format(icsDate)
	}
	parts := strings.Split(rule, ";")
	for i, part := range parts {
		if name, _, _ := strings.Cut(part, "="); strings.EqualFold(name, "UNTIL") {
			parts[i] = until
		}
	}
	return strings.Join(parts, ";")
}
