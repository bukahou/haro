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

// 账目的改动记录（internal/changes）：入账、手记、改、换图、删都记，和账目在同一个事务里。小票在入账之前的改动、分类不记。

// expenseItem 是改动记录里账目的名字（存进库里，不能改）。
const expenseItem = "expense"

// expenseState 是一笔账的样子（改动记录里存的）：金额是 micros，时间是 Unix 秒，图只记编号（按顺序）。来自哪张小票、建的时间不会变，
// 也写着：给主人看删掉的那笔时要用。
type expenseState struct {
	Merchant        string       `json:"merchant"`
	SpentAt         int64        `json:"spent_at"`
	Currency        string       `json:"currency"`
	Total           int64        `json:"total_micros"`
	Subtotal        *int64       `json:"subtotal_micros,omitempty"`
	Tax             *int64       `json:"tax_micros,omitempty"`
	ItemsIncludeTax *bool        `json:"items_include_tax,omitempty"`
	PaymentMethod   string       `json:"payment_method,omitempty"`
	Category        string       `json:"category,omitempty"`
	Note            string       `json:"note,omitempty"`
	Items           []storedItem `json:"items,omitempty"`
	Images          []string     `json:"images,omitempty"`
	ReceiptID       string       `json:"receipt_id,omitempty"`
	FromOutside     bool         `json:"from_outside,omitempty"`
	CreatedAt       int64        `json:"created_at"`
}

func stateOf(expense Expense) *expenseState {
	state := &expenseState{Merchant: expense.Merchant, SpentAt: expense.SpentAt.Unix(), Currency: expense.Total.Currency, Total: expense.Total.Micros,
		ItemsIncludeTax: expense.ItemsIncludeTax, PaymentMethod: expense.PaymentMethod, Category: expense.Category, Note: expense.Note,
		Items: storedItems(expense.Items), Images: expense.Images, ReceiptID: expense.ReceiptID, FromOutside: expense.FromOutside,
		CreatedAt: expense.CreatedAt.Unix()}
	if expense.Subtotal != nil {
		state.Subtotal = &expense.Subtotal.Micros
	}
	if expense.Tax != nil {
		state.Tax = &expense.Tax.Micros
	}
	return state
}

func (s expenseState) expense(id, person string) Expense {
	expense := Expense{ID: id, Person: person, Merchant: s.Merchant, SpentAt: time.Unix(s.SpentAt, 0).UTC(), Total: money.Amount{Micros: s.Total, Currency: s.Currency},
		ItemsIncludeTax: s.ItemsIncludeTax, PaymentMethod: s.PaymentMethod, Category: s.Category, Note: s.Note, Items: itemsFrom(s.Items, s.Currency),
		Images: s.Images, ReceiptID: s.ReceiptID, FromOutside: s.FromOutside, CreatedAt: time.Unix(s.CreatedAt, 0).UTC()}
	if s.Subtotal != nil {
		expense.Subtotal = &money.Amount{Micros: *s.Subtotal, Currency: s.Currency}
	}
	if s.Tax != nil {
		expense.Tax = &money.Amount{Micros: *s.Tax, Currency: s.Currency}
	}
	return expense
}

// ExpenseInChange 把改动记录里的一个样子（changes.Item 的 Before、After、Current）还原成账目；state 为 nil（那时没有这一笔、
// 或者内容已经清掉了）时 ErrNotFound。
func ExpenseInChange(change changes.Change, item changes.Item, state json.RawMessage) (Expense, error) {
	if item.Type != expenseItem || state == nil {
		return Expense{}, ErrNotFound
	}
	var stored expenseState
	if err := json.Unmarshal(state, &stored); err != nil {
		return Expense{}, fmt.Errorf("改动记录里的账目解不开: %w", err)
	}
	expense := stored.expense(item.ID, change.Person)
	expense.UpdatedAt = change.At
	return expense, nil
}

// expenseSubject 是账目这一种东西：现在什么样、写得回去吗、写回去（changes.Subject）。
type expenseSubject struct {
	keepDeleted time.Duration // 见 Options.KeepDeleted
	now         func() time.Time
}

func (expenseSubject) Current(ctx context.Context, tx *sql.Tx, id string) (*expenseState, error) {
	expense, err := liveExpense(ctx, tx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return stateOf(expense), nil
}

// Check：账目彻底删了的、要放回的图到期删了的，写不回去。最晚到什么时候 = 删掉（去掉那张图）以后留的天数。
func (s expenseSubject) Check(ctx context.Context, tx *sql.Tx, id string, target *expenseState) (time.Time, error) {
	var deleted sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM expenses WHERE id = ?`, id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, changes.ErrExpired
	}
	if err != nil || target == nil {
		return time.Time{}, err
	}
	ok, removed, err := imagesAvailable(ctx, tx, id, target.Images)
	if err != nil {
		return time.Time{}, err
	}
	if !ok {
		return time.Time{}, changes.ErrExpired
	}
	if deleted.Valid && (removed.IsZero() || deleted.Int64 < removed.Unix()) {
		removed = time.Unix(deleted.Int64, 0).UTC()
	}
	if removed.IsZero() || s.keepDeleted <= 0 {
		return time.Time{}, nil
	}
	return removed.Add(s.keepDeleted), nil
}

func (s expenseSubject) Write(ctx context.Context, tx *sql.Tx, id string, target *expenseState) error {
	now := s.now().UTC().Truncate(time.Second)
	if target == nil {
		err := markExpenseDeleted(ctx, tx, id, now)
		if errors.Is(err, ErrNotFound) {
			return changes.ErrExpired
		}
		return err
	}
	if _, err := s.Check(ctx, tx, id, target); err != nil {
		return err
	}
	expense := target.expense(id, "") // 行还在：属于谁、建的时间不改
	expense.UpdatedAt = now
	if err := putExpense(ctx, tx, expense); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE expenses SET deleted_at = NULL WHERE id = ?`, id); err != nil {
		return fmt.Errorf("恢复账目: %w", err)
	}
	return moveImages(ctx, tx, id, target.Images, now)
}

// record 做一次改动：write 在事务里改这一笔账，和改动记录一起提交。
func (s *Service) record(ctx context.Context, person string, action changes.Action, id string, write func(tx *sql.Tx) error) error {
	about := changes.About{Person: person, Actor: person, Kind: changes.KindExpense, Action: action}
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		if err := recorder.Watch(ctx, expenseItem, id); err != nil {
			return about, err
		}
		return about, write(tx)
	})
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

// UndoChange 实现 changes.Source：删掉的账恢复，去掉的图放回；向量由后台按写回去的内容重算。
func (s *Service) UndoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.rewrite(ctx, person, id, s.log.Undo)
}

// RedoChange 实现 changes.Source。
func (s *Service) RedoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.rewrite(ctx, person, id, s.log.Redo)
}

func (s *Service) rewrite(ctx context.Context, person, id string,
	write func(ctx context.Context, viewer changes.Viewer, id string) (changes.Change, error)) (changes.Change, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	change, err := write(ctx, viewer(person), id)
	if err != nil {
		return changes.Change{}, err
	}
	for _, item := range change.Items {
		s.index.Remove(vectorKey{person, item.ID})
	}
	s.poke()
	return change, nil
}
