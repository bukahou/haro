package watches

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/weather"
)

// 盯天气：哪几天、什么条件在建的时候就由模型（或者 App 的表单）换成了结构，看的时候由代码自己比，不问模型。
//
// 说到预报范围以外的日子的，先盯着，进了预报范围再看。

// Metric 是看哪一项。
type Metric string

const (
	MetricRainChance Metric = "rain_chance" // 降水概率（%）
	MetricRainAmount Metric = "rain_mm"     // 一天的雨量（毫米）
	MetricHigh       Metric = "high"        // 最高温
	MetricLow        Metric = "low"         // 最低温
)

// Metrics 是全部几项。
var Metrics = []Metric{MetricRainChance, MetricRainAmount, MetricHigh, MetricLow}

// Compare 是怎么比。
type Compare string

const (
	CompareBelow   Compare = "below"
	CompareAtMost  Compare = "at_most"
	CompareAtLeast Compare = "at_least"
	CompareAbove   Compare = "above"
)

// Compares 是全部几种。
var Compares = []Compare{CompareBelow, CompareAtMost, CompareAtLeast, CompareAbove}

// maxConditions：同一天最多几个条件。定值
const maxConditions = 4

// Condition 是一个条件。
type Condition struct {
	Metric  Metric  `json:"metric"`
	Compare Compare `json:"compare"`
	Number  float64 `json:"number"`
}

// holds 判断那一天的 value 符不符合；来源没给这一项的不算符合。
func (c Condition) holds(value *float64) bool {
	if value == nil {
		return false
	}
	switch c.Compare {
	case CompareBelow:
		return *value < c.Number
	case CompareAtMost:
		return *value <= c.Number
	case CompareAtLeast:
		return *value >= c.Number
	case CompareAbove:
		return *value > c.Number
	}
	return false
}

// WeatherTarget 是盯哪里、哪几天的天气，要怎样。
type WeatherTarget struct {
	Place      *weather.Place `json:"place,omitempty"` // nil = 家里
	From       string         `json:"from"`            // YYYY-MM-DD，那边的日子
	To         string         `json:"to"`              // 含
	All        bool           `json:"all,omitempty"`   // 每一天都要符合；false = 有哪一天符合就算
	Conditions []Condition    `json:"conditions"`      // 同一天都要满足
}

func (t WeatherTarget) same(other WeatherTarget) bool {
	if (t.Place == nil) != (other.Place == nil) || t.Place != nil && *t.Place != *other.Place {
		return false
	}
	return t.From == other.From && t.To == other.To && t.All == other.All && slices.Equal(t.Conditions, other.Conditions)
}

// check 核对写得对不对；today 是家里今天。
func (t WeatherTarget) check(today string) error {
	from, errFrom := time.Parse(time.DateOnly, t.From)
	to, errTo := time.Parse(time.DateOnly, t.To)
	switch {
	case errFrom != nil:
		return invalid("format", nil, "从哪天起要写成 YYYY-MM-DD", "weather", "from")
	case errTo != nil:
		return invalid("format", nil, "到哪天为止要写成 YYYY-MM-DD", "weather", "to")
	case to.Before(from):
		return invalid("not_before", map[string]string{"other": "from"}, "到哪天不能比从哪天早", "weather", "to")
	case t.To < today:
		return invalid("past", nil, "那几天已经过去了", "weather", "to")
	case to.Sub(from) >= MaxDays*24*time.Hour:
		return invalid("max_span", map[string]string{"other": "from", "limit": strconv.Itoa(MaxDays)}, fmt.Sprintf("一次最多盯 %d 天", MaxDays), "weather", "to")
	case len(t.Conditions) == 0 || len(t.Conditions) > maxConditions:
		return invalid("required", nil, fmt.Sprintf("要写 1 到 %d 个条件", maxConditions), "weather", "conditions")
	}
	for i, condition := range t.Conditions {
		if !slices.Contains(Metrics, condition.Metric) {
			return invalid("enum", map[string]string{"allowed": listed(Metrics)}, fmt.Sprintf("metric 只能是 %s", listed(Metrics)), "weather", "conditions", strconv.Itoa(i), "metric")
		}
		if !slices.Contains(Compares, condition.Compare) {
			return invalid("enum", map[string]string{"allowed": listed(Compares)}, fmt.Sprintf("compare 只能是 %s", listed(Compares)), "weather", "conditions", strconv.Itoa(i), "compare")
		}
	}
	return nil
}

func listed[T ~string](values []T) string {
	texts := make([]string, len(values))
	for i, value := range values {
		texts[i] = string(value)
	}
	return strings.Join(texts, ", ")
}

// weatherDay 是一天的预报里要看的几项。
type weatherDay struct {
	Date       string   `json:"date"`
	High       *float64 `json:"high,omitempty"`
	Low        *float64 `json:"low,omitempty"`
	RainChance *float64 `json:"rain_chance,omitempty"`
	RainAmount *float64 `json:"rain_mm,omitempty"`
}

func (d weatherDay) of(metric Metric) *float64 {
	return map[Metric]*float64{MetricRainChance: d.RainChance, MetricRainAmount: d.RainAmount, MetricHigh: d.High, MetricLow: d.Low}[metric]
}

func (t WeatherTarget) meets(day weatherDay) bool {
	return !slices.ContainsFunc(t.Conditions, func(condition Condition) bool { return !condition.holds(day.of(condition.Metric)) })
}

// weatherReading 是盯天气看到的值（Check.Value，JSON）：要写给他看的几天。All 的是全部几天，不然是符合的几天（一天都没有也是一种）。
type weatherReading struct {
	Days []weatherDay `json:"days"`
	Met  bool         `json:"met"`
}

// weatherMemo 是下次拿来比的：All 的只看上次符不符合，不然看哪几天符合、哪几天已经告诉过（Told，真的告诉了才记，见 withTold）。
type weatherMemo struct {
	Met  bool     `json:"met,omitempty"`
	Days []string `json:"days,omitempty"`
	Told []string `json:"told,omitempty"`
}

// weatherEye 看天气。
type weatherEye struct {
	home       weather.HomeLocator
	forecaster weather.Forecaster
	location   *time.Location // 家里的时区
	now        func() time.Time
}

// look 查一次那几天的预报，和上次的比。还没进预报范围的、那边已经过了那几天的，交回空的值。
func (e weatherEye) look(ctx context.Context, w Watch) (reading, error) {
	target := *w.Target.Weather
	if e.forecaster == nil {
		return reading{}, &UnwatchableError{Problem: ProblemWeather, Err: errors.New("没开天气")}
	}
	place := weather.Place{}
	if target.Place != nil {
		place = *target.Place
	} else {
		if e.home == nil {
			return reading{}, &UnwatchableError{Problem: ProblemNoHome, Err: weather.ErrHomeNotSet}
		}
		var err error
		if place, err = e.home.Home(ctx, w.Person); errors.Is(err, weather.ErrHomeNotSet) {
			return reading{}, &UnwatchableError{Problem: ProblemNoHome, Err: err}
		} else if err != nil {
			return reading{}, &UnwatchableError{Problem: ProblemWeather, Err: err}
		}
	}
	waiting := reading{memo: cmp.Or(w.Progress.Memo, "{}"), value: w.Progress.Value} // 记成已经看过：等进了预报范围，第一次看到就符合的也要告诉他
	if e.now().Before(target.forecastFrom(e.location).AddDate(0, 0, -1)) {           // 离预报范围还远（多留一天：那边的今天可能差一天），不用去查
		return waiting, nil
	}
	forecast, err := e.forecaster.ForecastFor(ctx, place, weather.MaxForecastDays)
	if err != nil {
		return reading{}, &UnwatchableError{Problem: ProblemWeather, Err: err}
	}
	var days []weatherDay
	last := ""
	for _, day := range forecast.Days {
		last = max(last, day.Date)
		if day.Date >= target.From && day.Date <= target.To {
			days = append(days, weatherDay{Date: day.Date, High: day.High, Low: day.Low, RainChance: day.RainChancePercent, RainAmount: day.RainMillimeters})
		}
	}
	if len(days) == 0 {
		return waiting, nil
	}
	return target.compare(days, last >= target.To, w.Progress)
}

// compare 从那几天的预报判断有没有他要的变化；whole 是那几天都有预报了。
func (t WeatherTarget) compare(days []weatherDay, whole bool, before Progress) (reading, error) {
	var memo weatherMemo
	first := before.Memo == ""
	if !first {
		if err := json.Unmarshal([]byte(before.Memo), &memo); err != nil {
			return reading{}, fmt.Errorf("上次看的天气解不开: %w", err)
		}
	}
	out := reading{first: first}
	seen := weatherReading{Days: days}
	if t.All {
		seen.Met = whole && !slices.ContainsFunc(days, func(day weatherDay) bool { return !t.meets(day) })
		if seen.Met != memo.Met && !first {
			out.change, out.wanted = map[bool]Change{true: ChangeMet, false: ChangeUnmet}[seen.Met], true
		}
		memo.Met = seen.Met
	} else {
		seen.Days = slices.DeleteFunc(slices.Clone(days), func(day weatherDay) bool { return !t.meets(day) })
		seen.Met = len(seen.Days) > 0
		var dates, fresh []string
		for _, day := range seen.Days {
			dates = append(dates, day.Date)
			if !slices.Contains(memo.Told, day.Date) {
				fresh = append(fresh, day.Date)
			}
		}
		if !first && !slices.Equal(dates, memo.Days) { // 不再符合了的只记下，不另外说：预报每天都在变
			out.change, out.wanted = ChangeMet, len(fresh) > 0
			if len(fresh) == 0 {
				out.change = ChangeUnmet
			}
		}
		if memo.Days = dates; first { // 建的时候看到的，那时就告诉他了
			memo.Told = dates
		}
	}
	value, err := json.Marshal(seen)
	if err != nil {
		return reading{}, err
	}
	next, err := json.Marshal(memo)
	out.value, out.memo = string(value), string(next)
	return out, err
}

// met 是最近一次看到的天气符不符合。
func (p Progress) met() bool {
	var seen weatherReading
	return json.Unmarshal([]byte(p.Value), &seen) == nil && seen.Met
}

// untold 是看到的值（weatherReading）里，有没有哪一天符合、还没告诉过他。
func (p Progress) untold() bool {
	var seen weatherReading
	var memo weatherMemo
	if json.Unmarshal([]byte(p.Value), &seen) != nil || json.Unmarshal([]byte(p.Memo), &memo) != nil {
		return false
	}
	return slices.ContainsFunc(seen.Days, func(day weatherDay) bool { return !slices.Contains(memo.Told, day.Date) })
}

// withTold 在 memo 里记下 dates 这几天都告诉过他了。
func withTold(memo string, dates []string) string {
	var known weatherMemo
	if json.Unmarshal([]byte(memo), &known) != nil {
		return memo
	}
	known.Told = append(known.Told, slices.DeleteFunc(slices.Clone(dates), func(date string) bool { return slices.Contains(known.Told, date) })...)
	data, err := json.Marshal(known)
	if err != nil {
		return memo
	}
	return string(data)
}

// toldDays 是 memo 里已经告诉过的几天；daysIn 是看到的值里写着的几天。
func toldDays(memo string) []string {
	var known weatherMemo
	_ = json.Unmarshal([]byte(memo), &known) // 空的、坏了的：都没告诉过
	return known.Told
}

func daysIn(value string) (dates []string) {
	var seen weatherReading
	_ = json.Unmarshal([]byte(value), &seen)
	for _, day := range seen.Days {
		dates = append(dates, day.Date)
	}
	return dates
}

// forecastFrom 是从哪一天起查得到 t 要看的第一天（家里的日子，00:00）。
func (t WeatherTarget) forecastFrom(location *time.Location) time.Time {
	from, err := time.ParseInLocation(time.DateOnly, t.From, location)
	if err != nil {
		return time.Time{}
	}
	return from.AddDate(0, 0, 1-weather.MaxForecastDays)
}

// over 是那几天过完的时刻（家里的日子）。
func (t WeatherTarget) over(location *time.Location) time.Time {
	to, err := time.ParseInLocation(time.DateOnly, t.To, location)
	if err != nil {
		return time.Time{}
	}
	return to.AddDate(0, 0, 1)
}
