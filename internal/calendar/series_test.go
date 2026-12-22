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

// 一条很密的提醒不会把别的日程从月历、手机的提醒清单里挤掉，再晚的也在；很密的那条只列前面的，列到哪一次标出来。
func TestDenseSeriesDoesNotHideOthers(t *testing.T) {
	for name, c := range map[string]struct {
		rule string
		cut  bool
	}{"每 5 分钟": {"FREQ=MINUTELY;INTERVAL=5", true}, "每半小时": {"FREQ=MINUTELY;INTERVAL=30", true}, "每小时": {"FREQ=HOURLY", false}} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			now := f.now
			create := func(title string, start time.Time, length time.Duration, rule string) {
				if _, err := f.calendar.Create(t.Context(), "主人", Input{Title: title, Start: start, End: start.Add(length), Rule: rule,
					Alerts: []time.Duration{0}, AlertPhone: true}); err != nil {
					t.Fatal(err)
				}
			}
			create("喝水", now.Add(time.Minute), 0, c.rule)
			create("吃药", now.Add(2*time.Minute), 0, "FREQ=DAILY")
			create("看牙", now.AddDate(0, 0, 29).Truncate(time.Hour), time.Hour, "")
			occurrences, err := f.calendar.Occurrences(t.Context(), "主人", now, now.AddDate(0, 0, 30))
			if err != nil {
				t.Fatal(err)
			}
			counts, last := map[string]int{}, map[string]Occurrence{}
			for i, occurrence := range occurrences {
				if i > 0 && occurrence.Start.Before(occurrences[i-1].Start) {
					t.Fatal("应按开始的先后")
				}
				if last[occurrence.Event.Title].RestOmitted {
					t.Errorf("「%s」标了列到这一次为止，后面却还有", occurrence.Event.Title)
				}
				counts[occurrence.Event.Title]++
				last[occurrence.Event.Title] = occurrence
			}
			if counts["吃药"] != 30 || counts["看牙"] != 1 || last["吃药"].RestOmitted || last["看牙"].RestOmitted {
				t.Errorf("平常的日程应全给：%v", counts)
			}
			if last["喝水"].RestOmitted != c.cut || len(occurrences) > maxListed {
				t.Errorf("一共 %d 次；「喝水」截了 = %v，应为 %v", len(occurrences), last["喝水"].RestOmitted, c.cut)
			}
			alerts, err := f.calendar.PhoneAlerts(t.Context(), "主人", now.AddDate(0, 0, 30))
			if err != nil {
				t.Fatal(err)
			}
			ringing := map[string]int{}
			for _, alert := range alerts {
				ringing[alert.Occurrence.Event.Title]++
			}
			if ringing["吃药"] != 30 || ringing["看牙"] != 1 || len(alerts) > maxListed {
				t.Errorf("手机的提醒清单里平常的应全在：%v", ringing)
			}
		})
	}
}

// 一天一次以内的再多条也全给；给模型的（一共几次写死）放不下时，次数多的几条平分，只有一次的都在。
func TestEverydayEventsAreAllListed(t *testing.T) {
	f := newFixture(t)
	start := f.now.Add(time.Minute)
	for range 12 {
		if _, err := f.calendar.Create(t.Context(), "主人", Input{Title: "习惯", Start: start, End: start, Rule: "FREQ=DAILY"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.calendar.Create(t.Context(), "主人", Input{Title: "看牙", Start: start.AddDate(0, 0, 90), End: start.AddDate(0, 0, 90).Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	all, err := f.calendar.Occurrences(t.Context(), "主人", f.now, f.now.AddDate(0, 0, 92))
	if err != nil || len(all) != 12*92+1 {
		t.Errorf("12 件每天的事、一次看牙应全给：%d 次 %v", len(all), err)
	}
	short, err := f.calendar.OccurrencesWithin(t.Context(), "主人", f.now, f.now.AddDate(0, 0, 92), 120)
	cut := 0
	for _, occurrence := range short {
		if occurrence.RestOmitted {
			cut++
		}
	}
	if err != nil || len(short) != 12*9+1 || cut != 12 || !slices.ContainsFunc(short, func(o Occurrence) bool { return o.Event.Title == "看牙" }) {
		t.Errorf("只给 120 次时每件平分、看牙也在：%d 次，截了 %d 条，%v", len(short), cut, err)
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

// 间隔看多几次：头两次离得远、后面挨着的也不收；开始得太早（每次读日历都要从头数）的不收，生日这种一年一次的照收。
func TestRuleLimits(t *testing.T) {
	f := newFixture(t)
	at := func(year, hour, minute int) time.Time { return time.Date(year, 12, 1, hour, minute, 0, 0, time.UTC) }
	for name, c := range map[string]struct {
		start time.Time
		rule  string
		ok    bool
	}{
		"10:01、11:00、11:01": {at(2026, 10, 1), "FREQ=DAILY;BYHOUR=10,11;BYMINUTE=0,1", false},
		"每半小时":              {at(2026, 10, 0), "FREQ=MINUTELY;INTERVAL=30", true},
		"公元 1000 年起每 5 分钟":  {at(1000, 10, 0), "FREQ=MINUTELY;INTERVAL=5", false},
		"2000 年起每 5 分钟":     {at(2000, 10, 0), "FREQ=MINUTELY;INTERVAL=5", false},
		"去年起每 5 分钟":         {at(2025, 10, 0), "FREQ=MINUTELY;INTERVAL=5", true},
		"1950 年的生日，每年":      {at(1950, 0, 0), "FREQ=YEARLY", true},
		"9999 年，写错了":        {at(9999, 10, 0), "", false},
		"1000 年的一次":         {at(1000, 10, 0), "", false},
		"2000 年起每天，照样能改能看":  {at(2000, 10, 0), "FREQ=DAILY", true},
	} {
		_, err := f.calendar.Create(t.Context(), "主人", Input{Title: "x", Start: c.start, End: c.start, Rule: c.rule})
		if c.ok != (err == nil) || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s：%v", name, err)
		}
	}
}
