package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/reminders"
)

func newCalendarBox(t *testing.T) *Toolbox {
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
	tokyo := time.FixedZone("JST", 9*3600)
	now := func() time.Time { return time.Date(2026, 11, 29, 23, 0, 0, 0, tokyo) }
	scheduler := reminders.NewScheduler(reminderStore, nobody{}, reminders.SchedulerOptions{Location: tokyo, Now: now}, quietLogger)
	service := calendar.NewService(store, calendar.Options{Scheduler: scheduler, Location: tokyo, Now: now, Logger: quietLogger, AlertKey: "ahead",
		Phrases: func(_, _ string, values map[string]string) string { return values["title"] }})
	scheduler.UseEvents(service)
	box, err := NewToolbox(ctx, quietLogger, CalendarTools(service, tokyo, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	return box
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
	if office.Event.Start != "2026-12-01" || !office.Event.AllDay || office.Event.End != "" || office.Event.AlertMinutes != nil {
		t.Errorf("全天、一天、不响：%+v", office.Event)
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
	if titles["去公司"].ID != office.Event.ID || !titles["健身"].Repeats || titles["看牙医"].Location != "车站前" {
		t.Errorf("查得到、带编号：%+v", listed.Entries)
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
	confirmed := brain.WithConfirmation(ownerTurn(), brain.Confirmation{ActionID: "act_1", Tool: DeleteCalendarEventTool, Person: "主人"})
	once := map[string]any{"id": gym.Event.ID, "scope": "this", "at": "2026-12-08T19:00:00+09:00"}
	if _, err := callJSONWith[deleteCalendarEventOutput](t, ownerTurn(), box, DeleteCalendarEventTool, once); !errors.Is(err, brain.ErrNotConfirmed) {
		t.Fatalf("删要主人确认：%v", err)
	}
	if out, err := callJSONWith[deleteCalendarEventOutput](t, confirmed, box, DeleteCalendarEventTool, once); err != nil || !out.Deleted {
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
		"那天没有这一次":    {"id": gym.Event.ID, "scope": "this", "at": "2026-12-09T19:00:00+09:00"},
	} {
		if _, err := callJSONWith[deleteCalendarEventOutput](t, confirmed, box, DeleteCalendarEventTool, arguments); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}
	if _, err := callJSONWith[deleteCalendarEventOutput](t, confirmed, box, DeleteCalendarEventTool, map[string]any{"id": gym.Event.ID}); err != nil {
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
	if !strings.Contains(text, "看牙医") || !strings.Contains(text, "「喝水」只列到 2026-12-03 19:00") {
		t.Errorf("看得到看牙医、说清喝水只列到哪天：%s", text[len(text)-900:])
	}
	day, err := callJSONWith[listCalendarOutput](t, ownerTurn(), box, ListCalendarTool, map[string]any{"from": "2026-12-28T00:00:00+09:00", "to": "2026-12-29T00:00:00+09:00"})
	if err != nil || len(day.Entries) != 49 || day.Note != "" {
		t.Errorf("只看一天时全给：%d 次 %q %v", len(day.Entries), day.Note, err)
	}
}
