package calendar

import (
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
