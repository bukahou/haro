package expenses

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/money"
)

// 花多了：这个月到某一天为止，和前几个月同一段日子比，总数和每个分类各比一次。
//
// 怎么比是拿造的账试出来的（config 的 phase-34-ledger-care.md「结果」）：
//   - 平常按中位数，不按平均：上个月有一笔特别大的，平均会被带高，这个月真的多花了反而看不出来。
//   - 固定支出两边都不算：付款的日子前后差一两天，会看成多花了一大笔。
//   - 光看「多三成」，平常的月份也几乎月月超：买的次数少的分类本来就忽高忽低。所以还要多出的钱够多、两边都有几笔、连着几天都这样。

// 门槛（定值）。
const (
	comparedMonths = 3   // 和前几个月比，最多几个
	leastMonths    = 2   // 至少几个完整的月才比
	overRatio      = 1.3 // 多三成
	overCount      = 4   // 这段日子里至少几笔（以前几个月平均也要这么多）：一两笔的，一次买得多就翻倍
	overFromDay    = 8   // 每月从几号起看：月初几天花了几笔，说明不了什么
	overLasting    = 5   // 连着几天都这样才说：刚好赶上一次大采购的，过几天就回到平常
	biggestListed  = 3   // 说清是哪几笔时最多列几笔
	fullFromDay    = 3   // 第一笔账在几号以前（含）的那个月算完整的月
	aboutSame      = 10  // 相差不到平时的百分之几（含）算「差不多」
	recordedShare  = 0.5 // 那一整个月记过账的天数，至少是这个月到现在的几成才算（固定支出自己记的不算）：再少的多半是没怎么记，拿来比什么都是花多了
)

// overExcess、overExcessTotal：多出的钱至少这么多（日元，换成主人的默认货币）。三千日元：一个人在外面吃一两顿，再少的不值得说；总数里样样都在，翻三倍多
var (
	overExcess      = money.Of(3000, "JPY")
	overExcessTotal = money.Of(10000, "JPY")
)

// Compared 是一项比的结果，金额是默认货币。
type Compared struct {
	Category string // 分类的键；总数、没分类的为空
	Spent    money.Amount
	Usual    money.Amount // 前几个月同期一般多少
	Over     bool         // 花多了（只看比到的这一天）
	Lasting  bool         // 连着 overLasting 天都这样：该说一声了
	Biggest  []Expense    // 这个月花得最多的几笔（biggestListed 笔以内），多的在前；固定支出不在里面
}

// Leaning 是比平时多、少，还是差不多。
type Leaning int

const (
	AboutUsual Leaning = iota // 相差不到平时的 aboutSame%（含）
	LessThanUsual
	MoreThanUsual
)

// Leaning 是比平时多还是少，差多少（不是负数），按显示出来的两个数算。平时是 0 的，花了的都算多出来的。
func (c Compared) Leaning() (Leaning, money.Amount) {
	leaning, usual := MoreThanUsual, c.Usual.AsShown().Micros
	apart := c.Spent.AsShown().Micros - usual
	if apart < 0 {
		leaning, apart = LessThanUsual, -apart
	}
	if usual < 0 { // 退款比花的多
		usual = -usual
	}
	if apart*100 <= usual*aboutSame {
		leaning = AboutUsual
	}
	return leaning, money.Amount{Micros: apart, Currency: c.Spent.Currency}
}

// Comparison 是这个月和前几个月同期比。
type Comparison struct {
	Months     int
	Through    time.Time // 比到哪一天（含，00:00 UTC）
	Ended      bool      // 看的是已经过完的月份：比的是整个月，不是到现在为止
	Total      Compared
	Categories []Compared // 多出来最多的在前
	Missing    []string   // 换算不了、没算进来的币种
	OneSided   bool       // 这个月或者平时写着 0，是因为那些账换算不了：不能说多了少了
}

// dated 是换成默认货币的一笔。
type dated struct {
	month, day int // 离这个月几个月（0 = 这个月）、几号
	category   string
	micros     int64
	expense    *Expense
}

// CompareMonth 拿 through（日子）所在的那个月到这一天为止和前几个月同期比；还不满 leastMonths 个完整的月时返回 nil。
func (s *Service) CompareMonth(ctx context.Context, person, currency string, converter money.Converter, through time.Time) (*Comparison, error) {
	first := time.Date(through.Year(), through.Month(), 1, 0, 0, 0, 0, time.UTC)
	began, err := s.firstDay(ctx, person)
	if err != nil || began.IsZero() {
		return nil, err
	}
	list, err := s.store.list(ctx, person, Filter{From: s.startOf(first.AddDate(0, -comparedMonths, 0)), To: s.startOf(through.AddDate(0, 0, 1))})
	if err != nil {
		return nil, err
	}
	rates := map[string]float64{}
	out := Comparison{Through: through, Ended: !s.today().Before(first.AddDate(0, 1, 0))}
	var all []dated
	uncounted := map[int]bool{}        // 哪几个月到那一号为止有换算不了的
	recorded := map[int]map[int]bool{} // 哪几个月的哪几天记过账：一天没有、没怎么记的，不当成花得少
	for i := range list {
		expense := &list[i]
		day := s.SpentOn(*expense)
		month := (first.Year()-day.Year())*12 + int(first.Month()) - int(day.Month())
		if expense.FixedCostID != "" {
			continue
		}
		if recorded[month] == nil {
			recorded[month] = map[int]bool{}
		}
		recorded[month][day.Day()] = true
		rate, known := rates[expense.Total.Currency]
		if !known {
			if rate, err = rateOf(converter, expense.Total.Currency, currency); err != nil {
				out.Missing = append(out.Missing, expense.Total.Currency)
			}
			rates[expense.Total.Currency] = rate
		}
		if rate > 0 {
			all = append(all, dated{month, day.Day(), expense.Category, int64(float64(expense.Total.Micros) * rate), expense})
		} else if day.Day() <= through.Day() {
			uncounted[month] = true
		}
	}
	var months []int
	for month := 1; month <= comparedMonths; month++ {
		start := first.AddDate(0, -month, 0)
		days := len(recorded[month])
		if days > 0 && float64(days) >= float64(len(recorded[0]))*recordedShare && (began.Before(start) || began.Before(start.AddDate(0, 0, fullFromDay))) {
			months = append(months, month)
		}
	}
	if out.Months = len(months); out.Months < leastMonths {
		return nil, nil
	}
	excess, errExcess := amountIn(converter, overExcess, currency)
	total, errTotal := amountIn(converter, overExcessTotal, currency)
	judged := errExcess == nil && errTotal == nil // 门槛换算不了：只给数，不判断
	compare := func(category *string, least int64) Compared {
		row := Compared{Lasting: judged}
		if category != nil {
			row.Category = *category
		}
		for back := range overLasting {
			spent, usual, enough := sumsThrough(all, months, through.Day()-back, category)
			over := judged && enough && through.Day()-back >= overFromDay && float64(spent) > float64(usual)*overRatio && spent-usual > least
			if back == 0 {
				row.Spent, row.Usual, row.Over = money.Amount{Micros: spent, Currency: currency}, money.Amount{Micros: usual, Currency: currency}, over
			}
			row.Lasting = row.Lasting && over
		}
		row.Biggest = biggestOf(all, category)
		return row
	}
	out.Total = compare(nil, total)
	out.OneSided = out.Total.Spent.Micros == 0 && uncounted[0] ||
		out.Total.Usual.Micros == 0 && slices.ContainsFunc(months, func(month int) bool { return uncounted[month] })
	seen := map[string]bool{}
	for _, one := range all {
		if !seen[one.category] {
			seen[one.category] = true
			if row := compare(&one.category, excess); row.Spent.Micros != 0 || row.Usual.Micros != 0 {
				out.Categories = append(out.Categories, row)
			}
		}
	}
	slices.SortFunc(out.Categories, func(a, b Compared) int {
		return cmp.Or(cmp.Compare(b.Spent.Micros-b.Usual.Micros, a.Spent.Micros-a.Usual.Micros), cmp.Compare(a.Category, b.Category))
	})
	slices.Sort(out.Missing)
	return &out, nil
}

// sumsThrough 是到 day 号为止（含）：这个月花了多少，前几个月同期的中位数；enough 是两边的笔数够不够看。category 为 nil 是总数。
func sumsThrough(all []dated, months []int, day int, category *string) (spent, usual int64, enough bool) {
	sums, counts := map[int]int64{}, map[int]int{}
	for _, one := range all {
		if one.day <= day && (category == nil || one.category == *category) {
			sums[one.month] += one.micros
			counts[one.month]++
		}
	}
	before := make([]int64, 0, len(months))
	count := 0
	for _, month := range months {
		before = append(before, sums[month])
		count += counts[month]
	}
	slices.Sort(before)
	middle := len(before) / 2
	usual = before[middle]
	if len(before)%2 == 0 {
		usual = (before[middle-1] + before[middle]) / 2
	}
	return sums[0], usual, counts[0] >= overCount && count >= overCount*len(months)
}

// biggestOf 是这个月花得最多的几笔；category 为 nil 是全部。
func biggestOf(all []dated, category *string) []Expense {
	mine := slices.DeleteFunc(slices.Clone(all), func(one dated) bool {
		return one.month != 0 || one.micros <= 0 || category != nil && one.category != *category
	})
	slices.SortStableFunc(mine, func(a, b dated) int { return cmp.Compare(b.micros, a.micros) })
	var biggest []Expense
	for _, one := range mine[:min(len(mine), biggestListed)] {
		biggest = append(biggest, *one.expense)
	}
	return biggest
}

// firstDay 是 person 的第一笔账在哪天；一笔都没有是零值。
func (s *Service) firstDay(ctx context.Context, person string) (time.Time, error) {
	var first sql.NullInt64
	if err := s.store.db.QueryRowContext(ctx, `SELECT MIN(spent_at) FROM expenses WHERE deleted_at IS NULL AND person = ?`, person).Scan(&first); err != nil {
		return time.Time{}, fmt.Errorf("读第一笔账: %w", err)
	}
	if !first.Valid {
		return time.Time{}, nil
	}
	return dayOf(time.Unix(first.Int64, 0).In(s.location)), nil
}

// rateOf 是 1 个 from 换几个 to；换算不了时返回错误。
func rateOf(converter money.Converter, from, to string) (float64, error) {
	if from == to {
		return 1, nil
	}
	const units = 1_000_000 // 换大一点的数：少丢零头
	amount, err := amountIn(converter, money.Of(units, from), to)
	return float64(amount) / (units * money.MicrosPerUnit), err
}

func amountIn(converter money.Converter, amount money.Amount, currency string) (int64, error) {
	if amount.Currency == currency {
		return amount.Micros, nil
	}
	if converter == nil {
		return 0, errors.New("没有汇率")
	}
	total, err := converter.Convert(money.Sum{amount.Currency: amount.Micros}, currency)
	return total.Amount.Micros, err
}

// MonthlyTotal 是 person 定的每月总额；没定的是 nil。
func (s *Service) MonthlyTotal(ctx context.Context, person string) (*money.Amount, error) {
	var micros sql.NullInt64
	var currency string
	err := s.store.db.QueryRowContext(ctx, `SELECT monthly_total_micros, currency FROM expense_settings WHERE person = ?`, person).Scan(&micros, &currency)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !micros.Valid {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读每月总额: %w", err)
	}
	return &money.Amount{Micros: micros.Int64, Currency: currency}, nil
}

// SetMonthlyTotal 定每月总额；nil = 不定了。
func (s *Service) SetMonthlyTotal(ctx context.Context, person string, total *money.Amount) error {
	var micros any
	currency := ""
	if total != nil {
		if total.Micros <= 0 {
			return fieldissue.InBody(ErrInvalid, "amount", nil, "每月总额要大于 0", "monthly_total")
		}
		micros, currency = total.Micros, total.Currency
	}
	if _, err := s.store.db.ExecContext(ctx, `INSERT INTO expense_settings (person, monthly_total_micros, currency) VALUES (?, ?, ?)
		ON CONFLICT (person) DO UPDATE SET monthly_total_micros = excluded.monthly_total_micros, currency = excluded.currency`, person, micros, currency); err != nil {
		return fmt.Errorf("存每月总额: %w", err)
	}
	return nil
}

// Budget 是每月总额用了多少。
type Budget struct {
	Limit, Spent money.Amount
	Missing      []string // 换算不了、没算进来的币种
}

// Share 是用了几成（1 = 正好用完）。
func (b Budget) Share() float64 { return float64(b.Spent.Micros) / float64(b.Limit.Micros) }

// BudgetOf 是 month 那个月用了每月总额的多少（固定支出也算）；没定总额的是 nil。
func (s *Service) BudgetOf(ctx context.Context, person string, month time.Time, converter money.Converter) (*Budget, error) {
	limit, err := s.MonthlyTotal(ctx, person)
	if err != nil || limit == nil {
		return nil, err
	}
	list, err := s.store.list(ctx, person, s.MonthFilter(month))
	if err != nil {
		return nil, err
	}
	sum := money.Sum{}
	for _, expense := range list {
		sum.Add(expense.Total)
	}
	spent, err := money.ConvertWhatCan(converter, sum, limit.Currency)
	if err != nil {
		return nil, err
	}
	return &Budget{Limit: *limit, Spent: spent.Amount, Missing: spent.Missing}, nil
}
