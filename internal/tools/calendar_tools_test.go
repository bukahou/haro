package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/reminders"
)

func newCalendarBox(t *testing.T) *Toolbox {
	t.Helper()
	return newCalendarBoxAt(t, time.Date(2026, 11, 29, 23, 0, 0, 0, time.FixedZone("JST", 9*3600)))
}

// newCalendarBoxAt 是日程、提醒的工具，和线上一样接在一起；现在是 now（时区也按它）。
func newCalendarBoxAt(t *testing.T, now time.Time) *Toolbox {
	t.Helper()
	box, _ := newCalendarBoxWithService(t, now)
	return box
}

// newCalendarBoxWithService 同 newCalendarBoxAt，另外交出背后的日历（测试直接往里放手机日历同步来的）。
func newCalendarBoxWithService(t *testing.T, now time.Time) (*Toolbox, *calendar.Service) {
	t.Helper()
	box, service, _ := newCalendarBoxOn(t, now.Location(), func() time.Time { return now })
	return box, service
}

// newCalendarBoxOn 同上，现在几点由 clock 说，另外交出提醒的库（测试标成响过了）。
func newCalendarBoxOn(t *testing.T, location *time.Location, clock func() time.Time) (*Toolbox, *calendar.Service, reminders.Store) {
	t.Helper()
	ctx := context.Background()
	reminderStore, err := reminders.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reminderStore.Close() })
	store, err := calendar.OpenStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	scheduler := reminders.NewScheduler(reminderStore, nobody{}, reminders.SchedulerOptions{Location: location, Now: clock}, quietLogger)
	service := calendar.NewService(store, calendar.Options{Scheduler: scheduler, Location: location, Now: clock, Logger: quietLogger, Phrases: phrases.Say,
		Defaults: calendar.DefaultAlerts{Lead: time.Hour, AllDayDays: 1, AllDayTime: 20 * time.Hour}, Conflicts: calendar.ConflictLimits{Days: 60, Listed: 3}})
	scheduler.UseEvents(service)
	box, err := NewToolbox(ctx, quietLogger, CalendarTools(service, location, quietLogger),
		ReminderTools(calendar.ReminderDesk{Calendar: service, Scheduler: scheduler}, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	return box, service, reminderStore
}

// 记日程：全天的（连着几天）、有钟点的、重复的；只认本人；记进去查得到、带编号；参数不对叫模型改。
func TestAddCalendarEvent(t *testing.T) {
	box := newCalendarBox(t)
	if _, err := callJSONWith[calendarEventOutput](t, brain.WithSpeaker(context.Background(), "主人"), box, AddCalendarEventTool,
		map[string]any{"title": "去公司", "date": "2026-12-01"}); err == nil || !strings.Contains(err.Error(), "没认出") {
		t.Fatalf("没认出本人时不能记：%v", err)
	}
	office, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, map[string]any{"title": "去公司", "date": "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	if office.Event.Start != "2026-12-01" || !office.Event.AllDay || office.Event.End != "" {
		t.Errorf("全天、一天：%+v", office.Event)
	}
	trip, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool,
		map[string]any{"title": "出差", "date": "2026-12-02", "end_date": "2026-12-04"})
	if err != nil || trip.Event.End != "2026-12-04" {
		t.Errorf("连着几天：%+v %v", trip.Event, err)
	}
	dentist, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, map[string]any{"title": "看牙医",
		"start": "2026-12-03T15:00:00+09:00", "end": "2026-12-03T16:00:00+09:00", "location": "车站前", "alert_minutes": []int{60}})
	if err != nil || dentist.Event.Start != "2026-12-03T15:00:00+09:00" || len(dentist.Event.AlertMinutes) != 1 || dentist.Event.AlertMinutes[0] != 60 {
		t.Errorf("有钟点、提前一小时：%+v %v", dentist.Event, err)
	}
	if _, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool,
		map[string]any{"title": "健身", "start": "2026-12-01T19:00:00+09:00", "rrule": "FREQ=WEEKLY;BYDAY=TU"}); err != nil {
		t.Fatal(err)
	}
	for name, arguments := range map[string]map[string]any{
		"date、start 都没有": {"title": "x"},
		"date、start 都有":  {"title": "x", "date": "2026-12-01", "start": "2026-12-01T10:00:00+09:00"},
		"日期写法不对":         {"title": "x", "date": "12月1日"},
		"结束早于开始":         {"title": "x", "start": "2026-12-01T10:00:00+09:00", "end": "2026-12-01T09:00:00+09:00"},
		"标题空的":           {"title": " ", "date": "2026-12-01"},
		"重复规则不对":         {"title": "x", "date": "2026-12-01", "rrule": "每周"},
	} {
		if _, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, arguments); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}
	listed, err := callJSONWith[listCalendarOutput](t, ownerTurn(), box, ListCalendarTool,
		map[string]any{"from": "2026-12-01T00:00:00+09:00", "to": "2026-12-09T00:00:00+09:00"})
	if err != nil {
		t.Fatal(err)
	}
	titles := map[string]calendarEntry{}
	for _, entry := range listed.Entries {
		titles[entry.Title] = entry
	}
	if titles["去公司"].ID != office.Event.ID || titles["健身"].RRule == "" || titles["看牙医"].Location != "车站前" {
		t.Errorf("查得到、带编号：%+v", listed.Entries)
	}
}

// 没说提醒的按默认补、说清会在什么时候响；明说不用的不加；要出远门的多加一次；说了几种的叫模型改。提醒按主人说话的语言说。
func TestAddCalendarEventAlerts(t *testing.T) {
	box := newCalendarBox(t)
	trip := func(extra map[string]any) map[string]any {
		arguments := map[string]any{"title": "看牙医", "start": "2026-12-03T15:00:00+09:00"}
		for key, value := range extra {
			arguments[key] = value
		}
		return arguments
	}
	for name, c := range map[string]struct {
		arguments map[string]any
		minutes   []int
		next      []string
	}{
		"没说":     {trip(nil), []int{60}, []string{"2026-12-03T14:00:00+09:00"}},
		"空的算没说":  {trip(map[string]any{"alert_minutes": []int{}}), []int{60}, []string{"2026-12-03T14:00:00+09:00"}},
		"不用提醒":   {trip(map[string]any{"no_alert": true}), nil, nil},
		"提前半小时":  {trip(map[string]any{"alert_minutes": []int{30}}), []int{30}, []string{"2026-12-03T14:30:00+09:00"}},
		"多加前一天的": {trip(map[string]any{"extra_alert_minutes": []int{1440}}), []int{60, 1440}, []string{"2026-12-02T15:00:00+09:00", "2026-12-03T14:00:00+09:00"}},
		"全天的":    {map[string]any{"title": "交房租", "date": "2026-12-03"}, []int{240}, []string{"2026-12-02T20:00:00+09:00"}},
	} {
		out, err := callJSONWith[calendarEventOutput](t, brain.WithLanguage(ownerTurn(), "ja"), box, AddCalendarEventTool, c.arguments)
		if err != nil || !slices.Equal(out.Event.AlertMinutes, c.minutes) || !slices.Equal(alertTimes(out.NextAlerts), c.next) {
			t.Errorf("%s：%+v %v", name, out, err)
		}
	}
	for name, extra := range map[string]map[string]any{
		"又说了又不用": {"alert_minutes": []int{30}, "no_alert": true},
		"又说了又多加": {"alert_minutes": []int{30}, "extra_alert_minutes": []int{60}},
		"不用又多加":  {"no_alert": true, "extra_alert_minutes": []int{60}},
	} {
		if _, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, trip(extra)); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}
	listed, err := callJSONWith[reminderListOutput](t, ownerTurn(), box, ListRemindersTool, map[string]any{})
	if err != nil || !slices.ContainsFunc(listed.Reminders, func(r reminderJSON) bool {
		return r.Text == "看牙医まで、あと1時間です。" && r.EventID != ""
	}) {
		t.Errorf("提醒按日语说：%+v %v", listed.Reminders, err)
	}
}

// 改日程：只改给了的；撞了的说出来；重复的不带范围退回、叫模型先问主人；只改一次的给新编号；没给要改什么、编号不对的退回。
func TestUpdateCalendarEvent(t *testing.T) {
	box := newCalendarBox(t)
	add := func(arguments map[string]any) calendarEventJSON {
		t.Helper()
		out, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, arguments)
		if err != nil {
			t.Fatal(err)
		}
		return out.Event
	}
	update := func(arguments map[string]any) (calendarEventOutput, error) {
		return callJSONWith[calendarEventOutput](t, ownerTurn(), box, UpdateCalendarEventTool, arguments)
	}
	dentist := add(map[string]any{"title": "看牙医", "start": "2026-12-03T15:00:00+09:00", "end": "2026-12-03T16:00:00+09:00", "location": "车站前", "notes": "空腹"})
	add(map[string]any{"title": "接孩子", "start": "2026-12-04T17:30:00+09:00"})
	moved, err := update(map[string]any{"id": dentist.ID, "start": "2026-12-04T17:00:00+09:00", "location": ""})
	if err != nil || moved.Event.ID != dentist.ID || moved.Event.End != "2026-12-04T18:00:00+09:00" || moved.Event.Location != "" || moved.Event.Notes != "空腹" ||
		!slices.Equal(moved.NextAlerts, []alertJSON{{At: "2026-12-04T16:00:00+09:00", Weekday: "星期五"}}) {
		t.Errorf("挪到 4 号五点、去掉地点：%+v %v", moved, err)
	}
	if len(moved.Conflicts) != 1 || moved.Conflicts[0].Title != "接孩子" || moved.Conflicts[0].Start != "2026-12-04T17:30:00+09:00" {
		t.Errorf("撞了接孩子：%+v", moved.Conflicts)
	}
	meeting := add(map[string]any{"title": "例会", "start": "2026-12-03T10:00:00+09:00", "rrule": "FREQ=WEEKLY;BYDAY=TH"})
	later := map[string]any{"id": meeting.ID, "start": "2026-12-10T16:00:00+09:00"}
	if _, err := update(later); !errors.Is(err, brain.ErrInvalidArguments) || !strings.Contains(err.Error(), "先问他") {
		t.Errorf("没说只改这一次还是以后都改：%v", err)
	}
	later["scope"], later["at"] = "all", "2026-12-10T10:00:00+09:00"
	if all, err := update(later); err != nil || all.Event.Start != "2026-12-03T16:00:00+09:00" || all.Event.ID != meeting.ID {
		t.Errorf("以后都改到四点，3 号那次也还在：%+v %v", all.Event, err)
	}
	once, err := update(map[string]any{"id": meeting.ID, "scope": "this", "at": "2026-12-10T16:00:00+09:00", "title": "例会（带材料）"})
	if err != nil || once.Event.ID == meeting.ID || once.Event.RRule != "" || once.Event.Start != "2026-12-10T16:00:00+09:00" {
		t.Errorf("只改一次的另建一条：%+v %v", once.Event, err)
	}
	class := add(map[string]any{"title": "游泳课", "start": "2026-12-02T18:00:00+09:00", "rrule": "FREQ=WEEKLY;BYDAY=WE"})
	last, err := update(map[string]any{"id": class.ID, "scope": "all", "at": "2026-12-16T18:00:00+09:00", "start": "2026-12-17T19:00:00+09:00", "rrule": ""})
	if err != nil || last.Event.RRule != "" || last.Event.Start != "2026-12-17T19:00:00+09:00" {
		t.Errorf("改成只剩一次、挪到 17 号：%+v %v", last.Event, err)
	}
	for name, arguments := range map[string]map[string]any{
		"没有的编号":      {"id": "nope", "title": "x"},
		"没说改什么":      {"id": dentist.ID},
		"全天、钟点混着填":   {"id": dentist.ID, "date": "2026-12-04", "start": "2026-12-04T10:00:00+09:00"},
		"又提醒又不提醒":    {"id": dentist.ID, "alert_minutes": []int{5}, "no_alert": true},
		"挪到别的星期没给规则": {"id": meeting.ID, "scope": "all", "at": "2026-12-17T16:00:00+09:00", "start": "2026-12-18T16:00:00+09:00"},
		"没有那一次":      {"id": meeting.ID, "scope": "all", "at": "2026-12-18T16:00:00+09:00", "start": "2026-12-18T17:00:00+09:00"},
		"scope 写错":   {"id": meeting.ID, "scope": "next", "at": "2026-12-17T16:00:00+09:00", "title": "x"},
	} {
		if _, err := update(arguments); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// 删日程：要主人确认；重复的可以只删一次；没有的编号叫模型先查。
func TestDeleteCalendarEvent(t *testing.T) {
	box := newCalendarBox(t)
	gym, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool,
		map[string]any{"title": "健身", "start": "2026-12-01T19:00:00+09:00", "rrule": "FREQ=WEEKLY;BYDAY=TU"})
	if err != nil {
		t.Fatal(err)
	}
	whole := map[string]any{"id": gym.Event.ID, "scope": "all"}
	once := map[string]any{"id": gym.Event.ID, "scope": "this", "at": "2026-12-08T19:00:00+09:00"}
	if _, err := callJSONWith[deleteCalendarEventOutput](t, brain.WithTurnGuard(ownerTurn(), nil), box, DeleteCalendarEventTool, once); !errors.Is(err, brain.ErrNotConfirmed) {
		t.Fatalf("删要主人确认：%v", err)
	}
	if out, err := callJSONWith[deleteCalendarEventOutput](t, agreed(t, box, DeleteCalendarEventTool, once), box, DeleteCalendarEventTool, once); err != nil || !out.Deleted {
		t.Fatalf("只删一次：%+v %v", out, err)
	}
	listed, _ := callJSONWith[listCalendarOutput](t, ownerTurn(), box, ListCalendarTool,
		map[string]any{"from": "2026-12-01T00:00:00+09:00", "to": "2026-12-16T00:00:00+09:00"})
	if len(listed.Entries) != 2 || listed.Entries[0].Start != "2026-12-01T19:00:00+09:00" || listed.Entries[1].Start != "2026-12-15T19:00:00+09:00" {
		t.Errorf("8 号那次删了：%+v", listed.Entries)
	}
	for name, arguments := range map[string]map[string]any{
		"没有的编号":      {"id": "nope"},
		"scope 不对":   {"id": gym.Event.ID, "scope": "some"},
		"只删一次却没给 at": {"id": gym.Event.ID, "scope": "this"},
		"重复的没说删哪几次":  {"id": gym.Event.ID},
		"那天没有这一次":    {"id": gym.Event.ID, "scope": "this", "at": "2026-12-09T19:00:00+09:00"},
	} {
		if _, err := callJSONWith[deleteCalendarEventOutput](t, ownerTurn(), box, DeleteCalendarEventTool, arguments); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}
	if _, err := callJSONWith[deleteCalendarEventOutput](t, agreed(t, box, DeleteCalendarEventTool, whole), box, DeleteCalendarEventTool, whole); err != nil {
		t.Fatal(err)
	}
	if listed, _ := callJSONWith[listCalendarOutput](t, ownerTurn(), box, ListCalendarTool,
		map[string]any{"from": "2026-12-01T00:00:00+09:00", "to": "2026-12-16T00:00:00+09:00"}); len(listed.Entries) != 0 {
		t.Errorf("整个删了：%+v", listed.Entries)
	}
}

// 重复得很密的只列前面的，写明列到哪天；月底的安排照样看得到，整份结果不超过一次工具结果的上限（大脑截到 20000 字）。
func TestDenseReminderLeavesRoomForOthers(t *testing.T) {
	box := newCalendarBox(t)
	for _, event := range []map[string]any{
		{"title": "喝水", "start": "2026-12-01T08:00:00+09:00", "rrule": "FREQ=MINUTELY;INTERVAL=30"},
		{"title": "看牙医", "start": "2026-12-28T15:00:00+09:00", "end": "2026-12-28T16:00:00+09:00"},
	} {
		if _, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, event); err != nil {
			t.Fatal(err)
		}
	}
	december := map[string]any{"from": "2026-12-01T00:00:00+09:00", "to": "2027-01-01T00:00:00+09:00"}
	text, err := box.Call(ownerTurn(), brain.ToolCall{Name: ListCalendarTool, Arguments: december})
	if err != nil || len([]rune(text)) > 20000 {
		t.Fatalf("%d 字，%v", len([]rune(text)), err)
	}
	if !strings.Contains(text, "看牙医") || !strings.Contains(text, "「喝水」只列到 2026-12-03 09:00") {
		t.Errorf("看得到看牙医、说清喝水只列到哪天：%s", text[len(text)-900:])
	}
	day, err := callJSONWith[listCalendarOutput](t, ownerTurn(), box, ListCalendarTool, map[string]any{"from": "2026-12-28T00:00:00+09:00", "to": "2026-12-29T00:00:00+09:00"})
	if err != nil || len(day.Entries) != 49 || day.Note != "" {
		t.Errorf("只看一天时全给：%d 次 %q %v", len(day.Entries), day.Note, err)
	}
}

// 带着重复日程的某一次问：那一次单独删了、挪走了的，照实说没有了；还在的给那一次。一次的日程不看是哪一次。
func TestOneOccurrence(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.Local)
	box, events := newCalendarBoxWithService(t, now)
	add := func(input calendar.Input) string {
		t.Helper()
		saved, err := events.Add(t.Context(), "主人", input)
		if err != nil {
			t.Fatal(err)
		}
		return saved.Event.ID
	}
	day := func(days int) time.Time { return now.Add(time.Hour).AddDate(0, 0, days) }
	weekly := add(calendar.Input{Title: "看牙医", Start: day(0), End: day(0).Add(time.Hour), Rule: "FREQ=WEEKLY"})
	once := add(calendar.Input{Title: "体检", Start: day(1), End: day(1).Add(time.Hour)})
	date := func(days int) time.Time { return time.Date(2026, 12, 25+days, 0, 0, 0, 0, time.UTC) }
	allDay := add(calendar.Input{Title: "倒垃圾", Start: date(0), End: date(1), AllDay: true, Rule: "FREQ=DAILY"})
	if err := events.Delete(t.Context(), "主人", weekly, calendar.Scope{Kind: calendar.ScopeThis, At: day(7)}); err != nil {
		t.Fatal(err)
	}
	if err := events.Delete(t.Context(), "主人", allDay, calendar.Scope{Kind: calendar.ScopeThis, At: date(1)}); err != nil {
		t.Fatal(err)
	}
	moved := day(14).Add(3 * time.Hour)
	if _, err := events.Edit(t.Context(), "主人", weekly, calendar.Patch{When: &calendar.When{Start: moved}}, calendar.Scope{Kind: calendar.ScopeThis, At: day(14)}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		id   string
		at   time.Time
		want string
	}{
		"还在的": {weekly, day(21), day(21).Format("2006-01-02T15:04")}, "删了的": {weekly, day(7), ""}, "挪走了的": {weekly, day(14), ""}, "本来就没有的": {weekly, day(3), ""},
		"全天的": {allDay, date(2), "2026-12-27"}, "全天的、删了": {allDay, date(1), ""}, "一次的": {once, day(5), day(1).Format("2006-01-02T15:04")},
	} {
		out, err := box.Call(ownerTurn(), brain.ToolCall{Name: ListCalendarTool, Arguments: map[string]any{"id": c.id, "at": c.at.Format(time.RFC3339)}})
		if gone := err != nil && strings.Contains(err.Error(), "那一次没有了"); gone != (c.want == "") || c.want != "" && !strings.Contains(out, c.want) {
			t.Errorf("%s：%s %v", name, out, err)
		}
	}
}

func alertTimes(alerts []alertJSON) (times []string) {
	for _, alert := range alerts {
		times = append(times, alert.At)
	}
	return times
}

// 交回的日期旁边写着星期几：记的、查的、连着好几天的、撞上的都有；按当地时间算是哪天。
func TestCalendarDatesCarryTheWeekday(t *testing.T) {
	box := newCalendarBoxAt(t, time.Date(2026, 12, 25, 10, 0, 0, 0, jstZone))
	add := func(arguments map[string]any) calendarEventOutput {
		t.Helper()
		out, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, arguments)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	trip := add(map[string]any{"title": "旅行", "date": "2027-01-15", "end_date": "2027-01-17"}).Event
	if trip.Weekday != "星期五" || trip.EndWeekday != "星期日" {
		t.Errorf("连着好几天的：%+v", trip)
	}
	early := add(map[string]any{"title": "接机", "start": "2027-01-18T16:00:00Z", "end": "2027-01-18T17:00:00Z"}).Event // 当地是 19 日凌晨一点
	if early.Weekday != "星期二" || early.EndWeekday != "" {
		t.Errorf("按当地时间，同一天结束的不重复写：%+v", early)
	}
	clash := add(map[string]any{"title": "开会", "start": "2027-01-19T01:30:00+09:00", "end": "2027-01-19T02:30:00+09:00"})
	if len(clash.Conflicts) != 1 || clash.Conflicts[0].Weekday != "星期二" {
		t.Errorf("撞上的：%+v", clash.Conflicts)
	}
	listed, err := callJSONWith[listCalendarOutput](t, ownerTurn(), box, ListCalendarTool, map[string]any{"from": "2027-01-15T00:00:00+09:00", "to": "2027-01-20T00:00:00+09:00"})
	if err != nil || len(listed.Entries) != 3 || listed.Entries[0].Weekday != "星期五" || listed.Entries[0].EndWeekday != "星期日" || listed.Entries[1].Weekday != "星期二" {
		t.Errorf("查的：%+v %v", listed, err)
	}
}
