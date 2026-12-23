package calendar

import (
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
