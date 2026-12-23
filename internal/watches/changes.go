package watches

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 盯着的改动记录（internal/changes）：建、改、停、重开、删都记，和数据在同一个事务里。只记主人改得了的几项；看到了什么、自己停下来的不算改动。

// watchItem 是改动记录里盯着的名字（存进库里，不能改）。
const watchItem = "watch"

// watchState 是一件盯着的样子（改动记录里存的）：时间是 Unix 秒。
type watchState struct {
	Kind        Kind   `json:"kind"`
	What        string `json:"what"`
	Target      Target `json:"target"`
	Every       int64  `json:"every_seconds"`
	Until       int64  `json:"until"`
	TellNow     bool   `json:"tell_now,omitempty"`
	Once        bool   `json:"once,omitempty"`
	Paused      bool   `json:"paused,omitempty"`
	Source      string `json:"source,omitempty"`
	Language    string `json:"language,omitempty"`
	FromOutside bool   `json:"from_outside,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

func stateOf(w Watch) *watchState {
	return &watchState{Kind: w.Kind, What: w.What, Target: w.Target, Every: int64(w.Every / time.Second), Until: w.Until.Unix(), TellNow: w.TellNow, Once: w.Once, Paused: w.Paused,
		Source: w.Source, Language: w.Language, FromOutside: w.FromOutside, CreatedAt: w.CreatedAt.Unix()}
}

func (s watchState) watch(id int64, person string, updated time.Time) Watch {
	return Watch{ID: id, Person: person, Kind: s.Kind, What: s.What, Target: s.Target, Every: time.Duration(s.Every) * time.Second, Until: time.Unix(s.Until, 0).UTC(),
		TellNow: s.TellNow, Once: s.Once, Paused: s.Paused, Source: s.Source, Language: s.Language, FromOutside: s.FromOutside, CreatedAt: time.Unix(s.CreatedAt, 0).UTC(), UpdatedAt: updated}
}

// WatchInChange 把改动记录里的一个样子（changes.Item 的 Before、After、Current）还原成盯着的一件。state 为 nil（那时没有这一条）时 ErrNotFound。
func WatchInChange(change changes.Change, item changes.Item, state json.RawMessage) (Watch, error) {
	if item.Type != watchItem || state == nil {
		return Watch{}, ErrNotFound
	}
	id, err := strconv.ParseInt(item.ID, 10, 64)
	if err != nil {
		return Watch{}, fmt.Errorf("改动记录里盯着的编号 %q: %w", item.ID, err)
	}
	var stored watchState
	if err := json.Unmarshal(state, &stored); err != nil {
		return Watch{}, fmt.Errorf("改动记录里盯着的解不开: %w", err)
	}
	return stored.watch(id, change.Person, change.At), nil
}

// watchSubject 是盯着的这一种东西：现在什么样、写回去（changes.Subject）。
type watchSubject struct{ now func() time.Time }

func (watchSubject) Current(ctx context.Context, tx *sql.Tx, id string) (*watchState, error) {
	w, err := oneWatch(queryWatches(ctx, tx, live+`w.id = ?`, id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return stateOf(w), nil
}

// Check：删了的在彻底清掉以前找得回来；写回去就又在盯了的，要还有名额。
func (s watchSubject) Check(ctx context.Context, tx *sql.Tx, id string, target *watchState) (time.Time, error) {
	var deleted sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM watches WHERE id = ?`, id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, changes.ErrExpired
	}
	if err != nil {
		return time.Time{}, err
	}
	var until time.Time
	if deleted.Valid {
		until = time.Unix(deleted.Int64, 0).UTC().Add(KeepDeleted)
	}
	if target == nil {
		return until, nil
	}
	stored, err := oneWatch(queryWatches(ctx, tx, `w.id = ?`, id))
	if err != nil {
		return time.Time{}, err
	}
	if back := s.back(stored, *target); !back.Active() || stored.Active() && !deleted.Valid {
		return until, nil
	}
	active, err := activeWatches(ctx, tx, stored.Person)
	if err == nil && active >= MaxPerPerson {
		err = changes.ErrFull
	}
	return until, err
}

// back 是把 stored 写回 target 的样子。
func (s watchSubject) back(stored Watch, target watchState) Watch {
	now := s.now().UTC().Truncate(time.Second)
	back := target.watch(stored.ID, stored.Person, now)
	back.Progress = stored.Progress
	if back.Progress.Stopped == StoppedExpired && back.Until.After(now) {
		back.Progress = back.Progress.reopened()
	}
	if back.differs(stored) {
		back.Progress = Progress{}
	}
	back.Progress.NextCheck = time.Time{}
	if back.Active() {
		back.Progress.NextCheck = now
	}
	return back
}

// Write 写回某个样子。盯的不是原来那样了的，下次从头看；还在盯的马上看一次。
func (s watchSubject) Write(ctx context.Context, tx *sql.Tx, id string, target *watchState) error {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return fmt.Errorf("改动记录里盯着的编号 %q: %w", id, err)
	}
	if target == nil {
		if err = deleteWatch(ctx, tx, number, s.now().UTC().Truncate(time.Second)); errors.Is(err, ErrNotFound) {
			return changes.ErrExpired
		}
		return err
	}
	stored, err := oneWatch(queryWatches(ctx, tx, `w.id = ?`, number)) // 删了的也要
	if errors.Is(err, ErrNotFound) {
		return changes.ErrExpired
	}
	if err != nil {
		return err
	}
	back := s.back(stored, *target)
	if err := saveSettings(ctx, tx, back); err != nil {
		return err
	}
	return saveProgress(ctx, tx, number, back.Progress)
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

// UndoChange 实现 changes.Source。
func (s *Service) UndoChange(ctx context.Context, person, id string) (changes.Change, error) {
	defer s.Wake()
	return s.log.Undo(ctx, viewer(person), id)
}

// RedoChange 实现 changes.Source。
func (s *Service) RedoChange(ctx context.Context, person, id string) (changes.Change, error) {
	defer s.Wake()
	return s.log.Redo(ctx, viewer(person), id)
}
