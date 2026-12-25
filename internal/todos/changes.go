package todos

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 要办的改动记录（internal/changes）：加、改、打勾、取消打勾、删都记，和数据在同一个事务里。打勾、取消打勾算「改」，动了哪几条、
// 是不是打勾用 Ticked 看。

// todoItem 是改动记录里要办的名字（存进库里，不能改）。
const todoItem = "todo"

// todoState 是一件要办的样子（改动记录里存的）：时间是 Unix 秒，0 = 没有。
type todoState struct {
	Title        string `json:"title"`
	Notes        string `json:"notes,omitempty"`
	Due          int64  `json:"due,omitempty"`
	DateOnly     bool   `json:"date_only,omitempty"`
	Rule         string `json:"rrule,omitempty"`
	RuleStart    int64  `json:"rule_start,omitempty"`
	RuleSlot     int64  `json:"rule_slot,omitempty"`
	RuleDateOnly bool   `json:"rule_date_only,omitempty"`
	Previous     int64  `json:"previous,omitempty"`
	DoneAt       int64  `json:"done_at,omitempty"`
	Source       string `json:"source,omitempty"`
	Language     string `json:"language,omitempty"`
	FromOutside  bool   `json:"from_outside,omitempty"`
	CreatedAt    int64  `json:"created_at"`
}

func stateOf(t Todo) *todoState {
	return &todoState{Title: t.Title, Notes: t.Notes, Due: seconds(t.Due.At), DateOnly: t.Due.DateOnly, Rule: t.Repeat.Rule,
		RuleStart: seconds(t.Repeat.First), RuleSlot: seconds(t.Repeat.Slot), RuleDateOnly: t.Repeat.DateOnly, Previous: t.Previous,
		DoneAt: seconds(t.DoneAt), Source: t.Source, Language: t.Language, FromOutside: t.FromOutside, CreatedAt: t.CreatedAt.Unix()}
}

func (s todoState) todo(id int64, person string, updated time.Time) Todo {
	return Todo{ID: id, Person: person, Title: s.Title, Notes: s.Notes, Due: Deadline{At: fromSeconds(s.Due), DateOnly: s.DateOnly},
		Repeat:   Repeat{Rule: s.Rule, First: fromSeconds(s.RuleStart), Slot: fromSeconds(s.RuleSlot), DateOnly: s.RuleDateOnly},
		Previous: s.Previous, DoneAt: fromSeconds(s.DoneAt), Source: s.Source, Language: s.Language, FromOutside: s.FromOutside,
		CreatedAt: time.Unix(s.CreatedAt, 0).UTC(), UpdatedAt: updated}
}

func seconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromSeconds(value int64) time.Time {
	return fromNull(sql.NullInt64{Int64: value, Valid: value != 0})
}

// TodoInChange 把改动记录里的一个样子（changes.Item 的 Before、After、Current）还原成要办的，照改的那时候看到的写：重复的忘了打勾、那天又
// 轮到了的，是那天那一次（日子按 location）。要现在的样子再过一遍 Service.Current。state 为 nil（那时没有这一条）时 ErrNotFound。
func TodoInChange(change changes.Change, item changes.Item, state json.RawMessage, location *time.Location) (Todo, error) {
	if item.Type != todoItem || state == nil {
		return Todo{}, ErrNotFound
	}
	id, err := strconv.ParseInt(item.ID, 10, 64)
	if err != nil {
		return Todo{}, fmt.Errorf("改动记录里要办的编号 %q: %w", item.ID, err)
	}
	var stored todoState
	if err := json.Unmarshal(state, &stored); err != nil {
		return Todo{}, fmt.Errorf("改动记录里要办的解不开: %w", err)
	}
	return stored.todo(id, change.Person, change.At).asOf(change.At, location)
}

// Tick 是一次改动里打勾的那一面：Done、Reopened 最多一个为 true（都不是 = 不是打勾的改动）；Next 是跟着出来（取消打勾时：收回去）的
// 下一次，没有、已经彻底删掉时为 nil。
type Tick struct {
	Done, Reopened bool
	Next           *Todo
}

// TickOf 看一次改动是不是打勾、取消打勾。内容已经清掉的看不出来，当成不是。
func TickOf(change changes.Change, location *time.Location) (Tick, error) {
	var tick Tick
	if change.Action != changes.ActionUpdated || change.Items[0].Before == nil || change.Items[0].After == nil {
		return tick, nil
	}
	before, err := TodoInChange(change, change.Items[0], change.Items[0].Before, location)
	if err != nil {
		return tick, err
	}
	after, err := TodoInChange(change, change.Items[0], change.Items[0].After, location)
	if err != nil {
		return tick, err
	}
	tick.Done, tick.Reopened = !before.Done() && after.Done(), before.Done() && !after.Done()
	if len(change.Items) > 1 && !change.Items[1].Cleared && (tick.Done || tick.Reopened) { // 下一次后来删了、满期限彻底删了的：只说打勾
		item := change.Items[1]
		state := item.After
		if tick.Reopened {
			state = item.Before
		}
		next, err := TodoInChange(change, item, state, location)
		if err != nil {
			return tick, err
		}
		tick.Next = &next
	}
	return tick, nil
}

// untouched 判断打勾以后出来的下一次（库里存的样子）还是不是刚出来时那样：没办完，每一项都没动。只看它自己，不和办完的那一件比：
// 那一件办完以后还能改标题、备注。
func untouched(ctx context.Context, db sqliteschema.Querier, next Todo) (bool, error) {
	created, err := changes.CreatedState(ctx, db, todoItem, strconv.FormatInt(next.ID, 10))
	if err != nil || created == nil {
		return false, err
	}
	var state todoState
	if err := json.Unmarshal(created, &state); err != nil {
		return false, fmt.Errorf("改动记录里要办的解不开: %w", err)
	}
	return state == *stateOf(next), nil
}

// todoSubject 是要办的这一种东西：现在什么样、写回去（changes.Subject）。
type todoSubject struct {
	now  func() time.Time
	kept *retention.Window // 见 Options.Retention
}

func (todoSubject) Current(ctx context.Context, tx *sql.Tx, id string) (*todoState, error) {
	t, err := oneTodo(queryTodos(ctx, tx, `SELECT `+todoColumns+live+`id = ?`, id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return stateOf(t), nil
}

// Check：彻底删了的、到期该彻底删了的写不回去；删掉的最晚留到什么时候。
func (s todoSubject) Check(ctx context.Context, tx *sql.Tx, id string, target *todoState) (time.Time, error) {
	var deleted sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM todos WHERE id = ?`, id).Scan(&deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && target != nil && deleted.Valid && s.kept.Expired(fromNull(deleted)):
		return time.Time{}, changes.ErrExpired
	case err != nil || !deleted.Valid || target == nil:
		return time.Time{}, err
	case target.Previous == 0:
		return s.kept.Until(fromNull(deleted)), nil
	}
	// 要找回来的是打勾以后出来的下一次：删掉以后又打过一次勾、已经另出了一条的，找回来就有两条一样的，以后各出各的
	switch _, err := nextOf(ctx, tx, target.Previous); {
	case err == nil:
		return time.Time{}, changes.ErrChanged
	case !errors.Is(err, ErrNotFound):
		return time.Time{}, err
	}
	return s.kept.Until(fromNull(deleted)), nil
}

func (s todoSubject) Write(ctx context.Context, tx *sql.Tx, id string, target *todoState) error {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return fmt.Errorf("改动记录里要办的编号 %q: %w", id, err)
	}
	now := s.now().UTC().Truncate(time.Second)
	if target == nil {
		err = deleteTodo(ctx, tx, number, now)
	} else {
		err = updateTodo(ctx, tx, target.todo(number, "", now))
	}
	if errors.Is(err, ErrNotFound) {
		return changes.ErrExpired
	}
	return err
}

var _ changes.Source = (*Service)(nil)

func viewer(person string) changes.Viewer {
	return changes.Viewer{Actor: person, Owners: []string{person}}
}

// ChangeKinds 实现 changes.Source。
func (s *Service) ChangeKinds() []changes.Kind { return s.log.Kinds() }

// Changes 实现 changes.Source。
func (s *Service) Changes(ctx context.Context, person string, query changes.Query) ([]changes.Change, error) {
	return s.log.List(ctx, viewer(person), query)
}

// Change 实现 changes.Source。
func (s *Service) Change(ctx context.Context, person, id string) (changes.Change, error) {
	return s.log.Get(ctx, viewer(person), id)
}

// UndoChange 实现 changes.Source。重复的打勾：下一次跟着收回去；下一次已经改过、办完、删了的撤不了（changes.ErrChanged）。
func (s *Service) UndoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.log.Undo(ctx, viewer(person), id)
}

// RedoChange 实现 changes.Source。
func (s *Service) RedoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.log.Redo(ctx, viewer(person), id)
}
