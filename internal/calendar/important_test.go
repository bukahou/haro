package calendar

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 要紧标在日程上：没说的照原来的（旧版 App 整条交回来不去掉），改了的能撤能找回，拆出来的跟着；语音定的提醒、列出来的也带着。
func TestImportantFollowsTheEvent(t *testing.T) {
	f, ctx, yes, no := newFixture(t), t.Context(), true, false
	start := f.now.Add(26 * time.Hour)
	input := Input{Title: "赶车", Start: start, End: start, Rule: "FREQ=DAILY", Alerts: []time.Duration{0}, AlertTerminal: true, AlertPhone: true, Important: &yes}
	event := must[Event](t)(f.calendar.Create(ctx, "主人", input))
	important := func(id string) bool {
		t.Helper()
		return must[Event](t)(f.calendar.Get(ctx, "主人", id)).Important
	}
	if !important(event.ID) {
		t.Fatal("新建时标的")
	}
	if plain := must[Event](t)(f.calendar.Create(ctx, "主人", Input{Title: "散步", Start: start, End: start})); plain.Important {
		t.Error("没说的不算要紧")
	}
	input.Title, input.Important = "赶早班车", nil
	must[Event](t)(f.calendar.Update(ctx, "主人", event.ID, input, Scope{Kind: ScopeAll}))
	if !important(event.ID) {
		t.Error("整条换掉、没写要不要紧的：照原来的")
	}
	split := must[Saved](t)(f.calendar.Edit(ctx, "主人", event.ID, Patch{When: &When{Start: start.Add(time.Hour)}}, Scope{Kind: ScopeThis, At: start}))
	if !split.Event.Important || split.Event.ID == event.ID {
		t.Errorf("拆出来的那一次跟着：%+v", split.Event)
	}
	must[Saved](t)(f.calendar.Edit(ctx, "主人", event.ID, Patch{Important: &no}, Scope{Kind: ScopeAll}))
	if important(event.ID) || !important(split.Event.ID) {
		t.Error("改成不要紧：只动说的那条")
	}
	change := f.latest(t)
	must[changes.Change](t)(f.calendar.UndoChange(ctx, "主人", change.ID))
	if !important(event.ID) {
		t.Error("撤销以后又要紧")
	}
	must[changes.Change](t)(f.calendar.RedoChange(ctx, "主人", change.ID))
	if important(event.ID) {
		t.Error("找回以后又不要紧")
	}

	set := must[reminders.Reminder](t)(f.desk.Set(ctx, "主人", reminders.Request{Text: "该吃药了。", After: time.Hour, Important: true}))
	if !set.Important || !important(set.EventID) {
		t.Errorf("语音定的：%+v", set)
	}
	if changed := must[reminders.Reminder](t)(f.desk.Update(ctx, "主人", set.ID, reminders.Edit{Important: &no}, "")); changed.Important || changed.ID != set.ID {
		t.Errorf("语音改的：%+v", changed)
	}
	must[reminders.Reminder](t)(f.desk.Update(ctx, "主人", set.ID, reminders.Edit{Important: &yes}, ""))
	for _, reminder := range must[reminders.Listing](t)(f.desk.List(ctx, "主人", false)).Active {
		if want := reminder.EventID == set.EventID || reminder.EventID == split.Event.ID; reminder.Important != want {
			t.Errorf("列出来的 %s：%v", reminder.Text, reminder.Important)
		}
	}
	if cancelled := must[reminders.Reminder](t)(f.desk.Cancel(ctx, "主人", set.ID)); !cancelled.Important {
		t.Error("取消的那条也写着")
	}
	if restored := must[reminders.Reminder](t)(f.desk.Restore(ctx, "主人", set.ID)); !restored.Important {
		t.Error("恢复以后还是要紧")
	}
}

// 旧库升级：原来的日程一律不算要紧；旧程序的写法在新的库里照样写得进去，改别的项时不动要不要紧。
func TestUpgradeAddsImportant(t *testing.T) {
	path, old := filepath.Join(t.TempDir(), "notes.db"), fstest.MapFS{}
	for _, name := range must[[]string](t)(fs.Glob(migrationFiles, "migrations/*.sql")) {
		if name < "migrations/00004" {
			old[name] = &fstest.MapFile{Data: must[[]byte](t)(migrationFiles.ReadFile(name))}
		}
	}
	db := must[*sql.DB](t)(sqliteschema.Open(t.Context(), path, old, sqliteschema.Options{VersionTable: versionTable, Shared: []sqliteschema.Schema{changes.Schema}}))
	const insert = `INSERT INTO events (id, person, title, starts_at, ends_at, alerts, source, created_at, updated_at) VALUES (?, '主人', ?, 1796205600, 1796205600, '[0]', 'haro', 1, 1)
		ON CONFLICT (id) DO UPDATE SET title = excluded.title`
	must[sql.Result](t)(db.Exec(insert, "e1", "吃药"))
	db.Close()

	f, yes := newFixtureAt(t, time.UTC, path), true
	if must[Event](t)(f.calendar.Get(t.Context(), "主人", "e1")).Important {
		t.Error("以前的一律不算要紧")
	}
	must[Saved](t)(f.calendar.Edit(t.Context(), "主人", "e1", Patch{Important: &yes}, Scope{Kind: ScopeAll}))
	must[sql.Result](t)(f.calendar.store.db.Exec(insert, "e1", "旧程序改的"))
	if event := must[Event](t)(f.calendar.Get(t.Context(), "主人", "e1")); !event.Important || event.Title != "旧程序改的" {
		t.Errorf("旧程序改过以后：%+v", event)
	}
}

// 到点那一次说的是哪一次：和手机的提醒清单（PhoneAlert）逐条一样。有钟点的、全天的，提前量是 0 和不是 0 的，重复的，挪过时间的某一次，
// 换夏令时那几天（开罗的夏令时从半夜 0 点起，那天没有 0 点）。
func TestAlertTellsWhichOccurrence(t *testing.T) {
	cairo := must[*time.Location](t)(time.LoadLocation("Africa/Cairo"))
	f, ctx := newFixtureIn(t, cairo), t.Context()
	f.now = time.Date(2027, 4, 25, 6, 0, 0, 0, cairo) // 4 月 30 日（周五）0 点换夏令时
	at := func(day, hour int) time.Time { return time.Date(2027, 4, day, hour, 0, 0, 0, cairo) }
	date := func(day int) time.Time { return time.Date(2027, 4, day, 0, 0, 0, 0, time.UTC) }
	leads := []time.Duration{0, 45 * time.Minute, 28 * time.Hour}
	for _, input := range []Input{
		{Title: "单次", Start: at(27, 15), End: at(27, 16)},
		{Title: "每天", Start: at(26, 8), End: at(26, 8), Rule: "FREQ=DAILY"},
		{Title: "全天一次", Start: date(28), End: date(29), AllDay: true},
		{Title: "全天每天", Start: date(26), End: date(27), AllDay: true, Rule: "FREQ=DAILY"},
	} {
		input.Alerts, input.AlertTerminal, input.AlertPhone = leads, true, true
		event := must[Event](t)(f.calendar.Create(ctx, "主人", input))
		if input.Title == "每天" { // 28 日那一次挪到下午，另成一条
			must[Saved](t)(f.calendar.Edit(ctx, "主人", event.ID, Patch{When: &When{Start: at(28, 17)}}, Scope{Kind: ScopeThis, At: at(28, 8)}))
		}
	}
	alerts := must[[]PhoneAlert](t)(f.calendar.PhoneAlerts(ctx, "主人", f.now.AddDate(0, 0, 9)))
	kinds := map[string]int{}
	for _, alert := range alerts {
		event := alert.Occurrence.Event
		line, ok, err := f.calendar.AlertText(ctx, event.ID, alert.Lead, alert.At)
		if err != nil || !ok || !line.OccurrenceStart.Equal(alert.Occurrence.Start) {
			t.Errorf("%s 提前 %v、%v 响的：说的是 %v，应是 %v（%v）", event.Title, alert.Lead, alert.At.In(cairo), line.OccurrenceStart, alert.Occurrence.Start, err)
		}
		if stands, err := f.calendar.AlertStands(ctx, event.ID, alert.Lead, alert.At); err != nil || !stands {
			t.Errorf("%s %v 这一次还在：%v %v", event.Title, alert.At, stands, err)
		}
		kinds[fmt.Sprint(event.Title, event.SplitFrom != "", alert.Lead)]++
	}
	if len(kinds) != 15 { // 五条日程 × 三个提前量
		t.Errorf("没有都测到：%v", kinds)
	}
}

// 等他应的时候日程变了：删了、改了时间、去掉了这个提醒、不在终端响了，那一次就不在了；只改标题、只挪别的一次的还在。
func TestAlertStandsUntilTheEventChanges(t *testing.T) {
	const lead = 30 * time.Minute
	for name, change := range map[string]struct {
		do     func(f *fixture, id string, start time.Time) error
		stands bool
	}{
		"没动": {func(*fixture, string, time.Time) error { return nil }, true},
		"改标题": {func(f *fixture, id string, _ time.Time) error {
			return f.edit(id, Patch{Title: new("看病")}, Scope{Kind: ScopeAll})
		}, true},
		"挪明天那次": {func(f *fixture, id string, start time.Time) error {
			next := start.AddDate(0, 0, 1)
			return f.edit(id, Patch{When: &When{Start: next.Add(time.Hour)}}, Scope{Kind: ScopeThis, At: next})
		}, true},
		"挪这一次": {func(f *fixture, id string, start time.Time) error {
			return f.edit(id, Patch{When: &When{Start: start.Add(time.Hour)}}, Scope{Kind: ScopeThis, At: start})
		}, false},
		"都挪": {func(f *fixture, id string, start time.Time) error {
			return f.edit(id, Patch{When: &When{Start: start.Add(time.Hour)}}, Scope{Kind: ScopeAll, At: start})
		}, false},
		"换提前量": {func(f *fixture, id string, _ time.Time) error {
			return f.edit(id, Patch{Alerts: &[]time.Duration{0}}, Scope{Kind: ScopeAll})
		}, false},
		"删了": {func(f *fixture, id string, _ time.Time) error {
			return f.calendar.Delete(t.Context(), "主人", id, Scope{Kind: ScopeAll})
		}, false},
		"只删这一次": {func(f *fixture, id string, start time.Time) error {
			return f.calendar.Delete(t.Context(), "主人", id, Scope{Kind: ScopeThis, At: start})
		}, false},
	} {
		f := newFixture(t)
		start := f.now.Add(time.Hour)
		event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "看牙医", Start: start, End: start, Rule: "FREQ=DAILY",
			Alerts: []time.Duration{lead}, AlertTerminal: true}))
		f.now = start.Add(-lead).Add(time.Minute) // 响过了
		if err := change.do(f, event.ID, start); err != nil {
			t.Fatal(name, err)
		}
		if stands, err := f.calendar.AlertStands(t.Context(), event.ID, lead, start.Add(-lead)); err != nil || stands != change.stands {
			t.Errorf("%s：%v %v", name, stands, err)
		}
	}
	if stands, err := newFixture(t).calendar.AlertStands(t.Context(), "没有的", 0, time.Now()); stands || err != nil {
		t.Errorf("没有的日程：%v %v", stands, err)
	}
}

func (f *fixture) edit(id string, patch Patch, scope Scope) error {
	_, err := f.calendar.Edit(context.Background(), "主人", id, patch, scope)
	return err
}
