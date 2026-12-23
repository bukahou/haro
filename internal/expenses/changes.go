package expenses

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
)

// 账目的改动记录（internal/changes）：入账、手记、改、换图、删都记，和账目在同一个事务里。小票在入账之前的改动、分类不记。
//
// 小票自己没有改动记录（旧版的程序不认得，会整张清单读不出来）：它跟着账目走。入账的那次改动撤销时，小票回到「解析好了」、图还给它；
// 找回时再收回来（withReceipt）。合并也一样：撤销 = 拆开，两边都回到原来的样子。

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

// Check：账目彻底删了的、要放回的图到期删了的、图还给了小票而小票之后又动过的，写不回去。最晚到什么时候 = 删掉（去掉那张图）以后留的天数。
func (s expenseSubject) Check(ctx context.Context, tx *sql.Tx, id string, target *expenseState) (time.Time, error) {
	var deleted sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM expenses WHERE id = ?`, id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, changes.ErrExpired
	}
	if err != nil || target == nil {
		return time.Time{}, err
	}
	removed, err := imagesAvailable(ctx, tx, id, target.ReceiptID, target.Images)
	if err != nil {
		return time.Time{}, err
	}
	if deleted.Valid {
		if taken, err := slotTaken(ctx, tx, id); err != nil {
			return time.Time{}, err
		} else if taken { // 固定支出的那一次已经另外记过了：放回去就记两遍
			return time.Time{}, changes.ErrChanged
		}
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
	return s.recordWith(ctx, person, action, nil, id, write)
}

// recordWith 同 record，另外在改动记录里写上 extra（nil = 没有）。
func (s *Service) recordWith(ctx context.Context, person string, action changes.Action, extra any, id string, write func(tx *sql.Tx) error) error {
	about := changes.About{Person: person, Actor: person, Kind: changes.KindExpense, Action: action, Extra: extra}
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		if err := recorder.Watch(ctx, expenseItem, id); err != nil {
			return about, err
		}
		return about, write(tx)
	})
	return err
}

// filingNote 是改动里一起记下的（changes.About.Extra）。
type filingNote struct {
	FiledBy string `json:"filed_by,omitempty"` // 入账的：FiledByOwner、FiledAuto、FiledFixed
	// SettledBy：删掉的是到日子自动记的那笔，因为主人说另外这一笔就是那次（见 settledPair）
	SettledBy string `json:"settled_by,omitempty"`
}

func noteOf(change changes.Change) (note filingNote, err error) {
	if len(change.Extra) == 0 {
		return note, nil
	}
	if err := json.Unmarshal(change.Extra, &note); err != nil {
		return note, fmt.Errorf("改动记录里怎么入账的解不开: %w", err)
	}
	return note, nil
}

// recordFiling 是入账的那次改动：账目 expense 是新的一笔，或者合进去以后的那一笔（receipt.Merged）。改动的编号写在小票上。
// parsed 为 true 时小票还在「解析中」，先把读出来的草稿存下，和入账一起成、一起不成。
func (s *Service) recordFiling(ctx context.Context, receipt Receipt, expense Expense, parsed bool) error {
	about := changes.About{Person: receipt.Person, Actor: receipt.Person, Kind: changes.KindExpense, Action: changes.ActionCreated,
		Extra: filingNote{FiledBy: receipt.FiledBy}}
	if receipt.Merged {
		about.Action = changes.ActionUpdated
	}
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		if parsed {
			if err := finishParse(ctx, tx, receipt); err != nil {
				return about, err
			}
		}
		if err := recorder.Watch(ctx, expenseItem, expense.ID); err != nil {
			return about, err
		}
		var err error
		if receipt.ChangeID, err = recorder.ChangeID(); err != nil {
			return about, err
		}
		if err := fileReceipt(ctx, tx, receipt, expense); err != nil || expense.FixedCostID == "" || receipt.Merged {
			return about, err
		}
		day, err := parseDay(expense.FixedDay) // 新记的，是固定支出的哪一次：那次有着落了
		if err != nil {
			return about, err
		}
		fixed, err := liveFixed(ctx, tx, receipt.Person, expense.FixedCostID)
		if err != nil {
			return about, err
		}
		return about, s.settleSlot(ctx, tx, fixed, day, false)
	})
	return err
}

// Filing 是一次改动里入了哪张小票的账。
type Filing struct {
	ReceiptID string // 空 = 这次改动不是入账
	FiledBy   string // 见 Receipt.FiledBy；开始记之前的为空
	Merged    bool   // 合进了先前记过的一笔
	images    []string
	after     *expenseState
}

// FilingInChange 看一次改动是不是小票入账：新建的那笔带着小票，或者原来没有小票的一笔有了。
func FilingInChange(change changes.Change) (Filing, error) {
	if change.Kind != changes.KindExpense || change.Action != changes.ActionCreated && change.Action != changes.ActionUpdated || len(change.Items) == 0 {
		return Filing{}, nil
	}
	var states [2]*expenseState
	for i, state := range []json.RawMessage{change.Items[0].Before, change.Items[0].After} {
		if state == nil {
			continue
		}
		states[i] = &expenseState{}
		if err := json.Unmarshal(state, states[i]); err != nil {
			return Filing{}, fmt.Errorf("改动记录里的账目解不开: %w", err)
		}
	}
	before, after := states[0], states[1]
	if after == nil || after.ReceiptID == "" || before != nil && before.ReceiptID != "" {
		return Filing{}, nil
	}
	filing := Filing{ReceiptID: after.ReceiptID, Merged: before != nil, images: after.Images, after: after}
	if before != nil {
		filing.images = slices.DeleteFunc(slices.Clone(after.Images), func(image string) bool { return slices.Contains(before.Images, image) })
	}
	note, err := noteOf(change)
	filing.FiledBy = note.FiledBy
	return filing, err
}

// alongside 是撤销（redo = 找回）一次账目的改动时跟着做的：来自的小票，认成固定支出那一次的另一笔。
func (s *Service) alongside(redo bool) changes.Along {
	return func(ctx context.Context, tx *sql.Tx, change changes.Change) error {
		if change.Kind != changes.KindExpense {
			return nil
		}
		note, err := noteOf(change)
		if err != nil {
			return err
		}
		if note.SettledBy != "" {
			pair := settledPair{dropped: change.Items[0].ID, kept: note.SettledBy}
			if redo {
				return pair.link(ctx, tx)
			}
			return pair.unlink(ctx, tx)
		}
		return s.withReceipt(ctx, tx, change, redo)
	}
}

// withReceipt 在撤销（redo = 找回）一次入账时带上那张小票。
func (s *Service) withReceipt(ctx context.Context, tx *sql.Tx, change changes.Change, redo bool) error {
	filing, err := FilingInChange(change)
	if err != nil || filing.ReceiptID == "" {
		return err
	}
	now, expenseID := s.now().UTC().Truncate(time.Second), change.Items[0].ID
	if redo {
		return refileReceipt(ctx, tx, Receipt{ID: filing.ReceiptID, ExpenseID: expenseID, FiledBy: filing.FiledBy, Merged: filing.Merged, ChangeID: change.ID}, now)
	}
	draft := DraftOf(filing.after.expense(expenseID, change.Person))
	return returnReceipt(ctx, tx, Receipt{ID: filing.ReceiptID, Person: change.Person, Draft: &draft}, expenseID, filing.images, now)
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

// UndoChange 实现 changes.Source：删掉的账恢复，去掉的图放回，入了账的小票退回来；向量由后台按写回去的内容重算。
func (s *Service) UndoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.rewrite(ctx, person, id, s.log.UndoAlong, s.alongside(false))
}

// RedoChange 实现 changes.Source。
func (s *Service) RedoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.rewrite(ctx, person, id, s.log.RedoAlong, s.alongside(true))
}

func (s *Service) rewrite(ctx context.Context, person, id string,
	write func(ctx context.Context, viewer changes.Viewer, id string, along changes.Along) (changes.Change, error), along changes.Along) (changes.Change, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	change, err := write(ctx, viewer(person), id, along)
	if err != nil {
		return changes.Change{}, err
	}
	for _, item := range change.Items {
		s.index.Remove(vectorKey{person, item.ID})
	}
	s.poke()
	return change, nil
}
