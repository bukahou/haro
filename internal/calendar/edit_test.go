package calendar

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func at(start, end time.Time) *When { return &When{Start: start, End: end} }

func text(value string) *string { return &value }

// 拿第二周那次说「以后都改到四点」：整个系列挪同样多，第一周那次还在；删过的那次不回来；次数、截止照旧；跨夏令时钟点一样。
func TestEditWholeSeriesFromOneOccurrence(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) // 周四
	beforeDST := time.Date(2026, 10, 22, 10, 0, 0, 0, newYork)
	for name, c := range map[string]struct {
		location *time.Location
		start    time.Time
		rule     string
		weeks    []int // 改完以后有哪几周
	}{
		"每周，不停":    {time.UTC, first, "FREQ=WEEKLY;BYDAY=TH", []int{0, 1, 3, 4, 5}},
		"共 4 次":    {time.UTC, first, "FREQ=WEEKLY;COUNT=4", []int{0, 1, 3}},
		"到某个时刻为止":  {time.UTC, first, "FREQ=WEEKLY;UNTIL=20261224T100000Z", []int{0, 1, 3}},
		"到某一天为止":   {time.UTC, first, "FREQ=WEEKLY;UNTIL=20261224", []int{0, 1, 3}},
		"中间夏令时结束了": {newYork, beforeDST, "FREQ=WEEKLY;BYDAY=TH", []int{0, 1, 3, 4, 5}},
	} {
		for direction, hour := range map[string]int{"往后挪": 16, "往前挪": 8} {
			t.Run(name+"/"+direction, func(t *testing.T) {
				f := newFixtureIn(t, c.location)
				event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "例会", Start: c.start, End: c.start.Add(time.Hour), Rule: c.rule}))
				week := func(n, hour int) time.Time {
					year, month, day := c.start.Date()
					return time.Date(year, month, day+7*n, hour, 0, 0, 0, c.location)
				}
				if err := f.calendar.Delete(t.Context(), "主人", event.ID, Scope{Kind: ScopeThis, At: week(2, 10)}); err != nil {
					t.Fatal(err)
				}
				saved, err := f.calendar.Edit(t.Context(), "主人", event.ID, Patch{When: at(week(1, hour), time.Time{})}, Scope{Kind: ScopeAll, At: week(1, 10)})
				if err != nil || saved.Event.ID != event.ID || saved.Event.End.Sub(saved.Event.Start) != time.Hour {
					t.Fatalf("%+v %v", saved.Event, err)
				}
				var want []time.Time
				for _, n := range c.weeks {
					want = append(want, week(n, hour).UTC())
				}
				if got := startsOf(t, f, week(0, 0), week(5, 23)); !slices.Equal(got, want) {
					t.Errorf("规则 %s\n得到 %v\n应为 %v", saved.Event.Rule, got, want)
				}
			})
		}
	}
}

// 挪到别的星期几：规则对不上，退回、把原来的规则说出来；规则一起给就行。没说是哪一次的不能改整个系列的时间；没有那一次的也不行。
func TestEditSeriesToAnotherWeekday(t *testing.T) {
	f := newFixture(t)
	first := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) // 周三
	event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "例会", Start: first, End: first.Add(time.Hour), Rule: "FREQ=WEEKLY;BYDAY=WE"}))
	second := first.AddDate(0, 0, 7)
	thursday := Patch{When: at(second.AddDate(0, 0, 1), time.Time{})}
	before := f.look(t)
	if _, err := f.calendar.Edit(t.Context(), "主人", event.ID, thursday, Scope{Kind: ScopeAll, At: second}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "BYDAY=WE") {
		t.Errorf("应退回、说出原来的规则：%v", err)
	}
	for name, scope := range map[string]Scope{"没说是哪一次": {Kind: ScopeAll}, "没有那一次": {Kind: ScopeAll, At: second.Add(time.Hour)}} {
		if _, err := f.calendar.Edit(t.Context(), "主人", event.ID, Patch{When: at(second.Add(time.Hour), time.Time{})}, scope); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s：%v", name, err)
		}
	}
	if _, err := f.calendar.Edit(t.Context(), "主人", event.ID, Patch{Title: text("例会二")}, Scope{}); !errors.Is(err, ErrScopeNeeded) {
		t.Errorf("没说管到哪：%v", err)
	}
	if got := f.look(t); got != before {
		t.Errorf("都没改成，什么都不该动：\n%s\n原来是\n%s", got, before)
	}
	thursday.Rule = text("FREQ=WEEKLY;BYDAY=TH")
	must[Saved](t)(f.calendar.Edit(t.Context(), "主人", event.ID, thursday, Scope{Kind: ScopeAll, At: second}))
	if got, want := startsOf(t, f, first, first.AddDate(0, 0, 9)), []time.Time{first.AddDate(0, 0, 1), second.AddDate(0, 0, 1)}; !slices.Equal(got, want) {
		t.Errorf("得到 %v，应为 %v", got, want)
	}
}

// 拿第二周那次改整个系列、同时改成不再重复：就用交来的时间（没给时间的留在那一次），不能换算到系列的第一天。
func TestEditSeriesIntoOneEvent(t *testing.T) {
	first := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) // 周三
	second := first.AddDate(0, 0, 7)
	moved := second.AddDate(0, 0, 1).Add(5 * time.Hour)
	single := Input{Title: "例会", Start: moved, End: moved.Add(30 * time.Minute)}
	for name, c := range map[string]struct {
		edit func(service *Service, id string) error
		want time.Time
		long time.Duration
	}{
		"整条替换": {func(service *Service, id string) error {
			_, err := service.Update(t.Context(), "主人", id, single, Scope{Kind: ScopeAll, At: second})
			return err
		}, moved, 30 * time.Minute},
		"只改几项，给了时间": {func(service *Service, id string) error {
			_, err := service.Edit(t.Context(), "主人", id, Patch{Rule: text(""), When: at(moved, time.Time{})}, Scope{Kind: ScopeAll, At: second})
			return err
		}, moved, time.Hour},
		"只说不再重复": {func(service *Service, id string) error {
			_, err := service.Edit(t.Context(), "主人", id, Patch{Rule: text("")}, Scope{Kind: ScopeAll, At: second})
			return err
		}, second, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "例会", Start: first, End: first.Add(time.Hour), Rule: "FREQ=WEEKLY;BYDAY=WE"}))
			if err := c.edit(f.calendar, event.ID); err != nil {
				t.Fatal(err)
			}
			got := must[Event](t)(f.calendar.Get(t.Context(), "主人", event.ID))
			if got.Rule != "" || !got.Start.Equal(c.want) || got.End.Sub(got.Start) != c.long {
				t.Errorf("规则 %q，%s 起 %s，应为 %s 起 %s", got.Rule, got.Start, got.End.Sub(got.Start), c.want, c.long)
			}
		})
	}
}

// 整个系列从全天换成有钟点的、反过来换：按那一次当地的日子算挪几天。东京早上八点在 UTC 还是前一天，不能差一天。
func TestEditSeriesBetweenAllDayAndTimed(t *testing.T) {
	tokyo := time.FixedZone("JST", 9*3600)
	day := func(date int) time.Time { return time.Date(2026, 12, date, 0, 0, 0, 0, time.UTC) }
	morning := func(date int) time.Time { return time.Date(2026, 12, date, 8, 0, 0, 0, tokyo) }
	for name, c := range map[string]struct {
		original, updated Input
		occurrence        time.Time
		want              []time.Time
	}{
		"全天换成早上八点": {Input{Title: "倒垃圾", Start: day(2), End: day(3), AllDay: true, Rule: "FREQ=WEEKLY"},
			Input{Title: "倒垃圾", Start: morning(9), End: morning(9).Add(time.Hour), Rule: "FREQ=WEEKLY"}, day(9), []time.Time{morning(2), morning(9), morning(16)}},
		"早上八点换成全天": {Input{Title: "倒垃圾", Start: morning(2), End: morning(2).Add(time.Hour), Rule: "FREQ=WEEKLY"},
			Input{Title: "倒垃圾", Start: day(9), End: day(10), AllDay: true, Rule: "FREQ=WEEKLY"}, morning(9), []time.Time{day(2), day(9), day(16)}},
		"换成全天，顺便晚一天": {Input{Title: "倒垃圾", Start: morning(2), End: morning(2).Add(time.Hour), Rule: "FREQ=WEEKLY"},
			Input{Title: "倒垃圾", Start: day(10), End: day(11), AllDay: true, Rule: "FREQ=WEEKLY"}, morning(9), []time.Time{day(3), day(10), day(17)}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixtureIn(t, tokyo)
			event := must[Event](t)(f.calendar.Create(t.Context(), "主人", c.original))
			got := must[Event](t)(f.calendar.Update(t.Context(), "主人", event.ID, c.updated, Scope{Kind: ScopeAll, At: c.occurrence}))
			if got.ID != event.ID || got.AllDay != c.updated.AllDay || got.End.Sub(got.Start) != c.updated.End.Sub(c.updated.Start) {
				t.Errorf("%+v", got)
			}
			var want []time.Time
			for _, start := range c.want {
				want = append(want, start.UTC())
			}
			if starts := startsOf(t, f, day(1), day(18)); !slices.Equal(starts, want) {
				t.Errorf("得到 %v\n应为 %v", starts, want)
			}
		})
	}
}

// 一天几次的，拿晚上那次改标题：每一次的时间都不动。
func TestEditTitleKeepsEveryTime(t *testing.T) {
	f := newFixture(t)
	morning := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "吃药", Start: morning, End: morning, Rule: "FREQ=DAILY;BYHOUR=8,20"}))
	before := startsOf(t, f, morning, morning.AddDate(0, 0, 3))
	saved := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", event.ID, Patch{Title: text("吃维生素")}, Scope{Kind: ScopeAll, At: morning.Add(36 * time.Hour)}))
	if after := startsOf(t, f, morning, morning.AddDate(0, 0, 3)); saved.Event.Title != "吃维生素" || !slices.Equal(after, before) {
		t.Errorf("%+v\n%v\n%v", saved.Event, before, after)
	}
}

// 一天几次的，单独删过的几次改完以后还是那几次：只改标题的不动，挪了钟点的跟着挪，不会变成同一天的另一次；挪晚上那次时早上的不动，
// 一天的次数变了的，只留新规则里还有的。
func TestDeletedDosesStayTheSameOnes(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("平常", func(t *testing.T) { deletedDosesStay(t, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) })
	t.Run("中间夏令时结束了", func(t *testing.T) { deletedDosesStay(t, time.Date(2026, 10, 29, 0, 0, 0, 0, newYork)) }) // 11 月 1 日
}

// deletedDosesStay 从 eve 的第二天算第 1 天。
func deletedDosesStay(t *testing.T, eve time.Time) {
	dose := func(day, hour int) time.Time {
		return time.Date(eve.Year(), eve.Month(), eve.Day()+day, hour, 0, 0, 0, eve.Location()).UTC()
	}
	skipped := []time.Time{dose(3, 20), dose(4, 8)}
	const twice = "FREQ=DAILY;BYHOUR=8,20;BYMINUTE=0"
	for name, c := range map[string]struct {
		rule  string
		patch Patch
		scope Scope
		want  []time.Time // 第 2 天到第 5 天
	}{
		"只改标题": {twice, Patch{Title: text("吃降压药")}, Scope{Kind: ScopeAll},
			[]time.Time{dose(2, 8), dose(2, 20), dose(3, 8), dose(4, 20), dose(5, 8), dose(5, 20)}},
		"从某一次起只改标题": {twice, Patch{Title: text("吃降压药")}, Scope{Kind: ScopeFuture, At: dose(2, 20)},
			[]time.Time{dose(2, 8), dose(2, 20), dose(3, 8), dose(4, 20), dose(5, 8), dose(5, 20)}},
		"早晚都晚一小时": {twice, Patch{When: at(dose(5, 9), time.Time{}), Rule: text("FREQ=DAILY;BYHOUR=9,21;BYMINUTE=0")}, Scope{Kind: ScopeAll, At: dose(5, 8)},
			[]time.Time{dose(2, 9), dose(2, 21), dose(3, 9), dose(4, 21), dose(5, 9), dose(5, 21)}},
		"早晚都晚一小时，拿晚上那次说": {twice, Patch{When: at(dose(5, 21), time.Time{}), Rule: text("FREQ=DAILY;BYHOUR=9,21;BYMINUTE=0")}, Scope{Kind: ScopeAll, At: dose(5, 20)},
			[]time.Time{dose(2, 9), dose(2, 21), dose(3, 9), dose(4, 21), dose(5, 9), dose(5, 21)}},
		"只有晚上的晚一小时": {twice, Patch{When: at(dose(5, 21), time.Time{}), Rule: text("FREQ=DAILY;BYHOUR=8,21;BYMINUTE=0")}, Scope{Kind: ScopeAll, At: dose(5, 20)},
			[]time.Time{dose(2, 8), dose(2, 21), dose(3, 8), dose(4, 21), dose(5, 8), dose(5, 21)}},
		"从某一次起，早晚都晚一小时": {twice, Patch{When: at(dose(3, 9), time.Time{}), Rule: text("FREQ=DAILY;BYHOUR=9,21;BYMINUTE=0")}, Scope{Kind: ScopeFuture, At: dose(3, 8)},
			[]time.Time{dose(2, 8), dose(2, 20), dose(3, 9), dose(4, 21), dose(5, 9), dose(5, 21)}},
		"以后只在晚上": {twice, Patch{When: at(dose(2, 20), time.Time{}), Rule: text("FREQ=DAILY;BYHOUR=20;BYMINUTE=0")}, Scope{Kind: ScopeAll, At: dose(2, 8)},
			[]time.Time{dose(2, 20), dose(4, 20), dose(5, 20)}},
		"中午加一次": {twice, Patch{Rule: text("FREQ=DAILY;BYHOUR=8,13,20;BYMINUTE=0")}, Scope{Kind: ScopeAll},
			[]time.Time{dose(2, 8), dose(2, 13), dose(2, 20), dose(3, 8), dose(3, 13), dose(4, 13), dose(4, 20), dose(5, 8), dose(5, 13), dose(5, 20)}},
		"每 12 小时的，晚一小时，截止跟着挪": {"FREQ=HOURLY;INTERVAL=12;UNTIL=" + dose(4, 20).Format("20060102T150405Z"), Patch{When: at(dose(2, 9), time.Time{})}, Scope{Kind: ScopeAll, At: dose(2, 8)},
			[]time.Time{dose(2, 9), dose(2, 21), dose(3, 9), dose(4, 21)}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixtureIn(t, eve.Location())
			event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "吃药", Start: dose(2, 8), End: dose(2, 8), Rule: c.rule}))
			for _, at := range skipped {
				if err := f.calendar.Delete(t.Context(), "主人", event.ID, Scope{Kind: ScopeThis, At: at}); err != nil {
					t.Fatal(err)
				}
			}
			must[Saved](t)(f.calendar.Edit(t.Context(), "主人", event.ID, c.patch, c.scope))
			if got := startsOf(t, f, dose(2, 0), dose(6, 0)); !slices.Equal(got, c.want) {
				t.Errorf("得到 %v\n应为 %v", got, c.want)
			}
		})
	}
}

// 只改给了的几项：别的不动；开始挪了没说结束的，时长不变；空的 = 清空；全天和有钟点的能互换；系统日历来的改不了。
func TestEditOnlyWhatWasGiven(t *testing.T) {
	start := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	base := Input{Title: "看牙医", Location: "车站前", Notes: "带医保卡", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{30 * time.Minute}, AlertPhone: true}
	none, quarter := []time.Duration{}, []time.Duration{15 * time.Minute}
	for name, c := range map[string]struct {
		patch Patch
		want  func(*Event)
	}{
		"挪到四点":        {Patch{When: at(start.Add(time.Hour), time.Time{})}, func(e *Event) { e.Start, e.End = start.Add(time.Hour), start.Add(2*time.Hour) }},
		"延长到五点":       {Patch{When: at(time.Time{}, start.Add(2*time.Hour))}, func(e *Event) { e.End = start.Add(2 * time.Hour) }},
		"改成全天":        {Patch{When: &When{Start: day, AllDay: true}}, func(e *Event) { e.Start, e.End, e.AllDay = day, day.AddDate(0, 0, 1), true }},
		"去掉地点、改备注":    {Patch{Location: text(""), Notes: text("空腹")}, func(e *Event) { e.Location, e.Notes = "", "空腹" }},
		"不用提醒了":       {Patch{Alerts: &none}, func(e *Event) { e.Alerts = nil }},
		"提前 15 分钟":    {Patch{Alerts: &quarter}, func(e *Event) { e.Alerts = quarter }},
		"改成每周":        {Patch{Rule: text("FREQ=WEEKLY")}, func(e *Event) { e.Rule = "FREQ=WEEKLY" }},
		"什么都没给，什么都不变": {Patch{}, func(*Event) {}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			want := must[Event](t)(f.calendar.Create(t.Context(), "主人", base))
			got := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", want.ID, c.patch, Scope{})).Event
			c.want(&want)
			if gotState, wantState := *stateOf(got), *stateOf(want); !equalStates(gotState, wantState) {
				t.Errorf("得到\n%+v\n应为\n%+v", gotState, wantState)
			}
		})
	}
	f := newFixture(t)
	must[SyncResult](t)(f.calendar.Sync(t.Context(), "主人", "work", "工作", []SyncedEvent{{ExternalID: "1", Title: "周会", Start: start, End: start.Add(time.Hour)}}))
	synced := must[[]Occurrence](t)(f.calendar.Occurrences(t.Context(), "主人", start, start.Add(time.Hour)))[0].Event
	if _, err := f.calendar.Edit(t.Context(), "主人", synced.ID, Patch{Title: text("x")}, Scope{}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("系统日历来的：%v", err)
	}
	mine := must[Event](t)(f.calendar.Create(t.Context(), "主人", base))
	if _, err := f.calendar.Edit(t.Context(), "老大", mine.ID, Patch{Title: text("x")}, Scope{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的：%v", err)
	}
}

func equalStates(a, b eventState) bool {
	return a.Title == b.Title && a.Location == b.Location && a.Notes == b.Notes && a.Start == b.Start && a.End == b.End && a.AllDay == b.AllDay &&
		a.Rule == b.Rule && slices.Equal(a.Alerts, b.Alerts) && a.AlertTerminal == b.AlertTerminal && a.AlertPhone == b.AlertPhone
}

// 两边同时改同一条的不同几项：都留下，不会拿旧的内容盖掉对方。
func TestEditsAtTheSameTimeBothStay(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	event := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "看牙医", Start: start, End: start}))
	for range 20 {
		var both sync.WaitGroup
		for _, patch := range []Patch{{Location: text("车站前")}, {Notes: text("带医保卡")}} {
			both.Go(func() {
				if _, err := f.calendar.Edit(t.Context(), "主人", event.ID, patch, Scope{}); err != nil {
					t.Error(err)
				}
			})
		}
		both.Wait()
		if got := must[Event](t)(f.calendar.Get(t.Context(), "主人", event.ID)); got.Location != "车站前" || got.Notes != "带医保卡" {
			t.Fatalf("丢了一项：%+v", got)
		}
		must[Saved](t)(f.calendar.Edit(t.Context(), "主人", event.ID, Patch{Location: text(""), Notes: text("")}, Scope{}))
	}
}
