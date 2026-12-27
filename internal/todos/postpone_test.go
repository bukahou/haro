package todos

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 挪到明天：只有日期的是明天那天，有钟点的钟点不变；过期几天的也是挪到明天（不是往后一天）；月底、跨年、换夏令时、那天没有这个钟点的都落在明天。
func TestPostponeMovesToTomorrow(t *testing.T) {
	santiago, beirut := mustZone("America/Santiago"), mustZone("Asia/Beirut") // 都是半夜 0 点直接拨到 1 点；time.Date 一个往前靠、一个往后靠
	for name, c := range map[string]struct {
		now       time.Time
		due, want Deadline
	}{
		"今天，只有日期":          {at(tokyo, 2026, 12, 9, 21, 0), OnDate(day(2026, 12, 9)), OnDate(day(2026, 12, 10))},
		"过期五天":             {at(tokyo, 2026, 12, 9, 21, 0), OnDate(day(2026, 12, 4)), OnDate(day(2026, 12, 10))},
		"今天下午三点，还没到点":      {at(tokyo, 2026, 12, 9, 9, 0), At(at(tokyo, 2026, 12, 9, 15, 0)), At(at(tokyo, 2026, 12, 10, 15, 0))},
		"今天早上八点，过了点":       {at(tokyo, 2026, 12, 9, 21, 0), At(at(tokyo, 2026, 12, 9, 8, 0)), At(at(tokyo, 2026, 12, 10, 8, 0))},
		"过期两天，有钟点":         {at(tokyo, 2026, 12, 9, 7, 0), At(at(tokyo, 2026, 12, 7, 8, 0)), At(at(tokyo, 2026, 12, 10, 8, 0))},
		"东京刚过半夜，UTC 还是前一天": {at(tokyo, 2026, 12, 9, 0, 30), OnDate(day(2026, 12, 9)), OnDate(day(2026, 12, 10))},
		"月底":          {at(tokyo, 2027, 2, 28, 21, 0), OnDate(day(2027, 2, 28)), OnDate(day(2027, 3, 1))},
		"跨年，有钟点":      {at(tokyo, 2026, 12, 31, 21, 0), At(at(tokyo, 2026, 12, 31, 8, 0)), At(at(tokyo, 2027, 1, 1, 8, 0))},
		"换夏令时，钟点不变":   {at(newYork, 2027, 3, 13, 21, 0), At(at(newYork, 2027, 3, 13, 10, 0)), At(at(newYork, 2027, 3, 14, 10, 0))},
		"换回来，钟点不变":    {at(newYork, 2027, 11, 6, 21, 0), At(at(newYork, 2027, 11, 6, 10, 0)), At(at(newYork, 2027, 11, 7, 10, 0))},
		"明天没有两点半":     {at(newYork, 2027, 3, 13, 21, 0), At(at(newYork, 2027, 3, 13, 2, 30)), At(at(newYork, 2027, 3, 14, 3, 30))},
		"明天没有零点半":     {at(santiago, 2027, 9, 4, 21, 0), At(at(santiago, 2027, 9, 4, 0, 30)), At(at(santiago, 2027, 9, 5, 1, 30))},
		"明天没有零点半，另一边": {at(beirut, 2027, 3, 27, 21, 0), At(at(beirut, 2027, 3, 27, 0, 30)), At(at(beirut, 2027, 3, 28, 1, 30))},
		"换夏令时那天，只有日期": {at(santiago, 2027, 9, 4, 21, 0), OnDate(day(2027, 9, 4)), OnDate(day(2027, 9, 5))},
	} {
		t.Run(name, func(t *testing.T) {
			s, hand := newTodos(t, c.now.AddDate(0, 0, -20))
			id := add(t, s, "倒垃圾", c.due, "").ID
			hand.set(c.now)
			postponed, err := s.Postpone(t.Context(), owner, id, "")
			if err != nil || !postponed.Due.Equal(c.want) || s.StandingOf(postponed) != StandingLater || s.DaysLeft(postponed) != 1 {
				t.Fatalf("挪到了 %v（%v），应是 %v", postponed.Due, err, c.want)
			}
			if stored, err := s.Get(t.Context(), owner, id); err != nil || !stored.Due.Equal(c.want) {
				t.Errorf("存的是 %v %v", stored.Due, err)
			}
			if _, err := s.Postpone(t.Context(), owner, id, ""); !errors.Is(err, ErrNotDue) { // 双击、重发不会挪两天
				t.Errorf("再点一次：%v", err)
			}
			hand.set(c.now.AddDate(0, 0, 1))
			if again, err := s.Postpone(t.Context(), owner, id, ""); err != nil || s.DaysLeft(again) != 1 { // 到了明天还能再挪
				t.Errorf("第二天再挪：%+v %v", again.Due, err)
			}
		})
	}
}

// 没到期、没期限、办完了、删了、别人的都不动，各说各的；什么都没改的不留改动记录。
func TestPostponeOnlyWhatIsDue(t *testing.T) {
	s, hand := newTodos(t, at(tokyo, 2026, 12, 9, 21, 0))
	today := OnDate(day(2026, 12, 9))
	done, deleted := add(t, s, "办完的", today, ""), add(t, s, "删了的", today, "")
	if _, err := s.Complete(t.Context(), owner, done.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(t.Context(), owner, deleted.ID); err != nil {
		t.Fatal(err)
	}
	others := add(t, s, "他的", today, "")
	later, undated := add(t, s, "下周的", OnDate(day(2026, 12, 16)), ""), add(t, s, "没期限的", Deadline{}, "")
	before := latest(t, s).ID
	for name, c := range map[string]struct {
		person string
		id     int64
		want   error
	}{"办完了": {owner, done.ID, ErrDone}, "删了": {owner, deleted.ID, ErrNotFound}, "别人的": {"客人", others.ID, ErrNotFound}, "没有的": {owner, 999, ErrNotFound},
		"没到期": {owner, later.ID, ErrNotDue}, "没期限": {owner, undated.ID, ErrNotDue}} {
		if _, err := s.Postpone(t.Context(), c.person, c.id, ""); !errors.Is(err, c.want) {
			t.Errorf("%s：%v，应是 %v", name, err, c.want)
		}
	}
	if latest(t, s).ID != before {
		t.Error("没挪成的也留了改动记录")
	}
	hand.pass(time.Hour)
	if kept, err := s.Get(t.Context(), owner, later.ID); err != nil || !kept.Due.Equal(OnDate(day(2026, 12, 16))) {
		t.Errorf("没到期的动了：%+v %v", kept, err)
	}
}

// 重复的只挪这一次：明天只有一件，办完以后照原来的规则出下一次。每天都有的，挪过去正好和明天那次重上，也只有一件；一天两次的一样。
func TestPostponeRepeatedKeepsTheRule(t *testing.T) {
	for name, c := range map[string]struct {
		due      Deadline
		rule     string
		now      time.Time
		moved    Deadline  // 挪到
		then     time.Time // 之后哪一刻看
		shown    Deadline  // 那时这一件的期限
		next     Deadline  // 那时办完以后的下一次
		standing Standing
	}{
		"每周的，明天办完":     {OnDate(day(2026, 12, 7)), "FREQ=WEEKLY", at(tokyo, 2026, 12, 7, 21, 0), OnDate(day(2026, 12, 8)), at(tokyo, 2026, 12, 8, 9, 0), OnDate(day(2026, 12, 8)), OnDate(day(2026, 12, 14)), StandingToday},
		"每周的，一直没办":     {OnDate(day(2026, 12, 7)), "FREQ=WEEKLY", at(tokyo, 2026, 12, 7, 21, 0), OnDate(day(2026, 12, 8)), at(tokyo, 2026, 12, 14, 9, 0), OnDate(day(2026, 12, 14)), OnDate(day(2026, 12, 21)), StandingToday},
		"每天的，和明天那次重上":  {OnDate(day(2026, 12, 7)), "FREQ=DAILY", at(tokyo, 2026, 12, 7, 21, 0), OnDate(day(2026, 12, 8)), at(tokyo, 2026, 12, 8, 9, 0), OnDate(day(2026, 12, 8)), OnDate(day(2026, 12, 9)), StandingToday},
		"每天的，挪完当晚又办完了": {OnDate(day(2026, 12, 7)), "FREQ=DAILY", at(tokyo, 2026, 12, 7, 21, 0), OnDate(day(2026, 12, 8)), at(tokyo, 2026, 12, 7, 23, 0), OnDate(day(2026, 12, 8)), OnDate(day(2026, 12, 8)), StandingLater},
		"每天的，后天还没办":    {OnDate(day(2026, 12, 7)), "FREQ=DAILY", at(tokyo, 2026, 12, 7, 21, 0), OnDate(day(2026, 12, 8)), at(tokyo, 2026, 12, 9, 9, 0), OnDate(day(2026, 12, 9)), OnDate(day(2026, 12, 10)), StandingToday},
		"每天八点，明天到点前":   {At(at(tokyo, 2026, 12, 7, 8, 0)), "FREQ=DAILY", at(tokyo, 2026, 12, 7, 21, 0), At(at(tokyo, 2026, 12, 8, 8, 0)), at(tokyo, 2026, 12, 8, 7, 0), At(at(tokyo, 2026, 12, 8, 8, 0)), At(at(tokyo, 2026, 12, 9, 8, 0)), StandingToday},
		"每天八点，明天过了点":   {At(at(tokyo, 2026, 12, 7, 8, 0)), "FREQ=DAILY", at(tokyo, 2026, 12, 7, 21, 0), At(at(tokyo, 2026, 12, 8, 8, 0)), at(tokyo, 2026, 12, 8, 22, 0), At(at(tokyo, 2026, 12, 8, 8, 0)), At(at(tokyo, 2026, 12, 9, 8, 0)), StandingToday},
		"一天两次，晚上那次挪了":  {At(at(tokyo, 2026, 12, 7, 8, 0)), "FREQ=DAILY;BYHOUR=8,20;BYMINUTE=0;BYSECOND=0", at(tokyo, 2026, 12, 7, 21, 0), At(at(tokyo, 2026, 12, 8, 20, 0)), at(tokyo, 2026, 12, 8, 21, 0), At(at(tokyo, 2026, 12, 8, 20, 0)), At(at(tokyo, 2026, 12, 9, 8, 0)), StandingToday},
	} {
		t.Run(name, func(t *testing.T) {
			s, hand := newTodos(t, at(tokyo, 2026, 12, 6, 9, 0))
			id := add(t, s, "倒垃圾", c.due, c.rule).ID
			hand.set(c.now)
			if moved, err := s.Postpone(t.Context(), owner, id, ""); err != nil || !moved.Due.Equal(c.moved) || moved.Repeat.Rule != c.rule {
				t.Fatalf("挪到了 %+v %v，应是 %v", moved.Due, err, c.moved)
			}
			hand.set(c.then)
			open, err := s.Open(t.Context(), owner)
			if err != nil || len(open) != 1 || !open[0].Due.Equal(c.shown) || s.StandingOf(open[0]) != c.standing {
				t.Fatalf("那时有 %+v %v，应只有一件、期限 %v", open, err, c.shown)
			}
			done, err := s.Complete(t.Context(), owner, id)
			if err != nil || done.Next == nil || !done.Next.Due.Equal(c.next) {
				t.Errorf("下一次是 %+v %v，应是 %v", done.Next, err, c.next)
			}
			if open, err := s.Open(t.Context(), owner); err != nil || len(open) != 1 {
				t.Errorf("办完以后还有 %d 件 %v", len(open), err)
			}
		})
	}
}

// 挪到明天是一次改动，认得出来；撤销回到原来的期限，重做又挪过去。主人自己把期限改到明天的不算。
func TestPostponeIsOneChange(t *testing.T) {
	s, _ := newTodos(t, at(tokyo, 2026, 12, 9, 21, 0))
	today, tomorrow := OnDate(day(2026, 12, 9)), OnDate(day(2026, 12, 10))
	id := add(t, s, "倒垃圾", today, "FREQ=WEEKLY").ID
	if _, err := s.Postpone(t.Context(), owner, id, ""); err != nil {
		t.Fatal(err)
	}
	change := latest(t, s)
	if !PostponedInChange(change) || change.Action != changes.ActionUpdated || len(change.Items) != 1 {
		t.Errorf("改动：%+v", change)
	}
	due := func(want Deadline, step string) {
		t.Helper()
		if got, err := s.Get(t.Context(), owner, id); err != nil || !got.Due.Equal(want) || got.Repeat.Rule != "FREQ=WEEKLY" {
			t.Errorf("%s：%+v %v", step, got, err)
		}
	}
	if undone, err := s.UndoChange(t.Context(), owner, change.ID); err != nil || !PostponedInChange(undone) {
		t.Errorf("撤销：%+v %v", undone, err)
	}
	due(today, "撤销")
	if _, err := s.RedoChange(t.Context(), owner, change.ID); err != nil {
		t.Error(err)
	}
	due(tomorrow, "重做")
	other := add(t, s, "交表", today, "").ID
	if _, err := s.Edit(t.Context(), owner, other, Patch{Due: &tomorrow}); err != nil || PostponedInChange(latest(t, s)) {
		t.Errorf("自己改的不算：%v", err)
	}
}

// 说的是哪一次：重复的轮到新的一次就换，只挪期限、改标题不换；不重复的一直是同一次。交错了的不动、交对了的照办，空的不核对。
func TestOccurrenceIsCheckedBeforeActing(t *testing.T) {
	s, hand := newTodos(t, at(tokyo, 2026, 12, 7, 21, 0))
	daily := add(t, s, "吃药", OnDate(day(2026, 12, 7)), "FREQ=DAILY")
	single := add(t, s, "交表", OnDate(day(2026, 12, 7)), "")
	hand.set(at(tokyo, 2026, 12, 8, 7, 0))
	now, err := s.Get(t.Context(), owner, daily.ID)
	if err != nil || now.Occurrence() == daily.Occurrence() || now.Occurrence() == "" {
		t.Fatalf("轮到了新的一次：%q → %q %v", daily.Occurrence(), now.Occurrence(), err)
	}
	if _, err := s.CompleteOccurrence(t.Context(), owner, daily.ID, daily.Occurrence()); !errors.Is(err, ErrOtherOccurrence) {
		t.Errorf("昨天的通知打勾：%v", err)
	}
	if _, err := s.Postpone(t.Context(), owner, daily.ID, daily.Occurrence()); !errors.Is(err, ErrOtherOccurrence) {
		t.Errorf("昨天的通知挪到明天：%v", err)
	}
	moved, err := s.Postpone(t.Context(), owner, daily.ID, now.Occurrence())
	if err != nil || moved.Occurrence() != now.Occurrence() {
		t.Errorf("挪了还是同一次：%q %v", moved.Occurrence(), err)
	}
	if done, err := s.CompleteOccurrence(t.Context(), owner, daily.ID, now.Occurrence()); err != nil || !done.Next.Due.Equal(OnDate(day(2026, 12, 9))) {
		t.Errorf("今天的通知，挪了以后又办完了：%+v %v", done, err)
	}
	if _, err := s.CompleteOccurrence(t.Context(), owner, daily.ID, now.Occurrence()); !errors.Is(err, ErrDone) {
		t.Errorf("办完了的说办完了：%v", err)
	}
	if moved, err := s.Postpone(t.Context(), owner, single.ID, single.Occurrence()); err != nil || moved.Occurrence() != single.Occurrence() {
		t.Errorf("不重复的：%v", err)
	}
	hand.set(at(tokyo, 2026, 12, 20, 7, 0))
	if _, err := s.CompleteOccurrence(t.Context(), owner, single.ID, single.Occurrence()); err != nil {
		t.Errorf("不重复的，多久以后点都是它：%v", err)
	}
}

// 每一次催写明说的是哪几件（没念出来的也在内）；只有一件的写明是哪一次、能做什么：今天的能打勾、能挪，前一天先说的只能打勾，
// 几件合在一起的都没有。照着做得成。
func TestUpcomingNagsSayWhatCanBeDone(t *testing.T) {
	outline := func(nags []UpcomingNag) string {
		var lines []string
		for _, nag := range nags {
			lines = append(lines, fmt.Sprintf("%s %v %v %v", nag.At.In(tokyo).Format("2T15"), nag.Todos, nag.Actions, nag.Occurrence != ""))
		}
		return strings.Join(lines, "；")
	}
	upcoming := func(s *Service, until time.Time) []UpcomingNag {
		t.Helper()
		nags, err := s.UpcomingNags(t.Context(), owner, until, "zh")
		if err != nil {
			t.Fatal(err)
		}
		return nags
	}
	s, hand := newTodos(t, at(tokyo, 2026, 12, 7, 10, 0))
	add(t, s, "吃药", OnDate(day(2026, 12, 7)), "FREQ=DAILY") // 1
	add(t, s, "赶车", At(at(tokyo, 2026, 12, 9, 8, 0)), "")   // 2：8 号晚上先说
	if got := outline(upcoming(s, at(tokyo, 2026, 12, 9, 23, 0))); got != "7T20 [1] [complete postpone] true；8T09 [1] [complete postpone] true；"+
		"8T20 [1 2] [] false；9T09 [2 1] [] false；9T20 [2 1] [] false" {
		t.Errorf("%s", got)
	}
	nags := upcoming(s, at(tokyo, 2026, 12, 8, 10, 0))
	if nags[0].Occurrence == nags[1].Occurrence {
		t.Errorf("今晚和明早说的是两次：%+v", nags)
	}
	hand.set(nags[1].At)
	if _, err := s.Postpone(t.Context(), owner, 1, nags[1].Occurrence); err != nil { // 提前几天排好的通知，到时候照样对得上
		t.Errorf("照着挪：%v", err)
	}
	if got := outline(upcoming(s, at(tokyo, 2026, 12, 8, 21, 0))); got != "8T20 [2] [complete] true" {
		t.Errorf("前一天先说的只能打勾：%s", got)
	}
	hand.set(at(tokyo, 2026, 12, 8, 20, 0))
	if _, err := s.CompleteOccurrence(t.Context(), owner, 2, upcomingOf(t, s, hand, at(tokyo, 2026, 12, 8, 20, 0)).Occurrence); err != nil {
		t.Errorf("照着打勾：%v", err)
	}

	// 五件：念三件，另外两件也在里面
	many, _ := newTodos(t, at(tokyo, 2026, 12, 7, 10, 0))
	for i := range 5 {
		add(t, many, fmt.Sprint("第", i+1, "件"), OnDate(day(2026, 12, 7)), "")
	}
	if nag := upcoming(many, at(tokyo, 2026, 12, 7, 21, 0))[0]; !slices.Equal(nag.Todos, []int64{1, 2, 3, 4, 5}) || nag.Actions != nil || nag.Occurrence != "" || strings.Contains(nag.Text, "第5件") {
		t.Errorf("没念出来的也算：%+v", nag)
	}

	// 每周一早八点的，上周的没办：周日晚上先说的是明天那次，这一件还是上周那次，打勾会打错，不给按钮
	missed, hand := newTodos(t, at(tokyo, 2026, 12, 1, 10, 0))
	add(t, missed, "晨会", At(at(tokyo, 2026, 12, 7, 8, 0)), "FREQ=WEEKLY")
	hand.set(at(tokyo, 2026, 12, 13, 10, 0))
	if got := outline(upcoming(missed, at(tokyo, 2026, 12, 13, 21, 0))); got != "13T20 [1] [] true" {
		t.Errorf("还没轮到的：%s", got)
	}
}

// upcomingOf 是 at 那一次催（钟拨到它之前去问，再拨回来）。
func upcomingOf(t *testing.T, s *Service, hand *clock, at time.Time) UpcomingNag {
	t.Helper()
	was := hand.at
	defer hand.set(was)
	hand.set(at.Add(-time.Second))
	nags, err := s.UpcomingNags(t.Context(), owner, at, "zh")
	if err != nil || len(nags) != 1 {
		t.Fatalf("%v 那次：%+v %v", at, nags, err)
	}
	return nags[0]
}
