package calendar

import (
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
)

// 没说要不要提醒的按默认补：有钟点的提前 1 小时，不到 1 小时的开始时，过去了的不加；全天的前一天 20 点（当地），过了就不加；
// 重复的看以后的。说了的照说的，不加默认的。
func TestDefaultAlerts(t *testing.T) {
	tokyo := time.FixedZone("东京", 9*3600)
	f := newFixtureIn(t, tokyo)
	f.now = time.Date(2026, 12, 1, 21, 0, 0, 0, tokyo)
	day := func(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }
	for name, c := range map[string]struct {
		input Input
		want  []time.Duration
		next  time.Time
	}{
		"明天三点":        {Input{Start: time.Date(2026, 12, 2, 15, 0, 0, 0, tokyo)}, []time.Duration{time.Hour}, time.Date(2026, 12, 2, 14, 0, 0, 0, tokyo)},
		"半小时以后":       {Input{Start: f.now.Add(30 * time.Minute)}, []time.Duration{0}, f.now.Add(30 * time.Minute)},
		"正好 1 小时":     {Input{Start: f.now.Add(time.Hour)}, []time.Duration{0}, f.now.Add(time.Hour)},
		"昨天的事":        {Input{Start: f.now.AddDate(0, 0, -1)}, nil, time.Time{}},
		"后天全天":        {Input{Start: day(3), AllDay: true}, []time.Duration{4 * time.Hour}, time.Date(2026, 12, 2, 20, 0, 0, 0, tokyo)},
		"明天全天，20 点过了": {Input{Start: day(2), AllDay: true}, nil, time.Time{}},
		"每年的生日，今年的过了": {Input{Start: day(1), AllDay: true, Rule: "FREQ=YEARLY"}, []time.Duration{4 * time.Hour}, time.Date(2027, 11, 30, 20, 0, 0, 0, tokyo)},
		"每天，半小时以后开始":  {Input{Start: f.now.Add(30 * time.Minute), Rule: "FREQ=DAILY"}, []time.Duration{time.Hour}, f.now.Add(23*time.Hour + 30*time.Minute)},
		"出远门，再加前一天":   {Input{Start: time.Date(2026, 12, 4, 7, 0, 0, 0, tokyo), Alerts: []time.Duration{24 * time.Hour}}, []time.Duration{time.Hour, 24 * time.Hour}, time.Date(2026, 12, 3, 7, 0, 0, 0, tokyo)},
	} {
		c.input.Title, c.input.End, c.input.DefaultAlerts = "x", c.input.Start, true
		saved := must[Saved](t)(f.calendar.Add(t.Context(), "主人", c.input))
		if !slices.Equal(saved.Event.Alerts, c.want) || !saved.Event.AlertsDefaulted || !saved.Event.AlertTerminal || !saved.Event.AlertPhone {
			t.Errorf("%s：%+v，应为 %v", name, saved.Event, c.want)
		}
		if (len(saved.NextAlerts) == 0) != c.next.IsZero() || len(saved.NextAlerts) > 0 && !saved.NextAlerts[0].Equal(c.next) {
			t.Errorf("%s：接下来响的时候 %v，应为 %v", name, saved.NextAlerts, c.next)
		}
	}
	own := must[Saved](t)(f.calendar.Add(t.Context(), "主人", Input{Title: "x", Start: day(9), End: day(9), Alerts: []time.Duration{10 * time.Minute}, AlertPhone: true}))
	if !slices.Equal(own.Event.Alerts, []time.Duration{10 * time.Minute}) || own.Event.AlertsDefaulted {
		t.Errorf("说了的照说的：%+v", own.Event)
	}
	if timed, allDay := f.calendar.DefaultAlertLeads(); timed != time.Hour || allDay != 4*time.Hour {
		t.Errorf("给 App 的：%v %v", timed, allDay)
	}
}

// 对话里改了时间：按默认补的按新的时间重新算，另外加的留着；主人自己定的不动。改了提醒就算他自己定的。撤销以后都回来。
func TestDefaultAlertsFollowTheNewTime(t *testing.T) {
	f := newFixture(t)
	start := f.now.AddDate(0, 0, 3)
	day := dateOf(start)
	soon, allDay := &When{Start: f.now.Add(20 * time.Minute)}, &When{Start: day, AllDay: true}
	for name, c := range map[string]struct {
		input Input
		when  *When
		want  []time.Duration
	}{
		"改到马上":         {Input{DefaultAlerts: true}, soon, []time.Duration{0}},
		"改成全天":         {Input{DefaultAlerts: true}, allDay, []time.Duration{4 * time.Hour}},
		"另外加的留着":       {Input{DefaultAlerts: true, Alerts: []time.Duration{24 * time.Hour}}, soon, []time.Duration{0, 24 * time.Hour}},
		"全天改成有钟点":      {Input{DefaultAlerts: true, AllDay: true}, &When{Start: start}, []time.Duration{time.Hour}},
		"主人定的 1 小时，不动": {Input{Alerts: []time.Duration{time.Hour}, AlertPhone: true}, soon, []time.Duration{time.Hour}},
	} {
		t.Run(name, func(t *testing.T) {
			c.input.Title, c.input.Start, c.input.End = "x", start, start
			event := must[Event](t)(f.calendar.Create(t.Context(), "主人", c.input))
			edited := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", event.ID, Patch{When: c.when}, Scope{})).Event
			if !slices.Equal(edited.Alerts, c.want) || edited.AlertsDefaulted != c.input.DefaultAlerts {
				t.Errorf("%v 默认 %v，应为 %v", edited.Alerts, edited.AlertsDefaulted, c.want)
			}
			must[changes.Change](t)(f.calendar.UndoChange(t.Context(), "主人", f.latest(t).ID))
			if back := must[Event](t)(f.calendar.Get(t.Context(), "主人", event.ID)); !slices.Equal(back.Alerts, event.Alerts) || back.AlertsDefaulted != event.AlertsDefaulted {
				t.Errorf("撤销以后：%+v", back)
			}
		})
	}
	event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "x", Start: start, End: start, DefaultAlerts: true}))
	mine := []time.Duration{time.Hour, 2 * time.Hour}
	if edited := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", event.ID, Patch{Alerts: &mine}, Scope{})).Event; edited.AlertsDefaulted {
		t.Error("主人改过提醒，不再算默认的")
	}
}

// 按默认补的提醒被主人动过以后就是他自己定的：取消掉的，之后只挪时间不再补回来；在 App 的表单里把全天改成有钟点、提醒原样交回的，
// 之后在对话里挪时间不再另补一个。
func TestDefaultAlertsTheOwnerTouchedAreHis(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	later := Patch{When: at(start.Add(time.Hour), time.Time{})}
	dentist := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "看牙医", Start: start, End: start, DefaultAlerts: true}))
	list, err := f.desk.List(t.Context(), "主人", false)
	if err != nil || len(list.Active) != 1 {
		t.Fatalf("%+v %v", list, err)
	}
	must[reminders.Reminder](t)(f.desk.Cancel(t.Context(), "主人", list.Active[0].ID))
	if moved := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", dentist.ID, later, Scope{})); len(moved.Event.Alerts) != 0 || len(moved.NextAlerts) != 0 {
		t.Errorf("取消掉的提醒又回来了：%v，下次响 %v", moved.Event.Alerts, moved.NextAlerts)
	}

	moving := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "搬家", Start: dateOf(start), End: dateOf(start), AllDay: true, DefaultAlerts: true}))
	form := Input{Title: "搬家", Start: start, End: start, Alerts: moving.Alerts, AlertTerminal: true, AlertPhone: true}
	must[Event](t)(f.calendar.Update(t.Context(), "主人", moving.ID, form, Scope{}))
	if moved := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", moving.ID, later, Scope{})); !slices.Equal(moved.Event.Alerts, moving.Alerts) {
		t.Errorf("表单里交回的提醒 %v，挪了时间变成 %v", moving.Alerts, moved.Event.Alerts)
	}
}
