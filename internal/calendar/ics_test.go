package calendar

import (
	"io"
	"strings"
	"testing"
	"time"
)

// 写出来的一份：重复的带家里的时区（夏令时的两边都写上），全天的只有日期，排除的那几次、提醒都在；标题里的逗号、换行、假的一行都转义了，
// 一行最多 75 个字节、不切断字。
func TestWriteICS(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("没有时区数据")
	}
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	start := time.Date(2026, 12, 28, 9, 0, 0, 0, newYork)
	var out strings.Builder
	err = WriteICS(&out, []Event{
		{ID: "a", Title: "例会,\nEND:VEVENT\\;" + strings.Repeat("很长的标题", 20), Location: "3 楼", Start: start, End: start.Add(time.Hour), Rule: "FREQ=WEEKLY;BYDAY=MO", Exdates: []time.Time{start.AddDate(0, 0, 7)}, Alerts: []time.Duration{time.Hour, 10 * time.Minute}},
		{ID: "b", Title: "倒垃圾", AllDay: true, Start: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)},
	}, newYork, now)
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\r\n"), "\r\n") {
		if len(line) > icsLineBytes || strings.ContainsAny(line, "\r\n") || strings.ToValidUTF8(line, "") != line {
			t.Errorf("这一行不对：%q", line)
		}
	}
	unfolded := strings.ReplaceAll(text, "\r\n ", "")
	for _, want := range []string{"DTSTART;TZID=America/New_York:20261228T090000", "DTEND;TZID=America/New_York:20261228T100000", "RRULE:FREQ=WEEKLY;BYDAY=MO", "EXDATE;TZID=America/New_York:20270104T090000",
		"TRIGGER:-PT10M", "TRIGGER:-PT60M", `SUMMARY:例会\,\nEND:VEVENT\\\;很长的标题`, "DTSTART;VALUE=DATE:20261225", "DTEND;VALUE=DATE:20261226",
		"BEGIN:STANDARD\r\nDTSTART:20261101T020000\r\nTZOFFSETFROM:-0400\r\nTZOFFSETTO:-0500\r\nTZNAME:EST", "BEGIN:DAYLIGHT\r\nDTSTART:20270314T020000\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0400\r\nTZNAME:EDT"} {
		if !strings.Contains(unfolded, want) {
			t.Errorf("没有 %q", want)
		}
	}
	if strings.Count(unfolded, "\r\nBEGIN:VEVENT") != 2 || strings.Count(unfolded, "\r\nEND:VEVENT") != 2 {
		t.Errorf("标题里的字变成了一行：%s", unfolded)
	}
	out.Reset()
	if err := WriteICS(&out, nil, time.FixedZone("Asia/Tokyo", 9*3600), now); err != nil || !strings.Contains(out.String(), "TZOFFSETTO:+0900") {
		t.Errorf("没有日程、没有夏令时的：%v\n%s", err, out.String())
	}
}

// writtenICS 是同样的几条分别写成导出的、订阅的（折的行接回来）。
func writtenICS(t *testing.T, events []Event, location *time.Location, now time.Time) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, write := range map[string]func(io.Writer, []Event, *time.Location, time.Time) error{"导出": WriteICS, "订阅": WriteSubscriptionICS} {
		var text strings.Builder
		if err := write(&text, events, location, now); err != nil {
			t.Fatal(err)
		}
		out[name] = strings.ReplaceAll(text.String(), "\r\n ", "")
	}
	return out
}

// 重复的写到哪为止：有钟点的写 UTC 的时刻（只写了日期的算到家里那天结束），全天的写日期；导出、订阅都一样，不然别的日历少最后一次。别的规则一个字不动。
func TestRuleEndMatchesTheStart(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	timed := time.Date(2026, 12, 28, 21, 0, 0, 0, tokyo)
	allDay := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, rule, want string
		allDay           bool
	}{
		{"有钟点，只写日期", "FREQ=DAILY;UNTIL=20261231", "FREQ=DAILY;UNTIL=20261231T145959Z", false},
		{"有钟点，日期写在中间", "FREQ=WEEKLY;UNTIL=20270201;BYDAY=MO", "FREQ=WEEKLY;UNTIL=20270201T145959Z;BYDAY=MO", false},
		{"有钟点，UTC 的时刻", "FREQ=DAILY;UNTIL=20261231T120000Z", "FREQ=DAILY;UNTIL=20261231T120000Z", false},
		{"有钟点，家里的时刻", "FREQ=DAILY;UNTIL=20261231T210000", "FREQ=DAILY;UNTIL=20261231T120000Z", false},
		{"全天，只写日期", "FREQ=DAILY;UNTIL=20261231", "FREQ=DAILY;UNTIL=20261231", true},
		{"全天，带时刻", "FREQ=DAILY;UNTIL=20261231T235959Z", "FREQ=DAILY;UNTIL=20261231", true},
		{"没有截止", "FREQ=MONTHLY;BYMONTHDAY=-1", "FREQ=MONTHLY;BYMONTHDAY=-1", false},
		{"共几次", "FREQ=DAILY;COUNT=3", "FREQ=DAILY;COUNT=3", true},
	} {
		event := Event{ID: "a", Title: "倒垃圾", Start: timed, End: timed.Add(time.Hour), Rule: c.rule}
		if c.allDay {
			event.Start, event.End, event.AllDay = allDay, allDay.AddDate(0, 0, 1), true
		}
		for name, text := range writtenICS(t, []Event{event}, tokyo, timed) {
			if !strings.Contains(text, "\r\nRRULE:"+c.want+"\r\n") {
				t.Errorf("%s，%s：应有 RRULE:%s，写的是\n%s", c.name, name, c.want, text)
			}
		}
	}
}

// 文字里标准不许的控制字符去掉（从 Word 贴进来的换行是一种），换行、制表符、别的字留着：有的日历遇到会整份不收。
func TestControlCharactersAreNotWritten(t *testing.T) {
	start := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	var dirty strings.Builder
	for char := range rune(0x20) {
		dirty.WriteRune(char)
	}
	dirty.WriteString("\x7f")
	event := Event{ID: "a", Title: "第一行\v第二行" + dirty.String() + "\u00e9😀", Location: "三\x00楼\t\x1b[31m东\r\n侧", Notes: "备\x07注", CalendarName: "公\x01司", Start: start, End: start, Alerts: []time.Duration{0}}
	for name, text := range writtenICS(t, []Event{event}, time.UTC, start) {
		for _, char := range strings.ReplaceAll(text, "\r\n", "") {
			if char < 0x20 && char != '\t' || char == 0x7f {
				t.Errorf("%s里有 %U", name, char)
			}
		}
		if !strings.Contains(text, "\r\nSUMMARY:第一行第二行\t\\n\\n\u00e9😀\r\n") || !strings.Contains(text, "\r\nLOCATION:三楼\t[31m东\\n侧\r\n") {
			t.Errorf("%s：\n%q", name, text)
		}
		if name == "导出" && (!strings.Contains(text, "\r\nDESCRIPTION:备注\r\n") || !strings.Contains(text, "\r\nCATEGORIES:公司\r\n")) {
			t.Errorf("备注、哪个日历：\n%q", text)
		}
	}
}
