package expenses

import (
	"context"
	"time"

	"github.com/teambition/rrule-go"

	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/recurrence"
)

// MonthlyFixed 是在记的固定支出一个月合计大约多少：每年、每周这些的摊到每个月，外币换成要的币种。
type MonthlyFixed struct {
	Total   money.Amount
	Counted int      // 算进来的有几条
	Varying int      // 每次不一样、不知道多少的有几条
	Missing []string // 没有汇率、没算进来的币种
}

// monthsSampled：数这么多个月里一共几次，再摊到每个月。定值：十二年，每两年、每三年一次的也除得尽，每月 31 号的只算有 31 号的月份
const monthsSampled = 144

// MonthlyFixed 见类型的说明；停了的、到头了的不算。
func (s *Service) MonthlyFixed(ctx context.Context, person, currency string, converter money.Converter) (MonthlyFixed, error) {
	list, err := s.FixedCosts(ctx, person)
	if err != nil {
		return MonthlyFixed{}, err
	}
	out, sum := MonthlyFixed{}, money.Sum{}
	for _, f := range list {
		switch {
		case f.Paused || f.Ended():
		case f.Amount == nil:
			out.Varying++
		default:
			times, err := f.timesSampled()
			if err != nil {
				return MonthlyFixed{}, err
			}
			out.Counted++
			sum.Add(money.Amount{Micros: int64(float64(f.Amount.Micros) * float64(times) / monthsSampled), Currency: f.Currency})
		}
	}
	total, err := money.ConvertWhatCan(converter, sum, currency)
	out.Total, out.Missing = total.Amount, total.Missing
	return out, err
}

// timesSampled 是从下一次起 monthsSampled 个月里一共几次；共几次、到哪天为止不管：说的是现在一个月多少。
func (f FixedCost) timesSampled() (times int, err error) {
	option, err := recurrence.ParseOption(f.Rule, time.UTC)
	if err != nil {
		return 0, err
	}
	option.Count, option.Until = 0, time.Time{}
	option.Dtstart = f.Next
	rule, err := rrule.NewRRule(*option)
	if err != nil {
		return 0, err
	}
	end, next := f.Next.AddDate(0, monthsSampled, 0), rule.Iterator()
	for at, ok := next(); ok && at.Before(end); at, ok = next() {
		times++
	}
	return times, nil
}
