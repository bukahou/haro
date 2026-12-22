package calendar

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/reminders"
)

func startsOf(t *testing.T, f *fixture, from, to time.Time) []time.Time {
	t.Helper()
	occurrences, err := f.calendar.Occurrences(t.Context(), "主人", from, to)
	if err != nil {
		t.Fatal(err)
	}
	var starts []time.Time
	for _, occurrence := range occurrences {
		starts = append(starts, occurrence.Start)
	}
	return starts
}

// 从某一次起改：后面单独删过的那一次不回来，跟着新的钟点挪。
func TestFutureEditKeepsLaterExceptions(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	base := Input{Title: "健身", Start: start, End: start.Add(time.Hour), Rule: "FREQ=DAILY"}
	event, err := f.calendar.Create(t.Context(), "主人", base)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.calendar.Delete(t.Context(), "主人", event.ID, Scope{Kind: ScopeThis, At: start.AddDate(0, 0, 3)}); err != nil {
		t.Fatal(err)
	}
	from := start.AddDate(0, 0, 2)
	base.Start, base.End = from.Add(time.Hour), from.Add(2*time.Hour)
	if _, err := f.calendar.Update(t.Context(), "主人", event.ID, base, Scope{Kind: ScopeFuture, At: from}); err != nil {
		t.Fatal(err)
	}
	want := []time.Time{start, start.AddDate(0, 0, 1), start.AddDate(0, 0, 2).Add(time.Hour), start.AddDate(0, 0, 4).Add(time.Hour)}
	if got := startsOf(t, f, start, start.AddDate(0, 0, 5)); !slices.Equal(got, want) {
		t.Errorf("得到 %v\n应为 %v", got, want)
	}
}

// 每周二的，只把这一次挪到周三：可以（单独的一次不受规则管）。改、删「这次 / 以后」却没说是哪一次的不收，不当成整个系列。
func TestOneOccurrenceMovesOffTheRule(t *testing.T) {
	f := newFixture(t)
	tuesday := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	base := Input{Title: "健身", Start: tuesday, End: tuesday.Add(time.Hour), Rule: "FREQ=WEEKLY;BYDAY=TU"}
	event, err := f.calendar.Create(t.Context(), "主人", base)
	if err != nil {
		t.Fatal(err)
	}
	next := tuesday.AddDate(0, 0, 7)
	base.Start, base.End = next.AddDate(0, 0, 1), next.AddDate(0, 0, 1).Add(time.Hour)
	if moved, err := f.calendar.Update(t.Context(), "主人", event.ID, base, Scope{Kind: ScopeThis, At: next}); err != nil || moved.Rule != "" {
		t.Errorf("挪到周三：%+v %v", moved, err)
	}
	for _, kind := range []string{ScopeThis, ScopeFuture} {
		if err := f.calendar.Delete(t.Context(), "主人", event.ID, Scope{Kind: kind}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s 没说是哪一次：%v", kind, err)
		}
	}
}

// 一条很密的提醒不会把后面的日程从日历、手机的提醒清单里挤掉。
func TestDenseSeriesDoesNotHideOthers(t *testing.T) {
	f := newFixture(t)
	now := f.now
	if _, err := f.calendar.Create(t.Context(), "主人", Input{Title: "喝水", Start: now.Add(time.Minute), End: now.Add(time.Minute), Rule: "FREQ=MINUTELY;INTERVAL=30",
		Alerts: []time.Duration{0}, AlertPhone: true}); err != nil {
		t.Fatal(err)
	}
	dentist := now.Add(5 * 24 * time.Hour).Truncate(time.Hour)
	if _, err := f.calendar.Create(t.Context(), "主人", Input{Title: "看牙", Start: dentist, End: dentist.Add(time.Hour), Alerts: []time.Duration{0}, AlertPhone: true}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(startsOf(t, f, now, now.AddDate(0, 0, 30)), dentist) {
		t.Error("30 天的日程里没有看牙")
	}
	alerts, err := f.calendar.PhoneAlerts(t.Context(), "主人", now.AddDate(0, 0, 30))
	if err != nil || !slices.ContainsFunc(alerts, func(alert PhoneAlert) bool { return alert.At.Equal(dentist) }) {
		t.Errorf("手机的提醒清单里没有看牙（%d 条，%v）", len(alerts), err)
	}
}

// 全天的按当地的日期算：昨天的不算进今天，连着几天的每天都在；零点整、没有时长的提醒算在当天；截止只写日期的，当天那次算。
func TestDayBoundaries(t *testing.T) {
	tokyo := time.FixedZone("东京", 9*3600)
	f := newFixtureIn(t, tokyo)
	day := func(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }
	create := func(input Input) {
		t.Helper()
		if _, err := f.calendar.Create(t.Context(), "主人", input); err != nil {
			t.Fatal(err)
		}
	}
	create(Input{Title: "交房租", AllDay: true, Start: day(3), End: day(4)})
	create(Input{Title: "出差", AllDay: true, Start: day(2), End: day(6)})
	midnight := time.Date(2026, 12, 4, 0, 0, 0, 0, tokyo)
	create(Input{Title: "抢票", Start: midnight, End: midnight})
	evening := time.Date(2026, 12, 2, 20, 0, 0, 0, tokyo)
	create(Input{Title: "吃药", Start: evening, End: evening, Rule: "FREQ=DAILY;UNTIL=20261204"})
	occurrences, err := f.calendar.Occurrences(t.Context(), "主人", midnight, midnight.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, occurrence := range occurrences {
		titles = append(titles, occurrence.Event.Title)
	}
	slices.Sort(titles)
	if want := []string{"出差", "吃药", "抢票"}; !slices.Equal(titles, want) {
		t.Errorf("12 月 4 日有 %v，应为 %v", titles, want)
	}
}

// 语音取消提醒：日程在 App 里另加的提醒也不再响；恢复按日程现在的时间；改日程换掉的不算主人取消的；说得出是每天的。
func TestReminderDeskFollowsTheEvent(t *testing.T) {
	f := newFixture(t)
	ctx, now := t.Context(), f.now
	set := func(text string, at time.Time, rule string) reminders.Reminder {
		t.Helper()
		reminder, err := f.desk.Set(ctx, "主人", reminders.Request{Text: text, At: at, Rule: rule})
		if err != nil {
			t.Fatal(err)
		}
		return reminder
	}
	at := now.Add(3 * time.Hour).Truncate(time.Hour)
	pickup := set("去接孩子", at, "")
	edited := Input{Title: "去接孩子", Start: at.Add(2 * time.Hour), End: at.Add(2 * time.Hour), Alerts: []time.Duration{0, 30 * time.Minute}, AlertTerminal: true}
	if _, err := f.calendar.Update(ctx, "主人", pickup.EventID, edited, Scope{}); err != nil {
		t.Fatal(err)
	}
	listing, _ := f.desk.List(ctx, "主人", true)
	if len(listing.Active) != 2 || len(listing.Cancelled) != 0 {
		t.Fatalf("改了日程：在用 %d 条、取消了的 %d 条，应为 2、0", len(listing.Active), len(listing.Cancelled))
	}
	onTime := listing.Active[1] // 准点的那个
	if _, err := f.desk.Cancel(ctx, "主人", onTime.ID); err != nil {
		t.Fatal(err)
	}
	if armed, _ := f.scheduler.EventReminders(ctx, pickup.EventID); len(armed) != 0 {
		t.Errorf("取消了还会响：%+v", armed)
	}
	restored, err := f.desk.Restore(ctx, "主人", onTime.ID)
	if err != nil || !restored.NextAt.Equal(at.Add(2*time.Hour)) {
		t.Errorf("恢复的时间应是日程现在的：%v %v", restored.NextAt, err)
	}
	if armed, _ := f.scheduler.EventReminders(ctx, pickup.EventID); len(armed) != 2 {
		t.Errorf("恢复以后应两个提醒都在：%+v", armed)
	}
	daily := set("该吃药了", at, "FREQ=DAILY")
	listing, _ = f.desk.List(ctx, "主人", false)
	if daily.Rule != "FREQ=DAILY" || !slices.ContainsFunc(listing.Active, func(r reminders.Reminder) bool { return r.EventID == daily.EventID && r.Rule == "FREQ=DAILY" }) {
		t.Errorf("每天的提醒要说得出是每天的：%q %+v", daily.Rule, listing.Active)
	}
	// 挂在普通日程上的：只去掉这一个提醒，日程还在；重启核对也不会把它挂回来
	meeting, err := f.calendar.Create(ctx, "主人", Input{Title: "开会", Start: at, End: at.Add(time.Hour), Alerts: []time.Duration{0, 10 * time.Minute}, AlertTerminal: true})
	if err != nil {
		t.Fatal(err)
	}
	armed, _ := f.scheduler.EventReminders(ctx, meeting.ID)
	if _, err := f.desk.Cancel(ctx, "主人", armed[0].ID); err != nil { // 提前 10 分钟的
		t.Fatal(err)
	}
	if err := f.calendar.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if kept, _ := f.calendar.Get(ctx, "主人", meeting.ID); !slices.Equal(kept.Alerts, []time.Duration{0}) {
		t.Errorf("只该去掉提前 10 分钟的：%v", kept.Alerts)
	}
	if armed, _ := f.scheduler.EventReminders(ctx, meeting.ID); len(armed) != 1 || armed[0].Lead != 0 {
		t.Errorf("还挂着的：%+v", armed)
	}
}

// 启动核对：该响、却没挂着的日程重新挂上；都挂着的不动。
func TestReconcileRestoresLostReminders(t *testing.T) {
	f := newFixture(t)
	at := f.now.Add(time.Hour)
	event, err := f.calendar.Create(t.Context(), "主人", Input{Title: "该吃药了", Start: at, End: at, Rule: "FREQ=DAILY", Alerts: []time.Duration{0}, AlertTerminal: true})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := f.scheduler.EventReminders(t.Context(), event.ID)
	if err := f.calendar.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after, _ := f.scheduler.EventReminders(t.Context(), event.ID); len(after) != 1 || after[0].ID != before[0].ID {
		t.Errorf("挂着的不该重新挂：%+v", after)
	}
	if err := f.scheduler.DisarmEvent(t.Context(), event.ID); err != nil { // 丢了
		t.Fatal(err)
	}
	if err := f.calendar.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after, _ := f.scheduler.EventReminders(t.Context(), event.ID); len(after) != 1 {
		t.Errorf("丢了的应重新挂上：%+v", after)
	}
}
