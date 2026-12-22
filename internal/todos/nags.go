package todos

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/reminders"
)

// 催：到期那天按配置的几个时刻各说一次，几件并成一句；过了那天不再说。早上（那天的第一次）说今天要办的，之后说还没办的。
// 怎么说出来、说不出来怎么办在 internal/reminders 的调度里（reminders.Nags）。

const (
	// spokenTodos：一句里最多念几件，再多的只说一共几件：再长就听不进去了。定值
	spokenTodos = 3
	// spokenTitleRunes：念出来的标题最多几个字
	spokenTitleRunes = 40
)

var _ reminders.Nags = (*Service)(nil)

// nagTimesOn 是 day（那天 00:00 UTC）那天催的几个时刻，早的在前。落在安静时段的推到它结束；推到第二天的那次就不催了，
// 推到同一刻的只算一次。
func (s *Service) nagTimesOn(day time.Time) []time.Time {
	var times []time.Time
	for _, clock := range s.nagTimes {
		at := time.Date(day.Year(), day.Month(), day.Day(), int(clock/time.Hour), int(clock%time.Hour/time.Minute), 0, 0, s.location)
		if quiet, ends := s.quiet.At(at); quiet {
			at = ends
		}
		if dateOf(at.In(s.location)).Equal(day) {
			times = append(times, at.UTC())
		}
	}
	slices.SortFunc(times, time.Time.Compare)
	return slices.CompactFunc(times, time.Time.Equal)
}

// today 是 now 那一天（写成 00:00 UTC）。
func (s *Service) today(now time.Time) time.Time { return dateOf(now.In(s.location)) }

// NextNag 实现 reminders.Nags。不看那时有没有要催的：每天就这几个时刻，到时候再看。
func (s *Service) NextNag(after time.Time) (time.Time, bool) {
	for day := range 3 { // 换夏令时、推到安静时段以后的，今天、明天总有一次
		for _, at := range s.nagTimesOn(s.today(after).AddDate(0, 0, day)) {
			if at.After(after) {
				return at, true
			}
		}
	}
	return time.Time{}, false
}

// DueNags 实现 reminders.Nags：今天到了点的几次里只看最近的那次（前面没说成的，并进这一次）。
func (s *Service) DueNags(ctx context.Context, now time.Time) ([]reminders.Nag, error) {
	var at time.Time
	for _, slot := range s.nagTimesOn(s.today(now)) {
		if !slot.After(now) {
			at = slot
		}
	}
	if at.IsZero() || now.Sub(at) > reminders.CatchUpWindow {
		return nil, nil
	}
	pending, err := s.nagging(ctx, at, now)
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	nagged, err := s.store.nagged(ctx, at)
	if err != nil {
		return nil, err
	}
	var nags []reminders.Nag
	for _, todo := range pending {
		nag := reminders.Nag{Person: todo.Person, At: at}
		if !nagged[todo.Person] && !slices.Contains(nags, nag) {
			nags = append(nags, nag)
		}
	}
	return nags, nil
}

// nagging 是 at 这一次要催的（所有人的，先到期的在前）：今天到期、还没办；at 之后才记下、才动过的不算：刚说过的事不马上催，等下一次。
func (s *Service) nagging(ctx context.Context, at, now time.Time) ([]Todo, error) {
	today := s.today(now)
	if !s.today(at).Equal(today) {
		return nil, nil
	}
	due, err := s.store.openDueBefore(ctx, today.AddDate(0, 0, 2)) // 各个时区的今天都在里面，下面细看
	if err != nil {
		return nil, err
	}
	due = slices.DeleteFunc(due, func(todo Todo) bool {
		justTouched := todo.UpdatedAt.After(at) && !todo.UpdatedAt.After(now) // 比现在还晚的是那时系统时间不对，不看它
		return todo.StandingAt(now, s.location) != StandingToday || justTouched
	})
	slices.SortFunc(due, byDue(s.location))
	return due, nil
}

// NagLine 实现 reminders.Nags。
func (s *Service) NagLine(ctx context.Context, nag reminders.Nag) (brain.AnnouncementLine, error) {
	pending, err := s.nagging(ctx, nag.At, s.now())
	if err != nil {
		return brain.AnnouncementLine{}, err
	}
	pending = slices.DeleteFunc(pending, func(todo Todo) bool { return todo.Person != nag.Person })
	if len(pending) == 0 {
		return brain.AnnouncementLine{}, nil
	}
	times := s.nagTimesOn(s.today(nag.At))
	return s.nagLine(latestLanguage(pending), pending, len(times) > 0 && nag.At.Equal(times[0])), nil
}

// UpcomingNag 是接下来的一次催：什么时候、说的那句话。
type UpcomingNag struct {
	At   time.Time
	Text string
}

// UpcomingNags 是 person 从现在（不含）到 until（含）的几次催，时间先后；照现在的情况算（之后办完了、改了的要重新问），话用 language 写。
// 手机上的通知从这里取，和终端那边是同样的几个时刻、同样的话。
func (s *Service) UpcomingNags(ctx context.Context, person string, until time.Time, language string) ([]UpcomingNag, error) {
	open, err := s.Open(ctx, person)
	if err != nil {
		return nil, err
	}
	now, byDay := s.now(), map[time.Time][]Todo{}
	for _, todo := range open {
		if !todo.Due.IsZero() {
			day := todo.Due.Day(s.location)
			byDay[day] = append(byDay[day], todo)
		}
	}
	var nags []UpcomingNag
	for _, day := range slices.SortedFunc(maps.Keys(byDay), time.Time.Compare) {
		for i, at := range s.nagTimesOn(day) {
			if at.After(now) && !at.After(until) {
				nags = append(nags, UpcomingNag{At: at, Text: s.nagLine(language, byDay[day], i == 0).Text})
			}
		}
	}
	return nags, nil
}

// NagClocks 是平常到期那天几点催（从 0 点起多久，按 Location）：落在安静时段的已经挪好了。
func (s *Service) NagClocks() []time.Duration {
	var clocks []time.Duration
	for _, at := range s.nagTimesOn(s.Today()) {
		at = at.In(s.location)
		clocks = append(clocks, time.Duration(at.Hour())*time.Hour+time.Duration(at.Minute())*time.Minute)
	}
	return clocks
}

// NagSpoken 实现 reminders.Nags。
func (s *Service) NagSpoken(ctx context.Context, nag reminders.Nag, at time.Time) error {
	return s.store.recordNag(ctx, nag.Person, nag.At, at)
}

// latestLanguage 是最近记的那一件的语言（在终端说的用它）。
func latestLanguage(pending []Todo) string {
	return slices.MaxFunc(pending, func(a, b Todo) int { return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID)) }).Language
}

// nagLine 是催的那句话：first = 那天的第一次。
func (s *Service) nagLine(language string, pending []Todo, first bool) brain.AnnouncementLine {
	say := func(key string, values map[string]string) string {
		return s.phrases(language, key, values)
	}
	spoken := pending[:min(len(pending), spokenTodos)]
	var line brain.AnnouncementLine
	items := ""
	for i, todo := range spoken {
		title := shorten(todo.Title, spokenTitleRunes)
		if !todo.Due.DateOnly {
			title = say(brain.PhraseTodoNagBy, map[string]string{"title": title, "time": todo.Due.At.In(s.location).Format("15:04")})
		}
		if i > 0 {
			items += say(brain.PhraseTodoNagSeparator, nil)
		}
		items += title
		line.FromOutside = line.FromOutside || todo.FromOutside
	}
	key := nagPhrases[first][min(len(pending)-1, 1)]
	rest := len(pending) - len(spoken)
	if rest > 0 {
		key = nagPhrases[first][2]
	}
	line.Text = say(key, map[string]string{"items": items, "count": strconv.Itoa(len(pending)), "rest": strconv.Itoa(rest)})
	return line
}

// nagPhrases 是催的几种说法：那天的第一次、之后的；各分一件、几件、多得念不完。
var nagPhrases = map[bool][3]string{
	true:  {brain.PhraseTodoNagTodayOne, brain.PhraseTodoNagTodayMany, brain.PhraseTodoNagTodayMore},
	false: {brain.PhraseTodoNagLeftOne, brain.PhraseTodoNagLeftMany, brain.PhraseTodoNagLeftMore},
}

// shorten 截到 limit 个字，截了的末尾加省略号。
func shorten(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "……"
	}
	return text
}
