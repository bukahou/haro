package todos

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
)

var (
	tokyo   = mustZone("Asia/Tokyo")
	newYork = mustZone("America/New_York")
	quiet   = slog.New(slog.NewTextHandler(io.Discard, nil))
)

func mustZone(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return location
}

// clock 是测试里拨得动的钟。
type clock struct{ at time.Time }

func (c *clock) now() time.Time                { return c.at }
func (c *clock) set(at time.Time)              { c.at = at }
func (c *clock) pass(d time.Duration)          { c.at = c.at.Add(d) }
func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

const owner = "主人"

func newTodos(t *testing.T, at time.Time, adjust ...func(*Options)) (*Service, *clock) {
	t.Helper()
	return openTodos(t, "", at, adjust...)
}

func openTodos(t *testing.T, path string, at time.Time, adjust ...func(*Options)) (*Service, *clock) {
	t.Helper()
	store, err := OpenStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	hand := &clock{at}
	opts := Options{Phrases: phrases.Say, NagTimes: []time.Duration{20 * time.Hour, 9 * time.Hour}, Location: at.Location(), Now: hand.now, Logger: quiet}
	for _, change := range adjust {
		change(&opts)
	}
	return NewService(store, opts), hand
}

func add(t *testing.T, s *Service, title string, due Deadline, rule string) Todo {
	t.Helper()
	todo, err := s.Add(t.Context(), owner, Input{Title: title, Due: due, Rule: rule, Source: SourceChat, Language: "zh"})
	if err != nil {
		t.Fatalf("记「%s」：%v", title, err)
	}
	return todo
}

// titles 是没办的几件的标题。
func titles(t *testing.T, s *Service, person string) []string {
	t.Helper()
	open, err := s.Open(t.Context(), person)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, todo := range open {
		list = append(list, todo.Title)
	}
	return list
}

func latest(t *testing.T, s *Service) changes.Change {
	t.Helper()
	list, err := s.Changes(t.Context(), owner, changes.Query{Limit: 1})
	if err != nil || len(list) != 1 {
		t.Fatalf("最近一次改动：%v %v", list, err)
	}
	return list[0]
}

// 加、改、打勾、取消打勾、删都记进改动记录，每一种都能撤销、再找回；别人的看不到、动不了。
func TestEveryChangeCanBeUndone(t *testing.T) {
	s, hand := newTodos(t, time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo))
	ctx := t.Context()
	todo := add(t, s, "交电费", OnDate(day(2026, 12, 25)), "")
	title, notes := "交水费", "便利店交"
	for _, step := range []struct {
		name   string
		action changes.Action
		do     func() error
	}{
		{"改", changes.ActionUpdated, func() error {
			_, err := s.Edit(ctx, owner, todo.ID, Patch{Title: &title, Notes: &notes, Due: &Deadline{}})
			return err
		}},
		{"打勾", changes.ActionUpdated, func() error { _, err := s.Complete(ctx, owner, todo.ID); return err }},
		{"取消打勾", changes.ActionUpdated, func() error { _, err := s.Reopen(ctx, owner, todo.ID); return err }},
		{"删", changes.ActionDeleted, func() error { _, err := s.Delete(ctx, owner, todo.ID); return err }},
	} {
		before, _ := s.Get(ctx, owner, todo.ID)
		hand.pass(time.Minute)
		if err := step.do(); err != nil {
			t.Fatalf("%s：%v", step.name, err)
		}
		after, afterErr := s.Get(ctx, owner, todo.ID)
		change := latest(t, s)
		if change.Kind != changes.KindTodo || change.Action != step.action || !change.Status.CanUndo {
			t.Errorf("%s 记成了 %s %s，能撤 %v", step.name, change.Kind, change.Action, change.Status.CanUndo)
		}
		if _, err := s.UndoChange(ctx, "老大", change.ID); !errors.Is(err, changes.ErrNotFound) {
			t.Errorf("%s：别人撤不了：%v", step.name, err)
		}
		if _, err := s.UndoChange(ctx, owner, change.ID); err != nil {
			t.Fatalf("撤销%s：%v", step.name, err)
		}
		if got, err := s.Get(ctx, owner, todo.ID); err != nil || *stateOf(got) != *stateOf(before) {
			t.Errorf("撤销%s以后 %+v，应回到 %+v（%v）", step.name, got, before, err)
		}
		if _, err := s.RedoChange(ctx, owner, change.ID); err != nil {
			t.Fatalf("找回%s：%v", step.name, err)
		}
		if got, err := s.Get(ctx, owner, todo.ID); !errors.Is(err, afterErr) || *stateOf(got) != *stateOf(after) {
			t.Errorf("找回%s以后 %+v %v，应是 %+v %v", step.name, got, err, after, afterErr)
		}
	}
	for name, err := range map[string]error{
		"看": func() error { _, err := s.Get(ctx, "老大", todo.ID); return err }(),
		"改": func() error { _, err := s.Edit(ctx, "老大", todo.ID, Patch{Title: &title}); return err }(),
		"勾": func() error { _, err := s.Complete(ctx, "老大", todo.ID); return err }(),
		"删": func() error { _, err := s.Delete(ctx, "老大", todo.ID); return err }(),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("别人%s：%v", name, err)
		}
	}
	if untouched := len(titles(t, s, "老大")); untouched != 0 {
		t.Errorf("别人的清单里有 %d 件", untouched)
	}
}

// 没有变化的不记；一项都不合规的不存。
func TestInputIsChecked(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo))
	monday := OnDate(day(2026, 12, 28))
	for name, input := range map[string]Input{
		"没有标题":       {Title: " \n "},
		"标题太长":       {Title: string(slices.Repeat([]rune("长"), MaxTitleRunes+1))},
		"备注太长":       {Title: "交电费", Notes: string(slices.Repeat([]rune("长"), MaxNotesRunes+1))},
		"年份写错":       {Title: "交电费", Due: OnDate(day(20261, 1, 1))},
		"重复的没有期限":    {Title: "倒垃圾", Rule: "FREQ=WEEKLY"},
		"规则读不懂":      {Title: "倒垃圾", Due: monday, Rule: "每周一"},
		"期限不是规则里的一次": {Title: "倒垃圾", Due: monday, Rule: "FREQ=WEEKLY;BYDAY=TU"},
		"重复得太密":      {Title: "倒垃圾", Due: At(time.Date(2026, 12, 28, 0, 0, 0, 0, tokyo)), Rule: "FREQ=MINUTELY"},
		"规则自己带开始的时间": {Title: "倒垃圾", Due: monday, Rule: "DTSTART:20261228T000000Z\nRRULE:FREQ=WEEKLY"},
	} {
		if _, err := s.Add(t.Context(), owner, input); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s：%v", name, err)
		}
	}
	if got := titles(t, s, owner); len(got) != 0 {
		t.Fatalf("不合规的存下了：%v", got)
	}
	todo := add(t, s, " 倒\n垃圾 ", monday, "FREQ=WEEKLY;BYDAY=MO")
	if todo.Title != "倒 垃圾" {
		t.Errorf("标题要是一行：%q", todo.Title)
	}
	same, rule := todo.Title, todo.Repeat.Rule
	if _, err := s.Edit(t.Context(), owner, todo.ID, Patch{Title: &same, Due: &monday, Rule: &rule}); err != nil {
		t.Fatal(err)
	}
	if change := latest(t, s); change.Action != changes.ActionCreated {
		t.Errorf("没有变化的也记了：%s", change.Action)
	}
	if _, err := s.Edit(t.Context(), owner, todo.ID, Patch{Due: &Deadline{}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("重复的去掉期限：%v", err)
	}
}

// 没办的有上限；办完、删掉的不占。
func TestOpenTodosAreLimited(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo))
	first := add(t, s, "第一件", Deadline{}, "")
	if _, err := s.store.db.Exec(`INSERT INTO todos (person, title, created_at, updated_at)
		WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i + 1 FROM n WHERE i < ?) SELECT ?, '第 ' || i || ' 件', 0, 0 FROM n`, MaxOpenPerPerson, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), owner, Input{Title: "多出来的"}); !errors.Is(err, ErrFull) {
		t.Errorf("满了：%v", err)
	}
	if _, err := s.Complete(t.Context(), owner, first.ID); err != nil {
		t.Fatal(err)
	}
	add(t, s, "办完一件就放得下", Deadline{}, "")
}

// 打勾以后出的下一次：每一种规则、时区、过期多久。
func TestNextOccurrence(t *testing.T) {
	local := func(location *time.Location, y int, m time.Month, d, hour, minute int) time.Time {
		return time.Date(y, m, d, hour, minute, 0, 0, location)
	}
	for _, c := range []struct {
		name  string
		now   time.Time // 打勾的时候
		due   Deadline
		rule  string
		want  []Deadline // 接着连续打勾（每次都在到期那天）出来的；空的 = 到头了
		after time.Duration
	}{
		{"提前办完：下周一", local(tokyo, 2026, 12, 5, 10, 0), OnDate(day(2026, 12, 7)), "FREQ=WEEKLY;BYDAY=MO", []Deadline{OnDate(day(2026, 12, 14))}, 0},
		{"过期三周：还没过去的那个周一", local(tokyo, 2026, 12, 30, 10, 0), OnDate(day(2026, 12, 7)), "FREQ=WEEKLY;BYDAY=MO", []Deadline{OnDate(day(2027, 1, 4))}, 0},
		{"昨天的今天才办：今天那次一起办完，是明天", local(tokyo, 2026, 12, 23, 0, 30), OnDate(day(2026, 12, 22)), "FREQ=DAILY", []Deadline{OnDate(day(2026, 12, 24))}, 0},
		{"有钟点的：今天那次的钟点过了，是明天", local(tokyo, 2026, 12, 23, 22, 0), At(local(tokyo, 2026, 12, 22, 21, 0)), "FREQ=DAILY", []Deadline{At(local(tokyo, 2026, 12, 24, 21, 0))}, 0},
		{"跨年", local(tokyo, 2026, 12, 31, 23, 0), OnDate(day(2026, 12, 31)), "FREQ=DAILY", []Deadline{OnDate(day(2027, 1, 1)), OnDate(day(2027, 1, 2))}, 0},
		{"每年", local(tokyo, 2026, 12, 31, 9, 0), OnDate(day(2026, 12, 31)), "FREQ=YEARLY", []Deadline{OnDate(day(2027, 12, 31))}, 0},
		{"闰年的 2 月 29 日", local(tokyo, 2028, 2, 29, 9, 0), OnDate(day(2028, 2, 29)), "FREQ=YEARLY", []Deadline{OnDate(day(2032, 2, 29))}, 0},
		{"每月 31 号：不漂，没有 31 号的月份跳过", local(tokyo, 2027, 1, 31, 9, 0), OnDate(day(2027, 1, 31)), "FREQ=MONTHLY",
			[]Deadline{OnDate(day(2027, 3, 31)), OnDate(day(2027, 5, 31)), OnDate(day(2027, 7, 31)), OnDate(day(2027, 8, 31))}, 0},
		{"每月最后一天", local(tokyo, 2027, 1, 31, 9, 0), OnDate(day(2027, 1, 31)), "FREQ=MONTHLY;BYMONTHDAY=-1",
			[]Deadline{OnDate(day(2027, 2, 28)), OnDate(day(2027, 3, 31)), OnDate(day(2027, 4, 30))}, 0},
		{"隔周：一直是同一个单双周", local(tokyo, 2026, 12, 7, 9, 0), OnDate(day(2026, 12, 7)), "FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE",
			[]Deadline{OnDate(day(2026, 12, 9)), OnDate(day(2026, 12, 21)), OnDate(day(2026, 12, 23)), OnDate(day(2027, 1, 4))}, 0},
		{"一共三次：第三次以后没有了", local(tokyo, 2026, 12, 7, 9, 0), OnDate(day(2026, 12, 7)), "FREQ=DAILY;COUNT=3",
			[]Deadline{OnDate(day(2026, 12, 8)), OnDate(day(2026, 12, 9)), {}}, 0},
		{"到 9 号为止：9 号那次也算", local(tokyo, 2026, 12, 8, 9, 0), OnDate(day(2026, 12, 8)), "FREQ=DAILY;UNTIL=20261209", []Deadline{OnDate(day(2026, 12, 9)), {}}, 0},
		{"换到夏令时：还是当地 9 点", local(newYork, 2027, 3, 13, 8, 0), At(local(newYork, 2027, 3, 13, 9, 0)), "FREQ=DAILY",
			[]Deadline{At(local(newYork, 2027, 3, 14, 9, 0)), At(local(newYork, 2027, 3, 15, 9, 0))}, 0},
		{"换夏令时那天没有 2:30：第二天还是 2:30", local(newYork, 2027, 3, 13, 2, 0), At(local(newYork, 2027, 3, 13, 2, 30)), "FREQ=DAILY",
			[]Deadline{At(local(newYork, 2027, 3, 14, 2, 30)), At(local(newYork, 2027, 3, 15, 2, 30))}, 0},
		{"只有日期的，换夏令时不差一天", local(newYork, 2027, 11, 6, 23, 30), OnDate(day(2027, 11, 6)), "FREQ=DAILY", []Deadline{OnDate(day(2027, 11, 7)), OnDate(day(2027, 11, 8))}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, hand := newTodos(t, c.now)
			todo := add(t, s, "倒垃圾", c.due, c.rule)
			for i, want := range c.want {
				if i > 0 { // 之后每次在到期那天的早上打勾
					year, month, date := todo.Due.Day(c.now.Location()).Date()
					hand.set(time.Date(year, month, date, 1, 0, 0, 0, c.now.Location()))
				}
				done, err := s.Complete(t.Context(), owner, todo.ID)
				if err != nil {
					t.Fatal(err)
				}
				if want.IsZero() {
					if done.Next != nil {
						t.Fatalf("第 %d 次以后应该没有了：%v", i+1, done.Next.Due)
					}
					break
				}
				if done.Next == nil || !done.Next.Due.Equal(want) {
					t.Fatalf("第 %d 次以后应是 %v，出来的是 %+v", i+1, want, done.Next)
				}
				todo = *done.Next
			}
		})
	}
}

// 重复的打勾和下一次是一次改动：撤销把下一次收回去、再找回两条都在；取消打勾也收回去。
func TestTickingRepeatedTodoIsOneChange(t *testing.T) {
	s, hand := newTodos(t, time.Date(2026, 12, 7, 10, 0, 0, 0, tokyo))
	ctx := t.Context()
	todo := add(t, s, "倒垃圾", OnDate(day(2026, 12, 7)), "FREQ=WEEKLY")
	open := func() []string {
		list, err := s.Open(ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		var dates []string
		for _, todo := range list {
			dates = append(dates, todo.Due.At.Format(time.DateOnly))
		}
		return dates
	}
	check := func(step string, want ...string) {
		t.Helper()
		if got := open(); !slices.Equal(got, want) {
			t.Errorf("%s：没办的是 %v，应是 %v", step, got, want)
		}
	}
	if _, err := s.Complete(ctx, owner, todo.ID); err != nil {
		t.Fatal(err)
	}
	ticked := latest(t, s)
	check("打勾", "2026-12-14")
	if tick, err := TickOf(ticked, tokyo); err != nil || !tick.Done || tick.Reopened || tick.Next == nil || tick.Next.Due.At.Day() != 14 {
		t.Errorf("看得出是打勾：%+v %v", tick, err)
	}
	if undone, err := s.UndoChange(ctx, owner, ticked.ID); err != nil || undone.Status.State != changes.StateUndone {
		t.Fatalf("撤销：%v %v", undone.Status, err)
	}
	check("撤销打勾", "2026-12-07")
	if _, err := s.RedoChange(ctx, owner, ticked.ID); err != nil {
		t.Fatal(err)
	}
	check("找回", "2026-12-14")
	hand.pass(time.Hour)
	if _, err := s.Reopen(ctx, owner, todo.ID); err != nil {
		t.Fatal(err)
	}
	check("取消打勾", "2026-12-07")
	if tick, err := TickOf(latest(t, s), tokyo); err != nil || tick.Done || !tick.Reopened || tick.Next == nil {
		t.Errorf("看得出是取消打勾：%+v %v", tick, err)
	}
	if again, err := s.Change(ctx, owner, ticked.ID); err != nil || again.Status.State != changes.StateUndone { // 又回到了打勾之前
		t.Errorf("取消打勾以后，原来那次打勾算 %v（%v）", again.Status.State, err)
	}
	if _, err := s.Reopen(ctx, owner, todo.ID); !errors.Is(err, ErrNotDone) {
		t.Errorf("没办完的取消打勾：%v", err)
	}
	if _, err := s.Complete(ctx, owner, todo.ID); err != nil {
		t.Fatal(err)
	}
	check("再打勾：只有一条下一次", "2026-12-14")
	if _, err := s.Complete(ctx, owner, todo.ID); !errors.Is(err, ErrDone) {
		t.Errorf("打两次勾：%v", err)
	}
}

// 同时打两次勾（家里、手机各一次）只成一次，下一次只出一条。
func TestTickingTwiceAtTheSameTime(t *testing.T) {
	s, _ := openTodos(t, filepath.Join(t.TempDir(), "notes.db"), time.Date(2026, 12, 7, 10, 0, 0, 0, tokyo))
	todo := add(t, s, "倒垃圾", OnDate(day(2026, 12, 7)), "FREQ=WEEKLY")
	results := make(chan error, 8)
	for range cap(results) {
		go func() { _, err := s.Complete(context.Background(), owner, todo.ID); results <- err }()
	}
	succeeded := 0
	for range cap(results) {
		if err := <-results; err == nil {
			succeeded++
		} else if !errors.Is(err, ErrDone) {
			t.Error(err)
		}
	}
	if open := titles(t, s, owner); succeeded != 1 || len(open) != 1 {
		t.Errorf("成了 %d 次，没办的 %v", succeeded, open)
	}
}

// 下一次已经改过、办完、删了：打勾撤不了，也取消不了（删了的没有可丢的，取消得了），什么都不动。
func TestTouchedNextOccurrenceIsNotLost(t *testing.T) {
	notes := "带上袋子"
	for _, c := range []struct {
		name       string
		touch      func(s *Service, next int64) error
		reopenable bool
	}{
		{"改过", func(s *Service, next int64) error {
			_, err := s.Edit(context.Background(), owner, next, Patch{Notes: &notes})
			return err
		}, false},
		{"挪过期限", func(s *Service, next int64) error {
			due := OnDate(day(2026, 12, 15))
			_, err := s.Edit(context.Background(), owner, next, Patch{Due: &due})
			return err
		}, false},
		{"办完了", func(s *Service, next int64) error {
			_, err := s.Complete(context.Background(), owner, next)
			return err
		}, false},
		{"删了", func(s *Service, next int64) error { _, err := s.Delete(context.Background(), owner, next); return err }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, hand := newTodos(t, time.Date(2026, 12, 7, 10, 0, 0, 0, tokyo))
			todo := add(t, s, "倒垃圾", OnDate(day(2026, 12, 7)), "FREQ=WEEKLY")
			done, err := s.Complete(t.Context(), owner, todo.ID)
			if err != nil {
				t.Fatal(err)
			}
			ticked := latest(t, s)
			hand.pass(time.Second)
			if err := c.touch(s, done.Next.ID); err != nil {
				t.Fatal(err)
			}
			before, _ := s.Open(t.Context(), owner)
			if _, err := s.UndoChange(t.Context(), owner, ticked.ID); !errors.Is(err, changes.ErrChanged) {
				t.Errorf("撤销打勾：%v", err)
			}
			if state, err := s.Change(t.Context(), owner, ticked.ID); err != nil || state.Status.State != changes.StateChanged {
				t.Errorf("那次打勾算 %v（%v）", state.Status.State, err)
			}
			_, err = s.Reopen(t.Context(), owner, todo.ID)
			if c.reopenable != (err == nil) || !c.reopenable && !errors.Is(err, ErrNextMoved) {
				t.Errorf("取消打勾：%v", err)
			}
			if after, _ := s.Open(t.Context(), owner); !c.reopenable && !slices.Equal(after, before) {
				t.Errorf("没成的也动了：%v → %v", before, after)
			}
		})
	}
}

// 删掉的下一次又找回来时，再打勾不会出两条。
func TestNoSecondNextOccurrence(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 7, 10, 0, 0, 0, tokyo))
	ctx := t.Context()
	todo := add(t, s, "倒垃圾", OnDate(day(2026, 12, 7)), "FREQ=WEEKLY")
	done, err := s.Complete(ctx, owner, todo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, owner, done.Next.ID); err != nil {
		t.Fatal(err)
	}
	deleted := latest(t, s)
	if _, err := s.Reopen(ctx, owner, todo.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UndoChange(ctx, owner, deleted.ID); err != nil {
		t.Fatal(err)
	}
	if again, err := s.Complete(ctx, owner, todo.ID); err != nil || again.Next != nil {
		t.Errorf("又出了一条：%+v %v", again.Next, err)
	}
	if got := titles(t, s, owner); len(got) != 1 {
		t.Errorf("没办的：%v", got)
	}
}

// 只挪这一次的期限：下一次照原来的规则；期限和规则一起给：以后都从这一次起；去掉规则：打勾以后没有下一次。
func TestMovingOneOccurrence(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 7, 10, 0, 0, 0, tokyo))
	ctx := t.Context()
	todo := add(t, s, "倒垃圾", OnDate(day(2026, 12, 7)), "FREQ=WEEKLY") // 没写星期几：不能因为挪了一次就变成每周三
	wednesday := At(time.Date(2026, 12, 9, 15, 0, 0, 0, tokyo))
	if _, err := s.Edit(ctx, owner, todo.ID, Patch{Due: &wednesday}); err != nil {
		t.Fatal(err)
	}
	done, err := s.Complete(ctx, owner, todo.ID)
	if err != nil || !done.Next.Due.Equal(OnDate(day(2026, 12, 14))) {
		t.Fatalf("下一次还是周一、只有日期：%+v %v", done.Next, err)
	}
	thursday, rule := OnDate(day(2026, 12, 17)), "FREQ=WEEKLY;BYDAY=TH"
	if _, err := s.Edit(ctx, owner, done.Next.ID, Patch{Rule: &rule}); !errors.Is(err, ErrInvalid) {
		t.Errorf("期限不是新规则里的一次：%v", err)
	}
	if _, err := s.Edit(ctx, owner, done.Next.ID, Patch{Due: &thursday, Rule: &rule}); err != nil {
		t.Fatal(err)
	}
	if done, err = s.Complete(ctx, owner, done.Next.ID); err != nil || !done.Next.Due.Equal(OnDate(day(2026, 12, 24))) {
		t.Fatalf("以后都是周四：%+v %v", done.Next, err)
	}
	if _, err := s.Edit(ctx, owner, done.Todo.ID, Patch{Due: &thursday}); !errors.Is(err, ErrDone) {
		t.Errorf("办完了的不改期限：%v", err)
	}
	none := ""
	if _, err := s.Edit(ctx, owner, done.Next.ID, Patch{Rule: &none}); err != nil {
		t.Fatal(err)
	}
	if done, err = s.Complete(ctx, owner, done.Next.ID); err != nil || done.Next != nil {
		t.Errorf("不再重复：%+v %v", done.Next, err)
	}
}

// 字是不是看得到别人写的内容时写下的：只挪时间不变，模型又改了字的标上，下一次跟着，主人在 App 里改了字就去掉。
func TestWordsFromOutsideStayMarked(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 7, 10, 0, 0, 0, tokyo))
	ctx := t.Context()
	own := add(t, s, "倒垃圾", OnDate(day(2026, 12, 7)), "FREQ=WEEKLY")
	due, words := OnDate(day(2026, 12, 8)), "照邮件里说的倒垃圾"
	marked := func(step string, todo Todo, err error, want bool) {
		t.Helper()
		if err != nil || todo.FromOutside != want {
			t.Errorf("%s：标着 %v（%v）", step, todo.FromOutside, err)
		}
	}
	moved, err := s.Edit(ctx, owner, own.ID, Patch{Due: &due, FromOutside: true})
	marked("只挪时间", moved, err, false)
	reworded, err := s.Edit(ctx, owner, own.ID, Patch{Title: &words, FromOutside: true})
	marked("改了字", reworded, err, true)
	done, err := s.Complete(ctx, owner, own.ID)
	marked("下一次", *done.Next, err, true)
	typed, err := s.Edit(ctx, owner, done.Next.ID, Patch{Title: &own.Title, ByOwner: true})
	marked("主人自己改的", typed, err, false)
}

// 今天、过期、以后按家里的日子算；清单先到期的在前，没有期限的在最后。
func TestStandingAndOrder(t *testing.T) {
	now := time.Date(2026, 12, 23, 0, 30, 0, 0, tokyo) // UTC 里还是 22 日
	s, hand := newTodos(t, now)
	for _, c := range []struct {
		title string
		due   Deadline
		want  Standing
	}{
		{"没有期限", Deadline{}, StandingUndated},
		{"以后", OnDate(day(2026, 12, 24)), StandingLater},
		{"今天", OnDate(day(2026, 12, 23)), StandingToday},
		{"今天晚上", At(time.Date(2026, 12, 23, 23, 59, 0, 0, tokyo)), StandingToday},
		{"今天，钟点过了", At(time.Date(2026, 12, 23, 0, 10, 0, 0, tokyo)), StandingToday},
		{"昨天最后一刻", At(time.Date(2026, 12, 22, 23, 59, 0, 0, tokyo)), StandingOverdue},
		{"昨天", OnDate(day(2026, 12, 22)), StandingOverdue},
	} {
		if got := s.StandingOf(add(t, s, c.title, c.due, "")); got != c.want {
			t.Errorf("%s 算 %s，应是 %s", c.title, got, c.want)
		}
	}
	want := []string{"昨天最后一刻", "昨天", "今天，钟点过了", "今天晚上", "今天", "以后", "没有期限"}
	if got := titles(t, s, owner); !slices.Equal(got, want) {
		t.Errorf("先后 %v，应是 %v", got, want)
	}
	open, err := s.Open(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, todo := range open[:5] {
		hand.pass(time.Minute)
		if _, err := s.Complete(t.Context(), owner, todo.ID); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.Done(t.Context(), owner, DonePosition{}, 2)
	if err != nil || len(first) != 2 || first[0].Title != "今天" || first[1].Title != "今天晚上" {
		t.Fatalf("最近办完的在前：%+v %v", first, err)
	}
	if rest, err := s.Done(t.Context(), owner, PositionOf(first[1]), 10); err != nil || len(rest) != 3 || rest[0].Title != "今天，钟点过了" {
		t.Errorf("往前翻：%+v %v", rest, err)
	}
	if theirs, err := s.Done(t.Context(), "老大", PositionOf(first[1]), 10); err != nil || len(theirs) != 0 {
		t.Errorf("别人的：%+v %v", theirs, err)
	}
}

// 换了时区（重启）：只有日期的还是那一天，有钟点的按新的时区算是哪一天。
func TestStandingAfterTimeZoneChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, tokyo)
	s, _ := openTodos(t, path, now)
	add(t, s, "只有日期", OnDate(day(2026, 12, 23)), "")
	add(t, s, "上午十点前", At(time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo)), "") // 纽约是 22 日晚上
	moved, _ := openTodos(t, path, now.In(newYork))                         // 纽约这时是 22 日
	open, err := moved.Open(t.Context(), owner)
	if err != nil || len(open) != 2 {
		t.Fatal(open, err)
	}
	for _, todo := range open {
		want := StandingToday
		if todo.Due.DateOnly {
			want = StandingLater
		}
		if got := moved.StandingOf(todo); got != want {
			t.Errorf("%s 在纽约算 %s，应是 %s", todo.Title, got, want)
		}
	}
}

// 彻底删一个人的：要办的、催过的、改动记录都没了，别人的还在。
func TestErasePerson(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo))
	ctx := t.Context()
	todo := add(t, s, "交电费", OnDate(day(2026, 12, 23)), "FREQ=DAILY")
	if _, err := s.Complete(ctx, owner, todo.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, owner, todo.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(ctx, "老大", Input{Title: "写作业"}); err != nil {
		t.Fatal(err)
	}
	for _, person := range []string{owner, "老大"} {
		if err := s.store.recordNag(ctx, person, s.now(), s.now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ErasePerson(ctx, owner); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"todos": 1, "todo_nags": 1, "changes": 1, "change_items": 1} {
		var count int
		if err := s.store.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil || count != want {
			t.Errorf("%s 剩 %d 行，应是 %d（%v）", table, count, want, err)
		}
	}
}
