package brain

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/money"
)

// 一样东西改了哪几项、每一项改之前和改之后是什么。存的是数据，给主人看、念给他听时才按语言写成字：
// 要确认的修改（App 的卡片、家里念的）和改动卡片上的「旧的 → 新的」用的是同一套。

// ItemValue 是一项的值，下面几种只填一种；零值 = 没有（改之前没填、改之后去掉了）。
type ItemValue struct {
	Text   string       `json:"text,omitempty"`   // 照原样的文字（标题、地点、内容……）
	Phrase string       `json:"phrase,omitempty"` // 固定的几种说法之一：固定的话里的键（按语言）
	Time   *TimeSpan    `json:"time,omitempty"`
	Repeat *Repeat      `json:"repeat,omitempty"` // 重复规则；不重复也写（Unit 为空）
	Alerts *ItemAlerts  `json:"alerts,omitempty"`
	Amount money.Amount `json:"amount,omitzero"`
	Count  int          `json:"count,omitempty"` // 几样东西（明细、图片）：只说一共几样
	// EveryHours：几小时一次（盯着的多久看一次）
	EveryHours int `json:"every_hours,omitempty"`
}

// IsZero 判断是不是「没有」。
func (v ItemValue) IsZero() bool { return v == ItemValue{} }

// TimeSpan 是什么时候。全天的 End 是最后一天的第二天（不含）；End 是零值、和 Start 一样时只有一个时刻。
// ClockOnly：整个重复的系列只挪了钟点，不写日期（系列可能是几年前开始的）。
type TimeSpan struct {
	Start     time.Time `json:"start"`
	End       time.Time `json:"end,omitzero"`
	AllDay    bool      `json:"all_day,omitempty"`
	ClockOnly bool      `json:"clock_only,omitempty"`
}

// RepeatUnit 是多久重复一次的单位。
type RepeatUnit string

// 多久一次。RepeatCustom 是别的、写不成一句短话的规则。
const (
	RepeatNever   RepeatUnit = ""
	RepeatDaily   RepeatUnit = "daily"
	RepeatWeekly  RepeatUnit = "weekly"
	RepeatMonthly RepeatUnit = "monthly"
	RepeatYearly  RepeatUnit = "yearly"
	RepeatCustom  RepeatUnit = "custom"
)

// Repeat 是怎么重复。Every 是每几个 Unit 一次（0、1 = 每个）；Days 是每周的哪几天，MonthDays 是每月的哪几号（-1 = 最后一天），没写明的为空；
// Count、Until 是一共几次、到哪天为止（零值 = 不停）。
type Repeat struct {
	Unit      RepeatUnit     `json:"unit,omitempty"`
	Every     int            `json:"every,omitempty"`
	Days      []time.Weekday `json:"days,omitempty"`
	MonthDays []int          `json:"month_days,omitempty"`
	Count     int            `json:"count,omitempty"`
	Until     time.Time      `json:"until,omitzero"`
}

// ItemAlerts 是提醒哪几次；一次都没有 = 不提醒。
type ItemAlerts struct {
	Alerts []ItemAlert `json:"alerts,omitempty"`
}

// ItemAlert 是一次提醒：有钟点的提前多久（Lead）；全天的是前 Days 天的几点（Clock，从 0 点起多久）。
type ItemAlert struct {
	Lead   time.Duration `json:"lead,omitempty"`
	AllDay bool          `json:"all_day,omitempty"`
	Days   int           `json:"days,omitempty"`
	Clock  time.Duration `json:"clock,omitempty"`
}

// ValueText 把一项的值写成 language 的字（App 上显示）；没有时为空。
func (p Phrases) ValueText(language string, value ItemValue) string {
	return p.valueText(language, value, shownItemRunes)
}

// valueText 同 ValueText，太长的截到 limit 个字。
func (p Phrases) valueText(language string, value ItemValue, limit int) string {
	switch {
	case value.Text != "":
		return p.plainLine(language, value.Text, limit)
	case value.Phrase != "":
		return p.Say(language, value.Phrase, nil)
	case value.Time != nil:
		return p.spanOfTime(language, *value.Time)
	case value.Repeat != nil:
		return p.repeatText(language, *value.Repeat)
	case value.Alerts != nil:
		return p.alertsText(language, value.Alerts.Alerts)
	case value.Amount.Currency != "":
		return p.Say(language, PhraseItemAmount, map[string]string{"amount": value.Amount.Rounded(), PhraseCurrency: value.Amount.Currency})
	case value.Count > 0:
		return p.Say(language, PhraseItemCount, map[string]string{"count": strconv.Itoa(value.Count)})
	case value.EveryHours > 0:
		return p.everyHoursText(language, value.EveryHours)
	}
	return ""
}

func (p Phrases) everyHoursText(language string, hours int) string {
	switch hours {
	case 1:
		return p.Say(language, PhraseWatchEveryHour, nil)
	case 24:
		return p.Say(language, PhraseWatchEveryDay, nil)
	}
	return p.Say(language, PhraseWatchEveryHours, map[string]string{"count": strconv.Itoa(hours)})
}

// TimeText 是从什么时候到什么时候（当地时间；全天的只有日期）：同一天的只写一次日期。
func (p Phrases) TimeText(language string, start, end time.Time, allDay bool) string {
	return p.spanOfTime(language, TimeSpan{Start: start, End: end, AllDay: allDay})
}

func (p Phrases) spanOfTime(language string, span TimeSpan) string {
	first, last := span.Start, span.End
	if span.AllDay {
		last = last.AddDate(0, 0, -1)
		if !last.After(first) {
			return p.itemTime(language, first, true)
		}
		return p.itemTime(language, first, true) + timeRange + p.itemTime(language, last, true)
	}
	first, last = first.Local(), last.Local()
	from := p.itemTime(language, first, false)
	if span.ClockOnly {
		from = first.Format(clockLayout)
	}
	if !last.After(first) {
		return from
	}
	if first.Format(time.DateOnly) == last.Format(time.DateOnly) || span.ClockOnly {
		return from + timeRange + last.Format(clockLayout)
	}
	return from + timeRange + p.itemTime(language, last, false)
}

const (
	clockLayout = "15:04"
	timeRange   = "–"
)

// WeekdayName 是星期几的短写法（「三」「水」「Wed」）。
func (p Phrases) WeekdayName(language string, day time.Weekday) string {
	return p.Say(language, phraseWeekday+strconv.Itoa(int(day)), nil)
}

// namedIntervals 是有现成说法的几种「每几个」（每两个月、每半年）。
var namedIntervals = map[RepeatUnit]map[int]string{RepeatMonthly: {2: PhraseFixedTwoMonths, 3: PhraseFixedThreeMonths, 6: PhraseFixedHalfYear}, RepeatWeekly: {2: PhraseFixedTwoWeeks}}

// monthDaysText 是每月的哪几号。
func (p Phrases) monthDaysText(language string, days []int) string {
	var names []string
	for _, day := range slices.SortedStableFunc(slices.Values(days), func(a, b int) int { return cmp.Compare(uint(a), uint(b)) }) { // 最后一天排在后面
		if day < 0 {
			names = append(names, p.Say(language, PhraseRepeatMonthLast, nil))
		} else {
			names = append(names, p.Say(language, PhraseRepeatMonthDay, map[string]string{"day": strconv.Itoa(day)}))
		}
	}
	return strings.Join(names, p.Say(language, PhraseListComma, nil))
}

func (p Phrases) repeatText(language string, repeat Repeat) string {
	key := PhraseRepeatNever
	if repeat.Unit != RepeatNever {
		key = phraseRepeat + string(repeat.Unit)
	}
	values := map[string]string{}
	switch named := namedIntervals[repeat.Unit][repeat.Every]; {
	case named != "":
		key = named
	case repeat.Every > 1:
		key, values["count"] = phraseRepeatEvery+string(repeat.Unit), strconv.Itoa(repeat.Every)
	case slices.Equal(repeat.MonthDays, []int{-1}):
		key = PhraseFixedMonthEnd
	case len(repeat.MonthDays) > 0:
		key, values["days"] = PhraseRepeatMonthDays, p.monthDaysText(language, repeat.MonthDays)
	}
	if repeat.Unit == RepeatWeekly && len(repeat.Days) > 0 {
		names := make([]string, 0, len(repeat.Days))
		for _, day := range repeat.Days {
			names = append(names, p.WeekdayName(language, day))
		}
		key, values["days"] = PhraseRepeatWeeklyOn, strings.Join(names, p.Say(language, PhraseListComma, nil))
	}
	text, comma := p.Say(language, key, values), p.Say(language, PhraseItemComma, nil)
	if repeat.Every > 1 && len(repeat.MonthDays) > 0 {
		text += comma + p.monthDaysText(language, repeat.MonthDays)
	}
	if repeat.Count > 0 {
		text += comma + p.Say(language, PhraseRepeatCount, map[string]string{"count": strconv.Itoa(repeat.Count)})
	}
	if !repeat.Until.IsZero() {
		text += comma + p.Say(language, PhraseRepeatUntil, map[string]string{"date": p.itemTime(language, repeat.Until, true)})
	}
	return text
}

func (p Phrases) alertsText(language string, alerts []ItemAlert) string {
	if len(alerts) == 0 {
		return p.Say(language, PhraseNoAlert, nil)
	}
	texts := make([]string, 0, len(alerts))
	for _, alert := range alerts {
		switch {
		case !alert.AllDay && alert.Lead <= 0:
			texts = append(texts, p.Say(language, PhraseAlertAtStart, nil))
		case !alert.AllDay:
			texts = append(texts, p.Say(language, PhraseAlertBefore, map[string]string{"span": SpanText(p.Say, language, alert.Lead)}))
		default:
			clock := time.Time{}.Add(alert.Clock).Format(clockLayout)
			key := PhraseAlertDaysBefore
			switch alert.Days {
			case 0:
				key = PhraseAlertSameDay
			case 1:
				key = PhraseAlertDayBefore
			}
			texts = append(texts, p.Say(language, key, map[string]string{"days": strconv.Itoa(alert.Days), "time": clock}))
		}
	}
	return strings.Join(texts, p.Say(language, PhraseListComma, nil))
}

// SpanText 是一段时间的念法（整分钟）：天、小时、分钟里最大的两个单位，满一天的不念分钟。
func SpanText(say func(language, key string, values map[string]string) string, language string, span time.Duration) string {
	if span >= 24*time.Hour {
		span = span.Round(time.Hour)
	}
	minutes := int(span / time.Minute)
	var parts []string
	for _, unit := range []struct {
		count     int
		one, many string
	}{
		{minutes / (24 * 60), PhraseSpanDay, PhraseSpanDays},
		{minutes / 60 % 24, PhraseSpanHour, PhraseSpanHours},
		{minutes % 60, PhraseSpanMinute, PhraseSpanMinutes},
	} {
		switch unit.count {
		case 0:
		case 1:
			parts = append(parts, say(language, unit.one, nil))
		default:
			parts = append(parts, say(language, unit.many, map[string]string{"count": strconv.Itoa(unit.count)}))
		}
	}
	switch len(parts) {
	case 0: // 不到一分钟
		return say(language, PhraseSpanMinutes, map[string]string{"count": "0"})
	case 1:
		return parts[0]
	}
	return say(language, PhraseSpanPair, map[string]string{"first": parts[0], "second": parts[1]})
}
