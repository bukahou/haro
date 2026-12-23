// Package calendar 是日历（第 18 段）：每个人的日程，语音和 App 共用的正本。重复规则（RFC 5545 RRULE）的展开、
// 「只改这一次 / 以后都改」只在这里算；日程要在终端响的提醒交给 internal/reminders 去说（每条提醒挂在日程上，
// 下一次到点问这里），要在手机响的由 App 按 Alerts 给的清单排本地通知。系统日历单向同步进来（只读）。
package calendar

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/teambition/rrule-go"

	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/reminders"
)

// 来源。
const (
	SourceHaro   = "haro"   // haro 自己的：能改
	SourceSystem = "system" // 从系统日历同步进来的：只读
)

// 上限（定值）。
const (
	MaxTitleRunes = 200
	MaxTextRunes  = 2000 // 地点、备注
	MaxAlerts     = 5
	MaxAlertLead  = 7 * 24 * time.Hour
	// maxListed 是查一段时间一共大约给几次：放不下时只截次数多的那几条（见 shareOut）。一条日程一次最多也展开这么多次
	maxListed = 1000
	// maxPastOccurrences：重复的日程从开始到现在最多已经有过几次。每次读日历都要从头数过来：每 5 分钟一次的从五年前开始也就这么多，
	// 从公元 1000 年开始的话读一次要好几秒
	maxPastOccurrences = 500_000
)

// 日程的开始要在这两个日期之间（开始含、结束不含）：写错年份的挡在外面。
var (
	earliestStart = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	latestStart   = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
)

// AlertChoices 是 App 新建 / 改日程时给主人选的提醒档位（少的在前）；语音定的提醒不限于这几个。
var AlertChoices = []time.Duration{0, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 24 * time.Hour}

// 错误（App 的接口按它们给状态）。
var (
	ErrNotFound = errors.New("没有这条日程")
	ErrReadOnly = errors.New("从系统日历同步进来的日程只读（要改去系统日历改）")
	ErrInvalid  = errors.New("日程不合规")
)

// Event 是一条日程。时间都是 UTC；全天的 Start 是那一天 00:00 UTC（只当日期用），End 是最后一天的第二天（不含）。
type Event struct {
	ID, Person                string
	Title, Location, Notes    string
	Start, End                time.Time
	AllDay                    bool
	Rule                      string      // RRULE 一行；空 = 一次
	Exdates                   []time.Time // 排除的那几次的开始时间
	Alerts                    []time.Duration
	AlertTerminal, AlertPhone bool
	Source, Calendar          string
	CalendarName, ExternalID  string
	Origin                    string // reminder = 语音定提醒时建的
	Language                  string
	SplitFrom                 string // 「只改这一次」「这一次和以后」拆出来的：原来那条的编号；空 = 不是
	AlertsDefaulted           bool   // 提醒是 haro 按默认补的，不是主人定的
	FromOutside               bool   // 标题、地点、备注是模型看得到别人写的内容（网页、邮件……）时写下的：交给模型时照样当成别人写的
	CreatedAt, UpdatedAt      time.Time
	DeletedAt                 *time.Time
}

// Editable 判断能不能在 haro 里改。
func (e Event) Editable() bool { return e.Source == SourceHaro }

// Occurrence 是展开后的一次。
type Occurrence struct {
	Event      Event
	Start, End time.Time
	// RestOmitted：这条日程重复得很密，这段时间里列到这一次为止，后面的没有给
	RestOmitted bool
}

// expander 展开一条日程的每一次。
type expander struct {
	event    Event
	set      *rrule.Set // nil = 一次
	duration time.Duration
	local    *time.Location // 全天的日程按哪个时区的日期算
}

// newExpander 按日程的重复规则准备展开；location 是重复规则里钟点的时区（全天的按 UTC 的日期算）。
func newExpander(event Event, location *time.Location) (expander, error) {
	ex := expander{event: event, duration: event.End.Sub(event.Start), local: location}
	if event.Rule == "" {
		return ex, nil
	}
	if event.AllDay {
		location = time.UTC
	}
	rule, err := parseRule(event.Rule, event.Start, location)
	if err != nil {
		return expander{}, err
	}
	set := &rrule.Set{}
	set.RRule(rule)
	for _, at := range event.Exdates {
		set.ExDate(at.In(location))
	}
	ex.set = set
	return ex, nil
}

// parseRule 解析一行 RRULE（不许带 DTSTART：起点是日程的开始）。
func parseRule(text string, start time.Time, location *time.Location) (*rrule.RRule, error) {
	text = strings.TrimSpace(text)
	if strings.Contains(text, "\n") || strings.Contains(strings.ToUpper(text), "DTSTART") {
		return nil, fieldissue.InBody(ErrInvalid, "rrule", nil, "rrule 只写一行重复规则，不带 DTSTART", "rrule")
	}
	option, err := parseOption(text, location)
	if err != nil {
		return nil, fieldissue.InBody(ErrInvalid, "rrule", nil, fmt.Sprintf("rrule 不是合法的 RFC 5545 重复规则：%v", err), "rrule")
	}
	option.Dtstart = start.In(location)
	rule, err := rrule.NewRRule(*option)
	if err != nil {
		return nil, fieldissue.InBody(ErrInvalid, "rrule", nil, fmt.Sprintf("rrule 不是合法的 RFC 5545 重复规则：%v", err), "rrule")
	}
	return rule, nil
}

// errStartOffRule：开始时间不是重复规则里的一次（例如规则是每周一，开始却是周二）。
var errStartOffRule = fieldissue.InBody(ErrInvalid, "rrule_start", nil, "开始时间不符合重复规则（例如规则是每周一，开始却是周二）", "start")

// checkRule 核对要存的重复规则（读的时候不再核对：以前存下的照样看得到）：开始本身要是一次，两次之间不能太近，
// 从开始到 now 不能已经有过太多次。
func checkRule(text string, start time.Time, location *time.Location, now time.Time) error {
	rule, err := parseRule(text, start, location)
	if err != nil {
		return err
	}
	if !startsRuleAt(rule, start) {
		return errStartOffRule
	}
	if _, ok := reminders.TooClose(rule, start); ok {
		return fieldissue.InBody(ErrInvalid, "rrule_gap", map[string]string{"minutes": strconv.Itoa(int(reminders.MinRecurrenceGap.Minutes()))},
			fmt.Sprintf("重复得太密（两次之间至少 %v）", reminders.MinRecurrenceGap), "rrule")
	}
	next := rule.Iterator()
	for count := 0; ; count++ {
		at, ok := next()
		if !ok || !at.Before(now) {
			return nil
		}
		if count >= maxPastOccurrences {
			return fieldissue.InBody(ErrInvalid, "rrule_past", nil, "开始得太早、重复得又密，到现在已经有过太多次：从最近的一次开始", "start")
		}
	}
}

func startsRuleAt(rule *rrule.RRule, start time.Time) bool {
	return rule.After(start, true).Equal(start.Truncate(time.Second))
}

// startsRule 判断从 start 开始的话，start 本身是不是这条规则里的一次。
func startsRule(text string, start time.Time, location *time.Location) bool {
	rule, err := parseRule(text, start, location)
	return err == nil && startsRuleAt(rule, start)
}

// between 是和 [from, to) 有交集的每一次（开始的先后）；最多展开 maxListed 次，展开不完的标在最后一次上。
func (x expander) between(from, to time.Time) []Occurrence {
	if x.event.AllDay { // 全天的只有日期（存成那一天的 0 点 UTC）：拿查的这段时间在当地的日期去比
		from, to = floating(from, x.local), floating(to, x.local)
	}
	// 开始在这段之前、结束在里面的也算；没有时长的（到点提醒）看开始在不在里面
	within := func(start, end time.Time) bool {
		return start.Before(to) && (end.After(from) || (end.Equal(start) && !start.Before(from)))
	}
	if x.set == nil {
		if within(x.event.Start, x.event.End) && !excluded(x.event, x.event.Start) {
			return []Occurrence{{Event: x.event, Start: x.event.Start, End: x.event.End}}
		}
		return nil
	}
	var out []Occurrence
	for _, start := range x.set.Between(from.Add(-x.duration), to, true) {
		end := start.Add(x.duration)
		if !within(start, end) {
			continue
		}
		if len(out) >= maxListed {
			out[len(out)-1].RestOmitted = true
			break
		}
		out = append(out, Occurrence{Event: x.event, Start: start.UTC(), End: end.UTC()})
	}
	return out
}

// after 是 t 之后（不含）开始的下一次；没有了返回 false。
func (x expander) after(t time.Time) (time.Time, bool) {
	if x.set == nil {
		if x.event.Start.After(t) && !excluded(x.event, x.event.Start) {
			return x.event.Start, true
		}
		return time.Time{}, false
	}
	next := x.set.After(t, false)
	return next.UTC(), !next.IsZero()
}

// has 判断有没有正好在 at 开始的一次。
func (x expander) has(at time.Time) bool {
	next, ok := x.after(at.Add(-time.Second))
	return ok && next.Equal(at)
}

// startsOn 是 at 那一天（全天的按 UTC 的日期，别的按当地的）开始的每一次。
func (x expander) startsOn(at time.Time) []time.Time {
	location := x.local
	if x.event.AllDay {
		location = time.UTC
	}
	year, month, day := at.In(location).Date()
	from, to := time.Date(year, month, day, 0, 0, 0, 0, location), time.Date(year, month, day+1, 0, 0, 0, 0, location)
	if x.set == nil {
		if start := x.event.Start; !start.Before(from) && start.Before(to) {
			return []time.Time{start}
		}
		return nil
	}
	return x.set.Between(from, to.Add(-time.Second), true)
}

func excluded(event Event, start time.Time) bool {
	for _, at := range event.Exdates {
		if at.Equal(start) {
			return true
		}
	}
	return false
}

// untilBefore 把重复规则截到 at 之前（「以后都改」时原来那条到这一次之前为止）。
func untilBefore(rule string, at time.Time, location *time.Location) (string, error) {
	option, err := parseOption(rule, location)
	if err != nil {
		return "", err
	}
	option.Count = 0
	option.Until = at.Add(-time.Second).In(location)
	text := option.RRuleString()
	return text, nil
}

// parseOption 解析一行重复规则。截止只写日期的（UNTIL=20261205）算到那天结束：解析库当成那天 0 点，当天那一次就没了。
func parseOption(text string, location *time.Location) (*rrule.ROption, error) {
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

// Repetition 是一条重复规则给人看的几件事。Freq 是 daily / weekly / monthly / yearly，写不成一句短话的（隔几周、一天几次、每月第几个
// 星期几……）是 custom；Days 是每周的哪几天。
type Repetition struct {
	Freq  string
	Days  []time.Weekday
	Count int
	Until time.Time
}

// RepetitionOf 读出 event 怎么重复（有钟点的按 location 的日子算）；不重复的 Freq 为空。
func RepetitionOf(event Event, location *time.Location) Repetition {
	if event.Rule == "" {
		return Repetition{}
	}
	if event.AllDay {
		location = time.UTC
	}
	option, err := parseOption(event.Rule, location)
	if err != nil {
		return Repetition{Freq: "custom"}
	}
	repeats := Repetition{Freq: "custom", Count: option.Count}
	if !option.Until.IsZero() {
		repeats.Until = dateOnly(option.Until.In(location))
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

// floating 是 t 在 location 里的日期和钟点，写成 UTC（只用来和全天的日程比日期）。
func floating(t time.Time, location *time.Location) time.Time {
	year, month, day := t.In(location).Date()
	hour, minute, second := t.In(location).Clock()
	return time.Date(year, month, day, hour, minute, second, 0, time.UTC)
}

// remainingFrom 是从 at 那一次起接着用的规则：写明次数的（COUNT）去掉 at 之前的几次，别的照原样。
func remainingFrom(event Event, at time.Time, location *time.Location) (string, error) {
	option, err := parseOption(event.Rule, location)
	if err != nil {
		return "", err
	}
	if option.Count == 0 {
		return event.Rule, nil
	}
	rule, err := parseRule(event.Rule, event.Start, location)
	if err != nil {
		return "", err
	}
	option.Count = max(option.Count-len(rule.Between(event.Start, at.Add(-time.Second), true)), 1)
	return option.RRuleString(), nil
}
