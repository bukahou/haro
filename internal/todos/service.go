package todos

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// Phrases 给出到点说的固定的话（brain.Phrases.Say）。
type Phrases func(language, key string, values map[string]string) string

// Service 是要办的。每次改动都在一个事务里先读再写，可以并发使用。交出去的每一件都是现在的样子（见 Current）。
type Service struct {
	store    *Store
	log      *changes.Log
	phrases  Phrases
	nagTimes []time.Duration
	quiet    quiethours.Book
	location *time.Location
	now      func() time.Time
	logger   *slog.Logger
}

// Options 是要办的部件。
type Options struct {
	Phrases  Phrases
	NagTimes []time.Duration // 到期那天几点催（从 0 点起多久）；空 = 不催
	Quiet    quiethours.Book // 每个人的安静时段：落在里面的推到它结束；nil = 都没有
	Location *time.Location  // 「今天」按哪个时区；nil = time.Local
	Now      func() time.Time
	Logger   *slog.Logger
	// Retention 是删掉的留多久再彻底删（Purge 的调用方也按它算）；nil = 一直留着
	Retention *retention.Window
}

// NewService 建要办的。
func NewService(store *Store, opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if opts.Quiet == nil {
		opts.Quiet = quiethours.Hours{}
	}
	return &Service{store: store, phrases: opts.Phrases, nagTimes: slices.Sorted(slices.Values(opts.NagTimes)), quiet: opts.Quiet,
		location: cmp.Or(opts.Location, time.Local), now: now, logger: opts.Logger.With("component", "todos"),
		log: changes.NewLog(store.db, now, []changes.Kind{changes.KindTodo}, changes.Register(todoItem, changes.Subject[todoState](todoSubject{now, opts.Retention})))}
}

// Location 是「今天」按哪个时区算。
func (s *Service) Location() *time.Location { return s.location }

// Current 是库里、改动记录里取出来的一件现在的样子（见 Todo.asOf）：交给别处、改之前都先过它，别处不另外判断眼下是哪一次。
func (s *Service) Current(t Todo) Todo { return s.asOf(t, s.now()) }

func (s *Service) asOf(t Todo, at time.Time) Todo {
	shown, err := t.asOf(at, s.location)
	if err != nil { // 存之前核对过，读不懂的只会是库里的坏了
		s.logger.Warn("重复规则读不懂：照存着的那一次算", "id", t.ID, "err", err)
	}
	return shown
}

// StandingOf 是一件现在算哪一种（今天、过期……）。
func (s *Service) StandingOf(t Todo) Standing { return t.StandingAt(s.now(), s.location) }

// DaysLeft 是期限那天离今天还有几天；过去了的是负的。没有期限的不能问。
func (s *Service) DaysLeft(t Todo) int { return t.Due.daysFrom(s.now(), s.location) }

// Today 是今天（写成那一天的 00:00 UTC，只当日期用）。
func (s *Service) Today() time.Time { return s.today(s.now()) }

func (s *Service) moment() time.Time { return s.now().UTC().Truncate(time.Second) }

// Input 是记一件要办的。
type Input struct {
	Title, Notes string
	Due          Deadline // 零值 = 没有期限
	Rule         string   // 重复的：RRULE 一行，从 Due 这一次起；空 = 不重复
	Source       string
	Language     string
	FromOutside  bool // 见 Todo.FromOutside
}

// Add 记一件。
func (s *Service) Add(ctx context.Context, person string, input Input) (Todo, error) {
	now := s.moment()
	todo := Todo{Person: person, Title: input.Title, Notes: input.Notes, Due: input.Due, Repeat: Repeat{Rule: input.Rule}, Source: input.Source,
		Language: input.Language, FromOutside: input.FromOutside, CreatedAt: now, UpdatedAt: now}
	if err := todo.normalize(); err != nil {
		return Todo{}, err
	}
	var err error
	if todo.Repeat, err = repeatFrom(input.Rule, todo.Due, s.location, now); err != nil {
		return Todo{}, err
	}
	err = s.change(ctx, person, changes.ActionCreated, func(tx *sql.Tx, recorder *changes.Recorder) error {
		open, err := countOpen(ctx, tx, person)
		if err != nil {
			return err
		}
		if open >= MaxOpenPerPerson {
			return ErrFull
		}
		todo.ID, err = create(ctx, tx, recorder, todo)
		return err
	})
	if err != nil {
		return Todo{}, err
	}
	return s.Current(todo), nil
}

// create 存一件新的，记进这次改动。
func create(ctx context.Context, tx *sql.Tx, recorder *changes.Recorder, todo Todo) (int64, error) {
	id, err := insertTodo(ctx, tx, todo)
	if err == nil {
		recorder.WatchNew(todoItem, strconv.FormatInt(id, 10))
	}
	return id, err
}

// change 做一次改动（person 改自己的），连同改动记录一个事务。
func (s *Service) change(ctx context.Context, person string, action changes.Action, run func(tx *sql.Tx, recorder *changes.Recorder) error) error {
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		return changes.About{Person: person, Actor: person, Kind: changes.KindTodo, Action: action}, run(tx, recorder)
	})
	return err
}

// watched 取 person 的一件（库里存的样子）、说一声要动它。
func watched(ctx context.Context, tx *sql.Tx, recorder *changes.Recorder, person string, id int64) (Todo, error) {
	todo, err := getTodo(ctx, tx, person, id)
	if err != nil {
		return Todo{}, err
	}
	return todo, recorder.Watch(ctx, todoItem, strconv.FormatInt(id, 10))
}

// Get 是 person 的一件（删了的当成没有）。
func (s *Service) Get(ctx context.Context, person string, id int64) (Todo, error) {
	todo, err := getTodo(ctx, s.store.db, person, id)
	if err != nil {
		return Todo{}, err
	}
	return s.Current(todo), nil
}

// Open 是 person 没办的，先到期的在前，没有期限的在最后。
func (s *Service) Open(ctx context.Context, person string) ([]Todo, error) {
	list, err := s.store.open(ctx, person)
	for i := range list {
		list[i] = s.Current(list[i])
	}
	slices.SortFunc(list, byDue(s.location))
	return list, err
}

// Around 是这几天的：今天到期还没办的、过期没办的（最近过期的在前）、明天到期的。重复的今天那次还没办的，不在明天里再列一遍。
type Around struct{ Today, Overdue, Tomorrow []Todo }

// DueAround 是 person 这几天到期的。
func (s *Service) DueAround(ctx context.Context, person string) (Around, error) {
	open, err := s.Open(ctx, person)
	if err != nil {
		return Around{}, err
	}
	var around Around
	tomorrow := s.startOf(s.Today().AddDate(0, 0, 1))
	for _, todo := range open {
		switch s.StandingOf(todo) {
		case StandingToday:
			around.Today = append(around.Today, todo)
			continue
		case StandingOverdue:
			around.Overdue = append(around.Overdue, todo)
		}
		if next := s.asOf(todo, tomorrow); next.StandingAt(tomorrow, s.location) == StandingToday {
			around.Tomorrow = append(around.Tomorrow, next)
		}
	}
	slices.Reverse(around.Overdue)
	slices.SortFunc(around.Tomorrow, byDue(s.location))
	return around, nil
}

// DonePosition 是办完的清单里的一个位置：什么时候办完的、编号。零值 = 最前面。记的是位置，不是哪一件：那一件后来取消打勾了，照样接着往下翻。
type DonePosition struct {
	At time.Time
	ID int64
}

// PositionOf 是 t 在办完的清单里的位置（翻下一页用）。
func PositionOf(t Todo) DonePosition { return DonePosition{At: t.DoneAt, ID: t.ID} }

// Done 是 person 办完的，最近办完的在前，最多 limit 件；after 是上一页最后一件的位置。
func (s *Service) Done(ctx context.Context, person string, after DonePosition, limit int) ([]Todo, error) {
	return s.store.done(ctx, person, after, limit)
}

// DoneCount 是 person 办完的一共几件。
func (s *Service) DoneCount(ctx context.Context, person string) (int, error) {
	return s.store.doneCount(ctx, person)
}

// Patch 是只改其中几项：nil = 不动。
type Patch struct {
	Title, Notes *string
	// Due：零值 = 去掉期限。重复的只给它、不给 Rule = 只挪这一次，下一次照原来的规则；和 Rule 一起给 = 以后都从这一次起
	Due         *Deadline
	Rule        *string // 空串 = 不再重复
	FromOutside bool    // 这次给的字可能来自别人写的内容（见 Todo.FromOutside）
	ByOwner     bool    // 主人自己在 App 里打的字：改过以后就是他自己的了
}

// Edit 改 person 的一件，返回改完的样子。办完了的只能改标题、备注（ErrDone）。
func (s *Service) Edit(ctx context.Context, person string, id int64, patch Patch) (Todo, error) {
	var updated Todo
	err := s.change(ctx, person, changes.ActionUpdated, func(tx *sql.Tx, recorder *changes.Recorder) error {
		original, err := watched(ctx, tx, recorder, person, id)
		if err != nil {
			return err
		}
		if updated, err = s.patched(original, patch); err != nil {
			return err
		}
		return updateTodo(ctx, tx, updated)
	})
	if err != nil {
		return Todo{}, err
	}
	return s.Current(updated), nil
}

// Preview 是照 Edit 改会变成什么样（什么都不动）。
func (s *Service) Preview(ctx context.Context, person string, id int64, patch Patch) (before, after Todo, err error) {
	if before, err = s.Get(ctx, person, id); err != nil {
		return Todo{}, Todo{}, err
	}
	after, err = s.patched(before, patch)
	return before, s.Current(after), err
}

// patched 是库里存的一件改完的样子：改的是它现在的样子（又轮到了的，是新的那一次）。
func (s *Service) patched(stored Todo, patch Patch) (Todo, error) {
	original := s.Current(stored)
	if original.Done() && (patch.Due != nil || patch.Rule != nil) {
		return Todo{}, ErrDone
	}
	updated := original
	if patch.Title != nil {
		updated.Title = *patch.Title
	}
	if patch.Notes != nil {
		updated.Notes = *patch.Notes
	}
	if patch.Due != nil {
		updated.Due = *patch.Due
	}
	rule := patch.Rule
	if rule != nil && *rule == original.Repeat.Rule && updated.Due.Equal(original.Due) { // 原样又交了一遍：不从头数
		rule = nil
	}
	if rule != nil {
		updated.Repeat = Repeat{Rule: *rule}
	}
	if err := updated.normalize(); err != nil {
		return Todo{}, err
	}
	if rule != nil {
		var err error
		if updated.Repeat, err = repeatFrom(*rule, updated.Due, s.location, s.now()); err != nil {
			return Todo{}, err
		}
	}
	if updated.Title != original.Title || updated.Notes != original.Notes {
		updated.FromOutside = !patch.ByOwner && (original.FromOutside || patch.FromOutside)
	}
	if updated.Due.Equal(original.Due) && updated.Repeat == original.Repeat { // 期限、重复都没改：照存着的，又轮到了不算改了期限
		updated.Due, updated.Repeat = stored.Due, stored.Repeat
	}
	updated.UpdatedAt = s.moment()
	return updated, nil
}

// Completion 是打了勾的一件；Next 是下一次：跟着出来的，或者早就在的（删掉以后又找回来的）；不重复的、到头了的为 nil。
type Completion struct {
	Todo Todo
	Next *Todo
}

// Complete 打勾。重复的办完的是现在的那一次（又轮到了的，是今天那次），按规则出它以后的下一次，两条是一次改动。已经办完的 ErrDone。
func (s *Service) Complete(ctx context.Context, person string, id int64) (Completion, error) {
	return s.CompleteOccurrence(ctx, person, id, "")
}

// CompleteOccurrence 同 Complete，occurrence 是要办完的是哪一次（见 Todo.Occurrence；空 = 现在的那次）：已经轮到了新的一次的 ErrOtherOccurrence，
// 昨晚的通知今早才点，不会把今天的打上勾。id 已经在别处办完了的，办的是那一次现在在的那一件：交回来的编号和 id 不一样。
func (s *Service) CompleteOccurrence(ctx context.Context, person string, id int64, occurrence string) (Completion, error) {
	var out Completion
	err := s.change(ctx, person, changes.ActionUpdated, func(tx *sql.Tx, recorder *changes.Recorder) error {
		todo, err := watchedOccurrence(ctx, tx, recorder, person, id, occurrence)
		if err != nil {
			return err
		}
		id := todo.ID
		if todo.Done() {
			return ErrDone
		}
		now := s.moment()
		todo = s.Current(todo)
		if err := todo.checkOccurrence(occurrence); err != nil {
			return err
		}
		todo.DoneAt, todo.UpdatedAt = now, now
		if err := updateTodo(ctx, tx, todo); err != nil {
			return err
		}
		out.Todo = todo
		if !todo.Repeats() {
			return nil
		}
		switch _, err := nextOf(ctx, tx, id); {
		case err == nil: // 出过下一次，还在（删掉以后又找回来的）：不再出一条
			existing, err := openNextOf(ctx, tx, id)
			if errors.Is(err, ErrNotFound) { // 都办完了
				return nil
			}
			if err != nil {
				return err
			}
			existing = s.Current(existing)
			out.Next = &existing
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		next, ok, err := todo.next(now, s.location)
		if err != nil || !ok {
			return err
		}
		if next.ID, err = create(ctx, tx, recorder, next); err != nil {
			return err
		}
		out.Next = &next
		return nil
	})
	if err != nil {
		return Completion{}, err
	}
	return out, nil
}

// Reopen 取消打勾。重复的把打勾时出来的下一次收回去；下一次已经改过、办完了的取消不了（ErrNextMoved），免得把那些丢掉。没办完的 ErrNotDone。
func (s *Service) Reopen(ctx context.Context, person string, id int64) (Todo, error) {
	var todo Todo
	err := s.change(ctx, person, changes.ActionUpdated, func(tx *sql.Tx, recorder *changes.Recorder) error {
		var err error
		if todo, err = watched(ctx, tx, recorder, person, id); err != nil {
			return err
		}
		if !todo.Done() {
			return ErrNotDone
		}
		now := s.moment()
		next, err := removableNext(ctx, tx, id)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			return err
		default:
			if err := recorder.Watch(ctx, todoItem, strconv.FormatInt(next.ID, 10)); err != nil {
				return err
			}
			if err := deleteTodo(ctx, tx, next.ID, now); err != nil {
				return err
			}
		}
		todo.DoneAt, todo.UpdatedAt = time.Time{}, now
		return updateTodo(ctx, tx, todo)
	})
	if err != nil {
		return Todo{}, err
	}
	return s.Current(todo), nil
}

// CheckReopen 看一件办完了的现在能不能取消打勾；不能时是 Reopen 会报的那个错（ErrNotDone、ErrNextMoved）。
func (s *Service) CheckReopen(ctx context.Context, todo Todo) error {
	switch {
	case !todo.Done():
		return ErrNotDone
	case !todo.Repeats():
		return nil
	}
	if _, err := removableNext(ctx, s.store.db, todo.ID); !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// removableNext 是取消 id 的打勾时要收回去的下一次：没出过的 ErrNotFound，已经动过、收回去会丢东西的 ErrNextMoved。
func removableNext(ctx context.Context, db sqliteschema.Querier, id int64) (Todo, error) {
	next, err := nextOf(ctx, db, id)
	if err != nil {
		return Todo{}, err
	}
	same, err := untouched(ctx, db, next)
	if err == nil && !same {
		err = ErrNextMoved
	}
	return next, err
}

// Delete 删 person 的一件（能找回），返回删掉的样子；重复的以后也不再出。
func (s *Service) Delete(ctx context.Context, person string, id int64) (Todo, error) {
	var todo Todo
	err := s.change(ctx, person, changes.ActionDeleted, func(tx *sql.Tx, recorder *changes.Recorder) error {
		var err error
		if todo, err = watched(ctx, tx, recorder, person, id); err != nil {
			return err
		}
		return deleteTodo(ctx, tx, id, s.moment())
	})
	if err != nil {
		return Todo{}, err
	}
	return s.Current(todo), nil
}

// Purge 彻底删掉 before 或更早删的，连同改动记录里存着的内容；找不回来。返回删了几件。
func (s *Service) Purge(ctx context.Context, before time.Time) (int64, error) {
	return s.store.purge(ctx, before)
}

// Full 数 before 或更早删的有几件、最早是什么时候删的；WaitedToPurge 数第一次彻底删之前等了多久（自己等自己的，见 retention.WaitedFor）。
func (s *Service) Full(ctx context.Context, before time.Time) (retention.Full, error) {
	return retention.CountFull(ctx, s.store.db, "todos", "deleted_at", before)
}
func (s *Service) WaitedToPurge(ctx context.Context, now time.Time) (time.Duration, error) {
	return retention.WaitedFor(ctx, s.store.db, "todos", now)
}

// ErasePerson 删掉这个人的全部要办的（彻底删账号时用）。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	return s.store.ErasePerson(ctx, person)
}
