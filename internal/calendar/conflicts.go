package calendar

import (
	"context"
	"encoding/json"
	"fmt"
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
	if event.AllDay || event.Origin == OriginReminder || s.limits.Listed <= 0 {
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
		if other.AllDay || other.Origin == OriginReminder || seriesOf(other.ID, splitFrom) == series {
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
			if overlaps(mine, other) {
				return other, true
			}
		}
	}
	return Occurrence{}, false
}

// overlaps 判断两次撞不撞。没有时长的当成一个时刻：落在对方的 [开始, 结束) 里算撞，两个时刻相同也算。
func overlaps(a, b Occurrence) bool {
	if a.Start.Equal(b.Start) {
		return true
	}
	return a.Start.Before(b.End) && b.Start.Before(a.End)
}
