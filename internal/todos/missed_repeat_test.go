package todos

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
)

// 重复的忘了打勾以后（internal/todos/todo.go 的 asOf）：又轮到的那天这一件就是那一次，打一次勾就办完，不再冒出那天的那一次。

func at(location *time.Location, y int, m time.Month, d, hour, minute int) time.Time {
	return time.Date(y, m, d, hour, minute, 0, 0, location)
}

// 一次都没打勾，到了 now 是哪一次、算哪一种；这时打勾，出来的是哪一次（空的 = 到头了）。
func TestMissedRepeatComesRoundAgain(t *testing.T) {
	on := func(m time.Month, d int) Deadline {
		year := 2026
		if m < time.June {
			year = 2027
		}
		return OnDate(day(year, m, d))
	}
	clock := func(m time.Month, d, hour, minute int) Deadline { return At(at(tokyo, 2026, m, d, hour, minute)) }
	const (
		weekly = "FREQ=WEEKLY;BYDAY=MO" // 2026-12-21 是周一
		twice  = "FREQ=DAILY;BYHOUR=8,20;BYMINUTE=0;BYSECOND=0"
	)
	for _, c := range []struct {
		name     string
		first    Deadline
		rule     string
		now      time.Time
		due      Deadline
		standing Standing
		next     Deadline
	}{
		{"每周一，第二天补打勾", on(12, 21), weekly, at(tokyo, 2026, 12, 22, 9, 0), on(12, 21), StandingOverdue, on(12, 28)},
		{"每周一，下一个周一的前一刻", on(12, 21), weekly, at(tokyo, 2026, 12, 27, 23, 59), on(12, 21), StandingOverdue, on(12, 28)},
		{"每周一，又到周一（刚过半夜）", on(12, 21), weekly, at(tokyo, 2026, 12, 28, 0, 0), on(12, 28), StandingToday, on(1, 4)},
		{"每周一，又过了一天：过期的是昨天那次", on(12, 21), weekly, at(tokyo, 2026, 12, 29, 9, 0), on(12, 28), StandingOverdue, on(1, 4)},
		{"每周一，过了好几次，又到周一", on(12, 21), weekly, at(tokyo, 2027, 1, 18, 9, 0), on(1, 18), StandingToday, on(1, 25)},
		{"隔周：没轮到的那个周一还是过期", on(12, 21), "FREQ=WEEKLY;INTERVAL=2;BYDAY=MO", at(tokyo, 2026, 12, 28, 9, 0), on(12, 21), StandingOverdue, on(1, 4)},
		{"隔周：轮到了", on(12, 21), "FREQ=WEEKLY;INTERVAL=2;BYDAY=MO", at(tokyo, 2027, 1, 4, 9, 0), on(1, 4), StandingToday, on(1, 18)},
		{"每天，第二天刚过半夜", on(12, 21), "FREQ=DAILY", at(tokyo, 2026, 12, 22, 0, 10), on(12, 22), StandingToday, on(12, 23)},
		{"每天，当天最后一刻", on(12, 21), "FREQ=DAILY", at(tokyo, 2026, 12, 21, 23, 59), on(12, 21), StandingToday, on(12, 22)},
		{"每月 31 号：二月没有，不算轮到", on(12, 31), "FREQ=MONTHLY", at(tokyo, 2027, 2, 28, 9, 0), on(1, 31), StandingOverdue, on(3, 31)},
		{"一共三次，到第三次", on(12, 21), "FREQ=DAILY;COUNT=3", at(tokyo, 2026, 12, 23, 9, 0), on(12, 23), StandingToday, Deadline{}},
		{"一共三次，都过去了", on(12, 21), "FREQ=DAILY;COUNT=3", at(tokyo, 2026, 12, 25, 9, 0), on(12, 23), StandingOverdue, Deadline{}},
		{"到 22 号为止，那天", on(12, 21), "FREQ=DAILY;UNTIL=20261222", at(tokyo, 2026, 12, 22, 9, 0), on(12, 22), StandingToday, Deadline{}},
		{"有钟点，今天的还没到点", clock(12, 21, 21, 0), "FREQ=DAILY", at(tokyo, 2026, 12, 22, 10, 0), clock(12, 22, 21, 0), StandingToday, clock(12, 23, 21, 0)},
		{"有钟点，今天的过了点", clock(12, 21, 21, 0), "FREQ=DAILY", at(tokyo, 2026, 12, 22, 22, 0), clock(12, 22, 21, 0), StandingToday, clock(12, 23, 21, 0)},
		{"半夜 0 点整的", clock(12, 21, 0, 0), "FREQ=DAILY", at(tokyo, 2026, 12, 22, 0, 0), clock(12, 22, 0, 0), StandingToday, clock(12, 23, 0, 0)},
		{"一天两次，第一次过了点", clock(12, 21, 8, 0), twice, at(tokyo, 2026, 12, 21, 9, 0), clock(12, 21, 8, 0), StandingToday, clock(12, 21, 20, 0)},
		{"一天两次，两次都过了点", clock(12, 21, 8, 0), twice, at(tokyo, 2026, 12, 21, 21, 0), clock(12, 21, 20, 0), StandingToday, clock(12, 22, 8, 0)},
		{"一天两次，第二天还没到点", clock(12, 21, 8, 0), twice, at(tokyo, 2026, 12, 22, 7, 0), clock(12, 22, 8, 0), StandingToday, clock(12, 22, 20, 0)},
		{"一天两次，正好到点", clock(12, 21, 8, 0), twice, at(tokyo, 2026, 12, 22, 20, 0), clock(12, 22, 20, 0), StandingToday, clock(12, 23, 8, 0)},
		{"换到夏令时那天", At(at(newYork, 2027, 3, 13, 9, 0)), "FREQ=DAILY", at(newYork, 2027, 3, 14, 10, 0), At(at(newYork, 2027, 3, 14, 9, 0)), StandingToday,
			At(at(newYork, 2027, 3, 15, 9, 0))},
		{"换到夏令时那天没有 2:30：也算轮到", At(at(newYork, 2027, 3, 13, 2, 30)), "FREQ=DAILY", at(newYork, 2027, 3, 14, 12, 0), At(at(newYork, 2027, 3, 14, 2, 30)),
			StandingToday, At(at(newYork, 2027, 3, 15, 2, 30))},
		{"换回来那天，只有日期", OnDate(day(2027, 11, 6)), "FREQ=DAILY", at(newYork, 2027, 11, 7, 23, 30), OnDate(day(2027, 11, 7)), StandingToday, OnDate(day(2027, 11, 8))},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, hand := newTodos(t, c.first.At.Add(-time.Hour).In(c.now.Location()))
			id := add(t, s, "倒垃圾", c.first, c.rule).ID
			hand.set(c.now)
			todo, err := s.Get(t.Context(), owner, id)
			if err != nil || !todo.Due.Equal(c.due) || s.StandingOf(todo) != c.standing {
				t.Errorf("是 %v 那次、算 %s（%v），应是 %v、%s", todo.Due, s.StandingOf(todo), err, c.due, c.standing)
			}
			done, err := s.Complete(t.Context(), owner, id)
			if err != nil {
				t.Fatal(err)
			}
			if !done.Todo.Due.Equal(c.due) {
				t.Errorf("办完的是 %v 那次，应是 %v", done.Todo.Due, c.due)
			}
			switch {
			case c.next.IsZero() && done.Next != nil:
				t.Errorf("到头了，还出来 %v", done.Next.Due)
			case !c.next.IsZero() && (done.Next == nil || !done.Next.Due.Equal(c.next)):
				t.Errorf("下一次是 %+v，应是 %v", done.Next, c.next)
			}
		})
	}
}

// 只挪了这一次期限的：挪到的那天算今天的；规则又轮到时，挪过的期限已经过去了的才换成新的那一次。哪天打勾都不再冒出当天的那一次。
func TestMissedRepeatThatWasMoved(t *testing.T) {
	for _, c := range []struct {
		name      string
		first, to Deadline
		now       time.Time
		due       Deadline
		standing  Standing
		next      Deadline
	}{
		{"挪到周三，那天", OnDate(day(2026, 12, 21)), OnDate(day(2026, 12, 23)), at(tokyo, 2026, 12, 23, 9, 0), OnDate(day(2026, 12, 23)), StandingToday, OnDate(day(2026, 12, 28))},
		{"挪到周三，过了", OnDate(day(2026, 12, 21)), OnDate(day(2026, 12, 23)), at(tokyo, 2026, 12, 24, 9, 0), OnDate(day(2026, 12, 23)), StandingOverdue, OnDate(day(2026, 12, 28))},
		{"挪到周三，又到周一", OnDate(day(2026, 12, 21)), At(at(tokyo, 2026, 12, 23, 15, 0)), at(tokyo, 2026, 12, 28, 9, 0), OnDate(day(2026, 12, 28)), StandingToday, OnDate(day(2027, 1, 4))},
		{"挪过了下个周一，那个周一：照挪的", OnDate(day(2026, 12, 21)), OnDate(day(2026, 12, 29)), at(tokyo, 2026, 12, 28, 9, 0), OnDate(day(2026, 12, 29)), StandingLater, OnDate(day(2027, 1, 4))},
		{"挪过了下个周一，周日就办完", OnDate(day(2026, 12, 21)), OnDate(day(2026, 12, 29)), at(tokyo, 2026, 12, 27, 9, 0), OnDate(day(2026, 12, 29)), StandingLater, OnDate(day(2026, 12, 28))},
		{"挪过了下个周一，挪到的那天也过了", OnDate(day(2026, 12, 21)), OnDate(day(2026, 12, 29)), at(tokyo, 2026, 12, 31, 9, 0), OnDate(day(2026, 12, 29)), StandingOverdue, OnDate(day(2027, 1, 4))},
		{"提前到周六，原来的那天", OnDate(day(2026, 12, 28)), OnDate(day(2026, 12, 26)), at(tokyo, 2026, 12, 28, 9, 0), OnDate(day(2026, 12, 26)), StandingOverdue, OnDate(day(2027, 1, 4))},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, hand := newTodos(t, at(tokyo, 2026, 12, 20, 9, 0))
			id := add(t, s, "倒垃圾", c.first, "FREQ=WEEKLY;BYDAY=MO").ID
			if _, err := s.Edit(t.Context(), owner, id, Patch{Due: &c.to}); err != nil {
				t.Fatal(err)
			}
			hand.set(c.now)
			todo, err := s.Get(t.Context(), owner, id)
			if err != nil || !todo.Due.Equal(c.due) || s.StandingOf(todo) != c.standing {
				t.Errorf("是 %v、算 %s（%v），应是 %v、%s", todo.Due, s.StandingOf(todo), err, c.due, c.standing)
			}
			if done, err := s.Complete(t.Context(), owner, id); err != nil || done.Next == nil || !done.Next.Due.Equal(c.next) {
				t.Errorf("下一次是 %+v（%v），应是 %v", done.Next, err, c.next)
			}
		})
	}
}

// 又轮到的那天打了勾：取消打勾、撤销、删了再找回，都回到打勾前的样子（那天看是今天的，之后照样往后轮）；改动记录里只有打勾，没有改期限。
func TestMissedRepeatGoesBackToHowItWas(t *testing.T) {
	for name, back := range map[string]func(t *testing.T, s *Service, id int64) error{
		"取消打勾": func(t *testing.T, s *Service, id int64) error { _, err := s.Reopen(t.Context(), owner, id); return err },
		"撤销": func(t *testing.T, s *Service, _ int64) error {
			_, err := s.UndoChange(t.Context(), owner, latest(t, s).ID)
			return err
		},
		"撤销以后删掉再找回": func(t *testing.T, s *Service, id int64) error {
			if _, err := s.UndoChange(t.Context(), owner, latest(t, s).ID); err != nil {
				return err
			}
			if _, err := s.Delete(t.Context(), owner, id); err != nil {
				return err
			}
			_, err := s.UndoChange(t.Context(), owner, latest(t, s).ID)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, hand := newTodos(t, at(tokyo, 2026, 12, 20, 9, 0))
			id := add(t, s, "倒垃圾", OnDate(day(2026, 12, 21)), "FREQ=WEEKLY;BYDAY=MO").ID
			hand.set(at(tokyo, 2026, 12, 28, 9, 0))
			before, err := s.Get(t.Context(), owner, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Complete(t.Context(), owner, id); err != nil {
				t.Fatal(err)
			}
			hand.pass(time.Minute)
			if err := back(t, s, id); err != nil {
				t.Fatal(err)
			}
			after, err := s.Get(t.Context(), owner, id)
			after.UpdatedAt = before.UpdatedAt
			if err != nil || after != before || s.StandingOf(after) != StandingToday {
				t.Errorf("回到的是 %+v（%v），打勾前是 %+v", after, err, before)
			}
			if got := titles(t, s, owner); len(got) != 1 {
				t.Errorf("没办的应是一件：%v", got)
			}
			hand.set(at(tokyo, 2027, 1, 4, 9, 0))
			if again, err := s.Get(t.Context(), owner, id); err != nil || !again.Due.Equal(OnDate(day(2027, 1, 4))) {
				t.Errorf("之后又轮到：%v %v", again.Due, err)
			}
		})
	}
}

// 又轮到的那天改它：改的是那一次。去掉重复的，留下的是今天的（不是一下子过期）；只改标题的，期限没动；什么都没改的不记。
func TestEditingMissedRepeat(t *testing.T) {
	open := func(t *testing.T) (*Service, int64) {
		s, hand := newTodos(t, at(tokyo, 2026, 12, 20, 9, 0))
		id := add(t, s, "倒垃圾", OnDate(day(2026, 12, 21)), "FREQ=WEEKLY;BYDAY=MO;COUNT=4").ID
		hand.set(at(tokyo, 2026, 12, 28, 9, 0))
		return s, id
	}
	none, title, rule, today := "", "倒厨余", "FREQ=WEEKLY;BYDAY=MO;COUNT=4", OnDate(day(2026, 12, 28))
	s, id := open(t)
	if once, err := s.Edit(t.Context(), owner, id, Patch{Rule: &none}); err != nil || !once.Due.Equal(today) || once.Repeats() {
		t.Errorf("不再重复：%+v %v", once, err)
	}
	s, id = open(t)
	created := latest(t, s).ID
	same := "倒垃圾"
	for _, patch := range []Patch{{Title: &same}, {Due: &today, Rule: &rule}} {
		if _, err := s.Edit(t.Context(), owner, id, patch); err != nil || latest(t, s).ID != created {
			t.Errorf("原样又交了一遍也记了一次改动：%+v %v", latest(t, s), err)
		}
	}
	if renamed, err := s.Edit(t.Context(), owner, id, Patch{Title: &title}); err != nil || !renamed.Due.Equal(today) {
		t.Errorf("只改标题：%+v %v", renamed, err)
	}
	if again, err := s.UndoChange(t.Context(), owner, latest(t, s).ID); err != nil || again.Status.State != changes.StateUndone {
		t.Errorf("撤得回来：%v %v", again.Status, err)
	}
	thursday := OnDate(day(2026, 12, 31))
	if _, err := s.Edit(t.Context(), owner, id, Patch{Due: &thursday}); err != nil {
		t.Fatal(err)
	}
	if done, err := s.Complete(t.Context(), owner, id); err != nil || done.Next == nil || !done.Next.Due.Equal(OnDate(day(2027, 1, 4))) {
		t.Errorf("把今天这次挪到周四、办完以后是下周一：%+v %v", done.Next, err)
	}
}

// 催、情况说明、手机上接下来几次：又轮到的那天照今天的算，没轮到的日子不催；打一次勾，当天不再催。
func TestMissedRepeatIsNaggedWhenItComesRound(t *testing.T) {
	s, hand := newTodos(t, at(tokyo, 2026, 12, 20, 9, 0))
	ctx := t.Context()
	id := add(t, s, "倒垃圾", OnDate(day(2026, 12, 21)), "FREQ=WEEKLY;BYDAY=MO").ID
	hand.set(at(tokyo, 2026, 12, 21, 21, 0))
	nags, err := s.UpcomingNags(ctx, owner, at(tokyo, 2027, 1, 4, 23, 0), "zh")
	if err != nil {
		t.Fatal(err)
	}
	said := map[time.Time]string{}
	for d := 22; d <= 22+13; d++ {
		for _, hour := range []int{9, 20} {
			hand.set(at(tokyo, 2026, 12, d, hour, 0))
			if people := due(t, s); len(people) > 0 {
				line, err := s.NagLine(ctx, reminders.Nag{Person: owner, At: hand.now()})
				if err != nil {
					t.Fatal(err)
				}
				said[hand.now().UTC()] = line.Text
			}
		}
	}
	want := map[time.Time]string{
		at(tokyo, 2026, 12, 28, 9, 0).UTC(): "今天要办一件事：倒垃圾。", at(tokyo, 2026, 12, 28, 20, 0).UTC(): "倒垃圾，今天到期，还没办。",
		at(tokyo, 2027, 1, 4, 9, 0).UTC(): "今天要办一件事：倒垃圾。", at(tokyo, 2027, 1, 4, 20, 0).UTC(): "倒垃圾，今天到期，还没办。"}
	if len(said) != len(want) {
		t.Errorf("家里说了 %v", said)
	}
	for when, text := range want {
		if said[when] != text {
			t.Errorf("%v 说的是 %q，应是 %q", when.In(tokyo), said[when], text)
		}
		if !slices.ContainsFunc(nags, func(nag UpcomingNag) bool { return nag.At.Equal(when) && nag.Text == text }) {
			t.Errorf("手机上没有 %v 的 %q：%+v", when.In(tokyo), text, nags)
		}
	}
	if len(nags) != len(want) {
		t.Errorf("手机上多了：%+v", nags)
	}
	brief := func(want string) {
		t.Helper()
		if got := s.Brief(owner); len(got.Lines) != 1 || !strings.Contains(got.Lines[0], want) {
			t.Errorf("情况说明 %v，应有 %q", got.Lines, want)
		}
	}
	hand.set(at(tokyo, 2026, 12, 24, 9, 0))
	brief("过期没办 1 件：#1 倒垃圾（12月21日）")
	hand.set(at(tokyo, 2026, 12, 28, 9, 30))
	brief("今天到期 1 件：#1 倒垃圾。")
	if _, err := s.Complete(ctx, owner, id); err != nil {
		t.Fatal(err)
	}
	hand.set(at(tokyo, 2026, 12, 28, 20, 0))
	if people := due(t, s); len(people) != 0 {
		t.Errorf("早上打了勾，晚上还催 %v", people)
	}
}

// 删掉的下一次：取消打勾、再打勾又出了一条以后，删掉的那条就找不回来了（不然两条一样的各出各的）；先找回来、再打勾的，下一次就是它。
func TestOnlyOneNextOccurrence(t *testing.T) {
	open := func(t *testing.T) (*Service, *clock, int64, string) {
		s, hand := newTodos(t, at(tokyo, 2026, 12, 21, 9, 0))
		id := add(t, s, "倒垃圾", OnDate(day(2026, 12, 21)), "FREQ=WEEKLY").ID
		done, err := s.Complete(t.Context(), owner, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Delete(t.Context(), owner, done.Next.ID); err != nil {
			t.Fatal(err)
		}
		deleted := latest(t, s).ID
		if _, err := s.Reopen(t.Context(), owner, id); err != nil {
			t.Fatal(err)
		}
		return s, hand, id, deleted
	}
	t.Run("再打勾以后找不回来", func(t *testing.T) {
		s, _, id, deleted := open(t)
		again, err := s.Complete(t.Context(), owner, id)
		if err != nil || again.Next == nil {
			t.Fatalf("再打勾：%+v %v", again, err)
		}
		if _, err := s.UndoChange(t.Context(), owner, deleted); !errors.Is(err, changes.ErrChanged) {
			t.Errorf("又找回来了：%v", err)
		}
		if change, err := s.Change(t.Context(), owner, deleted); err != nil || change.Status.CanUndo || !errors.Is(change.Status.Reason, changes.ErrChanged) {
			t.Errorf("卡片上还能点找回：%+v %v", change.Status, err)
		}
		if got := titles(t, s, owner); len(got) != 1 {
			t.Errorf("没办的：%v", got)
		}
		if _, err := s.Delete(t.Context(), owner, again.Next.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UndoChange(t.Context(), owner, deleted); err != nil { // 另一条也没了，又能找回了
			t.Errorf("另一条删了以后：%v", err)
		}
	})
	t.Run("先找回来再打勾", func(t *testing.T) {
		s, hand, id, deleted := open(t)
		if _, err := s.UndoChange(t.Context(), owner, deleted); err != nil {
			t.Fatal(err)
		}
		again, err := s.Complete(t.Context(), owner, id)
		if err != nil || again.Next == nil || again.Next.ID != id+1 || !again.Next.Due.Equal(OnDate(day(2026, 12, 28))) {
			t.Fatalf("下一次就是找回来的那条：%+v %v", again.Next, err)
		}
		if got := titles(t, s, owner); len(got) != 1 {
			t.Errorf("没办的：%v", got)
		}
		if _, err := s.Reopen(t.Context(), owner, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UndoChange(t.Context(), owner, latest(t, s).ID); err != nil { // 撤销取消打勾：两条都回来
			t.Fatal(err)
		}
		hand.set(at(tokyo, 2026, 12, 28, 9, 0))
		if _, err := s.Complete(t.Context(), owner, id+1); err != nil {
			t.Errorf("找回来的照样能打勾：%v", err)
		}
	})
	t.Run("找回来的已经办完了：下一次是再往后的那条", func(t *testing.T) {
		s, _, id, deleted := open(t)
		if _, err := s.UndoChange(t.Context(), owner, deleted); err != nil {
			t.Fatal(err)
		}
		later, err := s.Complete(t.Context(), owner, id+1)
		if err != nil {
			t.Fatal(err)
		}
		if again, err := s.Complete(t.Context(), owner, id); err != nil || again.Next == nil || again.Next.ID != later.Next.ID {
			t.Errorf("下一次：%+v %v", again.Next, err)
		}
	})
}

// 下一次没动过的才能取消打勾：办完的那件改了标题、备注不影响；下一次改过又改回去、打勾撤销了又找回来的，和刚出来时一样，也不影响。
func TestReopenLooksOnlyAtTheNextOccurrence(t *testing.T) {
	title, original := "倒厨余", "倒垃圾"
	for _, c := range []struct {
		name string
		do   func(s *Service, id, next int64, tick string) error
		can  bool
	}{
		{"办完的那件改了标题", func(s *Service, id, _ int64, _ string) error {
			_, err := s.Edit(context.Background(), owner, id, Patch{Title: &title, ByOwner: true})
			return err
		}, true},
		{"两件都改成一样的标题", func(s *Service, id, next int64, _ string) error {
			_, err := s.Edit(context.Background(), owner, id, Patch{Title: &title})
			_, errNext := s.Edit(context.Background(), owner, next, Patch{Title: &title})
			return errors.Join(err, errNext)
		}, false},
		{"下一次改过又改回去", func(s *Service, _, next int64, _ string) error {
			_, err := s.Edit(context.Background(), owner, next, Patch{Title: &title})
			_, errBack := s.Edit(context.Background(), owner, next, Patch{Title: &original})
			return errors.Join(err, errBack)
		}, true},
		{"撤销打勾又找回来", func(s *Service, _, _ int64, tick string) error {
			_, err := s.UndoChange(context.Background(), owner, tick)
			_, errRedo := s.RedoChange(context.Background(), owner, tick)
			return errors.Join(err, errRedo)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, hand := newTodos(t, at(tokyo, 2026, 12, 21, 9, 0))
			id := add(t, s, original, OnDate(day(2026, 12, 21)), "FREQ=WEEKLY").ID
			done, err := s.Complete(t.Context(), owner, id)
			if err != nil {
				t.Fatal(err)
			}
			hand.pass(time.Minute)
			if err := c.do(s, id, done.Next.ID, latest(t, s).ID); err != nil {
				t.Fatal(err)
			}
			hand.set(at(tokyo, 2026, 12, 28, 9, 0)) // 下一次也轮到了：只是到了日子，不算动过
			todo, err := s.Get(t.Context(), owner, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CheckReopen(t.Context(), todo); c.can != (err == nil) || !c.can && !errors.Is(err, ErrNextMoved) {
				t.Errorf("那个勾能不能点：%v", err)
			}
			if _, err := s.Reopen(t.Context(), owner, id); c.can != (err == nil) || !c.can && !errors.Is(err, ErrNextMoved) {
				t.Errorf("取消打勾：%v", err)
			}
		})
	}
}
