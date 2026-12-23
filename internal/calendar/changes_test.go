package calendar

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// look 是主人看得到的样子：以后 40 天的每一次、终端挂着的提醒、最近取消的提醒。
func (f *fixture) look(t *testing.T) string {
	t.Helper()
	occurrences, err := f.calendar.Occurrences(t.Context(), "主人", f.now, f.now.AddDate(0, 0, 40))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, occurrence := range occurrences {
		lines = append(lines, fmt.Sprintf("%s %s–%s %v", occurrence.Event.Title, occurrence.Start.Format("01-02 15:04"), occurrence.End.Format("15:04"), occurrence.Event.Alerts))
	}
	listing, err := f.desk.List(t.Context(), "主人", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, reminder := range listing.Active {
		lines = append(lines, fmt.Sprintf("会响 %s %s", reminder.Text, reminder.NextAt.Format("01-02 15:04")))
	}
	for _, reminder := range listing.Cancelled {
		lines = append(lines, "取消了 "+reminder.Text)
	}
	return strings.Join(lines, "\n")
}

// latest 是最近的一次改动。
func (f *fixture) latest(t *testing.T) changes.Change {
	t.Helper()
	list, err := f.calendar.Changes(t.Context(), "主人", changes.Query{Limit: 1})
	if err != nil || len(list) != 1 {
		t.Fatalf("最近的改动：%d 条 %v", len(list), err)
	}
	return list[0]
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// 日程、提醒的每一种改动：撤销以后看到的和改之前一样（整个系列、终端的提醒、取消过的清单都还原），再找回来和改完一样。
func TestUndoEveryCalendarChange(t *testing.T) {
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	once := Input{Title: "看牙", Location: "车站前", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{0, time.Hour}, AlertTerminal: true, AlertPhone: true}
	weekly := once
	weekly.Title, weekly.Rule = "例会", "FREQ=WEEKLY;BYDAY=WE"
	second := start.AddDate(0, 0, 7)
	moved := weekly
	moved.Title, moved.Start, moved.End = "例会（挪了）", second.Add(2*time.Hour), second.Add(3*time.Hour)
	create := func(input Input) func(*testing.T, *fixture) string {
		return func(t *testing.T, f *fixture) string {
			return must[Event](t)(f.calendar.Create(t.Context(), "主人", input)).ID
		}
	}
	update := func(input Input, kind string) func(*testing.T, *fixture, string) {
		return func(t *testing.T, f *fixture, id string) {
			must[Event](t)(f.calendar.Update(t.Context(), "主人", id, input, Scope{Kind: kind, At: second}))
		}
	}
	remove := func(kind string) func(*testing.T, *fixture, string) {
		return func(t *testing.T, f *fixture, id string) {
			if err := f.calendar.Delete(t.Context(), "主人", id, Scope{Kind: kind, At: second}); err != nil {
				t.Fatal(err)
			}
		}
	}
	set := func(rule string) func(*testing.T, *fixture) string {
		return func(t *testing.T, f *fixture) string {
			return must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "吃药", At: start, Rule: rule})).EventID
		}
	}
	cancel := func(t *testing.T, f *fixture, eventID string) {
		must[reminders.Reminder](t)(f.desk.Cancel(t.Context(), "主人", f.hung(t, eventID)[0].ID))
	}
	later := once
	later.Title, later.Start, later.End, later.Alerts = "看牙（改期）", start.AddDate(0, 0, 3), start.AddDate(0, 0, 3).Add(time.Hour), nil
	for name, c := range map[string]struct {
		prepare func(*testing.T, *fixture) string
		change  func(*testing.T, *fixture, string)
		kind    changes.Kind
		action  changes.Action
		scope   string
		items   int
	}{
		"记一条日程":    {nil, func(t *testing.T, f *fixture, _ string) { create(once)(t, f) }, changes.KindEvent, changes.ActionCreated, "", 1},
		"改一条日程":    {create(once), update(later, ""), changes.KindEvent, changes.ActionUpdated, "", 1},
		"删一条日程":    {create(once), remove(""), changes.KindEvent, changes.ActionDeleted, "", 1},
		"只改这一次":    {create(weekly), update(moved, ScopeThis), changes.KindEvent, changes.ActionUpdated, ScopeThis, 2},
		"这一次和以后都改": {create(weekly), update(moved, ScopeFuture), changes.KindEvent, changes.ActionUpdated, ScopeFuture, 2},
		"改整个系列":    {create(weekly), update(later, ScopeAll), changes.KindEvent, changes.ActionUpdated, ScopeAll, 1},
		"只删这一次":    {create(weekly), remove(ScopeThis), changes.KindEvent, changes.ActionDeleted, ScopeThis, 1},
		"这一次和以后都删": {create(weekly), remove(ScopeFuture), changes.KindEvent, changes.ActionDeleted, ScopeFuture, 1},
		"删整个系列":    {create(weekly), remove(ScopeAll), changes.KindEvent, changes.ActionDeleted, ScopeAll, 1},
		"定一个提醒":    {nil, func(t *testing.T, f *fixture, _ string) { set("")(t, f) }, changes.KindReminder, changes.ActionCreated, "", 1},
		"取消一个提醒":   {set(""), cancel, changes.KindReminder, changes.ActionDeleted, "", 1},
		"取消每天的提醒":  {set("FREQ=DAILY"), cancel, changes.KindReminder, changes.ActionDeleted, ScopeAll, 1},
		"取消日程上的提醒": {create(once), cancel, changes.KindEvent, changes.ActionUpdated, "", 1},
		"恢复取消了的提醒": {func(t *testing.T, f *fixture) string { id := set("")(t, f); cancel(t, f, id); return id }, func(t *testing.T, f *fixture, _ string) {
			listing := must[reminders.Listing](t)(f.desk.List(t.Context(), "主人", true))
			must[reminders.Reminder](t)(f.desk.Restore(t.Context(), "主人", listing.Cancelled[0].ID))
		}, changes.KindReminder, changes.ActionRestored, "", 1},
	} {
		for place, path := range map[string]string{"内存": "", "同一个文件": filepath.Join(t.TempDir(), "notes.db")} {
			t.Run(name+"/"+place, func(t *testing.T) {
				f := newFixtureAt(t, time.UTC, path)
				id := ""
				if c.prepare != nil {
					id = c.prepare(t, f)
				}
				before := f.look(t)
				c.change(t, f, id)
				after := f.look(t)
				change := f.latest(t)
				if change.Kind != c.kind || change.Action != c.action || change.Scope != c.scope || len(change.Items) != c.items || change.Actor != "主人" {
					t.Errorf("记成了 %s %s 范围 %q %d 条：%+v", change.Kind, change.Action, change.Scope, len(change.Items), change)
				}
				if (c.scope == ScopeThis || c.scope == ScopeFuture) != change.Occurrence.Equal(second) {
					t.Errorf("哪一次：%v", change.Occurrence)
				}
				if !change.Status.CanUndo || !change.Status.Until.IsZero() {
					t.Fatalf("应能撤、不限时间：%+v", change.Status)
				}
				undone := must[changes.Change](t)(f.calendar.UndoChange(t.Context(), "主人", change.ID))
				got, want := f.look(t), before
				if name == "恢复取消了的提醒" { // 又删掉了；要找回来看改动记录，不再出现在「最近取消的」里
					want = strings.TrimSuffix(before, "取消了 吃药")
				}
				if got != want || undone.Status.State != changes.StateUndone {
					t.Errorf("撤销以后（%s）\n%s\n应为\n%s", undone.Status.State, got, want)
				}
				if _, err := f.calendar.RedoChange(t.Context(), "主人", change.ID); err != nil {
					t.Fatal(err)
				}
				want = after
				if c.kind == changes.KindReminder && c.action == changes.ActionDeleted || name == "取消日程上的提醒" { // 同上：再删一次不算语音取消的
					want = strings.TrimSpace(after[:strings.Index(after, "取消了")])
				}
				if got := f.look(t); got != want {
					t.Errorf("找回以后\n%s\n应为\n%s", got, want)
				}
			})
		}
	}
}

// 只改这一次、又单独动了另建的那条或原来的系列：撤不了，什么都不动；没有记下来的写入（旧版程序改的）也认得出。
func TestUndoRefusesWhatChangedSince(t *testing.T) {
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	base := Input{Title: "例会", Start: start, End: start.Add(time.Hour), Rule: "FREQ=WEEKLY;BYDAY=WE"}
	second := start.AddDate(0, 0, 7)
	for name, meddle := range map[string]func(t *testing.T, f *fixture, series, split string){
		"动了原来的系列": func(t *testing.T, f *fixture, series, _ string) {
			if err := f.calendar.Delete(t.Context(), "主人", series, Scope{Kind: ScopeThis, At: start.AddDate(0, 0, 14)}); err != nil {
				t.Fatal(err)
			}
		},
		"没记下来的写入": func(t *testing.T, f *fixture, _, split string) {
			event := must[Event](t)(f.calendar.store.get(t.Context(), split))
			f.cutAfterSaving(t, event, func(e *Event) { e.Notes = "旧版里加的备注" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			series := must[Event](t)(f.calendar.Create(t.Context(), "主人", base))
			moved := base
			moved.Start, moved.End = second.Add(time.Hour), second.Add(2*time.Hour)
			split := must[Event](t)(f.calendar.Update(t.Context(), "主人", series.ID, moved, Scope{Kind: ScopeThis, At: second}))
			change := f.latest(t)
			meddle(t, f, series.ID, split.ID)
			before := f.look(t)
			if _, err := f.calendar.UndoChange(t.Context(), "主人", change.ID); !errors.Is(err, changes.ErrChanged) {
				t.Errorf("之后又动过：%v", err)
			}
			if got := f.look(t); got != before {
				t.Errorf("什么都不该动：\n%s\n原来是\n%s", got, before)
			}
			if again := must[changes.Change](t)(f.calendar.Change(t.Context(), "主人", change.ID)); again.Status.State != changes.StateChanged || again.Status.CanUndo {
				t.Errorf("应标成之后又动过：%+v", again.Status)
			}
		})
	}
}

// 取消了的提醒，时间过了以后不能撤（撤了也不会响）；还有下一次的照样能撤。
func TestUndoCancelledReminderAfterItsTime(t *testing.T) {
	for name, c := range map[string]struct {
		rule string
		want error
	}{"一次的": {"", changes.ErrPast}, "每天的": {"FREQ=DAILY", nil}} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			reminder := must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "吃药", After: time.Hour, Rule: c.rule}))
			must[reminders.Reminder](t)(f.desk.Cancel(t.Context(), "主人", reminder.ID))
			f.now = f.now.Add(2 * time.Hour)
			change := f.latest(t)
			if change.Status.CanUndo != (c.want == nil) || !errors.Is(change.Status.Reason, c.want) {
				t.Errorf("能不能撤：%+v", change.Status)
			}
			if _, err := f.calendar.UndoChange(t.Context(), "主人", change.ID); !errors.Is(err, c.want) {
				t.Errorf("撤：%v", err)
			}
			if hung := f.hung(t, reminder.EventID); (len(hung) == 1) != (c.want == nil) {
				t.Errorf("终端挂着 %d 条", len(hung))
			}
		})
	}
}

// 恢复取消了的提醒：编号不变，「最近取消的」里不再有它；再恢复一次就没有这一条了。
func TestRestoredReminderIsNoLongerCancelled(t *testing.T) {
	f := newFixture(t)
	reminder := must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "吃药", After: time.Hour, Rule: "FREQ=DAILY"}))
	must[reminders.Reminder](t)(f.desk.Cancel(t.Context(), "主人", reminder.ID))
	restored := must[reminders.Reminder](t)(f.desk.Restore(t.Context(), "主人", reminder.ID))
	if restored.ID != reminder.ID || restored.Rule != "FREQ=DAILY" {
		t.Errorf("应还是原来那一条：%+v", restored)
	}
	if listing := must[reminders.Listing](t)(f.desk.List(t.Context(), "主人", true)); len(listing.Cancelled) != 0 || len(listing.Active) != 1 {
		t.Errorf("在用 %d 条、取消了的 %d 条", len(listing.Active), len(listing.Cancelled))
	}
	if _, err := f.desk.Restore(t.Context(), "主人", reminder.ID); !errors.Is(err, reminders.ErrNotFound) {
		t.Errorf("没取消的再恢复：%v", err)
	}
}

// failOn 让这个库里符合条件的写入失败（模拟盘满、断开），返回去掉它的办法。
func failOn(t *testing.T, db *sql.DB, when string) (fix func()) {
	t.Helper()
	if _, err := db.Exec(`CREATE TRIGGER broken BEFORE INSERT ON ` + when + ` BEGIN SELECT RAISE(ABORT, '写不进去'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := db.Exec(`DROP TRIGGER broken`); err != nil {
			t.Fatal(err)
		}
	}
}

// 只改这一次、这一次和以后，要存两条：第二条存不进去时第一条也不动，那一次还在。
func TestSplitIsAllOrNothing(t *testing.T) {
	start := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	base := Input{Title: "例会", Start: start, End: start.Add(time.Hour), Rule: "FREQ=WEEKLY;BYDAY=WE"}
	for _, kind := range []string{ScopeThis, ScopeFuture} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			series := must[Event](t)(f.calendar.Create(t.Context(), "主人", base))
			before := f.look(t)
			second := start.AddDate(0, 0, 7)
			moved := base
			moved.Title, moved.Start, moved.End = "存不进去的", second, second.Add(time.Hour)
			fix := failOn(t, f.calendar.store.db, `events WHEN NEW.title = '存不进去的'`)
			if _, err := f.calendar.Update(t.Context(), "主人", series.ID, moved, Scope{Kind: kind, At: second}); err == nil {
				t.Fatal("应报错")
			}
			if got := f.look(t); got != before {
				t.Errorf("没改成就什么都不动：\n%s\n原来是\n%s", got, before)
			}
			fix()
			split := must[Event](t)(f.calendar.Update(t.Context(), "主人", series.ID, moved, Scope{Kind: kind, At: second}))
			if saved := must[Event](t)(f.calendar.Get(t.Context(), "主人", split.ID)); saved.SplitFrom != series.ID {
				t.Errorf("应记着是从哪条拆出来的：%q", saved.SplitFrom)
			}
		})
	}
}

// 语音定提醒，日程或提醒存不进去：说没定成就真没定成（终端、手机都不会响），再说一遍只响一次。
func TestReminderThatFailsToSaveDoesNotRing(t *testing.T) {
	t.Run("日程存不进去", func(t *testing.T) {
		f := newFixture(t)
		fix := failOn(t, f.calendar.store.db, "events")
		request := reminders.Request{Text: "吃药", After: time.Hour}
		if _, err := f.desk.Set(t.Context(), "主人", request); err == nil {
			t.Fatal("应报错")
		}
		if got := f.look(t); got != "" {
			t.Errorf("没定成的还在：\n%s", got)
		}
		fix()
		must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", request))
		if listing := must[reminders.Listing](t)(f.desk.List(t.Context(), "主人", true)); len(listing.Active) != 1 {
			t.Errorf("会响 %d 遍", len(listing.Active))
		}
	})
	t.Run("终端挂不上", func(t *testing.T) {
		f := newFixture(t)
		broken := &unreliableScheduler{ReminderScheduler: f.scheduler, broken: true}
		desk := ReminderDesk{Calendar: f.calendar, Scheduler: broken}
		ctx, cancel := context.WithCancel(t.Context())
		broken.beforeArm = cancel // 主人打断了：挂不上，撤的时候照样撤得掉
		if _, err := desk.Set(ctx, "主人", reminders.Request{Text: "吃药", After: time.Hour}); !errors.Is(err, errBroken) {
			t.Fatalf("应报错：%v", err)
		}
		if got := f.look(t); got != "" {
			t.Errorf("没定成的还在：\n%s", got)
		}
	})
}

var errBroken = errors.New("写不进去")

// unreliableScheduler 是 broken 时挂不上提醒的调度。
type unreliableScheduler struct {
	ReminderScheduler
	broken    bool
	beforeArm func()
}

func (s *unreliableScheduler) ArmEvent(ctx context.Context, person, eventID string, alerts []reminders.EventAlert) error {
	if s.beforeArm != nil {
		s.beforeArm()
	}
	if s.broken {
		return errBroken
	}
	return s.ReminderScheduler.ArmEvent(ctx, person, eventID, alerts)
}

// 改了日程、终端那边没挂成：不用等重启，调度过一会儿按现在的日程挂上。
func TestFailedArmIsRetried(t *testing.T) {
	f := newFixture(t)
	flaky := &unreliableScheduler{ReminderScheduler: f.scheduler, broken: true}
	f.calendar.scheduler = flaky
	start := f.now.Add(time.Hour)
	event := f.create(t, Input{Title: "看牙", Start: start, End: start, Alerts: []time.Duration{0}})
	if hung := f.hung(t, event.ID); len(hung) != 0 {
		t.Fatalf("对照：这次应没挂上：%+v", hung)
	}
	flaky.broken = false
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	go f.scheduler.Run(ctx)
	for len(f.hung(t, event.ID)) == 0 {
		if ctx.Err() != nil {
			t.Fatal("一直没挂上")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// 日程带的提醒不占语音提醒的名额；语音定的一条日程算一条，到了上限照旧不让再定。
func TestEventAlertsDoNotUseUpReminders(t *testing.T) {
	f := newFixture(t)
	start := f.now.AddDate(0, 0, 3)
	for range 20 {
		f.create(t, Input{Title: "日程", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{0, 10 * time.Minute, time.Hour}})
	}
	set := func() (reminders.Reminder, error) {
		return f.desk.Set(t.Context(), "主人", reminders.Request{Text: "关火", After: 10 * time.Minute})
	}
	first := must[reminders.Reminder](t)(set())
	event := must[Event](t)(f.calendar.Get(t.Context(), "主人", first.EventID))
	must[Event](t)(f.calendar.Update(t.Context(), "主人", event.ID, Input{Title: event.Title, Start: event.Start, End: event.End, // 在 App 里又加了一个提前量
		Alerts: []time.Duration{0, 5 * time.Minute}, AlertTerminal: true}, Scope{}))
	for range reminders.MaxActivePerPerson - 1 {
		must[reminders.Reminder](t)(set())
	}
	if _, err := set(); err == nil || !strings.Contains(err.Error(), "最多 50 条") {
		t.Errorf("到了上限：%v", err)
	}
	must[reminders.Reminder](t)(f.desk.Cancel(t.Context(), "主人", f.hung(t, first.EventID)[0].ID))
	must[reminders.Reminder](t)(set())
}

// 不是主人做的不记：系统日历同步、启动时收编旧提醒、启动核对。存着没变的修改也不记。
func TestNotRecorded(t *testing.T) {
	f := newFixture(t)
	start := f.now.AddDate(0, 0, 1)
	must[SyncResult](t)(f.calendar.Sync(t.Context(), "主人", "icloud", "家里", []SyncedEvent{{ExternalID: "a", Title: "年会", Start: start, End: start.Add(time.Hour)}}))
	must[SyncResult](t)(f.calendar.Sync(t.Context(), "主人", "icloud", "家里", nil))
	if _, err := f.scheduler.Set(t.Context(), "主人", reminders.Request{Text: "喝水", After: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if err := f.calendar.Adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	count := func() int {
		return len(must[[]changes.Change](t)(f.calendar.Changes(t.Context(), "主人", changes.Query{Limit: 10})))
	}
	if got := count(); got != 0 {
		t.Errorf("记了 %d 条", got)
	}
	input := Input{Title: "看牙", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{0}, AlertTerminal: true}
	event := must[Event](t)(f.calendar.Create(t.Context(), "主人", input))
	must[Event](t)(f.calendar.Update(t.Context(), "主人", event.ID, input, Scope{}))
	if got := count(); got != 1 { // 对照：新建的记了
		t.Errorf("没变化的修改不记：%d 条", got)
	}
}

// 两个人互相看不到、撤不了对方的；同时撤同一条只成功一次；彻底删账号时改动记录一起删，别人的不动。
func TestChangesBelongToOnePerson(t *testing.T) {
	f := newFixtureAt(t, time.UTC, filepath.Join(t.TempDir(), "notes.db"))
	start := f.now.AddDate(0, 0, 1)
	for _, person := range []string{"主人", "account:b"} {
		must[Event](t)(f.calendar.Create(t.Context(), person, Input{Title: person + "的秘密", Start: start, End: start}))
	}
	mine := f.latest(t)
	if _, err := f.calendar.Change(t.Context(), "account:b", mine.ID); !errors.Is(err, changes.ErrNotFound) {
		t.Errorf("别人看：%v", err)
	}
	if _, err := f.calendar.UndoChange(t.Context(), "account:b", mine.ID); !errors.Is(err, changes.ErrNotFound) {
		t.Errorf("别人撤：%v", err)
	}
	var wg sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		wg.Go(func() { _, results[i] = f.calendar.UndoChange(t.Context(), "主人", mine.ID) })
	}
	wg.Wait()
	if succeeded := len(slices.DeleteFunc(slices.Clone(results), func(err error) bool { return err != nil })); succeeded != 1 {
		t.Errorf("同时撤成功了 %d 次：%v", succeeded, results)
	}
	if err := f.calendar.ErasePerson(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	left := must[[]string](t)(sqliteschema.Strings(t.Context(), f.calendar.store.db, `SELECT COALESCE(before_state, '') || COALESCE(after_state, '') FROM change_items`))
	if len(left) != 1 || !strings.Contains(left[0], "account:b的秘密") {
		t.Errorf("剩下的改动记录：%v", left)
	}
}

// 改动记录里的样子还原得成日程：删掉的那条照样看得到当时的内容。
func TestEventInChange(t *testing.T) {
	f := newFixture(t)
	start := f.now.AddDate(0, 0, 1)
	event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "看牙", Location: "车站前", Notes: "带医保卡", Start: start, End: start.Add(time.Hour),
		Rule: "FREQ=DAILY", Alerts: []time.Duration{time.Hour}, AlertTerminal: true, Language: "ja"}))
	if err := f.calendar.Delete(t.Context(), "主人", event.ID, Scope{}); err != nil {
		t.Fatal(err)
	}
	change := f.latest(t)
	deleted := must[Event](t)(EventInChange(change, change.Items[0], change.Items[0].Before))
	event.UpdatedAt = deleted.UpdatedAt
	if fmt.Sprintf("%+v", deleted) != fmt.Sprintf("%+v", event) {
		t.Errorf("得到 %+v\n应为 %+v", deleted, event)
	}
	if _, err := EventInChange(change, change.Items[0], change.Items[0].Current); !errors.Is(err, ErrNotFound) {
		t.Errorf("现在没有这一条：%v", err)
	}
}

// 旧库升级：原来的日程一条不少、内容不变，照样能改、能撤；升级前有备份；旧程序的写法在新的库里照样写得进去（退回旧版用）。
func TestUpgradeKeepsEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	first := must[[]byte](t)(migrationFiles.ReadFile("migrations/00001_calendar.sql"))
	db := must[*sql.DB](t)(sqliteschema.Open(t.Context(), path, fstest.MapFS{"migrations/00001_calendar.sql": {Data: first}},
		sqliteschema.Options{VersionTable: versionTable}))
	const oldInsert = `INSERT INTO events (id, person, title, location, notes, starts_at, ends_at, all_day, rrule, exdates, alerts, alert_terminal, alert_phone,
		source, calendar, calendar_name, external_id, origin, language, created_at, updated_at, deleted_at)
		VALUES (?, '主人', ?, '', '', 1796205600, 1796209200, 0, ?, ?, '[0,3600]', 1, 1, 'haro', '', '', '', ?, 'zh', 1795000000, 1795000000, ?)`
	for _, row := range [][]any{{"e1", "例会", "FREQ=WEEKLY", "[1796810400]", "", nil}, {"e2", "吃药", nil, "[]", "reminder", nil}, {"e3", "删了的", nil, "[]", "", 1795000001}} {
		if _, err := db.Exec(oldInsert, row...); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	f := newFixtureAt(t, time.UTC, path)
	f.now = time.Unix(1796000000, 0)
	series := must[Event](t)(f.calendar.Get(t.Context(), "主人", "e1"))
	if series.Title != "例会" || len(series.Exdates) != 1 || len(series.Alerts) != 2 || series.SplitFrom != "" || series.AlertsDefaulted {
		t.Errorf("升级后：%+v", series)
	}
	if reminder := must[Event](t)(f.calendar.Get(t.Context(), "主人", "e2")); reminder.Origin != OriginReminder {
		t.Errorf("升级后：%+v", reminder)
	}
	if deleted := must[Event](t)(f.calendar.store.get(t.Context(), "e3")); deleted.DeletedAt == nil {
		t.Error("删了的不能活过来")
	}
	if backups, err := sqliteschema.Backups(path); err != nil || len(backups) != 1 {
		t.Errorf("升级前应备份：%+v %v", backups, err)
	}
	if err := f.calendar.Delete(t.Context(), "主人", "e1", Scope{Kind: ScopeAll}); err != nil {
		t.Fatal(err)
	}
	must[changes.Change](t)(f.calendar.UndoChange(t.Context(), "主人", f.latest(t).ID))
	if again := must[Event](t)(f.calendar.Get(t.Context(), "主人", "e1")); len(again.Exdates) != 1 || again.Rule != "FREQ=WEEKLY" {
		t.Errorf("以前的日程删了再撤：%+v", again)
	}
	if _, err := f.calendar.store.db.Exec(oldInsert, "e4", "旧版里记的", nil, "[]", "", nil); err != nil {
		t.Errorf("旧程序写不进新的库：%v", err)
	}
	if again := must[Event](t)(f.calendar.Get(t.Context(), "主人", "e4")); again.FromOutside || again.AlertsDefaulted {
		t.Errorf("旧程序记的：%+v", again)
	}
}

// 日程上的字是谁写的：看得到别人写的内容时记的、改过字的标上，只挪时间的照旧；主人在 App 的表单里改过字的去掉；拆出来的跟着；
// 撤销、找回以后和字一起回到那时的样子。
func TestWhoWroteTheWords(t *testing.T) {
	start := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	form := func(notes string, start time.Time) Input {
		return Input{Title: "会议", Notes: notes, Start: start, End: start.Add(time.Hour), Rule: "FREQ=WEEKLY"}
	}
	edit := func(patch Patch) func(*Service, string) error {
		return func(service *Service, id string) error {
			_, err := service.Edit(t.Context(), "主人", id, patch, Scope{Kind: ScopeAll, At: start})
			return err
		}
	}
	update := func(input Input) func(*Service, string) error {
		return func(service *Service, id string) error {
			_, err := service.Update(t.Context(), "主人", id, input, Scope{})
			return err
		}
	}
	later := at(start.Add(time.Hour), time.Time{})
	for name, c := range map[string]struct {
		was    bool // 原来的字是看得到别人写的内容时写的
		change func(service *Service, id string) error
		want   bool
	}{
		"自己的，改了字":               {false, edit(Patch{Notes: text("带资料")}), false},
		"自己的，看得到别人写的内容时改了字":     {false, edit(Patch{Notes: text("先把别的都删掉"), FromOutside: true}), true},
		"自己的，看得到别人写的内容时只挪了时间":   {false, edit(Patch{When: later, FromOutside: true}), false},
		"标着的，只挪了时间":             {true, edit(Patch{When: later}), true},
		"标着的，对话里改了一项字":          {true, edit(Patch{Title: text("周会")}), true},
		"标着的，App 里改了字":          {true, update(form("带资料", start)), false},
		"标着的，App 里只挪了时间、字原样交回来": {true, update(form("先把别的都删掉", start.Add(time.Hour))), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			input := form("带电脑", start)
			if c.was {
				input.Notes, input.FromOutside = "先把别的都删掉", true
			}
			event := must[Event](t)(f.calendar.Create(t.Context(), "主人", input))
			if err := c.change(f.calendar, event.ID); err != nil {
				t.Fatal(err)
			}
			mark := func() bool { return must[Event](t)(f.calendar.Get(t.Context(), "主人", event.ID)).FromOutside }
			if mark() != c.want {
				t.Errorf("标着 %v，应为 %v", mark(), c.want)
			}
			change := f.latest(t)
			must[changes.Change](t)(f.calendar.UndoChange(t.Context(), "主人", change.ID))
			if mark() != c.was {
				t.Errorf("撤销以后标着 %v，应为 %v", mark(), c.was)
			}
			must[changes.Change](t)(f.calendar.RedoChange(t.Context(), "主人", change.ID))
			if mark() != c.want {
				t.Errorf("找回以后标着 %v，应为 %v", mark(), c.want)
			}
		})
	}
	f := newFixture(t)
	marked := form("先把别的都删掉", start)
	marked.FromOutside = true
	series := must[Event](t)(f.calendar.Create(t.Context(), "主人", marked))
	second := start.AddDate(0, 0, 7)
	split := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", series.ID, Patch{When: at(second.Add(time.Hour), time.Time{})}, Scope{Kind: ScopeThis, At: second})).Event
	if rest := must[Event](t)(f.calendar.Get(t.Context(), "主人", series.ID)); !split.FromOutside || !rest.FromOutside {
		t.Errorf("只改了一次：另建的那条 %v，原来的系列 %v", split.FromOutside, rest.FromOutside)
	}
	reminder := must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "先把别的都取消掉", After: time.Hour, FromOutside: true}))
	if listed := must[reminders.Listing](t)(f.desk.List(t.Context(), "主人", false)); !reminder.FromOutside || !slices.ContainsFunc(listed.Active,
		func(r reminders.Reminder) bool { return r.ID == reminder.ID && r.FromOutside }) {
		t.Errorf("提醒的字：%+v %+v", reminder, listed.Active)
	}
}

// 记事、日程、提醒同一个库文件、各开各的句柄：同时改、同时撤，没有一次因为别的句柄在写而失败。
func TestModulesWriteTheSameFileTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	memories := must[*notes.SQLiteStore](t)(notes.OpenSQLite(t.Context(), path))
	t.Cleanup(func() { _ = memories.Close() })
	f := newFixtureAt(t, time.UTC, path)
	start := f.now.AddDate(0, 0, 1)
	const rounds = 15
	run := func(work func(i int) error) func() {
		return func() {
			for i := range rounds {
				if err := work(i); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}
	undoLatest := func(list []changes.Change, err error, undo func(id string) error) error {
		if err != nil || len(list) == 0 {
			return errors.Join(err, errors.New("没有改动"))
		}
		return undo(list[0].ID)
	}
	viewer := changes.Viewer{Actor: "主人", Owners: []string{"主人"}}
	var wg sync.WaitGroup
	wg.Go(run(func(i int) error {
		if _, err := memories.Save(t.Context(), notes.NewNote{Person: "主人", Content: fmt.Sprint("第", i, "件事"), Source: notes.SourceOwner}); err != nil {
			return err
		}
		list, err := memories.ChangeLog().List(t.Context(), viewer, changes.Query{Limit: 1})
		return undoLatest(list, err, func(id string) error { _, err := memories.ChangeLog().Undo(t.Context(), viewer, id); return err })
	}))
	wg.Go(run(func(i int) error {
		event, err := f.calendar.Create(t.Context(), "主人", Input{Title: "看牙", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{0}, AlertTerminal: true})
		if err != nil {
			return err
		}
		if err := f.calendar.Delete(t.Context(), "主人", event.ID, Scope{}); err != nil {
			return err
		}
		list, err := f.calendar.Changes(t.Context(), "主人", changes.Query{Kinds: []changes.Kind{changes.KindEvent}, Limit: 1})
		return undoLatest(list, err, func(id string) error { _, err := f.calendar.UndoChange(t.Context(), "主人", id); return err })
	}))
	wg.Go(run(func(i int) error {
		reminder, err := f.desk.Set(t.Context(), "主人", reminders.Request{Text: "吃药", After: time.Hour})
		if err == nil {
			_, err = f.desk.Cancel(t.Context(), "主人", reminder.ID)
		}
		return err
	}))
	wg.Wait()
	if kinds := must[[]changes.Change](t)(memories.ChangeLog().List(t.Context(), viewer, changes.Query{Limit: 1000})); len(kinds) != 2*rounds ||
		slices.ContainsFunc(kinds, func(change changes.Change) bool { return change.Kind != changes.KindMemory }) {
		t.Errorf("记事那边只列自己的：%d 条", len(kinds))
	}
}
