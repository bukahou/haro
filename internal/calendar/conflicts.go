package calendar

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// ConflictLimits 是找撞车的范围（部署的配置）：重复的日程往后看几天、最多列几条。
type ConflictLimits struct{ Days, Listed int }

// Conflict 是和刚记、刚改的日程撞上的一条：撞的是它的哪一次。Calendar 是从哪个系统日历同步进来的（标题可能是别人写的），haro 自己的为空。
type Conflict struct {
	EventID  string    `json:"event_id"`
	Title    string    `json:"title"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	Calendar string    `json:"calendar,omitempty"`
	// FromOutside：标题可能是别人写的（见 Event.FromOutside）；只在当时的结果里用，不存
	FromOutside bool `json:"-"`
}

// changeExtra 是一次改动里当时记下、以后不变的（改动记录的 Extra）。
type changeExtra struct {
	Conflicts []Conflict `json:"conflicts,omitempty"`
}

// ConflictsInChange 是记、改那条日程的时候和哪些撞了（改动记录里存的，不随后来的日程变）。
func ConflictsInChange(change changes.Change) ([]Conflict, error) {
	if len(change.Extra) == 0 {
		return nil, nil
	}
	var extra changeExtra
	if err := json.Unmarshal(change.Extra, &extra); err != nil {
		return nil, fmt.Errorf("改动记录里的撞车解不开: %w", err)
	}
	return extra.Conflicts, nil
}

// conflicts 找和 event 时间撞上的日程（系统日历同步进来的也看），时间先后，一条日程只列撞上的第一次。不算撞：全天的、提醒、
// 同一个系列拆出来的；前一个结束正好接着后一个开始的也不算。
func (s *Service) conflicts(ctx context.Context, event Event) ([]Conflict, error) {
	if !takesTime(event) || s.limits.Listed <= 0 {
		return nil, nil
	}
	from, to := event.Start, event.End.Add(time.Second) // 没有时长的也要查得到同一时刻的
	if event.Rule != "" {
		if now := s.now(); now.After(from) {
			from = now
		}
		to = from.AddDate(0, 0, s.limits.Days)
	}
	ex, err := newExpander(event, s.location)
	if err != nil {
		return nil, err
	}
	own := ex.between(from, to)
	others, err := s.expand(ctx, event.Person, from, to)
	if err != nil {
		return nil, err
	}
	splitFrom := map[string]string{event.ID: event.SplitFrom}
	for _, occurrences := range others {
		splitFrom[occurrences[0].Event.ID] = occurrences[0].Event.SplitFrom
	}
	series := seriesOf(event.ID, splitFrom)
	var found []Conflict
	for _, occurrences := range others {
		other := occurrences[0].Event
		if !takesTime(other) || seriesOf(other.ID, splitFrom) == series {
			continue
		}
		if hit, ok := firstOverlap(own, occurrences); ok {
			found = append(found, Conflict{EventID: other.ID, Title: other.Title, Start: hit.Start, End: hit.End, Calendar: other.CalendarName,
				FromOutside: other.FromOutside})
		}
	}
	slices.SortStableFunc(found, func(a, b Conflict) int { return a.Start.Compare(b.Start) })
	return found[:min(len(found), s.limits.Listed)], nil
}

// takesTime 判断这条日程占不占时间：全天的、提醒不占，不会和别的撞。
func takesTime(event Event) bool { return !event.AllDay && event.Origin != OriginReminder }

// seriesOf 顺着「从哪条拆出来的」找到最早的那条：拆出来的几条算同一个系列。
func seriesOf(id string, splitFrom map[string]string) string {
	for range len(splitFrom) {
		parent := splitFrom[id]
		if parent == "" {
			return id
		}
		id = parent
	}
	return id
}

// firstOverlap 是 others 里最早和 own 的某一次撞上的（两边都按开始的先后）。
func firstOverlap(own, others []Occurrence) (Occurrence, bool) {
	for _, other := range others {
		for _, mine := range own {
			if mine.Start.After(other.End) {
				break
			}
			if overlaps(span{mine.Start, mine.End}, span{other.Start, other.End}) {
				return other, true
			}
		}
	}
	return Occurrence{}, false
}

// span 是一段时间；没有时长的两头一样。
type span struct{ start, end time.Time }

// overlaps 判断两次撞不撞。没有时长的当成一个时刻：落在对方的 [开始, 结束) 里算撞，两个时刻相同也算。
func overlaps(a, b span) bool {
	if a.start.Equal(b.start) {
		return true
	}
	return a.start.Before(b.end) && b.start.Before(a.end)
}

// Clash 是一次日程和别的撞了：时间最早的是哪件、一共几件（一条日程撞上两次算一件）。零值 = 没撞。
type Clash struct {
	Title string
	Count int
}

// Listed 是列出来的一次，带上这一次和什么撞了。
type Listed struct {
	Occurrence
	Clash Clash
}

// Listing 同 Occurrences，每一次带上和什么撞了（规则和记、改的时候找撞车的是同一套；关掉找撞车时都没有）。
func (s *Service) Listing(ctx context.Context, person string, from, to time.Time) ([]Listed, error) {
	occurrences, err := s.Occurrences(ctx, person, from, to)
	if err != nil {
		return nil, err
	}
	clashes, err := s.clashes(ctx, person, from, to, occurrences)
	if err != nil {
		return nil, err
	}
	out := make([]Listed, 0, len(occurrences))
	for _, occurrence := range occurrences {
		out = append(out, Listed{Occurrence: occurrence, Clash: clashes[moment{occurrence.Event.ID, occurrence.Start.Unix()}]})
	}
	return out, nil
}

// clashReach 是比对时往列的那段时间前后最多各放宽多久：列出来的一次可能很长，和它撞的在那段时间外面。定值，和一次最多列多长一样：
// 更长的（连着几个月都占着时间的一条）那几件数不全，不为它把几年的都展开。
const clashReach = 92 * 24 * time.Hour

// moment 认得出一条日程的哪一次。
type moment struct {
	eventID string
	start   int64
}

// clashes 是 occurrences（[from, to) 里列出来的）各和什么撞了，没撞的不在里面。和这个人的全部日程比，列得很密、没全列出来的也比。
func (s *Service) clashes(ctx context.Context, person string, from, to time.Time, occurrences []Occurrence) (map[moment]Clash, error) {
	if s.limits.Listed <= 0 {
		return nil, nil
	}
	wanted := map[moment]bool{}
	reach := span{start: to, end: from} // 列出来的最早开始、最晚结束
	for _, occurrence := range occurrences {
		if !takesTime(occurrence.Event) {
			continue
		}
		wanted[moment{occurrence.Event.ID, occurrence.Start.Unix()}] = true
		reach.start, reach.end = earlier(reach.start, occurrence.Start), later(reach.end, occurrence.End.Add(time.Second)) // 没有时长的也要查得到同一时刻的
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	reach.start, reach.end = later(reach.start, from.Add(-clashReach)), earlier(reach.end, to.Add(clashReach))
	events, err := s.store.live(ctx, person, reach.start, reach.end)
	if err != nil {
		return nil, err
	}
	spans, series := s.spansOf(events, reach)
	found := map[moment]Clash{}
	counted := make([]int, len(events)) // 每条日程上一次算进了第几个（从 1 起）：一条日程撞上两次只算一件
	var open []timed                    // 开始得更早（或同时）、到这会儿还没结束的，开始的先后
	for i, current := range spans {
		open = slices.DeleteFunc(open, func(before timed) bool { return !overlaps(before.span, current.span) })
		at := moment{events[current.event].ID, current.start.Unix()}
		if wanted[at] {
			var clash Clash
			count := func(other timed) {
				if counted[other.event] == i+1 || series[other.event] == series[current.event] {
					return
				}
				counted[other.event] = i + 1
				if clash.Count++; clash.Count == 1 {
					clash.Title = events[other.event].Title
				}
			}
			for _, before := range open {
				count(before)
			}
			for _, next := range spans[i+1:] {
				if !overlaps(current.span, next.span) { // 后面的开始得更晚，也不会撞
					break
				}
				count(next)
			}
			if clash.Count > 0 {
				found[at] = clash
			}
		}
		open = append(open, current)
	}
	return found, nil
}

// timed 是第几条日程的一次。
type timed struct {
	span
	event int
}

// spansOf 是占时间的日程（events 里的第几条）和 within 有交集的每一次，开始的先后；series 是每一条属于哪个系列（拆出来的几条是同一个号）。
func (s *Service) spansOf(events []Event, within span) (spans []timed, series []int) {
	splitFrom := map[string]string{}
	for i, event := range events {
		splitFrom[event.ID] = event.SplitFrom
		if !takesTime(event) {
			continue
		}
		ex, err := newExpander(event, s.location)
		if err != nil { // 列的时候已经写过日志
			continue
		}
		starts, _ := ex.starts(within.start, within.end, math.MaxInt) // 两次之间至少隔几分钟（recurrence.MinGap），多不到哪去
		for _, start := range starts {
			spans = append(spans, timed{span{start, start.Add(ex.duration)}, i})
		}
	}
	slices.SortStableFunc(spans, func(a, b timed) int { return a.start.Compare(b.start) })
	numbers := map[string]int{}
	for _, event := range events {
		first := seriesOf(event.ID, splitFrom)
		if _, ok := numbers[first]; !ok {
			numbers[first] = len(numbers)
		}
		series = append(series, numbers[first])
	}
	return spans, series
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
