package todos

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 手机通知上的「明天再说」：今天到期、过期没办的挪到明天，明天接着催。通知可能过了一阵才点，所以要说得出它说的是哪一次。

// 错误（App 的接口按它们给状态）。
var (
	// ErrNotDue：没到期、没有期限的不用挪。旧通知点晚了、双击、重发都落在这里，不会一挪再挪
	ErrNotDue = errors.New("这一件现在没有到期，不用挪到明天")
	// ErrOtherOccurrence：重复的已经轮到了新的一次，要动的是以前的那次
	ErrOtherOccurrence = errors.New("说的是以前的那一次，现在已经轮到新的一次了")
)

// Occurrence 说的是哪一次：重复的每一次不一样（只挪了这一次的期限还是同一次），不重复的总是同一个。交给别处原样带回来，⛔ 别处不拆开看。
func (t Todo) Occurrence() string {
	switch {
	case !t.Repeats():
		return "once"
	case t.Repeat.DateOnly:
		return fmt.Sprintf("d%d", t.Repeat.Slot.Unix())
	}
	return fmt.Sprintf("t%d", t.Repeat.Slot.Unix())
}

// covers 判断 occurrence 说的是不是这一件：它自己的那一次；或者期限正好挪到了规则里的后一次上，两次重成一件，说的是哪一次都算。
func (t Todo) covers(occurrence string) bool {
	if occurrence == t.Occurrence() {
		return true
	}
	merged := t
	merged.Repeat.Slot = t.Due.At
	return t.Repeats() && t.Due.DateOnly == t.Repeat.DateOnly && occurrence == merged.Occurrence()
}

// checkOccurrence 核对要动的是不是现在的这一次；occurrence 为空 = 不核对。t 是现在的样子（见 Service.Current）。
func (t Todo) checkOccurrence(occurrence string) error {
	if occurrence != "" && !t.covers(occurrence) {
		return ErrOtherOccurrence
	}
	return nil
}

// watchedOccurrence 同 watched，取的是 occurrence 说的那一次现在在的那一件（空 = 就是 id 这一件）。手机的通知是提前排好的，排的时候以后的几次都还在
// id 上；id 在别处办完了，后来的就在跟着出来的那一件上：顺着往后找到说的那一次，或者还没办的那一件。
func watchedOccurrence(ctx context.Context, tx *sql.Tx, recorder *changes.Recorder, person string, id int64, occurrence string) (Todo, error) {
	todo, err := getTodo(ctx, tx, person, id)
	if err != nil {
		return Todo{}, err
	}
	var merged int64 // 办完的里期限正好挪到了那一次上的：挪过去以后才办完的，那一次就没有另出，办完的就是它
	for occurrence != "" && todo.Done() && todo.Occurrence() != occurrence {
		if todo.covers(occurrence) {
			merged = todo.ID
		}
		next, err := nextOf(ctx, tx, todo.ID)
		if errors.Is(err, ErrNotFound) { // 后来的删了、到头了
			break
		}
		if err != nil {
			return Todo{}, err
		}
		todo = next
	}
	if merged != 0 && !todo.covers(occurrence) {
		todo.ID = merged
	}
	return watched(ctx, tx, recorder, person, todo.ID)
}

// Postpone 把今天到期、过期没办的一件的期限挪到明天，有钟点的钟点不变；重复的只挪这一次，规则不动。occurrence 见 CompleteOccurrence。
// 办完了的 ErrDone，没到期、没有期限的 ErrNotDue，不是现在这一次的 ErrOtherOccurrence。
func (s *Service) Postpone(ctx context.Context, person string, id int64, occurrence string) (Todo, error) {
	var postponed Todo
	about := changes.About{Person: person, Actor: person, Kind: changes.KindTodo, Action: changes.ActionUpdated, Extra: postponedNote{Postponed: true}}
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		stored, err := watchedOccurrence(ctx, tx, recorder, person, id, occurrence)
		if err != nil {
			return about, err
		}
		now := s.now() // 哪一次、到没到期、明天是哪天按同一刻算
		postponed = s.asOf(stored, now)
		if postponed.Done() {
			return about, ErrDone
		}
		if err := postponed.checkOccurrence(occurrence); err != nil {
			return about, err
		}
		if standing := postponed.StandingAt(now, s.location); standing != StandingToday && standing != StandingOverdue {
			return about, ErrNotDue
		}
		postponed.Due = s.tomorrowFor(postponed.Due, now)
		postponed.UpdatedAt = now.UTC().Truncate(time.Second)
		return about, updateTodo(ctx, tx, postponed)
	})
	if err != nil {
		return Todo{}, err
	}
	return s.Current(postponed), nil
}

// tomorrowFor 是 due 挪到 now 的明天。
func (s *Service) tomorrowFor(due Deadline, now time.Time) Deadline {
	tomorrow := s.today(now).AddDate(0, 0, 1)
	if due.DateOnly {
		return OnDate(tomorrow)
	}
	return At(s.sameClock(tomorrow, due.At))
}

// skipsOne 判断 now 时把这一件挪到明天，会不会越过规则里的下一次（一天好几次的）：越过的那次就盖掉了，不会再催。
func (s *Service) skipsOne(todo Todo, now time.Time) bool {
	if !todo.Repeats() {
		return false
	}
	next, ok, err := todo.Repeat.after(now, s.location)
	return err != nil || (ok && s.tomorrowFor(todo.Due, now).comesAfter(next.deadline(), s.location))
}

// sameClock 是 day（那天 00:00 UTC）那天、和 at 在家里同一个钟点的时刻。那天没有这个钟点的（换夏令时跳过去了），往后顺：两点半没有了就是三点半，
// 还在那一天。
func (s *Service) sameClock(day, at time.Time) time.Time {
	hour, minute, second := at.In(s.location).Clock()
	wanted := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, second, 0, time.UTC)
	moment := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, second, 0, s.location)
	year, month, date := moment.In(s.location).Date()
	hour, minute, second = moment.Clock()
	if early := wanted.Sub(time.Date(year, month, date, hour, minute, second, 0, time.UTC)); early > 0 { // time.Date 落在了跳过去的那一段前面
		moment = moment.Add(early)
	}
	return moment
}

// postponedNote 是「明天再说」的那次改动里一起记下的（changes.About.Extra）。
type postponedNote struct {
	Postponed bool `json:"postponed"`
}

// PostponedInChange 判断一次改动是不是「明天再说」：主人自己把期限改到明天的不算。
func PostponedInChange(change changes.Change) bool {
	var note postponedNote
	return change.Kind == changes.KindTodo && len(change.Extra) > 0 && json.Unmarshal(change.Extra, &note) == nil && note.Postponed
}
