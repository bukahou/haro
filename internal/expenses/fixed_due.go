package expenses

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 到日子了：金额固定的记一笔，每次不一样的开始问。
//
// 和主人自己记的对上：那天前后 fixedNearDays 天以内已经有一笔同样名字、同样金额、还不属于哪条固定支出的，就是这一次，认下来、不另记。名字不一样的看不出来，
// 照记；口头记的时候由工具提醒模型问一句（MaybeFixed、SettleWith）。之后交来的小票和自动记的那笔，由认小票那一步认出来合并（sameAmount）。

// fixedNearDays：付款的日子和写明的日子最多差几天。定值：遇到周末、放假顺延，几天；再远就碰到别的账了
const fixedNearDays = 7

// FiledFixed 是到日子自动记的（改动记录里怎么入账的）。
const FiledFixed = "fixed"

// RecordDue 把到了日子的都记上（停机错过的照该记的日子补），返回记了几笔。serves 判断这个人现在还给不给记：账号停用了的先不记，恢复以后补上。
func (s *Service) RecordDue(ctx context.Context, serves func(person string) bool) (recorded int, err error) {
	s.changing.Lock() // 和改账、改固定支出排开
	defer s.changing.Unlock()
	today := s.today()
	due, err := queryFixed(ctx, s.store.db, `deleted_at IS NULL AND paused = 0 AND next_day <> '' AND next_day <= ? ORDER BY next_day, id`, dayText(today))
	if err != nil {
		return 0, err
	}
	var failed []error
	for _, f := range due {
		if !serves(f.Person) {
			continue
		}
		for !f.Next.IsZero() && !f.Next.After(today) {
			added, err := s.recordNext(ctx, &f)
			if err != nil { // 一条出错不耽误别的
				failed = append(failed, fmt.Errorf("固定支出 %s 的 %s: %w", f.ID, dayText(f.Next), err))
				break
			}
			recorded += added
		}
	}
	if recorded > 0 {
		s.poke()
	}
	return recorded, errors.Join(failed...)
}

// recordNext 处理 f 的下一次：记账（或者开始问）和挪到再下一次在同一个事务里。
func (s *Service) recordNext(ctx context.Context, f *FixedCost) (added int, err error) {
	rule, err := f.rule()
	if err != nil {
		return 0, err
	}
	day, due, after := f.Next, *f, *f
	if f.Said != nil { // 他先说好了这次多少
		due.Amount, due.Currency = f.Said, f.Said.Currency
	}
	after.Last, after.Next, after.Said, after.UpdatedAt = day, rule.After(day, false), nil, f.UpdatedAt // 自己往后挪不算改动
	expense, err := s.fixedExpense(ctx, due, day)
	if err != nil {
		return 0, err
	}
	expense.FixedAuto = true
	about := changes.About{Person: f.Person, Actor: f.Person, Kind: changes.KindExpense, Action: changes.ActionCreated, Extra: filingNote{FiledBy: FiledFixed}}
	_, err = s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		if err := recorder.Watch(ctx, expenseItem, expense.ID); err != nil { // 没记成新的一笔时不留改动记录
			return about, err
		}
		settled, err := settledOn(ctx, tx, f.ID, day)
		if err != nil {
			return about, err
		}
		if !settled {
			if settled, err = s.adoptRecorded(ctx, tx, due, day); err != nil {
				return about, err
			}
		}
		if !settled && due.Amount != nil {
			if err := putExpense(ctx, tx, expense); err != nil {
				return about, err
			}
			added = 1
		}
		if f.Amount == nil { // 每次不一样的：没记上的在等他说；照先说好的记了的，那笔撤销了也接着等
			after.MentionedOn = ""
			if err := s.ask(ctx, tx, &after, day); err != nil {
				return about, err
			}
		}
		return about, putFixed(ctx, tx, after)
	})
	if err != nil {
		return 0, err
	}
	s.logger.Info("固定支出到日子了", "id", f.ID, "day", dayText(day), "recorded", added == 1, "asking", len(after.Asks), "next", dayText(after.Next))
	*f = after
	return added, nil
}

// fixedExpense 是 f 在 day 那天的一笔账；金额没定的合计是零。
func (s *Service) fixedExpense(ctx context.Context, f FixedCost, day time.Time) (Expense, error) {
	spent, amount := s.noonOf(day), money.Amount{Currency: f.Currency}
	if f.Amount != nil {
		amount = *f.Amount
	}
	expense, err := s.expenseWith(ctx, f.Person, Draft{Merchant: f.Name, SpentAt: &spent, Currency: f.Currency, Total: amount.Decimal(), PaymentMethod: f.PaymentMethod,
		Category: f.Category, Note: f.Note, FromOutside: f.FromOutside}, f.Category) // 分类删掉了也照记
	expense.FixedCostID, expense.FixedDay = f.ID, dayText(day)
	return expense, err
}

// settledOn 判断这一条的这一天记过没有（撤销了的也算记过）。
func settledOn(ctx context.Context, db sqliteschema.Querier, id string, day time.Time) (settled bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM expenses WHERE fixed_cost_id = ? AND fixed_day = ?)`, id, dayText(day)).Scan(&settled)
	return settled, err
}

// adoptRecorded 找主人自己已经记过的那一笔，认成 f 在 day 那天的一次。每次不一样的不找：金额对不上，看不出来。
func (s *Service) adoptRecorded(ctx context.Context, tx *sql.Tx, f FixedCost, day time.Time) (bool, error) {
	if f.Amount == nil {
		return false, nil
	}
	near, err := queryExpenses(ctx, tx, liveExpenses+` AND person = ? AND currency = ? AND total_micros = ? AND fixed_cost_id = '' AND spent_at >= ? AND spent_at < ?
		ORDER BY spent_at DESC, id`, f.Person, f.Currency, f.Amount.Micros, s.startOf(day.AddDate(0, 0, -fixedNearDays)).Unix(), s.startOf(day.AddDate(0, 0, fixedNearDays+1)).Unix())
	if err != nil {
		return false, err
	}
	at := slices.IndexFunc(near, func(expense Expense) bool { return sameName(expense.Merchant, f.Name) })
	if at < 0 {
		return false, nil
	}
	s.logger.Info("固定支出：主人自己记过这一次了", "id", f.ID, "day", dayText(day), "expense", near[at].ID)
	return true, linkFixed(ctx, tx, near[at].ID, f.ID, day)
}

// startOf 是 day 那天 00:00（家里的时区）。
func (s *Service) startOf(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, s.location)
}

// linkFixed 记下这笔账是哪条固定支出哪天的那次。不算改动：账目上写的什么都没变。
func linkFixed(ctx context.Context, tx *sql.Tx, expenseID, fixedID string, day time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE expenses SET fixed_cost_id = ?, fixed_day = ?, fixed_auto = 0 WHERE id = ?`, fixedID, dayText(day), expenseID)
	if err != nil {
		return fmt.Errorf("记下是哪条固定支出: %w", err)
	}
	return nil
}

// sameName 判断两个名字是不是一样：不看空白、标点、大小写。
func sameName(a, b string) bool { return nameKey(a) == nameKey(b) }

func nameKey(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
}

// Answered 是说了「这次多少」以后。
type Answered struct {
	Fixed   FixedCost // 记好以后的
	Day     time.Time // 说的是哪一次
	Expense *Expense  // 记下的那一笔；nil = 这次没有，或者还没到日子（先记着这个数，到那天照它记）
}

// AnswerFixed 说一次多少（十进制写法；currency 空 = 这一条的币种；dueOn 见 slotFor）。到了日子的记一笔账，日子是那一次的日子；还没到的先记着这个数，
// 到那天照它记。
func (s *Service) AnswerFixed(ctx context.Context, person, id string, dueOn time.Time, amount, currency string) (Answered, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	f, err := s.FixedCost(ctx, person, id)
	if err != nil {
		return Answered{}, err
	}
	day, err := s.slotFor(f, dueOn)
	if err != nil {
		return Answered{}, err
	}
	paid, err := positiveAmount(amount, cmp.Or(currency, f.Currency))
	if err != nil {
		return Answered{}, err
	}
	if day.After(s.today()) {
		f.Said = &paid
		err = s.within(ctx, func(tx *sql.Tx) error { return putFixed(ctx, tx, f) })
		return Answered{Fixed: f, Day: day}, err
	}
	answered := f
	answered.Amount, answered.Currency = &paid, paid.Currency
	expense, err := s.fixedExpense(ctx, answered, day)
	if err != nil {
		return Answered{}, err
	}
	if now := s.now().UTC().Truncate(time.Second); expense.SpentAt.After(now) { // 当天上午说的：不写成还没到的中午
		expense.SpentAt = now
	}
	err = s.record(ctx, person, changes.ActionCreated, expense.ID, func(tx *sql.Tx) error {
		if err := putExpense(ctx, tx, expense); err != nil {
			return err
		}
		return s.settleSlot(ctx, tx, f, day, false)
	})
	if err != nil {
		return Answered{}, err
	}
	s.poke()
	f, err = s.FixedCost(ctx, person, id)
	return Answered{Fixed: f, Day: day, Expense: &expense}, err
}

// SkipFixed 是那一次没有（dueOn 见 slotFor）：在等的不再等；下一次的跳过去。
func (s *Service) SkipFixed(ctx context.Context, person, id string, dueOn time.Time) (Answered, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	f, err := s.FixedCost(ctx, person, id)
	if err != nil {
		return Answered{}, err
	}
	day, err := s.slotFor(f, dueOn)
	if err != nil {
		return Answered{}, err
	}
	if err := s.within(ctx, func(tx *sql.Tx) error { return s.settleSlot(ctx, tx, f, day, true) }); err != nil {
		return Answered{}, err
	}
	f, err = s.FixedCost(ctx, person, id)
	return Answered{Fixed: f, Day: day}, err
}

// SettleWith 是「这笔账就是这条固定支出的一次」：认下来，那次不再等、不再记；已经自动记过的，自动的那笔删掉（能撤销）。dueOn 是哪一次；
// 零值 = 日子最近的那次，离得太远的 ErrNotThisOne。
func (s *Service) SettleWith(ctx context.Context, person, id, expenseID string, dueOn time.Time) (FixedCost, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	f, err := s.FixedCost(ctx, person, id)
	if err != nil {
		return FixedCost{}, err
	}
	expense, err := s.Expense(ctx, person, expenseID)
	if err != nil {
		return FixedCost{}, err
	}
	if expense.FixedCostID == f.ID {
		return f, nil
	}
	spent := dayOf(expense.SpentAt.In(s.location))
	fits := func(day time.Time) bool {
		if !dueOn.IsZero() {
			return day.Equal(dueOn)
		}
		return !day.IsZero() && spent.Sub(day).Abs() <= fixedNearDays*24*time.Hour
	}
	recorded, err := s.store.expenses(ctx, liveExpenses+` AND person = ? AND fixed_cost_id = ? ORDER BY fixed_day DESC LIMIT ?`, person, f.ID, MaxAsks)
	if err != nil {
		return FixedCost{}, err
	}
	type slot struct {
		day     time.Time
		already *Expense // 已经记过的那笔；nil = 还没有
	}
	var slots []slot
	for i := range recorded {
		day, err := parseDay(recorded[i].FixedDay)
		if err != nil {
			return FixedCost{}, err
		}
		slots = append(slots, slot{day, &recorded[i]})
	}
	for _, day := range f.Asks {
		slots = append(slots, slot{day: day})
	}
	if !f.Paused {
		slots = append(slots, slot{day: f.Next})
	}
	slots = slices.DeleteFunc(slots, func(s slot) bool { return !fits(s.day) })
	if len(slots) == 0 {
		if !dueOn.IsZero() {
			return FixedCost{}, ErrNotDue
		}
		return FixedCost{}, ErrNotThisOne
	}
	this := slices.MinFunc(slots, func(a, b slot) int { return cmp.Compare(spent.Sub(a.day).Abs(), spent.Sub(b.day).Abs()) })
	if this.already == nil {
		if err := s.within(ctx, func(tx *sql.Tx) error {
			if err := linkFixed(ctx, tx, expense.ID, f.ID, this.day); err != nil {
				return err
			}
			return s.settleSlot(ctx, tx, f, this.day, false)
		}); err != nil {
			return FixedCost{}, err
		}
		return s.FixedCost(ctx, person, id)
	}
	now := s.now().UTC().Truncate(time.Second)
	if err := s.record(ctx, person, changes.ActionDeleted, this.already.ID, func(tx *sql.Tx) error {
		if err := markExpenseDeleted(ctx, tx, this.already.ID, now); err != nil {
			return err
		}
		return linkFixed(ctx, tx, expense.ID, f.ID, this.day)
	}); err != nil {
		return FixedCost{}, err
	}
	s.logger.Info("固定支出：自动记的和主人记的是同一笔，留主人记的", "id", f.ID, "day", dayText(this.day), "kept", expense.ID, "dropped", this.already.ID)
	s.index.Remove(vectorKey{person, this.already.ID})
	return s.FixedCost(ctx, person, id)
}

// Likely 是一笔刚记的账可能就是哪条固定支出的哪一次。
type Likely struct {
	Fixed FixedCost
	Day   time.Time
	// Recorded：那一次已经自动记过了
	Recorded bool
}

// MaybeFixed 看 expense 像不像某条固定支出的一次：日子差不多，名字一样或者金额一样。没有的 ok 为 false。只是提醒，要主人说了才算（SettleWith）。
func (s *Service) MaybeFixed(ctx context.Context, person string, expense Expense) (likely Likely, ok bool, err error) {
	if expense.FixedCostID != "" {
		return Likely{}, false, nil
	}
	list, err := s.FixedCosts(ctx, person)
	if err != nil {
		return Likely{}, false, err
	}
	spent := dayOf(expense.SpentAt.In(s.location))
	for _, f := range list {
		if f.Paused || !sameName(f.Name, expense.Merchant) && (f.Amount == nil || *f.Amount != expense.Total) {
			continue
		}
		type slot struct {
			day      time.Time
			recorded bool
		}
		var slots []slot
		for _, day := range slices.Backward(f.Asks) {
			slots = append(slots, slot{day, false})
		}
		for _, slot := range append(slots, slot{f.Last, true}, slot{f.Next, false}) {
			if slot.day.IsZero() || spent.Sub(slot.day).Abs() > fixedNearDays*24*time.Hour {
				continue
			}
			if slot.recorded {
				if slot.recorded, err = s.store.liveOn(ctx, f.ID, slot.day); err != nil || !slot.recorded { // 撤销了的、这次没有的
					continue
				}
			}
			return Likely{Fixed: f, Day: slot.day, Recorded: slot.recorded}, true, nil
		}
	}
	return Likely{}, false, err
}

func (s *Store) liveOn(ctx context.Context, id string, day time.Time) (live bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM expenses WHERE fixed_cost_id = ? AND fixed_day = ? AND deleted_at IS NULL)`, id, dayText(day)).Scan(&live)
	return live, err
}

// NoteMentioned 记下 day 那天在对话里顺便问过这几条了。
func (s *Service) NoteMentioned(ctx context.Context, ids []string, day time.Time) error {
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = s.store.db.ExecContext(ctx, `UPDATE fixed_costs SET mentioned_on = ? WHERE id IN (SELECT value FROM json_each(?))`, dayText(day), string(list))
	return err
}

func (s *Service) within(ctx context.Context, run func(tx *sql.Tx) error) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}
