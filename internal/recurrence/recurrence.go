// Package recurrence 是重复规则（RFC 5545 的 RRULE 一行）的解析、能不能存的核对、给人看的几件事。日程（internal/calendar）和要办的
// （internal/todos）、固定支出（internal/expenses）共用；提醒的（internal/reminders）只用这里的间隔检查。解析和推算交给 rrule-go，代码不理解「每周一」这样的话。
package recurrence

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teambition/rrule-go"

	"github.com/bukahou/haro/internal/fieldissue"
)

const (
	// MinGap：两次之间至少隔这么久。挡住模型写错规则（例如 FREQ=SECONDLY）时一直响；「每半小时提醒喝水」这样的用法照样能定。定值
	MinGap = 5 * time.Minute
	// gapSamples：检查两次之间的间隔时，从第一次起看这么多次（BYHOUR=8,9 这样一天几次的规则间隔不均匀，要多看几次）
	gapSamples = 24
	// maxPast：从开始到现在最多已经有过几次。每次读都要从头数过来：每 5 分钟一次的从五年前开始也就这么多，从公元 1000 年开始的话
	// 读一次要好几秒
	maxPast = 500_000
)

// 时间要在这两个日期之间（开始含、结束不含）：写错年份的挡在外面。
var (
	earliest = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	latest   = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
)

// Fields 是报错时用的：错误算哪个领域的哪一种（errors.Is 认得），第一次的时间在请求里叫什么（例如 start、due）、在说明里叫什么。
type Fields struct {
	Invalid     error
	Start       string
	StartInText string
}

// CheckTime 核对时间的年份。
func (f Fields) CheckTime(at time.Time) error {
	switch {
	case at.Before(earliest):
		return fieldissue.InBody(f.Invalid, "minimum", map[string]string{"limit": earliest.Format(time.DateOnly)}, f.StartInText+"太早了：看看年份", f.Start)
	case !at.Before(latest):
		return fieldissue.InBody(f.Invalid, "maximum", map[string]string{"limit": latest.Format(time.DateOnly)}, f.StartInText+"太晚了：看看年份", f.Start)
	}
	return nil
}

// OffRule 是「第一次的时间不是规则里的一次」（例如规则是每周一，给的却是周二）。
func (f Fields) OffRule() error {
	return fieldissue.InBody(f.Invalid, offRule, nil, f.StartInText+"不符合重复规则（例如规则是每周一，给的却是周二）", f.Start)
}

const offRule = "rrule_start"

// IsOffRule 判断 err 是不是 OffRule 报的。
func IsOffRule(err error) bool {
	var issue *fieldissue.Issue
	return errors.As(err, &issue) && issue.Rule == offRule
}

// Parse 解析一行 RRULE（不许带 DTSTART：第一次是 start）；规则里的钟点按 location 算。
func (f Fields) Parse(text string, start time.Time, location *time.Location) (*rrule.RRule, error) {
	text = strings.TrimSpace(text)
	if strings.Contains(text, "\n") || strings.Contains(strings.ToUpper(text), "DTSTART") {
		return nil, fieldissue.InBody(f.Invalid, "rrule", nil, "rrule 只写一行重复规则，不带 DTSTART", "rrule")
	}
	option, err := ParseOption(text, location)
	if err != nil {
		return nil, fieldissue.InBody(f.Invalid, "rrule", nil, fmt.Sprintf("rrule 不是合法的 RFC 5545 重复规则：%v", err), "rrule")
	}
	option.Dtstart = start.In(location)
	rule, err := rrule.NewRRule(*option)
	if err != nil {
		return nil, fieldissue.InBody(f.Invalid, "rrule", nil, fmt.Sprintf("rrule 不是合法的 RFC 5545 重复规则：%v", err), "rrule")
	}
	return rule, nil
}

// Check 核对要存的重复规则（读的时候不再核对：以前存下的照样看得到）：第一次本身要是规则里的一次，两次之间不能太近，
// 从第一次到 now 不能已经有过太多次。
func (f Fields) Check(text string, start time.Time, location *time.Location, now time.Time) error {
	rule, err := f.Parse(text, start, location)
	if err != nil {
		return err
	}
	if !StartsAt(rule, start) {
		return f.OffRule()
	}
	if _, ok := TooClose(rule, start); ok {
		return fieldissue.InBody(f.Invalid, "rrule_gap", map[string]string{"minutes": strconv.Itoa(int(MinGap.Minutes()))},
			fmt.Sprintf("重复得太密（两次之间至少 %v）", MinGap), "rrule")
	}
	next := rule.Iterator()
	for count := 0; ; count++ {
		at, ok := next()
		if !ok || !at.Before(now) {
			return nil
		}
		if count >= maxPast {
			return fieldissue.InBody(f.Invalid, "rrule_past", nil, f.StartInText+"太早、重复得又密，到现在已经有过太多次：从最近的一次开始", f.Start)
		}
	}
}

// StartsAt 判断从 start 开始的话，start 本身是不是这条规则里的一次。
func StartsAt(rule *rrule.RRule, start time.Time) bool {
	return rule.After(start, true).Equal(start.Truncate(time.Second))
}

// TooClose 从第一次起看 gapSamples 次，有两次隔得不到 MinGap 时返回隔了多久。
func TooClose(rule *rrule.RRule, first time.Time) (time.Duration, bool) {
	previous := first.Truncate(time.Second)
	for range gapSamples {
		next := rule.After(previous, false)
		if next.IsZero() {
			return 0, false
		}
		if gap := next.Sub(previous); gap < MinGap {
			return gap, true
		}
		previous = next
	}
	return 0, false
}

// ParseOption 解析一行重复规则。截止只写日期的（UNTIL=20261205）算到那天结束：解析库当成那天 0 点，当天那一次就没了。
func ParseOption(text string, location *time.Location) (*rrule.ROption, error) {
	option, err := rrule.StrToROptionInLocation(text, location)
	if err != nil {
		return nil, err
	}
	for part := range strings.SplitSeq(text, ";") {
		if name, value, _ := strings.Cut(part, "="); strings.EqualFold(name, "UNTIL") && len(value) == len("20060102") {
			option.Until = option.Until.AddDate(0, 0, 1).Add(-time.Second)
		}
	}
	return option, nil
}

// sameSamples：两条规则从第一次起这么多次都一样，就当成同一个意思。定值：每年一次的也看到几十年以后，月底、闰年的差别早就出来了
const sameSamples = 64

// Simplest 把一行规则换成同一个意思里最简单的写法：和开始那天一致的「几号」「星期几」「几月」、INTERVAL=1 去掉（FREQ=MONTHLY;BYMONTHDAY=27 从 27 号起
// 就是 FREQ=MONTHLY）；和 known 里的哪一条是一回事的，用那一条。共几次、到哪天为止照原样留着。start 要是规则里的一次；规则不对的照原样返回。
func Simplest(text string, start time.Time, location *time.Location, known ...string) string {
	var parts, limits []string
	for part := range strings.SplitSeq(strings.ToUpper(strings.TrimSpace(text)), ";") {
		if strings.HasPrefix(part, "COUNT=") || strings.HasPrefix(part, "UNTIL=") {
			limits = append(limits, part)
		} else if part != "" {
			parts = append(parts, part)
		}
	}
	wanted := samples(parts, start, location)
	if len(wanted) == 0 {
		return text
	}
	same := func(candidate []string) bool {
		return slices.EqualFunc(samples(candidate, start, location), wanted, time.Time.Equal)
	}
	for _, rule := range known {
		if candidate := strings.Split(rule, ";"); same(candidate) {
			return strings.Join(append(candidate, limits...), ";")
		}
	}
	for changed := true; changed; {
		changed = false
		for i, part := range parts {
			if without := slices.Delete(slices.Clone(parts), i, i+1); !strings.HasPrefix(part, "FREQ=") && same(without) {
				parts, changed = without, true
				break
			}
		}
	}
	return strings.Join(append(parts, limits...), ";")
}

// samples 是规则从 start 起的前 sameSamples 次；规则不对的没有。
func samples(parts []string, start time.Time, location *time.Location) (times []time.Time) {
	option, err := ParseOption(strings.Join(parts, ";"), location)
	if err != nil {
		return nil
	}
	option.Dtstart = start.In(location)
	rule, err := rrule.NewRRule(*option)
	if err != nil {
		return nil
	}
	next := rule.Iterator()
	for range sameSamples {
		at, ok := next()
		if !ok {
			break
		}
		times = append(times, at)
	}
	return times
}

// Regular 是「每几个月」「每月几号」这样的规则：每 Every 个 Unit（daily / weekly / monthly / yearly）一次；Unit 是 monthly 时 MonthDays 写明是哪几号
// （-1 = 最后一天）。
type Regular struct {
	Unit      string
	Every     int
	MonthDays []int
}

// RegularOf 读出 text 是不是 Regular 说得清的；别的（每月第几个星期几……）ok 为 false。
func RegularOf(text string, location *time.Location) (regular Regular, ok bool) {
	option, err := ParseOption(text, location)
	if err != nil || len(option.Bysetpos)+len(option.Bymonth)+len(option.Byyearday)+len(option.Byweekno)+len(option.Byweekday)+len(option.Byhour)+len(option.Byminute)+
		len(option.Bysecond)+len(option.Byeaster) > 0 || len(option.Bymonthday) > 0 && option.Freq != rrule.MONTHLY {
		return Regular{}, false
	}
	units := map[rrule.Frequency]string{rrule.DAILY: "daily", rrule.WEEKLY: "weekly", rrule.MONTHLY: "monthly", rrule.YEARLY: "yearly"}
	regular = Regular{Unit: units[option.Freq], Every: max(option.Interval, 1), MonthDays: slices.Sorted(slices.Values(option.Bymonthday))}
	if len(regular.MonthDays) > 0 && regular.MonthDays[0] < -1 { // 倒数第几天：说不清楚
		return Regular{}, false
	}
	return regular, regular.Unit != ""
}

// Repetition 是一条重复规则给人看的几件事。Freq 是 daily / weekly / monthly / yearly，写不成一句短话的（隔几周、一天几次、每月第几个
// 星期几……）是 custom，不重复的为空；Days 是每周的哪几天。
type Repetition struct {
	Freq  string
	Days  []time.Weekday
	Count int
	Until time.Time
}

// Describe 读出一行规则怎么重复（钟点、日子按 location 算）；空的是不重复。
func Describe(text string, location *time.Location) Repetition {
	if text == "" {
		return Repetition{}
	}
	option, err := ParseOption(text, location)
	if err != nil {
		return Repetition{Freq: "custom"}
	}
	repeats := Repetition{Freq: "custom", Count: option.Count}
	if !option.Until.IsZero() {
		year, month, day := option.Until.In(location).Date()
		repeats.Until = time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	}
	plain := option.Interval <= 1 && len(option.Bysetpos)+len(option.Bymonth)+len(option.Bymonthday)+len(option.Byyearday)+len(option.Byweekno)+
		len(option.Byhour)+len(option.Byminute)+len(option.Bysecond)+len(option.Byeaster) == 0
	switch {
	case !plain:
	case option.Freq == rrule.WEEKLY:
		repeats.Freq = "weekly"
		for _, day := range option.Byweekday {
			repeats.Days = append(repeats.Days, time.Weekday((day.Day()+1)%7)) // 库里 0 是周一
		}
	case len(option.Byweekday) > 0:
	case option.Freq == rrule.DAILY:
		repeats.Freq = "daily"
	case option.Freq == rrule.MONTHLY:
		repeats.Freq = "monthly"
	case option.Freq == rrule.YEARLY:
		repeats.Freq = "yearly"
	}
	return repeats
}

// Same 判断两条说起来是不是一样（写不成一句短话的都当成不一样）。
func (r Repetition) Same(other Repetition) bool {
	return r.Freq == other.Freq && r.Freq != "custom" && slices.Equal(r.Days, other.Days) && r.Count == other.Count && r.Until.Equal(other.Until)
}
