package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// nobody 是没有在线终端的开口的一方（工具的测试不到点）。
type nobody struct{}

func (nobody) Announce(brain.Announcement) bool { return false }

// newReminderBox 和线上一样：提醒的工具接在日历上。
func newReminderBox(t *testing.T) *Toolbox {
	t.Helper()
	return newCalendarBoxAt(t, time.Date(2026, 11, 27, 7, 0, 0, 0, time.FixedZone("JST", 9*3600)))
}

// 主人（声纹认出）在说话的一轮。
func ownerTurn() context.Context { return owner(context.Background()) }

// 定、查：只有声纹认出的这句能定；时间按服务端的时区写给模型，带上离到点还有多少秒；只看得到自己的。
func TestReminderToolsSetAndList(t *testing.T) {
	box := newReminderBox(t)
	set := map[string]any{"text": "该喝水了。", "after_seconds": 600}
	unverified := brain.WithSpeaker(context.Background(), "主人") // 声纹没算出来、沿用上一句的人：不算本人
	if _, err := callJSONWith[reminderOutput](t, unverified, box, SetReminderTool, set); err == nil ||
		!strings.Contains(err.Error(), "没认出") {
		t.Fatalf("声纹没认出时不能定：%v", err)
	}
	created, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, set)
	if err != nil {
		t.Fatal(err)
	}
	if created.Reminder.NextAt != "2026-11-27T07:10:00+09:00" || created.Reminder.NextWeekday != "星期五" || created.Reminder.InSeconds == nil || *created.Reminder.InSeconds != 600 {
		t.Errorf("时间按服务端时区写、带还有多少秒：%+v", created.Reminder)
	}
	if _, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool,
		map[string]any{"text": "该吃药了。", "at": "2026-11-28T08:00:00+09:00", "rrule": "FREQ=DAILY"}); err != nil {
		t.Fatal(err)
	}
	if _, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool,
		map[string]any{"text": "该吃药了。", "at": "明天早上八点"}); err == nil || !strings.Contains(err.Error(), "RFC 3339") {
		t.Errorf("at 不是 RFC 3339 时说清楚：%v", err)
	}
	listed, err := callJSONWith[reminderListOutput](t, ownerTurn(), box, ListRemindersTool, map[string]any{})
	if err != nil || len(listed.Reminders) != 2 || listed.Reminders[0].Text != "该喝水了。" || listed.Reminders[1].RRule != "FREQ=DAILY" {
		t.Fatalf("按下一次到点排：%+v %v", listed, err)
	}
	other := brain.WithVoiceVerified(brain.WithSpeaker(context.Background(), "老大"), true)
	if theirs, _ := callJSONWith[reminderListOutput](t, other, box, ListRemindersTool, map[string]any{}); len(theirs.Reminders) != 0 {
		t.Errorf("只看得到自己的：%+v", theirs)
	}
}

// 取消会破坏：工具箱自己守门，没有主人的确认不执行；确认后取消，没有的编号写进 not_found；恢复要本人的声音。
func TestReminderToolsCancelAndRestore(t *testing.T) {
	box := newReminderBox(t)
	created, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 600})
	if err != nil {
		t.Fatal(err)
	}
	cancel := map[string]any{"ids": []any{created.Reminder.ID, 99}}
	if _, err := box.Call(brain.WithTurnGuard(ownerTurn(), nil), brain.ToolCall{Name: CancelReminderTool, Arguments: cancel}); !errors.Is(err, brain.ErrNotConfirmed) {
		t.Fatalf("没确认不该取消：%v", err)
	}
	cancelled, err := callJSONWith[cancelRemindersOutput](t, agreed(t, box, CancelReminderTool, cancel), box, CancelReminderTool, cancel)
	if err != nil || len(cancelled.Cancelled) != 1 || len(cancelled.NotFound) != 1 || cancelled.NotFound[0] != 99 {
		t.Fatalf("取消：%+v %v", cancelled, err)
	}
	listed, _ := callJSONWith[reminderListOutput](t, ownerTurn(), box, ListRemindersTool, map[string]any{"include_cancelled": true})
	if len(listed.Reminders) != 0 || len(listed.Cancelled) != 1 || listed.Cancelled[0].CancelledAt == "" {
		t.Errorf("取消后列在最近取消的里：%+v", listed)
	}
	restore := map[string]any{"id": created.Reminder.ID}
	if _, err := callJSONWith[reminderOutput](t, brain.WithSpeaker(context.Background(), "主人"), box, RestoreReminderTool, restore); err == nil {
		t.Error("声纹没认出时不能恢复")
	}
	restored, err := callJSONWith[reminderOutput](t, ownerTurn(), box, RestoreReminderTool, restore)
	if err != nil || restored.Reminder.CancelledAt != "" {
		t.Fatalf("恢复：%+v %v", restored, err)
	}
	if _, err := callJSONWith[reminderOutput](t, ownerTurn(), box, RestoreReminderTool, restore); err == nil ||
		!strings.Contains(err.Error(), "没有这个编号") {
		t.Errorf("没取消的恢复不了：%v", err)
	}
}

// 改提醒：时间、说的话，编号不变；重复的不带范围退回、叫模型先问主人，只改下一次的另给编号、以后的照旧；日程带的提醒叫模型去改日程。
func TestUpdateReminder(t *testing.T) {
	box := newReminderBox(t)
	set := func(arguments map[string]any) reminderJSON {
		t.Helper()
		out, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, arguments)
		if err != nil {
			t.Fatal(err)
		}
		return out.Reminder
	}
	update := func(arguments map[string]any) (reminderJSON, error) {
		out, err := callJSONWith[reminderOutput](t, ownerTurn(), box, UpdateReminderTool, arguments)
		return out.Reminder, err
	}
	water := set(map[string]any{"text": "该喝水了。", "after_seconds": 600})
	if later, err := update(map[string]any{"id": water.ID, "after_seconds": 1800}); err != nil || later.ID != water.ID || later.NextAt != "2026-11-27T07:30:00+09:00" || later.Text != water.Text {
		t.Errorf("推到半小时后：%+v %v", later, err)
	}
	if renamed, err := update(map[string]any{"id": water.ID, "text": "该喝药了。"}); err != nil || renamed.Text != "该喝药了。" || renamed.NextAt != "2026-11-27T07:30:00+09:00" {
		t.Errorf("只改说的话：%+v %v", renamed, err)
	}
	pills := set(map[string]any{"text": "该吃药了。", "at": "2026-11-27T08:00:00+09:00", "rrule": "FREQ=DAILY"})
	nine := map[string]any{"id": pills.ID, "at": "2026-11-27T09:00:00+09:00"}
	if _, err := update(nine); !errors.Is(err, brain.ErrInvalidArguments) || !strings.Contains(err.Error(), "先问他") {
		t.Errorf("没说只改下一次还是以后都改：%v", err)
	}
	nine["scope"] = "this"
	once, err := update(nine)
	if err != nil || once.ID == pills.ID || once.NextAt != "2026-11-27T09:00:00+09:00" || once.RRule != "" {
		t.Errorf("只改下一次：%+v %v", once, err)
	}
	if every, err := update(map[string]any{"id": pills.ID, "scope": "all", "at": "2026-11-28T10:00:00+09:00"}); err != nil || every.ID != pills.ID ||
		every.NextAt != "2026-11-28T10:00:00+09:00" || every.RRule != "FREQ=DAILY" {
		t.Errorf("以后都改到十点（今天那次已经单独改过，不回来）：%+v %v", every, err)
	}
	if _, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, map[string]any{"title": "看牙医", "start": "2026-11-30T15:00:00+09:00"}); err != nil {
		t.Fatal(err)
	}
	listed, err := callJSONWith[reminderListOutput](t, ownerTurn(), box, ListRemindersTool, map[string]any{})
	if err != nil || len(listed.Reminders) != 4 || listed.Reminders[3].EventID == "" || listed.Reminders[0].EventID != "" {
		t.Fatalf("日程带的标出是哪条日程，语音定的不标：%+v %v", listed.Reminders, err)
	}
	for name, c := range map[string]struct {
		arguments map[string]any
		want      string
	}{
		"日程带的提醒": {map[string]any{"id": listed.Reminders[3].ID, "at": "2026-11-30T10:00:00+09:00"}, UpdateCalendarEventTool},
		"没有的编号":  {map[string]any{"id": 99, "text": "x"}, ListRemindersTool},
		"没说改什么":  {map[string]any{"id": water.ID}, "没有填"},
		"时间过了":   {map[string]any{"id": water.ID, "at": "2026-11-27T06:00:00+09:00"}, "已经过了"},
		"两种时间都给": {map[string]any{"id": water.ID, "at": "2026-11-27T09:00:00+09:00", "after_seconds": 60}, "只能填一个"},
	} {
		if _, err := update(c.arguments); !errors.Is(err, brain.ErrInvalidArguments) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// 取消、改标成有时要先问主人，定、恢复不用确认，查是只读。
func TestReminderToolAnnotations(t *testing.T) {
	needs := confirmations(newReminderBox(t))
	for name, want := range map[string]bool{SetReminderTool: false, ListRemindersTool: false, CancelReminderTool: true,
		RestoreReminderTool: false, UpdateReminderTool: true, UpdateCalendarEventTool: true} {
		if got, ok := needs[name]; !ok || got != want {
			t.Errorf("%s 要不要确认：%v（有没有这个工具：%v），应为 %v", name, got, ok, want)
		}
	}
}

// 要紧由模型填：定提醒、记日程时标上，结果、清单里写着；没填的不算；之后改得了。
func TestImportantRemindersAndEvents(t *testing.T) {
	box := newReminderBox(t)
	set, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, map[string]any{"text": "该吃药了。", "after_seconds": 600, "important": true})
	if err != nil || !set.Reminder.Important {
		t.Fatalf("定的：%+v %v", set, err)
	}
	event, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool,
		map[string]any{"title": "赶飞机", "start": "2026-11-28T08:00:00+09:00", "important": true})
	if err != nil || !event.Event.Important {
		t.Fatalf("记的：%+v %v", event, err)
	}
	if plain, err := callJSONWith[reminderOutput](t, ownerTurn(), box, SetReminderTool, map[string]any{"text": "该喝水了。", "after_seconds": 60}); err != nil || plain.Reminder.Important {
		t.Errorf("没填的：%+v %v", plain, err)
	}
	listed, err := callJSONWith[listCalendarOutput](t, ownerTurn(), box, ListCalendarTool, map[string]any{"from": "2026-11-28T00:00:00+09:00", "to": "2026-11-29T00:00:00+09:00"})
	if err != nil || len(listed.Entries) != 1 || !listed.Entries[0].Important {
		t.Errorf("查日程：%+v %v", listed, err)
	}
	if updated, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, UpdateCalendarEventTool, map[string]any{"id": event.Event.ID, "important": false}); err != nil || updated.Event.Important {
		t.Errorf("改日程：%+v %v", updated, err)
	}
	if updated, err := callJSONWith[reminderOutput](t, ownerTurn(), box, UpdateReminderTool, map[string]any{"id": set.Reminder.ID, "important": false}); err != nil || updated.Reminder.Important {
		t.Errorf("改提醒：%+v %v", updated, err)
	}
	for _, reminder := range remindersIn(t, box) {
		if reminder.Important {
			t.Errorf("查提醒：%+v", reminder)
		}
	}
}

func remindersIn(t *testing.T, box *Toolbox) []reminderJSON {
	t.Helper()
	listed, err := callJSONWith[reminderListOutput](t, ownerTurn(), box, ListRemindersTool, map[string]any{})
	if err != nil || len(listed.Reminders) == 0 {
		t.Fatalf("查提醒：%+v %v", listed, err)
	}
	return listed.Reminders
}
