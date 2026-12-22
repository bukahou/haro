package calendar

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/reminders"
)

// 到点说的话：全天的按离那天几天，有钟点的按天、小时、分钟，三种语言；晚了补说按当时重新算，开始了的说已经开始了。
func TestAlertText(t *testing.T) {
	tokyo := time.FixedZone("东京", 9*3600)
	f := newFixtureIn(t, tokyo)
	day := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	office := Event{Title: "去公司", Start: day, End: day.AddDate(0, 0, 1), AllDay: true}
	three := time.Date(2026, 12, 24, 15, 0, 0, 0, tokyo)
	dentist := Event{Title: "看牙医", Start: three, End: three.Add(time.Hour)}
	pill := Event{Title: "该吃药了", Start: three, End: three, Origin: OriginReminder}
	in := func(event Event, language string) Event { event.Language = language; return event }
	for name, c := range map[string]struct {
		event      Event
		lead, late time.Duration
		want       string
	}{
		"全天，前一天 20 点":   {office, 4 * time.Hour, 0, "明天：去公司。"},
		"全天，前两天 20 点":   {office, 28 * time.Hour, 0, "后天：去公司。"},
		"全天，前一周 20 点":   {office, 6*24*time.Hour + 4*time.Hour, 0, "7 天后：去公司。"},
		"全天，当天 0 点":     {office, 0, 0, "今天：去公司。"},
		"全天，半夜才补说":      {office, 10 * time.Minute, 15 * time.Minute, "今天：去公司。"},
		"全天，日语":         {in(office, "ja"), 4 * time.Hour, 0, "明日の予定：去公司。"},
		"全天，英语":         {in(office, "en"), 4 * time.Hour, 0, "Tomorrow: 去公司."},
		"到点":            {dentist, 0, 3 * time.Second, "看牙医"},
		"提前 1 小时，慢了几秒":  {dentist, time.Hour, 3 * time.Second, "看牙医，还有 1 小时。"},
		"提前 1 小时，晚了 20": {dentist, time.Hour, 20 * time.Minute, "看牙医，还有 40 分钟。"},
		"提前 90 分钟":      {dentist, 90 * time.Minute, 0, "看牙医，还有 1 小时 30 分钟。"},
		"提前 1 天":        {dentist, 24 * time.Hour, 0, "看牙医，还有 1 天。"},
		"提前 1 天，晚了 20":  {dentist, 24 * time.Hour, 20 * time.Minute, "看牙医，还有 23 小时 40 分钟。"},
		"提前 1 天多":       {dentist, 26*time.Hour + 10*time.Minute, 0, "看牙医，还有 1 天 2 小时。"},
		"提前 15，晚了 20":   {dentist, 15 * time.Minute, 20 * time.Minute, "看牙医，已经开始了。"},
		"提前 15，正好开始":    {dentist, 15 * time.Minute, 15 * time.Minute, "看牙医"},
		"提前 2 天，日语":     {in(dentist, "ja"), 50 * time.Hour, 0, "看牙医まで、あと2日2時間です。"},
		"提前 1 分钟，英语":    {in(dentist, "en"), time.Minute, 0, "看牙医 in 1 minute."},
		"开始了，英语":        {in(dentist, "en"), 0, 5 * time.Minute, "看牙医 has already started."},
		"开始了，日语":        {in(dentist, "ja"), 0, 5 * time.Minute, "看牙医は、もう始まっています。"},
		"没有这种语言":        {in(dentist, "fr"), time.Hour, 0, "看牙医，还有 1 小时。"},
		"语音定的提醒，晚了也照念":  {pill, 0, 20 * time.Minute, "该吃药了"},
	} {
		at := f.calendar.alertBase(c.event, c.event.Start).Add(-c.lead)
		if got := f.calendar.alertText(c.event, c.lead, at, at.Add(c.late)); got != c.want {
			t.Errorf("%s：%q，应为 %q", name, got, c.want)
		}
	}
}

// 看得到别人写的内容时定的提醒，到点说的那句带着标记；主人自己定的不带。
func TestAlertTextTellsWhoWroteIt(t *testing.T) {
	f := newFixture(t)
	for _, outside := range []bool{true, false} {
		set := must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "取快递", After: time.Hour, FromOutside: outside}))
		f.now = set.NextAt
		line, ok, err := f.calendar.AlertText(t.Context(), set.EventID, set.Lead, set.NextAt)
		if line.Text != "取快递" || line.FromOutside != outside || !ok || err != nil {
			t.Errorf("别人写的 %v：%+v %v %v", outside, line, ok, err)
		}
	}
}

// 看得到别人写的内容时定的提醒错过了：告诉主人的情况说明里只有编号，没有那句话；主人自己定的照写。
func TestMissedBriefingKeepsOutsideWordsOut(t *testing.T) {
	for _, outside := range []bool{true, false} {
		f := newFixture(t)
		set := must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "取快递", After: time.Hour, FromOutside: outside}))
		if err := f.reminders.Missed(t.Context(), set.ID, set.NextAt, time.Time{}); err != nil {
			t.Fatal(err)
		}
		lines := f.scheduler.Brief("主人").Lines
		if len(lines) != 1 || strings.Contains(lines[0], "取快递") == outside || !strings.Contains(lines[0], "本该在 12月1日 10:00 说") {
			t.Errorf("别人写的 %v：%q", outside, lines)
		}
	}
}

// 到点了、正等终端连上补说的提醒：改标题不动时间，照样留着补说、按现在的内容说；改了时间的按新的来；编号一直不变。
func TestEditKeepsReminderWaitingToBeSaid(t *testing.T) {
	f := newFixture(t)
	start := f.now.Add(30 * time.Minute)
	input := Input{Title: "看牙医", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{20 * time.Minute}, AlertTerminal: true}
	event := f.create(t, input)
	before := f.hung(t, event.ID)
	f.now = start.Add(-15 * time.Minute) // 5 分钟前到的点，还没有终端
	input.Title = "看牙医（带医保卡）"
	must[Event](t)(f.calendar.Update(t.Context(), "主人", event.ID, input, Scope{}))
	hung := f.hung(t, event.ID)
	if len(hung) != 1 || !hung[0].NextAt.Equal(start.Add(-20*time.Minute)) || hung[0].ID != before[0].ID {
		t.Fatalf("还没说的那次应留着：%+v", hung)
	}
	if line, ok, err := f.calendar.AlertText(t.Context(), event.ID, hung[0].Lead, hung[0].NextAt); line.Text != "看牙医（带医保卡），还有 15 分钟。" || line.FromOutside || !ok || err != nil {
		t.Errorf("现在说的话：%+v %v %v", line, ok, err)
	}
	input.Start, input.End = start.Add(time.Hour), start.Add(2*time.Hour)
	must[Event](t)(f.calendar.Update(t.Context(), "主人", event.ID, input, Scope{}))
	if hung := f.hung(t, event.ID); len(hung) != 1 || !hung[0].NextAt.Equal(input.Start.Add(-20*time.Minute)) || hung[0].ID != before[0].ID {
		t.Errorf("改了时间按新的来：%+v", hung)
	}
	input.Alerts = []time.Duration{0, 20 * time.Minute}
	must[Event](t)(f.calendar.Update(t.Context(), "主人", event.ID, input, Scope{}))
	if ids := idsOf(f.hung(t, event.ID)); len(ids) != 2 || !slices.Contains(ids, before[0].ID) {
		t.Errorf("加了一个提醒，原来那个编号不变：%v", ids)
	}
}

func idsOf(list []reminders.Reminder) []int64 {
	var ids []int64
	for _, reminder := range list {
		ids = append(ids, reminder.ID)
	}
	return ids
}
