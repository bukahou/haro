package expenses

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 固定支出的哪几次（fixed_cost_slots）：
//
//   - 每次不一样的，到日子了在等主人说这次多少，一直没说的一次一次留着（MaxAsks 次以内），各说各的。有一笔在用的账是那一次的，就是答过了：
//     这是现算的，所以那笔账删了、撤销了（拍来的单据也一样），那一次又回到在等。答过很久了的（answeredKept）不再留着：翻出老账来删，不会又问一遍。
//   - 金额固定的、提前付了的那一次也留着：那笔账撤销了要接着等，不然那天既不记也不问。
//   - 还没到日子、主人先说了这次多少的，记着这个数，到那天照它记（RecordDue），账的日子是那一天。
//   - 攒得太多的，最早的几次去掉不等了，写进那个月的小结（Unrecorded）。

// MaxAsks：一条固定支出最多留几次没说的，再多去掉最早的。来历：App 第 8 批的方案（每月一次的留一年）
const MaxAsks = 12

// answeredKept：答过的那一次再留多少天。定值：比改动记录撤得了的 30 天长，两个月前的账删了多半是在理旧账
const answeredKept = 62

// droppedKept：去掉了的记着多久：上月小结最晚次月 7 号出，留得比两个月长就够。定值
const droppedKept = 70

// 一次现在怎样（存进库里）。
const (
	slotAsked   = "asked"
	slotSaid    = "said"
	slotDropped = "dropped"
)

// openSlot 是「还在等主人说」的条件，用在 fixed_cost_slots AS slot 上。
const openSlot = `slot.state = '` + slotAsked + `' AND NOT EXISTS (SELECT 1 FROM expenses AS paid WHERE paid.fixed_cost_id = slot.fixed_cost_id AND paid.fixed_day = slot.day AND paid.deleted_at IS NULL)`

// parseDays 解开 JSON 数组写的几天。
func parseDays(data string) (days []time.Time, err error) {
	var texts []string
	if err := json.Unmarshal([]byte(data), &texts); err != nil {
		return nil, err
	}
	for _, text := range texts {
		day, err := parseDay(text)
		if err != nil {
			return nil, err
		}
		days = append(days, day)
	}
	return days, nil
}

func putSlot(ctx context.Context, tx *sql.Tx, f FixedCost, day time.Time, state string, amount *money.Amount, since time.Time) error {
	var micros any
	currency := ""
	if amount != nil {
		micros, currency = amount.Micros, amount.Currency
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO fixed_cost_slots (fixed_cost_id, person, day, state, amount_micros, currency, since) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (fixed_cost_id, day) DO UPDATE SET state = excluded.state, amount_micros = excluded.amount_micros, currency = excluded.currency, since = excluded.since`,
		f.ID, f.Person, dayText(day), state, micros, currency, dayText(since)); err != nil {
		return fmt.Errorf("存固定支出的一次: %w", err)
	}
	return nil
}

func dropSlots(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM fixed_cost_slots WHERE `+where, args...); err != nil {
		return fmt.Errorf("去掉固定支出的一次: %w", err)
	}
	return nil
}

// putSaid 让库里先说好的那个数和 f.Said 一样。
func putSaid(ctx context.Context, tx *sql.Tx, f FixedCost) error {
	if err := dropSlots(ctx, tx, `fixed_cost_id = ? AND state = ?`, f.ID, slotSaid); err != nil || f.Said == nil || f.Next.IsZero() {
		return err
	}
	return putSlot(ctx, tx, f, f.Next, slotSaid, f.Said, f.Next)
}

// ask 开始等 day 那一次；攒得太多的去掉最早的几次。
func (s *Service) ask(ctx context.Context, tx *sql.Tx, f *FixedCost, day time.Time) error {
	today := s.today()
	if err := putSlot(ctx, tx, *f, day, slotAsked, nil, today); err != nil {
		return err
	}
	f.Asks = append(slices.Clone(f.Asks), day)
	if len(f.Asks) <= MaxAsks {
		return nil
	}
	for ; len(f.Asks) > MaxAsks; f.Asks = f.Asks[1:] {
		if err := putSlot(ctx, tx, *f, f.Asks[0], slotDropped, nil, today); err != nil {
			return err
		}
		s.logger.Info("固定支出攒了太多次没说多少：最早的不等了", "id", f.ID, "day", dayText(f.Asks[0]))
	}
	return dropSlots(ctx, tx, `state = ? AND since < ?`, slotDropped, dayText(today.AddDate(0, 0, -droppedKept)))
}

// dropAnswered 不再留着答过很久了的几次。
func (s *Store) dropAnswered(ctx context.Context, before time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM fixed_cost_slots AS slot WHERE slot.state = ? AND slot.day < ? AND NOT (`+openSlot+`)`, slotAsked, dayText(before)); err != nil {
		return fmt.Errorf("清掉答过很久的固定支出: %w", err)
	}
	return nil
}

// slotFor 是说的是哪一次。dueOn 是写明的那一天：不在等、也不是下一次的 ErrNotDue；零值 = 没说是哪次：最近在等的那次，没有在等的是下一次，都没有的 ErrState。
func (s *Service) slotFor(f FixedCost, dueOn time.Time) (time.Time, error) {
	next := !f.Next.IsZero() && !f.Paused
	switch {
	case !dueOn.IsZero() && (slices.ContainsFunc(f.Asks, dueOn.Equal) || next && f.Next.Equal(dueOn)):
		return dueOn, nil
	case !dueOn.IsZero():
		return time.Time{}, ErrNotDue
	case len(f.Asks) > 0:
		return f.Asks[len(f.Asks)-1], nil
	case next:
		return f.Next, nil
	}
	return time.Time{}, ErrState
}

// settleSlot 记下 day 那次有着落了：是下一次的，挪到再下一次。none 是这次没有：不再等了；不然那次的账删了、撤销了还会接着等：已经挪到再下一次，不等就再也不记了。
func (s *Service) settleSlot(ctx context.Context, tx *sql.Tx, f FixedCost, day time.Time, none bool) error {
	if f.Next.Equal(day) {
		rule, err := f.rule()
		if err != nil {
			return err
		}
		f.Last, f.Next, f.Said = day, rule.After(day, false), nil
	}
	var err error
	switch asked := slices.ContainsFunc(f.Asks, day.Equal); {
	case none:
		err = dropSlots(ctx, tx, `fixed_cost_id = ? AND day = ?`, f.ID, dayText(day))
	case !asked:
		err = putSlot(ctx, tx, f, day, slotAsked, nil, s.today())
	}
	if err != nil {
		return err
	}
	return putFixed(ctx, tx, f)
}

// slotTaken 判断删掉的这笔账是哪条固定支出的哪一次，而那一次已经另外有一笔在用的账了。因为认成同一笔才删掉的，认上的那笔不算：找回时跟着解开（settledPair）。
func slotTaken(ctx context.Context, db sqliteschema.Querier, expenseID string) (taken bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM expenses AS gone JOIN expenses AS other ON other.fixed_cost_id = gone.fixed_cost_id AND other.fixed_day = gone.fixed_day
		AND other.id <> gone.id AND other.id <> gone.settled_by AND other.deleted_at IS NULL WHERE gone.id = ? AND gone.fixed_cost_id <> '')`, expenseID).Scan(&taken)
	return taken, err
}

// settledPair 是主人说「就是同一笔」的两笔账：删掉的自动记的那笔 dropped，留下来、算作那一次的 kept。
type settledPair struct{ dropped, kept string }

// link 让 kept 算作 dropped 的那一次；kept 之后又算作别的一次了的，不动。
func (p settledPair) link(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE expenses SET settled_by = ? WHERE id = ?`, p.kept, p.dropped); err != nil {
		return fmt.Errorf("记下认成了哪一笔: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE expenses SET fixed_auto = 0, (fixed_cost_id, fixed_day) = (SELECT fixed_cost_id, fixed_day FROM expenses WHERE id = ?)
		WHERE id = ? AND fixed_cost_id = ''`, p.dropped, p.kept); err != nil {
		return fmt.Errorf("记下是哪条固定支出: %w", err)
	}
	return nil
}

// unlink 是认错了：kept 变回一笔平常的账。
func (p settledPair) unlink(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE expenses SET fixed_cost_id = '', fixed_day = '' WHERE id = ? AND (fixed_cost_id, fixed_day) = (SELECT fixed_cost_id, fixed_day FROM expenses WHERE id = ?)`,
		p.kept, p.dropped); err != nil {
		return fmt.Errorf("解开认成同一笔的: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE expenses SET settled_by = '' WHERE id = ?`, p.dropped); err != nil {
		return fmt.Errorf("解开认成同一笔的: %w", err)
	}
	return nil
}

// AskingFixed 是 person 在等他说「这次多少」的几条，最近轮到的在前；停了的不问。
func (s *Service) AskingFixed(ctx context.Context, person string) ([]FixedCost, error) {
	list, err := queryFixed(ctx, s.store.db, `deleted_at IS NULL AND paused = 0 AND person = ? ORDER BY id`, person)
	list = slices.DeleteFunc(list, func(f FixedCost) bool { return len(f.Asks) == 0 })
	slices.SortStableFunc(list, func(a, b FixedCost) int { return b.Asks[len(b.Asks)-1].Compare(a.Asks[len(a.Asks)-1]) })
	return list, err
}

// Unrecorded 是一条固定支出没记上的几次。
type Unrecorded struct {
	Fixed FixedCost
	Days  []time.Time // 早的在前
}

// Unrecorded 是 month 那个月没记上的：那个月到日子、到现在还没说多少的，和那个月里攒得太多去掉了的（可能是更早的日子）。
func (s *Service) Unrecorded(ctx context.Context, person string, month time.Time) ([]Unrecorded, error) {
	first := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	from, to := dayText(first), dayText(first.AddDate(0, 1, 0))
	rows, err := s.store.db.QueryContext(ctx, `SELECT slot.fixed_cost_id, slot.day FROM fixed_cost_slots AS slot JOIN fixed_costs AS f ON f.id = slot.fixed_cost_id
		WHERE slot.person = ? AND f.deleted_at IS NULL AND f.paused = 0
			AND (`+openSlot+` AND slot.day >= ? AND slot.day < ? OR slot.state = '`+slotDropped+`' AND slot.since >= ? AND slot.since < ?) ORDER BY slot.day`, person, from, to, from, to)
	if err != nil {
		return nil, fmt.Errorf("读没记上的固定支出: %w", err)
	}
	defer rows.Close()
	missed := map[string][]time.Time{}
	for rows.Next() {
		var id, text string
		if err := rows.Scan(&id, &text); err != nil {
			return nil, fmt.Errorf("读没记上的固定支出: %w", err)
		}
		day, err := parseDay(text)
		if err != nil {
			return nil, err
		}
		missed[id] = append(missed[id], day)
	}
	if err := rows.Err(); err != nil || len(missed) == 0 {
		return nil, err
	}
	list, err := s.FixedCosts(ctx, person)
	if err != nil {
		return nil, err
	}
	var out []Unrecorded
	for _, f := range list {
		if days := missed[f.ID]; len(days) > 0 {
			out = append(out, Unrecorded{Fixed: f, Days: days})
		}
	}
	slices.SortStableFunc(out, func(a, b Unrecorded) int {
		return cmp.Or(a.Days[0].Compare(b.Days[0]), cmp.Compare(a.Fixed.Name, b.Fixed.Name))
	})
	return out, nil
}
