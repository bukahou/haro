package expenses

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
)

// 固定支出的改动记录：加、改、停、重开、删都记。到日子自己往后挪、开始问、主人答了不算改动（记的那笔账有自己的改动记录）。

// fixedItem 是改动记录里固定支出的名字（存进库里，不能改）。
const fixedItem = "fixed_cost"

// fixedState 是一条固定支出的样子（改动记录里存的）。
type fixedState struct {
	Name          string `json:"name"`
	Category      string `json:"category,omitempty"`
	PaymentMethod string `json:"payment_method,omitempty"`
	Note          string `json:"note,omitempty"`
	Currency      string `json:"currency"`
	Amount        *int64 `json:"amount_micros,omitempty"`
	Rule          string `json:"rule"`
	Start         string `json:"start"`
	Paused        bool   `json:"paused,omitempty"`
	FromOutside   bool   `json:"from_outside,omitempty"`
	CreatedAt     int64  `json:"created_at"`
}

func fixedStateOf(f FixedCost) *fixedState {
	state := &fixedState{Name: f.Name, Category: f.Category, PaymentMethod: f.PaymentMethod, Note: f.Note, Currency: f.Currency, Rule: f.Rule, Start: dayText(f.Start),
		Paused: f.Paused, FromOutside: f.FromOutside, CreatedAt: f.CreatedAt.Unix()}
	if f.Amount != nil {
		state.Amount = &f.Amount.Micros
	}
	return state
}

// onto 把记下的样子写到 f 上（记到哪了的几项不动）。
func (s fixedState) onto(f FixedCost) (FixedCost, error) {
	start, err := parseDay(s.Start)
	if err != nil {
		return f, fmt.Errorf("改动记录里固定支出的日子: %w", err)
	}
	f.Name, f.Category, f.PaymentMethod, f.Note, f.Currency, f.Rule, f.Start, f.Paused, f.FromOutside = s.Name, s.Category, s.PaymentMethod, s.Note, s.Currency, s.Rule, start, s.Paused, s.FromOutside
	f.CreatedAt, f.Amount = time.Unix(s.CreatedAt, 0).UTC(), nil
	if s.Amount != nil {
		f.Amount = &money.Amount{Micros: *s.Amount, Currency: s.Currency}
	}
	return f, nil
}

// FixedInChange 把改动记录里的一个样子还原成固定支出；state 为 nil（那时没有这一条）时 ErrNotFound。
func FixedInChange(change changes.Change, item changes.Item, state json.RawMessage) (FixedCost, error) {
	if item.Type != fixedItem || state == nil {
		return FixedCost{}, ErrNotFound
	}
	var stored fixedState
	if err := json.Unmarshal(state, &stored); err != nil {
		return FixedCost{}, fmt.Errorf("改动记录里的固定支出解不开: %w", err)
	}
	return stored.onto(FixedCost{ID: item.ID, Person: change.Person, UpdatedAt: change.At})
}

// NextInChange 是改动记录里的一个样子 shown（FixedInChange 交回的）下一次是哪天；停了、到头了、现在已经删掉了的是零值。
// 记到哪了不在改动记录里，要看现在的这一条：和现在一样的就是它的下一次，不一样的（改之前的）照撤销成那个样子时那样算（见 fixedSubject.Write）。
func (s *Service) NextInChange(ctx context.Context, shown FixedCost) (time.Time, error) {
	now, err := s.FixedCost(ctx, shown.Person, shown.ID)
	switch {
	case errors.Is(err, ErrNotFound) || err == nil && shown.Paused:
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, err
	case !now.Paused && now.Rule == shown.Rule && now.Start.Equal(shown.Start):
		return now.Next, nil
	}
	shown.Last, shown.Next = now.Last, now.Next
	return shown.upcoming(s.today())
}

// fixedSubject 是固定支出这一种东西（changes.Subject）。
type fixedSubject struct{ service *Service }

func (fixedSubject) Current(ctx context.Context, tx *sql.Tx, id string) (*fixedState, error) {
	f, err := oneFixed(queryFixed(ctx, tx, `deleted_at IS NULL AND id = ?`, id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return fixedStateOf(f), nil
}

// Check：删了的在彻底清掉以前找得回来，要还有地方。
func (s fixedSubject) Check(ctx context.Context, tx *sql.Tx, id string, target *fixedState) (time.Time, error) {
	var deleted sql.NullInt64
	var person string
	err := tx.QueryRowContext(ctx, `SELECT person, deleted_at FROM fixed_costs WHERE id = ?`, id).Scan(&person, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, changes.ErrExpired
	}
	if err != nil || target == nil || !deleted.Valid {
		return time.Time{}, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixed_costs WHERE person = ? AND deleted_at IS NULL`, person).Scan(&count); err != nil {
		return time.Time{}, err
	}
	if count >= MaxFixedCosts {
		return time.Time{}, changes.ErrFull
	}
	if s.service.keepDeleted <= 0 {
		return time.Time{}, nil
	}
	return time.Unix(deleted.Int64, 0).UTC().Add(s.service.keepDeleted), nil
}

// Write 写回某个样子：下一次从今天起重新算，停着、删着的那段不补。
func (s fixedSubject) Write(ctx context.Context, tx *sql.Tx, id string, target *fixedState) error {
	if target == nil {
		err := markFixedDeleted(ctx, tx, id, s.service.now().UTC().Truncate(time.Second))
		if errors.Is(err, ErrNotFound) {
			return changes.ErrExpired
		}
		return err
	}
	stored, err := oneFixed(queryFixed(ctx, tx, `id = ?`, id)) // 删了的也要
	if errors.Is(err, ErrNotFound) {
		return changes.ErrExpired
	}
	if err != nil {
		return err
	}
	back, err := target.onto(stored)
	if err != nil {
		return err
	}
	if back.Next, err = back.upcoming(s.service.today()); err != nil {
		return err
	}
	if !back.Next.Equal(stored.Next) { // 先说好的数说的是原来的下一次
		back.Said = nil
	}
	back.UpdatedAt = s.service.now().UTC().Truncate(time.Second)
	return putFixed(ctx, tx, back)
}

// FixedInFiling 判断一次改动是不是固定支出到日子自动记的那笔账。
func FixedInFiling(change changes.Change) (bool, error) {
	if change.Kind != changes.KindExpense || change.Action != changes.ActionCreated {
		return false, nil
	}
	note, err := noteOf(change)
	return note.FiledBy == FiledFixed, err
}
