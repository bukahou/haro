package expenses

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/money"
)

// 看着像固定支出的规律：同一家店、同样的金额和币种，隔差不多一个月，连着 habitTimes 次。由代码找，不问模型；同一家店、同样金额只问一次，答过不要的不再问。
// 店名、金额、哪几天只留到他答为止；答过以后只留一个摘要（patternOf），认得出问过了。还没答、账已经都删了的，整条不要了（dropStaleHabits）。

// 怎么算有规律（定值）：每月一次的隔 28 到 31 天，遇到周末、放假前后各差几天。
const (
	habitTimes  = 3
	habitMinGap = 25 * 24 * time.Hour
	habitMaxGap = 36 * 24 * time.Hour
)

// Habit 是看出来的一个规律。Days 是看到的那几天，早的在前。
type Habit struct {
	ID, Person    string
	Name          string
	Category      string
	PaymentMethod string
	Amount        money.Amount
	Days          []time.Time
	FromOutside   bool
}

// 问过以后怎么答的（存进库里）。
const (
	habitAccepted  = "accepted"
	habitDismissed = "dismissed"
)

// patternOf 是哪家店、什么金额的摘要：问没问过按它认，从它看不出是哪家店。
func patternOf(expense Expense) string {
	sum := sha256.Sum256([]byte(expense.Person + "|" + nameKey(expense.Merchant) + "|" + expense.Total.Currency + "|" + strconv.FormatInt(expense.Total.Micros, 10)))
	return hex.EncodeToString(sum[:])
}

// FindHabits 找出还没问过的规律，记下来，返回新找到的几个。
func (s *Service) FindHabits(ctx context.Context, person string) ([]Habit, error) {
	since := s.startOf(s.today()).Add(-habitTimes * habitMaxGap)
	list, err := s.store.expenses(ctx, liveExpenses+` AND person = ? AND fixed_cost_id = '' AND total_micros > 0 AND spent_at >= ? ORDER BY spent_at, id`, person, since.Unix())
	if err != nil {
		return nil, err
	}
	fixed, err := s.FixedCosts(ctx, person)
	if err != nil {
		return nil, err
	}
	groups := map[string][]Expense{}
	for _, expense := range list {
		if nameKey(expense.Merchant) == "" || slices.ContainsFunc(fixed, func(f FixedCost) bool { return sameName(f.Name, expense.Merchant) }) {
			continue
		}
		groups[patternOf(expense)] = append(groups[patternOf(expense)], expense)
	}
	var found []Habit
	for pattern, expenses := range groups {
		days, ok := s.monthly(expenses)
		if !ok {
			continue
		}
		latest := expenses[len(expenses)-1]
		id, err := randomID()
		if err != nil {
			return nil, err
		}
		habit := Habit{ID: id, Person: person, Name: latest.Merchant, Category: latest.Category, PaymentMethod: latest.PaymentMethod, Amount: latest.Total, Days: days,
			FromOutside: latest.FromOutside}
		added, err := s.store.addHabit(ctx, habit, pattern, s.now())
		if err != nil {
			return nil, err
		}
		if added {
			found = append(found, habit)
		}
	}
	slices.SortFunc(found, func(a, b Habit) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return found, nil
}

// monthly 看最近 habitTimes 次是不是各隔差不多一个月、现在还在继续；中间多买过几次的（同一家咖啡店、同样的价钱）不算。
func (s *Service) monthly(expenses []Expense) (days []time.Time, ok bool) {
	for _, expense := range expenses {
		if day := dayOf(expense.SpentAt.In(s.location)); len(days) == 0 || !days[len(days)-1].Equal(day) {
			days = append(days, day)
		}
	}
	if len(days) < habitTimes || s.today().Sub(days[len(days)-1]) > habitMaxGap {
		return nil, false
	}
	for i := 1; i < len(days); i++ {
		if gap := days[i].Sub(days[i-1]); gap < habitMinGap || gap > habitMaxGap {
			return nil, false
		}
	}
	return days[len(days)-habitTimes:], true
}

func (s *Store) addHabit(ctx context.Context, habit Habit, pattern string, at time.Time) (bool, error) {
	days := make([]string, 0, len(habit.Days))
	for _, day := range habit.Days {
		days = append(days, dayText(day))
	}
	data, err := json.Marshal(days)
	if err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO fixed_cost_hints (id, person, pattern, name, category, payment_method, currency, amount_micros, days, from_outside, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (person, pattern) DO NOTHING`, habit.ID, habit.Person, pattern, habit.Name, habit.Category, habit.PaymentMethod,
		habit.Amount.Currency, habit.Amount.Micros, string(data), habit.FromOutside, at.Unix())
	if err != nil {
		return false, fmt.Errorf("记下像固定支出的规律: %w", err)
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// Habits 是 person 还没答的几个规律，早看出来的在前。
func (s *Service) Habits(ctx context.Context, person string) ([]Habit, error) {
	return s.store.habits(ctx, `person = ? AND answer = '' ORDER BY created_at, name, id`, person)
}

func (s *Store) habits(ctx context.Context, where string, args ...any) ([]Habit, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, person, name, category, payment_method, currency, amount_micros, days, from_outside FROM fixed_cost_hints WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读像固定支出的规律: %w", err)
	}
	defer rows.Close()
	var list []Habit
	for rows.Next() {
		var habit Habit
		var days string
		if err := rows.Scan(&habit.ID, &habit.Person, &habit.Name, &habit.Category, &habit.PaymentMethod, &habit.Amount.Currency, &habit.Amount.Micros, &days, &habit.FromOutside); err != nil {
			return nil, fmt.Errorf("读像固定支出的规律: %w", err)
		}
		if habit.Days, err = parseDays(days); err != nil {
			return nil, fmt.Errorf("规律 %s 的日子解不开: %w", habit.ID, err)
		}
		list = append(list, habit)
	}
	return list, rows.Err()
}

// dropStaleHabits 去掉照着的账都删了、还没答的规律：店名、金额不能比账留得久。
func (s *Service) dropStaleHabits(ctx context.Context) error {
	open, err := s.store.habits(ctx, `answer = ''`)
	if err != nil {
		return err
	}
	for _, habit := range open {
		same, err := s.store.expenses(ctx, liveExpenses+` AND person = ? AND currency = ? AND total_micros = ?`, habit.Person, habit.Amount.Currency, habit.Amount.Micros)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(same, func(expense Expense) bool { return sameName(expense.Merchant, habit.Name) }) {
			continue
		}
		if _, err := s.store.db.ExecContext(ctx, `DELETE FROM fixed_cost_hints WHERE id = ? AND answer = ''`, habit.ID); err != nil {
			return fmt.Errorf("去掉账都删了的规律: %w", err)
		}
	}
	return nil
}

// answerHabit 记下怎么答的，店名、金额这些清空；不是他的、答过了的 ErrNotFound。
func answerHabit(ctx context.Context, tx *sql.Tx, person, id, answer string) error {
	result, err := tx.ExecContext(ctx, `UPDATE fixed_cost_hints SET answer = ?, name = '', category = '', payment_method = '', currency = '', amount_micros = 0, days = '[]', from_outside = 0
		WHERE id = ? AND person = ? AND answer = ''`, answer, id, person)
	if err != nil {
		return fmt.Errorf("记下规律怎么答的: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return cmp.Or(err, ErrNotFound)
	}
	return nil
}

// DismissHabit 不当固定支出，不再问。
func (s *Service) DismissHabit(ctx context.Context, person, id string) error {
	return s.within(ctx, func(tx *sql.Tx) error { return answerHabit(ctx, tx, person, id, habitDismissed) })
}

// AcceptHabit 照规律加成固定支出：每月一次，从最近那次的下个月起，日子照最近那次；都在月底的是每月最后一天，29、30 号的记在 28 号（没有那天的月份会跳过）。
// 已经有一样的一条了，就是它。
func (s *Service) AcceptHabit(ctx context.Context, person, id, language string) (FixedCost, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	list, err := s.store.habits(ctx, `person = ? AND id = ? AND answer = ''`, person, id)
	if err != nil {
		return FixedCost{}, err
	}
	if len(list) == 0 {
		return FixedCost{}, ErrNotFound
	}
	habit := list[0]
	last := habit.Days[len(habit.Days)-1]
	rule, start := "FREQ=MONTHLY", time.Date(last.Year(), last.Month()+1, min(last.Day(), 28), 0, 0, 0, 0, time.UTC)
	if !slices.ContainsFunc(habit.Days, func(day time.Time) bool { return day.AddDate(0, 0, 1).Day() != 1 }) {
		rule, start = "FREQ=MONTHLY;BYMONTHDAY=-1", time.Date(last.Year(), last.Month()+2, 0, 0, 0, 0, 0, time.UTC)
	}
	category := habit.Category
	if ok, err := s.knownCategory(ctx, person, category); err != nil {
		return FixedCost{}, err
	} else if !ok {
		category = ""
	}
	created, err := s.newFixed(ctx, person, FixedInput{Name: habit.Name, Category: category, PaymentMethod: habit.PaymentMethod, Currency: habit.Amount.Currency, Amount: habit.Amount.Decimal(),
		Rule: rule, Start: start, Source: SourceHint, Language: language, FromOutside: habit.FromOutside})
	if have, already := AlreadyFixed(err); already {
		return have, s.within(ctx, func(tx *sql.Tx) error { return answerHabit(ctx, tx, person, id, habitAccepted) })
	}
	if err != nil {
		return FixedCost{}, err
	}
	err = s.recordFixed(ctx, person, changes.ActionCreated, created.ID, func(tx *sql.Tx) error {
		return errors.Join(answerHabit(ctx, tx, person, id, habitAccepted), s.insertFixed(ctx, tx, created))
	})
	return created, err
}
