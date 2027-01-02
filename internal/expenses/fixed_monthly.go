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
	Sum     money.Sum   // 换算前按币种分开的
	Total   money.Total // Missing 是没有汇率、没算进来的币种
	Counted int         // 知道多少的有几条
	Varying int         // 每次不一样、不知道多少的有几条
}

// Known 是合计说不说得出来：一条知道多少的都没有、或者全都没有汇率的，合计是 0，不是一个月不用付钱。
func (m MonthlyFixed) Known() bool { return m.Counted > 0 && len(m.Total.Missing) < len(m.Sum) }

// monthsSampled：数这么多个月里一共几次，再摊到每个月。定值：十二年，每两年、每三年一次的也除得尽，每月 31 号的只算有 31 号的月份
const monthsSampled = 144

// MonthlyFixed 见类型的说明；停了的、到头了的不算。
func (s *Service) MonthlyFixed(ctx context.Context, person, currency string, converter money.Converter) (MonthlyFixed, error) {
	list, err := s.FixedCosts(ctx, person)
	if err != nil {
		return MonthlyFixed{}, err
	}
	out := MonthlyFixed{Sum: money.Sum{}}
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
			out.Sum.Add(money.Amount{Micros: int64(float64(f.Amount.Micros) * float64(times) / monthsSampled), Currency: f.Currency})
		}
	}
	out.Total, err = money.ConvertWhatCan(converter, out.Sum, currency)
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
