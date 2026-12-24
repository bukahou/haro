package calendar

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/reminders"
)

// 存日程和挂提醒是两步。这里照「存完日程、还没重新挂」断开的样子摆好（只存，不挂），再跑启动时的核对。

// hung 是一条日程在终端还会到点的提醒。
func (f *fixture) hung(t *testing.T, eventID string) []reminders.Reminder {
	t.Helper()
	all, err := f.scheduler.EventReminders(t.Context(), eventID)
	if err != nil {
		t.Fatal(err)
	}
	var active []reminders.Reminder
	for _, reminder := range all {
		if reminder.Active() {
			active = append(active, reminder)
		}
	}
	return active
}

// create 建一条在终端响的日程。
func (f *fixture) create(t *testing.T, input Input) Event {
	t.Helper()
	input.AlertTerminal = true
	event, err := f.calendar.Create(t.Context(), "主人", input)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

// cutAfterSaving 改日程，存下以后、重新挂提醒之前断开。
func (f *fixture) cutAfterSaving(t *testing.T, event Event, change func(*Event)) {
	t.Helper()
	change(&event)
	if err := f.calendar.store.put(t.Context(), event); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) reconcile(t *testing.T) {
	t.Helper()
	if err := f.calendar.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// 改了时间、标题、提前多久，挂着的还是旧的：核对时按现在的日程重新挂。
func TestReconcileFixesStaleReminders(t *testing.T) {
	start := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		change   func(*Event)
		wantAt   time.Time
		wantText string
	}{
		"往后改": {func(e *Event) { e.Start, e.End = start.Add(2*time.Hour), start.Add(3*time.Hour) }, start.Add(2 * time.Hour), "看牙"},
		"往前改": {func(e *Event) { e.Start, e.End = start.Add(-2*time.Hour), start }, start.Add(-2 * time.Hour), "看牙"},
		"改标题": {func(e *Event) { e.Title = "看牙（带医保卡）" }, start, "看牙（带医保卡）"},
		"提前半小时": {func(e *Event) { e.Alerts = []time.Duration{30 * time.Minute} }, start.Add(-30 * time.Minute),
			"看牙，还有 30 分钟。"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			event := f.create(t, Input{Title: "看牙", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{0}})
			f.cutAfterSaving(t, event, c.change)
			f.reconcile(t)
			hung := f.hung(t, event.ID)
			if len(hung) != 1 || !hung[0].NextAt.Equal(c.wantAt) || hung[0].Text != c.wantText {
				t.Errorf("应只挂着「%s」%v：%+v", c.wantText, c.wantAt, hung)
			}
		})
	}
}

// 删了的、不在终端响了的、提醒都去掉了的日程：挂着的提醒去掉。
func TestReconcileRemovesOrphanReminders(t *testing.T) {
	start := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	for name, change := range map[string]func(*Event){
		"删了":     func(e *Event) { e.DeletedAt = &start },
		"不在终端响了": func(e *Event) { e.AlertTerminal = false },
		"提醒去掉了":  func(e *Event) { e.Alerts = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			event := f.create(t, Input{Title: "聚餐", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{0, time.Hour}})
			f.cutAfterSaving(t, event, change)
			f.reconcile(t)
			if hung := f.hung(t, event.ID); len(hung) != 0 {
				t.Errorf("还会响：%+v", hung)
			}
		})
	}
}

// 对得上的不动（编号不变）：还没到的，和重启期间到了点、还没说的（等着补说，不能因为核对丢掉）。
func TestReconcileKeepsMatchingReminders(t *testing.T) {
	f := newFixture(t)
	start := f.now.Add(time.Hour)
	once := f.create(t, Input{Title: "看牙", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{0, 10 * time.Minute}})
	daily := f.create(t, Input{Title: "吃药", Start: start, End: start, Rule: "FREQ=DAILY", Alerts: []time.Duration{0}})
	before := append(f.hung(t, once.ID), f.hung(t, daily.ID)...)
	for _, now := range []time.Time{f.now, start.Add(5 * time.Minute)} {
		f.now = now
		f.reconcile(t)
		after := append(f.hung(t, once.ID), f.hung(t, daily.ID)...)
		if len(after) != len(before) {
			t.Fatalf("%v：挂着的从 %d 条变成 %d 条", now, len(before), len(after))
		}
		for i := range after {
			if after[i] != before[i] {
				t.Errorf("%v：对得上的被动了：%+v → %+v", now, before[i], after[i])
			}
		}
	}
}

// 到了点、还没说的那一次，日程其实改到了以后：不按旧的补说，按新的时间响。
func TestReconcileDropsStaleDueReminder(t *testing.T) {
	f := newFixture(t)
	start := f.now.Add(time.Hour)
	event := f.create(t, Input{Title: "看牙", Start: start, End: start, Alerts: []time.Duration{0}})
	f.cutAfterSaving(t, event, func(e *Event) { e.Start, e.End = start.Add(2*time.Hour), start.Add(2*time.Hour) })
	f.now = start.Add(5 * time.Minute)
	f.reconcile(t)
	if hung := f.hung(t, event.ID); len(hung) != 1 || !hung[0].NextAt.Equal(start.Add(2*time.Hour)) {
		t.Errorf("应按新的时间响：%+v", hung)
	}
}

// 错过了、还没告诉主人的那一次：启动核对时重新挂（改了时间、标题、不在终端响了、删了）以后照样告诉他，只告诉一次。
func TestReconcileKeepsMissedOnes(t *testing.T) {
	for name, change := range map[string]func(*Event){
		"改了标题":   func(e *Event) { e.Title = "吃药（饭后）" },
		"改了时间":   func(e *Event) { e.Start, e.End = e.Start.Add(time.Hour), e.End.Add(time.Hour) },
		"不在终端响了": func(e *Event) { e.AlertTerminal = false },
		"删了":     func(e *Event) { e.DeletedAt = &e.Start },
		"没变":     func(*Event) {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			start := f.now.Add(time.Hour)
			event := f.create(t, Input{Title: "吃药", Start: start, End: start, Rule: "FREQ=DAILY", Alerts: []time.Duration{0}})
			if err := f.reminders.Missed(t.Context(), f.hung(t, event.ID)[0].ID, start, start.AddDate(0, 0, 1)); err != nil {
				t.Fatal(err)
			}
			f.now = start.Add(2 * time.Hour)
			f.cutAfterSaving(t, event, change)
			f.reconcile(t)
			f.reconcile(t)
			briefing := f.scheduler.Brief("主人")
			if len(briefing.Lines) != 1 || !strings.Contains(briefing.Lines[0], "「吃药」本该在 12月1日 10:00") {
				t.Errorf("错过的那次应照样告诉主人：%q", briefing.Lines)
			}
			briefing.Delivered()
			if again := f.scheduler.Brief("主人"); len(again.Lines) != 0 {
				t.Errorf("告诉过了：%q", again.Lines)
			}
		})
	}
}

// 系统时间一度跳到以后，重复的提醒算到了那时的下一次；时间改回来、重启核对以后，照现在的下一次响。
func TestReconcileAfterClockJump(t *testing.T) {
	f := newFixture(t)
	start := f.now.Add(time.Hour)
	event := f.create(t, Input{Title: "吃药", Start: start, End: start, Rule: "FREQ=DAILY", Alerts: []time.Duration{0}})
	real := f.now
	f.now = real.AddDate(2, 0, 0)
	if err := f.calendar.Rearm(t.Context(), event.ID); err != nil {
		t.Fatal(err)
	}
	f.now = real
	f.reconcile(t)
	if hung := f.hung(t, event.ID); len(hung) != 1 || !hung[0].NextAt.Equal(start) {
		t.Errorf("应在 %v 响：%+v", start, hung)
	}
}

// 改了时区：全天的日程按新时区的 0 点响。
func TestReconcileAfterTimeZoneChange(t *testing.T) {
	f := newFixture(t)
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	event := f.create(t, Input{Title: "交房租", Start: day, End: day.AddDate(0, 0, 1), AllDay: true, Alerts: []time.Duration{0}})
	f.calendar.location = time.FixedZone("JST", 9*3600)
	f.reconcile(t)
	if hung := f.hung(t, event.ID); len(hung) != 1 || !hung[0].NextAt.Equal(day.Add(-9*time.Hour)) {
		t.Errorf("应在当地 0 点响：%+v", hung)
	}
}

// 语音定提醒，在日程存下、提醒还没挂上去之间断开：重启以后还是一条日程、响一遍。同一个时间说了两次同样的话的，各自一条。
func TestAdoptFinishesHalfDoneReminder(t *testing.T) {
	f := newFixture(t)
	request := reminders.Request{Text: "该吃药了", At: f.now.Add(time.Hour), Rule: "FREQ=DAILY"}
	if _, err := f.desk.Set(t.Context(), "主人", request); err != nil { // 以前定过一条一模一样的，已经挂好
		t.Fatal(err)
	}
	reminder, err := f.scheduler.Set(t.Context(), "主人", request)
	if err != nil {
		t.Fatal(err)
	}
	event, err := f.calendar.eventForReminder("主人", reminder.Text, reminder.StartsAt, reminder.Rule)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.calendar.store.put(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	if err := f.calendar.Adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	occurrences, err := f.calendar.Occurrences(t.Context(), "主人", f.now, f.now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	listing, err := f.scheduler.List(t.Context(), "主人", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(occurrences) != 2 || len(listing.Active) != 2 {
		t.Errorf("定了两次应各一条：日程 %d 条、会响 %d 遍", len(occurrences), len(listing.Active))
	}
	if hung := f.hung(t, event.ID); len(hung) != 1 || hung[0].ID != reminder.ID {
		t.Errorf("提醒应挂在原来建的那条日程上：%+v", hung)
	}
}

// 有一条收编不了：别的照样收编，这一条到点照样响。
func TestAdoptSkipsTheOneThatFails(t *testing.T) {
	f := newFixtureAt(t, time.UTC, filepath.Join(t.TempDir(), "notes.db"))
	for _, text := range []string{"收编不了", "喝水"} {
		if _, err := f.scheduler.Set(t.Context(), "主人", reminders.Request{Text: text, At: f.now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.calendar.store.db.Exec(`CREATE TRIGGER full BEFORE INSERT ON events WHEN new.title = '收编不了' BEGIN SELECT RAISE(FAIL, '盘满了'); END`); err != nil {
		t.Fatal(err)
	}
	if err := f.calendar.Adopt(t.Context()); err == nil {
		t.Error("没收编成的要报出来")
	}
	occurrences, err := f.calendar.Occurrences(t.Context(), "主人", f.now, f.now.Add(2*time.Hour))
	if err != nil || len(occurrences) != 1 || occurrences[0].Event.Title != "喝水" {
		t.Errorf("%+v %v", occurrences, err)
	}
	if listing, err := f.scheduler.List(t.Context(), "主人", false); err != nil || len(listing.Active) != 2 {
		t.Errorf("两条都还会响：%+v %v", listing, err)
	}
}
