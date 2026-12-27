package calendar

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
)

func titlesOf(conflicts []Conflict) []string {
	var titles []string
	for _, conflict := range conflicts {
		titles = append(titles, conflict.Title)
	}
	return titles
}

// 记的时候找时间撞上的：没有时长的当一个时刻；接着的不算；全天的、提醒不算；系统日历来的算；最多列 3 条，时间先后。
func TestConflicts(t *testing.T) {
	three := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	hour := func(h float64) time.Time { return three.Add(time.Duration(h * float64(time.Hour))) }
	f := newFixture(t)
	create := func(title string, start, end time.Time, adjust func(*Input)) {
		t.Helper()
		input := Input{Title: title, Start: start, End: end}
		if adjust != nil {
			adjust(&input)
		}
		if saved := must[Saved](t)(f.calendar.Add(t.Context(), "主人", input)); len(saved.Conflicts) > 0 {
			t.Fatalf("摆的时候就撞了：%+v", saved)
		}
	}
	create("面试", hour(0), hour(1), nil)
	create("接孩子", hour(3), hour(3), nil) // 没说到几点
	create("放假", three, three, func(input *Input) { input.AllDay = true })
	must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "喝水", At: hour(5)}))
	must[SyncResult](t)(f.calendar.Sync(t.Context(), "主人", "work", "工作", []SyncedEvent{{ExternalID: "1", Title: "周会", Start: hour(7), End: hour(8)}}))
	must[Event](t)(f.calendar.Create(t.Context(), "老大", Input{Title: "老大的课", Start: hour(9), End: hour(10)}))
	for name, c := range map[string]struct {
		input Input
		want  []string
	}{
		"同一个时刻，没有时长":  {Input{Start: hour(3), End: hour(3)}, []string{"接孩子"}},
		"落在里面的时刻":     {Input{Start: hour(0.5), End: hour(0.5)}, []string{"面试"}},
		"刚好接在后面的时刻":   {Input{Start: hour(1), End: hour(1)}, nil},
		"和开始同一刻":      {Input{Start: hour(0), End: hour(0)}, []string{"面试"}},
		"接在后面":        {Input{Start: hour(1), End: hour(2)}, nil},
		"接在前面":        {Input{Start: hour(-1), End: hour(0)}, nil},
		"盖住三件，时间先后":   {Input{Start: hour(-1), End: hour(9)}, []string{"面试", "接孩子", "周会"}},
		"只和提醒同时":      {Input{Start: hour(5), End: hour(6)}, nil},
		"全天的不找":       {Input{Start: three, AllDay: true}, nil},
		"别人的不算":       {Input{Start: hour(9), End: hour(10)}, nil},
		"每天三点，60 天以内": {Input{Start: hour(-48), End: hour(-47), Rule: "FREQ=DAILY"}, []string{"面试"}},
		"再过 60 天以后才撞": {Input{Start: hour(-48), End: hour(-47), Rule: "FREQ=YEARLY;BYMONTH=12;BYMONTHDAY=1"}, nil},
	} {
		c.input.Title = "新的"
		saved := must[Saved](t)(f.calendar.Add(t.Context(), "主人", c.input))
		if got := titlesOf(saved.Conflicts); !slices.Equal(got, c.want) {
			t.Errorf("%s：%v，应为 %v", name, got, c.want)
		}
		must[changes.Change](t)(f.calendar.UndoChange(t.Context(), "主人", f.latest(t).ID))
	}
	for _, minutes := range []int{10, 20, 30} {
		must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "临时", Start: three.Add(time.Duration(minutes) * time.Minute), End: hour(1)}))
	}
	if saved := must[Saved](t)(f.calendar.Add(t.Context(), "主人", Input{Title: "新的", Start: three, End: hour(9)})); len(saved.Conflicts) != 3 {
		t.Errorf("最多列 3 条：%v", titlesOf(saved.Conflicts))
	}
}

// 改的时候：挪了时间才找，只改标题不再提；拆出来的和原来的系列不算撞。撞了哪些和改动一起记下，之后对方改了也不变。
func TestConflictsWhenEditing(t *testing.T) {
	f := newFixture(t)
	three := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
	interview := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "面试", Start: three, End: three.Add(time.Hour)}))
	standup := must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "站会", Start: three.Add(-2 * time.Hour), End: three.Add(-time.Hour), Rule: "FREQ=DAILY"}))
	today := standup.Start
	moved := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", standup.ID, Patch{When: at(three.Add(30*time.Minute), time.Time{})}, Scope{Kind: ScopeThis, At: today}))
	if len(moved.Conflicts) != 1 || moved.Conflicts[0].EventID != interview.ID || !moved.Conflicts[0].Start.Equal(three) || moved.Event.ID == standup.ID {
		t.Fatalf("%+v", moved)
	}
	change := f.latest(t)
	if renamed := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", moved.Event.ID, Patch{Title: text("站会（挪了）")}, Scope{})); renamed.Conflicts != nil {
		t.Errorf("只改标题不用再提：%+v", renamed.Conflicts)
	}
	onSeries := must[Saved](t)(f.calendar.Edit(t.Context(), "主人", moved.Event.ID, Patch{When: at(today.AddDate(0, 0, 1), time.Time{})}, Scope{}))
	if len(onSeries.Conflicts) != 0 {
		t.Errorf("和自己的系列不算撞：%+v", onSeries.Conflicts)
	}
	must[Saved](t)(f.calendar.Edit(t.Context(), "主人", interview.ID, Patch{Title: text("二面")}, Scope{}))
	kept, err := ConflictsInChange(must[changes.Change](t)(f.calendar.Change(t.Context(), "主人", change.ID)))
	if err != nil || len(kept) != 1 || kept[0].Title != "面试" {
		t.Errorf("当时撞的那条：%+v %v", kept, err)
	}
}

// clashesOf 是 [from, to) 里列出来的每一次撞了什么：「标题 开始 → 最早的那件 ×几件」，没撞的不列。
func (f *fixture) clashesOf(t *testing.T, from, to time.Time) []string {
	t.Helper()
	var out []string
	for _, listed := range must[[]Listed](t)(f.calendar.Listing(t.Context(), "主人", from, to)) {
		if listed.Clash != (Clash{}) {
			out = append(out, fmt.Sprintf("%s %s → %s ×%d", listed.Event.Title, listed.Start.Format("2T15:04"), listed.Clash.Title, listed.Clash.Count))
		}
	}
	return out
}

// 列出来的每一次各说各的：重复的只有撞的那次有；最早的那件说名字，一条日程撞上两次算一件；全天的、提醒、接着的、同一个系列拆出来的不算；
// 边上的和范围外面的撞了也说得出来；关掉找撞车的都没有。
func TestListingSaysWhatEachOccurrenceClashesWith(t *testing.T) {
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h float64) time.Time { return day.Add(time.Duration(h * float64(time.Hour))) }
	f := newFixture(t)
	create := func(person string, input Input) Event {
		t.Helper()
		return must[Event](t)(f.calendar.Create(t.Context(), person, input))
	}
	standup := create("主人", Input{Title: "站会", Start: hour(10), End: hour(10.5), Rule: "FREQ=DAILY"})
	create("主人", Input{Title: "牙医", Start: hour(24 + 10.25), End: hour(24 + 11)})
	create("主人", Input{Title: "接着牙医的", Start: hour(24 + 11), End: hour(24 + 12)})
	create("主人", Input{Title: "放假", Start: day.AddDate(0, 0, 1), AllDay: true})
	must[reminders.Reminder](t)(f.desk.Set(t.Context(), "主人", reminders.Request{Text: "喝水", At: hour(24 + 11.5)}))
	create("老大", Input{Title: "老大的课", Start: hour(24 + 11), End: hour(24 + 12)})
	if got := f.clashesOf(t, day, day.AddDate(0, 0, 4)); !slices.Equal(got, []string{"站会 4T10:00 → 牙医 ×1", "牙医 4T10:15 → 站会 ×1"}) {
		t.Errorf("只有撞的那一次有：%q", got)
	}

	create("主人", Input{Title: "出差", Start: hour(48 + 9), End: hour(96 + 12)}) // 盖住 5、6、7 号三次站会
	must[SyncResult](t)(f.calendar.Sync(t.Context(), "主人", "work", "工作", []SyncedEvent{{ExternalID: "1", Title: "周会", Start: hour(72 + 10), End: hour(72 + 11)}}))
	create("主人", Input{Title: "没说到几点", Start: hour(72 + 10), End: hour(72 + 10)})
	want := []string{"出差 5T09:00 → 站会 ×3", "站会 5T10:00 → 出差 ×1", "周会 6T10:00 → 出差 ×3", "没说到几点 6T10:00 → 出差 ×3", "站会 6T10:00 → 出差 ×3", "站会 7T10:00 → 出差 ×1"}
	got := f.clashesOf(t, day.AddDate(0, 0, 2), day.AddDate(0, 0, 5))
	if slices.Sort(got); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("盖住三天的：\n%q\n应为\n%q", got, want)
	}
	// 只看 7 号：出差从 5 号开始，照样在里面，它和 5、6 号的几件撞了也算
	if got := f.clashesOf(t, day.AddDate(0, 0, 4), day.AddDate(0, 0, 5)); !slices.Equal(got, []string{"出差 5T09:00 → 站会 ×3", "站会 7T10:00 → 出差 ×1"}) {
		t.Errorf("边上的和范围外面的比：%q", got)
	}

	ten := standup.Start.AddDate(0, 0, 7)
	must[Saved](t)(f.calendar.Edit(t.Context(), "主人", standup.ID, Patch{When: at(ten.Add(24*time.Hour+15*time.Minute), time.Time{})}, Scope{Kind: ScopeThis, At: ten}))
	if got := f.clashesOf(t, day.AddDate(0, 0, 7), day.AddDate(0, 0, 10)); got != nil {
		t.Errorf("同一个系列拆出来的不算：%q", got)
	}

	f.calendar.limits.Listed = 0
	if got := f.clashesOf(t, day, day.AddDate(0, 0, 5)); got != nil {
		t.Errorf("关掉了：%q", got)
	}
}

// 重复得很密、没全列出来的照样比：排在后面那几个月的也撞得上。
func TestListingComparesWithTheOccurrencesLeftOut(t *testing.T) {
	f := newFixture(t)
	from := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "巡一圈", Start: from, End: from.Add(time.Minute), Rule: "FREQ=MINUTELY;INTERVAL=30"}))
	late := from.AddDate(0, 0, 90).Add(10*time.Hour - 5*time.Minute)
	must[Event](t)(f.calendar.Create(t.Context(), "主人", Input{Title: "面试", Start: late, End: late.Add(time.Hour)}))
	listed := must[[]Listed](t)(f.calendar.Listing(t.Context(), "主人", from, from.AddDate(0, 0, 92)))
	if last := listed[len(listed)-1]; last.Event.Title != "面试" || last.Clash != (Clash{Title: "巡一圈", Count: 1}) {
		t.Errorf("%+v", last.Clash)
	}
	if left := listed[len(listed)-2]; !left.RestOmitted || !left.Start.Before(late.AddDate(0, 0, -30)) {
		t.Fatalf("对照：排得很密的只列到前面：%v", left.Start)
	}
}

// 随便摆的一堆，每一次撞了什么和两两比出来的一样；一次的日程还和记的时候找撞车的（conflicts）给的一样。
func TestListingAgreesWithComparingEveryPair(t *testing.T) {
	random := rand.New(rand.NewPCG(39, 1))
	base := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	clashed := 0
	for range 40 {
		f := newFixture(t)
		f.calendar.limits.Listed = 1000
		for i := range 4 + random.IntN(12) {
			start := base.Add(time.Duration(random.IntN(6*24*4)) * 15 * time.Minute)
			input := Input{Title: fmt.Sprint("第", i, "件"), Start: start, End: start.Add(time.Duration(random.IntN(12)) * 15 * time.Minute)}
			switch random.IntN(8) {
			case 0:
				input.Rule = "FREQ=DAILY"
			case 1:
				input.Rule = "FREQ=HOURLY;INTERVAL=5"
			case 2:
				input.End = start.Add(time.Duration(random.IntN(72)) * time.Hour)
			case 3:
				input.Start, input.End, input.AllDay = start.Truncate(24*time.Hour), time.Time{}, true
			}
			must[Event](t)(f.calendar.Create(t.Context(), "主人", input))
		}
		from := base.Add(time.Duration(random.IntN(48)) * time.Hour)
		all := must[[]Occurrence](t)(f.calendar.Occurrences(t.Context(), "主人", base.AddDate(0, 0, -5), base.AddDate(0, 0, 20)))
		for _, listed := range must[[]Listed](t)(f.calendar.Listing(t.Context(), "主人", from, from.AddDate(0, 0, 2))) {
			var want Clash
			seen := map[string]bool{listed.Event.ID: true}
			for _, other := range all {
				if listed.Event.AllDay || other.Event.AllDay || seen[other.Event.ID] || !overlaps(span{listed.Start, listed.End}, span{other.Start, other.End}) {
					continue
				}
				if seen[other.Event.ID] = true; want.Count == 0 {
					want.Title = other.Event.Title
				}
				want.Count++
			}
			if listed.Clash != want {
				t.Errorf("%s %v–%v：%+v，两两比的是 %+v", listed.Event.Title, listed.Start, listed.End, listed.Clash, want)
			}
			clashed += min(want.Count, 1)
			if listed.Event.Rule == "" {
				if found := must[[]Conflict](t)(f.calendar.conflicts(t.Context(), listed.Event)); len(found) != listed.Clash.Count || (len(found) > 0 && found[0].Title != listed.Clash.Title) {
					t.Errorf("%s：记的时候找到 %v，列的时候说 %+v", listed.Event.Title, titlesOf(found), listed.Clash)
				}
			}
		}
	}
	if clashed < 50 {
		t.Fatalf("对照：撞上的太少（%d），比不出什么", clashed)
	}
}

// 三个月、几千次：要一直很快。都挤在同一段时间里的（两两都撞）也一样。
func TestListingStaysFastWithThousands(t *testing.T) {
	from := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	for name, start := range map[string]func(i int) time.Time{
		"散在三个月里": func(i int) time.Time { return from.Add(time.Duration(i) * 21 * time.Minute) },
		"挤在一起":   func(i int) time.Time { return from.Add(time.Duration(i) * time.Second) },
	} {
		f := newFixture(t)
		for calendar := range 3 {
			var events []SyncedEvent
			for i := range 2000 {
				at := start(calendar*2000 + i)
				events = append(events, SyncedEvent{ExternalID: fmt.Sprint(i), Title: fmt.Sprint("会 ", i), Start: at, End: at.Add(2 * time.Hour)})
			}
			must[SyncResult](t)(f.calendar.Sync(t.Context(), "主人", fmt.Sprint(calendar), "工作", events))
		}
		plain := time.Now()
		must[[]Occurrence](t)(f.calendar.Occurrences(t.Context(), "主人", from, from.AddDate(0, 0, 92)))
		without := time.Since(plain)
		began := time.Now()
		listed := must[[]Listed](t)(f.calendar.Listing(t.Context(), "主人", from, from.AddDate(0, 0, 92)))
		took := time.Since(began)
		t.Logf("%s：%d 次，%v（不找撞车 %v）", name, len(listed), took, without)
		if len(listed) != 6000 || listed[3000].Clash.Count < 10 || took > 5*time.Second {
			t.Errorf("%s：%d 次，第 3001 次撞 %d 件，用了 %v", name, len(listed), listed[3000].Clash.Count, took)
		}
	}
}
