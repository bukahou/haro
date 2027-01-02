package expenses

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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
//   - 每次不一样的，没说的每一次都留着等（MaxAsks 次以内），见 fixed_slots.go。
//   - 改金额、改日子只管以后的。怎么到日子记、怎么和主人自己记的对上，见 fixed_due.go。
//   - 重复规则存最简单的写法（recurrence.Simplest）：一样的意思只有一种写法，认得出一样的两条，名字也写得出来。

// MaxFixedCosts：每人最多几条（停了的也算）。定值：平常的家里十几条
const MaxFixedCosts = 100

// FixedRules 是常用的几种多久一次（RRULE 一行）：表单里能选的，和存之前先往这几种上靠。
var FixedRules = []string{"FREQ=MONTHLY", "FREQ=MONTHLY;BYMONTHDAY=-1", "FREQ=MONTHLY;INTERVAL=2", "FREQ=MONTHLY;INTERVAL=3", "FREQ=MONTHLY;INTERVAL=6", "FREQ=YEARLY",
	"FREQ=WEEKLY", "FREQ=WEEKLY;INTERVAL=2"}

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
	// ErrNotDue：说的那一次没有在等：答过了、说过没有了，或者不是这条固定支出的日子
	ErrNotDue = errors.New("这条固定支出的那一次没有在等人说：已经答过了，或者没有那一次")
)

// alreadyFixed 是已经有一样的一条了，不再加。
type alreadyFixed struct{ have FixedCost }

func (e *alreadyFixed) Error() string {
	return fmt.Sprintf("已经有一样的固定支出「%s」了（编号 %s）", e.have.Name, e.have.ID)
}

// AlreadyFixed 判断 err 是不是「已经有一样的一条」，是哪一条。
func AlreadyFixed(err error) (have FixedCost, ok bool) {
	var already *alreadyFixed
	if errors.As(err, &already) {
		return already.have, true
	}
	return FixedCost{}, false
}

// FixedCost 是一条固定支出。Start、Next、Last、Asks 都是日子（00:00 UTC），零值 = 没有。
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

	Next time.Time // 下一次；停了的也留着，重开时重新算
	Last time.Time // 最近轮到的一次
	// Asks 是到日子了、还在等主人说这次多少的几次，早的在前。停了的也留着，只是先不问
	Asks []time.Time
	// Said 是主人先说好的下一次（Next）多少；nil = 没说
	Said *money.Amount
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
	f.Rule = strings.ToUpper(f.Rule)
	if err := fixedRule.Check(f.Rule, f.Start, time.UTC, s.now()); recurrence.IsOffRule(err) {
		return invalid("fixed_start", nil, "第一次的日子不是规则里的一次（例如「每月最后一天」的要写月底那天）", "start")
	} else if err != nil {
		return err
	}
	rule, err := f.rule()
	if err != nil {
		return err
	}
	if second := rule.After(f.Start, false); !second.IsZero() && second.Sub(f.Start) < 24*time.Hour {
		return invalid("rrule_gap_day", nil, "最密一天一次", "rrule")
	}
	f.Rule = recurrence.Simplest(f.Rule, f.Start, time.UTC, FixedRules...)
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

// upcoming 是从今天起（含）的第一次；f.Next 还是原来的下一次。记过、问过、说了这次没有的那一期不算：25 号记了、26 号改成 27 号的，这个月不再记一次 ——
// 离上次不到一期一半的跳过。换了多久一次的，一期多长看原来的（上次到原来的下一次）和新的里短的那个：每月 20 号记过、改成每年的，明年那次照记。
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
	for !next.IsZero() && !f.Last.IsZero() {
		following := rule.After(next, false)
		if following.IsZero() {
			break
		}
		period := following.Sub(next)
		if f.Next.After(f.Last) {
			period = min(period, f.Next.Sub(f.Last))
		}
		if next.Sub(f.Last) >= period/2 {
			break
		}
		next = following
	}
	return next, nil
}

// shortestMonth 是最短的月有几天：这一天和以前的日子每个月都有。
const shortestMonth = 28

// SuggestedStart 是 rule 建议的第一次：今天或以后第一个落在规则里的日子；从那天起会因为有的月份、年份没有那一天而跳过的，是下个月 1 号。
// 拿它去新建，不会说「第一次的日子不是规则里的一次」。
func (s *Service) SuggestedStart(rule string) (time.Time, error) {
	today := s.today()
	first, err := FixedCost{Rule: rule, Start: today}.upcoming(today)
	if err != nil || first.Day() <= shortestMonth {
		return first, err
	}
	next := time.Date(first.Year(), first.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	times, err := FixedCost{Rule: rule, Next: first}.timesSampled()
	if err != nil {
		return time.Time{}, err
	}
	if regular, err := (FixedCost{Rule: rule, Next: next}).timesSampled(); err != nil || times >= regular {
		return first, err
	}
	return next, nil
}

// CreateFixed 加一条。从今天起记，以前的不补。已经有一样的在记了的不加（AlreadyFixed）：不然每次都记两遍。
func (s *Service) CreateFixed(ctx context.Context, person string, input FixedInput) (FixedCost, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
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

// newFixed 是照 input 新建的一条，还没存；已经有一样的（名字、金额、币种、多久一次）在记的，返回 AlreadyFixed 认得的错误。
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
	if f.Next, err = f.upcoming(s.today()); err != nil {
		return FixedCost{}, err
	}
	named, err := s.SameNamed(ctx, f)
	if err != nil {
		return FixedCost{}, err
	}
	for _, have := range named {
		if have.Currency == f.Currency && have.Rule == f.Rule && (have.Amount == nil) == (f.Amount == nil) && (f.Amount == nil || *have.Amount == *f.Amount) {
			return FixedCost{}, &alreadyFixed{have}
		}
	}
	return f, nil
}

// SameNamed 是和 f 同名、在记的另外几条（名字不看空白、标点、大小写）。
func (s *Service) SameNamed(ctx context.Context, f FixedCost) ([]FixedCost, error) {
	list, err := s.FixedCosts(ctx, f.Person)
	return slices.DeleteFunc(list, func(other FixedCost) bool {
		return other.ID == f.ID || other.Paused || other.Ended() || !sameName(other.Name, f.Name)
	}), err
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
	moved := f.Rule != before.Rule || !f.Start.Equal(before.Start)
	if moved || before.Paused && !f.Paused {
		var err error
		if f.Next, err = f.upcoming(s.today()); err != nil {
			return FixedCost{}, err
		}
	}
	// 先说好了的下一次：之后又改了金额的，照新的；只是换了日子的，还是那个数；停过、重开以后下一次不是那次了的，不算数
	if patch.Amount != nil || !moved && !f.Next.Equal(before.Next) {
		f.Said = nil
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
	next_day, last_day, mentioned_on`

// fixedSelect 另外读出在等的几次、下一次先说好的数（见 fixed_slots.go）。
const fixedSelect = `SELECT ` + fixedColumns + `,
	(SELECT json_group_array(day ORDER BY day) FROM fixed_cost_slots AS slot WHERE slot.fixed_cost_id = fixed_costs.id AND ` + openSlot + `),
	(SELECT amount_micros FROM fixed_cost_slots WHERE fixed_cost_id = fixed_costs.id AND state = '` + slotSaid + `' AND day = next_day),
	COALESCE((SELECT currency FROM fixed_cost_slots WHERE fixed_cost_id = fixed_costs.id AND state = '` + slotSaid + `' AND day = next_day), '')
	FROM fixed_costs`

func queryFixed(ctx context.Context, db sqliteschema.Querier, where string, args ...any) ([]FixedCost, error) {
	rows, err := db.QueryContext(ctx, fixedSelect+` WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读固定支出: %w", err)
	}
	defer rows.Close()
	var list []FixedCost
	for rows.Next() {
		var f FixedCost
		var amount, said sql.NullInt64
		var created, updated int64
		var days [3]string // start、next、last
		var asks, saidCurrency string
		if err := rows.Scan(&f.ID, &f.Person, &f.Name, &f.Category, &f.PaymentMethod, &f.Note, &f.Currency, &amount, &f.Rule, &days[0], &f.Paused, &f.Source, &f.Language,
			&f.FromOutside, &created, &updated, &days[1], &days[2], &f.MentionedOn, &asks, &said, &saidCurrency); err != nil {
			return nil, fmt.Errorf("读固定支出: %w", err)
		}
		if amount.Valid {
			f.Amount = &money.Amount{Micros: amount.Int64, Currency: f.Currency}
		}
		for i, into := range []*time.Time{&f.Start, &f.Next, &f.Last} {
			if *into, err = parseDay(days[i]); err != nil {
				return nil, fmt.Errorf("固定支出 %s 的日子: %w", f.ID, err)
			}
		}
		if f.Asks, err = parseDays(asks); err != nil {
			return nil, fmt.Errorf("固定支出 %s 在等的几次: %w", f.ID, err)
		}
		if said.Valid {
			f.Said = &money.Amount{Micros: said.Int64, Currency: saidCurrency}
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

// putFixed 存一条（新的，或整条替换；删掉的恢复），连同下一次先说好的数；在等的几次不在这里动（fixed_slots.go）。
func putFixed(ctx context.Context, tx *sql.Tx, f FixedCost) error {
	var amount any
	if f.Amount != nil {
		amount = f.Amount.Micros
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO fixed_costs (`+fixedColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, category = excluded.category, payment_method = excluded.payment_method, note = excluded.note,
			currency = excluded.currency, amount_micros = excluded.amount_micros, rule = excluded.rule, start_day = excluded.start_day, paused = excluded.paused,
			from_outside = excluded.from_outside, updated_at = excluded.updated_at, next_day = excluded.next_day, last_day = excluded.last_day,
			mentioned_on = excluded.mentioned_on, deleted_at = NULL`, f.ID, f.Person, f.Name, f.Category, f.PaymentMethod, f.Note,
		f.Currency, amount, f.Rule, dayText(f.Start), f.Paused, f.Source, f.Language, f.FromOutside, f.CreatedAt.Unix(), f.UpdatedAt.Unix(), dayText(f.Next), dayText(f.Last),
		f.MentionedOn)
	if err != nil {
		return fmt.Errorf("存固定支出: %w", err)
	}
	return putSaid(ctx, tx, f)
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
