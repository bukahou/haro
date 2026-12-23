package expenses

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/teambition/rrule-go"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/recurrence"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 固定支出（房租、订阅、水电）：金额固定的到日子自动记一笔，每次不一样的到日子问这次多少。
//
//   - 日子是家里的日子，写成那一天的 00:00 UTC，只当日期用；推算交给 internal/recurrence，和日程、要办的一样：每月 31 号的，没有 31 号的月份跳过，
//     月底用 BYMONTHDAY=-1。
//   - 一条固定支出的同一天只记一次，看账目里有没有「这一条、这一天」的（删掉的也算：撤销了的不再记）；记账和挪到下一次在同一个事务里，中间断了、
//     重启几次都一样。停机错过的，起来以后照该记的日子补。
//   - 改金额、改日子只管以后的。怎么到日子记、怎么和主人自己记的对上，见 fixed_due.go。

// MaxFixedCosts：每人最多几条（停了的也算）。定值：平常的家里十几条
const MaxFixedCosts = 100

// 固定支出从哪来的。
const (
	SourceChat = "chat"
	SourceApp  = "app"
	SourceHint = "hint" // 照看出来的规律加的
)

// 错误。
var (
	ErrFixedCostsFull = fmt.Errorf("固定支出已经有 %d 条，放不下了：先删掉一些", MaxFixedCosts)
	// ErrNotThisOne：说是固定支出的这一次，可是日子离得太远，对不上
	ErrNotThisOne = errors.New("这笔账的日子和这条固定支出对不上")
)

// FixedCost 是一条固定支出。Start、Next、Last、Asking 都是日子（00:00 UTC），零值 = 没有。
type FixedCost struct {
	ID, Person           string
	Name                 string // 记账时写在店名那一项
	Category             string
	PaymentMethod, Note  string
	Currency             string
	Amount               *money.Amount // nil = 每次不一样，到日子问
	Rule                 string
	Start                time.Time
	Paused               bool
	Source, Language     string
	FromOutside          bool
	CreatedAt, UpdatedAt time.Time

	Next   time.Time // 下一次；停了的也留着，重开时重新算
	Last   time.Time // 最近轮到的一次
	Asking time.Time // 正在问哪天的那次
	// MentionedOn 是哪天在对话里顺便问过了（YYYY-MM-DD）
	MentionedOn string
}

// Ended 判断是不是到头了（规则写明了次数、截止）。
func (f FixedCost) Ended() bool { return f.Next.IsZero() }

// FixedInput 是新建一条。
type FixedInput struct {
	Name, Category, PaymentMethod, Note string
	Currency                            string
	Amount                              string // 十进制写法；空 = 每次不一样
	Rule                                string
	Start                               time.Time
	Source, Language                    string
	FromOutside                         bool
}

// FixedPatch 是只改其中几项：nil = 不动。
type FixedPatch struct {
	Name, Category, PaymentMethod, Note *string
	Currency, Amount                    *string // Amount 空字符串 = 改成每次不一样
	Rule                                *string
	Start                               *time.Time
	Paused                              *bool
	FromOutside                         bool // 这次给的字可能来自别人写的内容
	ByOwner                             bool // 主人自己在 App 里打的字
}

// dayOf 是 t 在它自己时区里的那一天，写成 00:00 UTC；dayText、parseDay 是存进库的写法。
func dayOf(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func dayText(day time.Time) string {
	if day.IsZero() {
		return ""
	}
	return day.Format(time.DateOnly)
}

func parseDay(text string) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.DateOnly, text)
}

// today 是家里今天。
func (s *Service) today() time.Time { return dayOf(s.now().In(s.location)) }

// noonOf 是 day 那天中午（家里的时区）：自动记的账算在这个时候，设备在别的时区也还显示成那一天。
func (s *Service) noonOf(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, s.location).UTC()
}

var fixedRule = recurrence.Fields{Invalid: ErrInvalid, Start: "start", StartInText: "第一次的日子"}

func (f FixedCost) rule() (*rrule.RRule, error) { return fixedRule.Parse(f.Rule, f.Start, time.UTC) }

// normalize 核对主人写的几项，改成存的写法。current 是原来的分类：没换的，删掉了也照样留着。
func (s *Service) normalizeFixed(ctx context.Context, f *FixedCost, current string) error {
	invalid := func(rule string, values map[string]string, message, pointer string) error {
		return fieldissue.InBody(ErrInvalid, rule, values, message, pointer)
	}
	f.Name, f.PaymentMethod, f.Note, f.Rule = strings.Join(strings.Fields(f.Name), " "), strings.TrimSpace(f.PaymentMethod), strings.TrimSpace(f.Note), strings.TrimSpace(f.Rule)
	limit := map[string]string{"limit": strconv.Itoa(MaxTextRunes)}
	switch {
	case f.Name == "":
		return invalid("required", nil, "要写是什么（房租、电费……）", "name")
	case utf8.RuneCountInString(f.Name) > MaxTextRunes:
		return invalid("maxLength", limit, fmt.Sprintf("名字最多 %d 字", MaxTextRunes), "name")
	case utf8.RuneCountInString(f.PaymentMethod) > MaxTextRunes:
		return invalid("maxLength", limit, fmt.Sprintf("付款方式最多 %d 字", MaxTextRunes), "payment_method")
	case utf8.RuneCountInString(f.Note) > MaxNoteRunes:
		return invalid("maxLength", map[string]string{"limit": strconv.Itoa(MaxNoteRunes)}, fmt.Sprintf("说明最多 %d 字", MaxNoteRunes), "note")
	case f.Rule == "":
		return invalid("required", nil, "要写多久一次", "rrule")
	case f.Start.IsZero():
		return invalid("required", nil, "要写第一次是哪天", "start")
	}
	if f.Category != "" && f.Category != current {
		if ok, err := s.knownCategory(ctx, f.Person, f.Category); err != nil {
			return err
		} else if !ok {
			return invalid("category", nil, "没有这个分类", "category")
		}
	}
	if err := fixedRule.CheckTime(f.Start); err != nil {
		return err
	}
	if err := fixedRule.Check(f.Rule, f.Start, time.UTC, s.now()); err != nil {
		return err
	}
	rule, err := f.rule()
	if err != nil {
		return err
	}
	if second := rule.After(f.Start, false); !second.IsZero() && second.Sub(f.Start) < 24*time.Hour {
		return invalid("rrule_gap_day", nil, "最密一天一次", "rrule")
	}
	return nil
}

// amountOf 是 text 写的金额（空 = 每次不一样），连同币种。
func fixedAmount(text, currency string) (*money.Amount, string, error) {
	code, err := money.ParseCurrency(currency)
	if err != nil {
		return nil, "", fieldissue.InBody(ErrInvalid, "currency", nil, fmt.Sprintf("币种：%v", err), "currency")
	}
	if strings.TrimSpace(text) == "" {
		return nil, code, nil
	}
	amount, err := positiveAmount(text, code)
	return &amount, code, err
}

// positiveAmount 是大于 0 的金额。
func positiveAmount(text, currency string) (money.Amount, error) {
	amount, err := money.ParseAmount(text, currency)
	if err != nil {
		return money.Amount{}, fieldissue.InBody(ErrInvalid, "amount", nil, fmt.Sprintf("金额：%v", err), "amount")
	}
	if amount.Micros <= 0 {
		return money.Amount{}, fieldissue.InBody(ErrInvalid, "amount", nil, "金额要大于 0", "amount")
	}
	return amount, nil
}

// upcoming 是从今天起（含）的第一次。刚记过、刚问过的那一期不算：25 号记了、26 号改成 27 号的，这个月不再记一次 —— 离上次不到这一期一半的跳过。
func (f FixedCost) upcoming(today time.Time) (time.Time, error) {
	rule, err := f.rule()
	if err != nil {
		return time.Time{}, err
	}
	from := today
	if f.Start.After(from) {
		from = f.Start
	}
	next := rule.After(from, true)
	for !next.IsZero() && !f.Last.IsZero() && !next.Equal(f.Last) {
		following := rule.After(next, false)
		if following.IsZero() || next.Sub(f.Last) >= following.Sub(next)/2 {
			break
		}
		next = following
	}
	return next, nil
}

// CreateFixed 加一条。从今天起记，以前的不补。
func (s *Service) CreateFixed(ctx context.Context, person string, input FixedInput) (FixedCost, error) {
	created, err := s.newFixed(ctx, person, input)
	if err != nil {
		return FixedCost{}, err
	}
	err = s.recordFixed(ctx, person, changes.ActionCreated, created.ID, func(tx *sql.Tx) error { return s.insertFixed(ctx, tx, created) })
	if err != nil {
		return FixedCost{}, err
	}
	s.logger.Info("加了一条固定支出", "id", created.ID, "person", person, "asks", created.Amount == nil, "next", dayText(created.Next))
	return created, nil
}

func (s *Service) insertFixed(ctx context.Context, tx *sql.Tx, f FixedCost) error {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixed_costs WHERE person = ? AND deleted_at IS NULL`, f.Person).Scan(&count); err != nil {
		return err
	}
	if count >= MaxFixedCosts {
		return ErrFixedCostsFull
	}
	return putFixed(ctx, tx, f)
}

func (s *Service) newFixed(ctx context.Context, person string, input FixedInput) (FixedCost, error) {
	id, err := randomID()
	if err != nil {
		return FixedCost{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	f := FixedCost{ID: id, Person: person, Name: input.Name, Category: input.Category, PaymentMethod: input.PaymentMethod, Note: input.Note, Rule: input.Rule,
		Start: input.Start, Source: input.Source, Language: input.Language, FromOutside: input.FromOutside, CreatedAt: now, UpdatedAt: now}
	if f.Amount, f.Currency, err = fixedAmount(input.Amount, input.Currency); err != nil {
		return FixedCost{}, err
	}
	if err := s.normalizeFixed(ctx, &f, ""); err != nil {
		return FixedCost{}, err
	}
	f.Next, err = f.upcoming(s.today())
	return f, err
}

// FixedCosts 是 person 的全部：还在记的在前，照下一次的先后。
func (s *Service) FixedCosts(ctx context.Context, person string) ([]FixedCost, error) {
	return queryFixed(ctx, s.store.db, `deleted_at IS NULL AND person = ? ORDER BY paused OR next_day = '', next_day, name, id`, person)
}

// FixedCost 是 person 的一条（删了的当成没有）。
func (s *Service) FixedCost(ctx context.Context, person, id string) (FixedCost, error) {
	return liveFixed(ctx, s.store.db, person, id)
}

// PreviewFixed 是照 patch 改会变成什么样（什么都不动）。
func (s *Service) PreviewFixed(ctx context.Context, person, id string, patch FixedPatch) (before, after FixedCost, err error) {
	if before, err = s.FixedCost(ctx, person, id); err != nil {
		return FixedCost{}, FixedCost{}, err
	}
	after, err = s.patchedFixed(ctx, before, patch)
	return before, after, err
}

func (s *Service) patchedFixed(ctx context.Context, before FixedCost, patch FixedPatch) (FixedCost, error) {
	f := before
	set := func(field *string, given *string) {
		if given != nil {
			*field = *given
		}
	}
	set(&f.Name, patch.Name)
	set(&f.Category, patch.Category)
	set(&f.PaymentMethod, patch.PaymentMethod)
	set(&f.Note, patch.Note)
	set(&f.Rule, patch.Rule)
	if patch.Start != nil {
		f.Start = *patch.Start
	}
	if patch.Amount != nil || patch.Currency != nil {
		text := ""
		if patch.Amount != nil {
			text = *patch.Amount
		} else if f.Amount != nil {
			text = f.Amount.Decimal()
		}
		currency := f.Currency
		set(&currency, patch.Currency)
		var err error
		if f.Amount, f.Currency, err = fixedAmount(text, currency); err != nil {
			return FixedCost{}, err
		}
	}
	if err := s.normalizeFixed(ctx, &f, before.Category); err != nil {
		return FixedCost{}, err
	}
	if f.Name != before.Name || f.Note != before.Note || f.PaymentMethod != before.PaymentMethod {
		f.FromOutside = !patch.ByOwner && (before.FromOutside || patch.FromOutside)
	}
	if patch.Paused != nil {
		f.Paused = *patch.Paused
	}
	if f.Rule != before.Rule || !f.Start.Equal(before.Start) || before.Paused && !f.Paused {
		var err error
		if f.Next, err = f.upcoming(s.today()); err != nil {
			return FixedCost{}, err
		}
	}
	if f.Paused || f.Amount != nil { // 不问了
		f.Asking = time.Time{}
	}
	f.UpdatedAt = s.now().UTC().Truncate(time.Second)
	return f, nil
}

// AmendFixed 改 person 的一条，返回改完的样子。
func (s *Service) AmendFixed(ctx context.Context, person, id string, patch FixedPatch) (FixedCost, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	_, after, err := s.PreviewFixed(ctx, person, id, patch)
	if err != nil {
		return FixedCost{}, err
	}
	if err := s.recordFixed(ctx, person, changes.ActionUpdated, id, func(tx *sql.Tx) error { return putFixed(ctx, tx, after) }); err != nil {
		return FixedCost{}, err
	}
	s.logger.Info("改了一条固定支出", "id", id, "paused", after.Paused, "next", dayText(after.Next))
	return after, nil
}

// DeleteFixed 删 person 的一条（能找回）；记过的账都留着。
func (s *Service) DeleteFixed(ctx context.Context, person, id string) (FixedCost, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	f, err := s.FixedCost(ctx, person, id)
	if err != nil {
		return FixedCost{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	return f, s.recordFixed(ctx, person, changes.ActionDeleted, id, func(tx *sql.Tx) error { return markFixedDeleted(ctx, tx, id, now) })
}

// recordFixed 做一次固定支出的改动，和改动记录一起提交。
func (s *Service) recordFixed(ctx context.Context, person string, action changes.Action, id string, write func(tx *sql.Tx) error) error {
	about := changes.About{Person: person, Actor: person, Kind: changes.KindFixedCost, Action: action}
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		if err := recorder.Watch(ctx, fixedItem, id); err != nil {
			return about, err
		}
		return about, write(tx)
	})
	return err
}

// --- 存取

const fixedColumns = `id, person, name, category, payment_method, note, currency, amount_micros, rule, start_day, paused, source, language, from_outside, created_at, updated_at,
	next_day, last_day, asking_day, mentioned_on`

func queryFixed(ctx context.Context, db sqliteschema.Querier, where string, args ...any) ([]FixedCost, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+fixedColumns+` FROM fixed_costs WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读固定支出: %w", err)
	}
	defer rows.Close()
	var list []FixedCost
	for rows.Next() {
		var f FixedCost
		var amount sql.NullInt64
		var created, updated int64
		var days [4]string // start、next、last、asking
		if err := rows.Scan(&f.ID, &f.Person, &f.Name, &f.Category, &f.PaymentMethod, &f.Note, &f.Currency, &amount, &f.Rule, &days[0], &f.Paused, &f.Source, &f.Language,
			&f.FromOutside, &created, &updated, &days[1], &days[2], &days[3], &f.MentionedOn); err != nil {
			return nil, fmt.Errorf("读固定支出: %w", err)
		}
		if amount.Valid {
			f.Amount = &money.Amount{Micros: amount.Int64, Currency: f.Currency}
		}
		for i, into := range []*time.Time{&f.Start, &f.Next, &f.Last, &f.Asking} {
			if *into, err = parseDay(days[i]); err != nil {
				return nil, fmt.Errorf("固定支出 %s 的日子: %w", f.ID, err)
			}
		}
		f.CreatedAt, f.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		list = append(list, f)
	}
	return list, rows.Err()
}

func oneFixed(list []FixedCost, err error) (FixedCost, error) {
	if err != nil {
		return FixedCost{}, err
	}
	if len(list) == 0 {
		return FixedCost{}, ErrNotFound
	}
	return list[0], nil
}

func liveFixed(ctx context.Context, db sqliteschema.Querier, person, id string) (FixedCost, error) {
	return oneFixed(queryFixed(ctx, db, `deleted_at IS NULL AND id = ? AND person = ?`, id, person))
}

// putFixed 存一条（新的，或整条替换；删掉的恢复）。
func putFixed(ctx context.Context, tx *sql.Tx, f FixedCost) error {
	var amount any
	if f.Amount != nil {
		amount = f.Amount.Micros
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO fixed_costs (`+fixedColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, category = excluded.category, payment_method = excluded.payment_method, note = excluded.note,
			currency = excluded.currency, amount_micros = excluded.amount_micros, rule = excluded.rule, start_day = excluded.start_day, paused = excluded.paused,
			from_outside = excluded.from_outside, updated_at = excluded.updated_at, next_day = excluded.next_day, last_day = excluded.last_day,
			asking_day = excluded.asking_day, mentioned_on = excluded.mentioned_on, deleted_at = NULL`, f.ID, f.Person, f.Name, f.Category, f.PaymentMethod, f.Note,
		f.Currency, amount, f.Rule, dayText(f.Start), f.Paused, f.Source, f.Language, f.FromOutside, f.CreatedAt.Unix(), f.UpdatedAt.Unix(), dayText(f.Next), dayText(f.Last),
		dayText(f.Asking), f.MentionedOn)
	if err != nil {
		return fmt.Errorf("存固定支出: %w", err)
	}
	return nil
}

func markFixedDeleted(ctx context.Context, tx *sql.Tx, id string, at time.Time) error {
	result, err := tx.ExecContext(ctx, `UPDATE fixed_costs SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`, at.Unix(), at.Unix(), id)
	if err != nil {
		return fmt.Errorf("删固定支出: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return cmp.Or(err, ErrNotFound)
	}
	return nil
}
