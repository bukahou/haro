package todos

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/reminders"
)

// 催：到期那天按配置的几个时刻各说一次，几件并成一句；过了那天不再说。早上（那天的第一次）说今天要办的，之后说还没办的。
// 期限不晚于那天第一次催的，等到那时已经来不及：前一天的最后一次先说。说哪几件只在 nagsAt 挑，终端和手机的通知共用。
// 怎么说出来、说不出来怎么办在 internal/reminders 的调度里（reminders.Nags）。

const (
	// spokenTodos：一句里最多念几件，再多的只说一共几件：再长就听不进去了。定值
	spokenTodos = 3
	// spokenTitleRunes：念出来的标题最多几个字
	spokenTitleRunes = 40
)

var _ reminders.Nags = (*Service)(nil)

// nagTime 是一天里的一次催。
type nagTime struct {
	at time.Time // 真要催的时刻
	// clock 是配置的那个钟点：落在安静时段的比 at 早；几次推到同一刻的是最晚的那个
	clock time.Time
}

// nagsOn 是 day（那天 00:00 UTC）那天的几次催，早的在前。落在安静时段（quiet）的推到它结束；推到第二天的那次就不催了，推到同一刻的只算一次。
func (s *Service) nagsOn(day time.Time, quiet quiethours.Hours) []nagTime {
	var times []nagTime
	for _, clock := range s.nagTimes {
		planned := time.Date(day.Year(), day.Month(), day.Day(), int(clock/time.Hour), int(clock%time.Hour/time.Minute), 0, 0, s.location)
		at := planned
		if silent, ends := quiet.At(at); silent {
			at = ends
		}
		if dateOf(at.In(s.location)).Equal(day) {
			times = append(times, nagTime{at: at.UTC(), clock: planned.UTC()})
		}
	}
	slices.SortFunc(times, func(a, b nagTime) int { return cmp.Or(a.at.Compare(b.at), b.clock.Compare(a.clock)) })
	return slices.CompactFunc(times, func(a, b nagTime) bool { return a.at.Equal(b.at) })
}

// nagTimesOn 是 nagsOn 真要催的几个时刻。
func (s *Service) nagTimesOn(day time.Time, quiet quiethours.Hours) []time.Time {
	var times []time.Time
	for _, nag := range s.nagsOn(day, quiet) {
		times = append(times, nag.at)
	}
	return times
}

// today 是 now 那一天（写成 00:00 UTC）。
func (s *Service) today(now time.Time) time.Time { return dateOf(now.In(s.location)) }

// NextNag 实现 reminders.Nags。不看那时有没有要催的、是谁的：每天就这几个时刻（各家的安静时段都算上），到时候再看。
func (s *Service) NextNag(after time.Time) (time.Time, bool) {
	var next time.Time
	for _, quiet := range s.quiet.Every() {
		for day := range 3 { // 换夏令时、推到安静时段以后的，今天、明天总有一次
			for _, at := range s.nagTimesOn(s.today(after).AddDate(0, 0, day), quiet) {
				if at.After(after) && (next.IsZero() || at.Before(next)) {
					next = at
				}
			}
		}
	}
	return next, !next.IsZero()
}

// DueNags 实现 reminders.Nags：今天到了点的几次里只看最近的那次（前面没说成的，并进这一次）。
func (s *Service) DueNags(ctx context.Context, now time.Time) ([]reminders.Nag, error) {
	return s.unspokenNags(ctx, now, false)
}

// MissedNags 实现 reminders.Nags：今天最近的那次过了补说的时间还没说成。
func (s *Service) MissedNags(ctx context.Context, now time.Time) ([]reminders.Nag, error) {
	return s.unspokenNags(ctx, now, true)
}

// unspokenNags 是今天最近的那次还没说过、有事要催的人；late 只要过了补说的时间的，否则只要还能补说的。
func (s *Service) unspokenNags(ctx context.Context, now time.Time, late bool) ([]reminders.Nag, error) {
	if !slices.ContainsFunc(s.quiet.Every(), func(quiet quiethours.Hours) bool {
		at := s.latestNag(now, quiet).at
		return !at.IsZero() && now.Sub(at) > reminders.CatchUpWindow == late
	}) {
		return nil, nil
	}
	open, err := s.openSoon(ctx, now)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(open, byDue(s.location))
	var nags []reminders.Nag
	seen := map[string]bool{}
	for _, todo := range open {
		if seen[todo.Person] {
			continue
		}
		seen[todo.Person] = true
		latest := s.latestNag(now, s.quiet.Of(todo.Person))
		nag := reminders.Nag{Person: todo.Person, At: latest.at}
		if nag.At.IsZero() || now.Sub(nag.At) > reminders.CatchUpWindow != late || s.nagging(open, nag, now).empty() {
			continue
		}
		// 从配置的那个钟点起催过就算：刚催过他就改了安静时段，这一次的时刻跟着挪了，同样的话不能再说一遍
		nagged, err := s.store.nagged(ctx, latest.clock, now)
		if err != nil {
			return nil, err
		}
		if !nagged[nag.Person] {
			nags = append(nags, nag)
		}
	}
	return nags, nil
}

// latestNag 是 now 那天到了点的最近一次；还没有到点的是零值。
func (s *Service) latestNag(now time.Time, quiet quiethours.Hours) nagTime {
	var latest nagTime
	for _, nag := range s.nagsOn(s.today(now), quiet) {
		if !nag.at.After(now) {
			latest = nag
		}
	}
	return latest
}

// nagList 是一次催要说的几件，各自先到期的在前。
type nagList struct {
	today []Todo // 今天到期、还没办的
	early []Todo // 明天到期、不晚于明天第一次催的：今天最后一次先说
}

func (l nagList) empty() bool { return len(l.today)+len(l.early) == 0 }

// nagsAt 从没办的几件里挑出 at 这一次（定好的那个时刻）要说的，照 now 时的样子算。重复的忘了打勾、今天的还没办的只说今天的：
// 一件不在一句话里说两遍。
func (s *Service) nagsAt(open []Todo, quiet quiethours.Hours, at, now time.Time) nagList {
	day := s.today(at)
	times, tomorrow := s.nagTimesOn(day, quiet), day.AddDate(0, 0, 1)
	var first time.Time // 明天的第一次；零值 = 这一次不是今天的最后一次，不用看明天的
	if len(times) > 0 && at.Equal(times[len(times)-1]) {
		if times := s.nagTimesOn(tomorrow, quiet); len(times) > 0 {
			first = times[0]
		}
	}
	starts := s.startOf(tomorrow)
	var list nagList
	for _, todo := range open {
		if todo = s.asOf(todo, now); todo.StandingAt(now, s.location) == StandingToday {
			list.today = append(list.today, todo)
			continue
		}
		if first.IsZero() {
			continue
		}
		if todo = s.asOf(todo, starts); todo.StandingAt(starts, s.location) == StandingToday && !todo.Due.DateOnly && !todo.Due.At.After(first) {
			list.early = append(list.early, todo)
		}
	}
	slices.SortFunc(list.today, byDue(s.location))
	slices.SortFunc(list.early, byDue(s.location))
	return list
}

// startOf 是 day（那天 00:00 UTC）那天在家里的时区里开始的时候；换夏令时、那天没有 0 点的，是换完以后的一刻。
func (s *Service) startOf(day time.Time) time.Time {
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, s.location)
	if s.today(start).Before(day) {
		start = start.Add(time.Hour)
	}
	return start
}

// openSoon 是所有人没办、到期在这一两天的（各个时区的今天、明天都在里面，nagsAt 细看）。
func (s *Service) openSoon(ctx context.Context, now time.Time) ([]Todo, error) {
	return s.store.openDueBefore(ctx, s.today(now).AddDate(0, 0, 3))
}

// nagging 从 open 里挑出这个人的这一次现在要催的；那一刻之后才记下、才动过的不算：刚说过的事不马上催，等下一次。
func (s *Service) nagging(open []Todo, nag reminders.Nag, now time.Time) nagList {
	if !s.today(nag.At).Equal(s.today(now)) {
		return nagList{}
	}
	his := slices.DeleteFunc(slices.Clone(open), func(todo Todo) bool {
		justTouched := todo.UpdatedAt.After(nag.At) && !todo.UpdatedAt.After(now) // 比现在还晚的是那时系统时间不对，不看它
		return justTouched || todo.Person != nag.Person
	})
	return s.nagsAt(his, s.quiet.Of(nag.Person), nag.At, now)
}

// NagLine 实现 reminders.Nags。
func (s *Service) NagLine(ctx context.Context, nag reminders.Nag) (brain.AnnouncementLine, error) {
	open, err := s.openSoon(ctx, s.now())
	if err != nil {
		return brain.AnnouncementLine{}, err
	}
	list := s.nagging(open, nag, s.now())
	if list.empty() {
		return brain.AnnouncementLine{}, nil
	}
	told := slices.Concat(list.today, list.early)
	line := s.nagLine(latestLanguage(told), list, s.quiet.Of(nag.Person), nag.At)
	if len(told) == 1 {
		line.TargetID = strconv.FormatInt(told[0].ID, 10)
	}
	return line, nil
}

// UpcomingNag 是接下来的一次催：什么时候、说的那句话。
type UpcomingNag struct {
	At   time.Time
	Text string
	// Todos 是这一句算进去的全部（没念出来的也在内），念的先后
	Todos []int64
	// Occurrence 是说的那一件的哪一次（见 Todo.Occurrence）、Actions 是能直接对它做的：几件合在一起的都没有
	Occurrence string
	Actions    []NagAction
}

// NagAction 是一次催的通知上能直接做的事。
type NagAction string

const (
	NagComplete NagAction = "complete" // 打勾（CompleteOccurrence）
	NagPostpone NagAction = "postpone" // 挪到明天（Postpone）
)

// NagActions 是全部。
var NagActions = []NagAction{NagComplete, NagPostpone}

// UpcomingNags 是 person 从现在（不含）到 until（含）的几次催，时间先后；照现在的情况算（之后办完了、改了的要重新问），话用 language 写。
// 手机上的通知从这里取，和终端那边是同样的几个时刻、同样的话；挪到之后的那次已经催过的（unspokenNags）不给。
func (s *Service) UpcomingNags(ctx context.Context, person string, until time.Time, language string) ([]UpcomingNag, error) {
	open, err := s.Open(ctx, person)
	if err != nil {
		return nil, err
	}
	open = slices.DeleteFunc(open, func(todo Todo) bool { return todo.Due.IsZero() })
	if len(open) == 0 {
		return nil, nil
	}
	now, quiet := s.now(), s.quiet.Of(person)
	var nags []UpcomingNag
	for day := s.today(now); !day.After(s.today(until)); day = day.AddDate(0, 0, 1) {
		for _, nag := range s.nagsOn(day, quiet) {
			if !nag.at.After(now) || nag.at.After(until) {
				continue
			}
			if !nag.clock.After(now) {
				nagged, err := s.store.nagged(ctx, nag.clock, now)
				if err != nil {
					return nil, err
				}
				if nagged[person] {
					continue
				}
			}
			if list := s.nagsAt(open, quiet, nag.at, nag.at); !list.empty() {
				upcoming := UpcomingNag{At: nag.at, Text: s.nagLine(language, list, quiet, nag.at).Text}
				for _, todo := range slices.Concat(list.today, list.early) {
					upcoming.Todos = append(upcoming.Todos, todo.ID)
				}
				if len(upcoming.Todos) == 1 {
					upcoming.Occurrence, upcoming.Actions = s.offered(open, list, nag.at)
				}
				nags = append(nags, upcoming)
			}
		}
	}
	return nags, nil
}

// offered 是只说一件（list 里只有它）的那次催说的是哪一次、能直接对它做什么。今天到期的能打勾、能挪到明天（一天好几次的不能挪：会盖掉中间那次）；
// 前一天先说的只能打勾，再挪就过了期限。
// 前一天先说的要是还没轮到（上一次过期没办，明天一早又轮到了），打勾打的是上一次：不给。
func (s *Service) offered(open []Todo, list nagList, at time.Time) (occurrence string, actions []NagAction) {
	if len(list.today) > 0 {
		told := list.today[0]
		if s.skipsOne(told, at) {
			return told.Occurrence(), []NagAction{NagComplete}
		}
		return told.Occurrence(), []NagAction{NagComplete, NagPostpone}
	}
	told := list.early[0]
	stored := open[slices.IndexFunc(open, func(todo Todo) bool { return todo.ID == told.ID })]
	if s.asOf(stored, at).Occurrence() != told.Occurrence() {
		return told.Occurrence(), nil
	}
	return told.Occurrence(), []NagAction{NagComplete}
}

// NagClocks 是安静时段是 quiet 的那家平常到期那天几点催（从 0 点起多久，按 Location）：落在安静时段的已经挪好了。
func (s *Service) NagClocks(quiet quiethours.Hours) []time.Duration {
	var clocks []time.Duration
	for _, at := range s.nagTimesOn(s.Today(), quiet.Daily()) {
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

// nagLine 是 at 这一次催的话：今天的一句，明天一早的一句。
func (s *Service) nagLine(language string, list nagList, quiet quiethours.Hours, at time.Time) brain.AnnouncementLine {
	say := func(key string, values map[string]string) string {
		return s.phrases(language, key, values)
	}
	line := brain.AnnouncementLine{Language: language}
	// sentence 念 list 里的前几件，by 是有钟点的一件怎么说，phrase 是整句用哪种说法（rest：没念的几件）
	sentence := func(list []Todo, by func(Todo) string, phrase func(rest int) string) string {
		spoken := list[:min(len(list), spokenTodos)]
		items := ""
		for i, todo := range spoken {
			title := shorten(todo.Title, spokenTitleRunes)
			if !todo.Due.DateOnly {
				title = say(by(todo), map[string]string{"title": title, "time": todo.Due.At.In(s.location).Format("15:04")})
			}
			if i > 0 {
				items += say(brain.PhraseTodoNagSeparator, nil)
			}
			items += title
			line.FromOutside = line.FromOutside || todo.FromOutside
		}
		rest := len(list) - len(spoken)
		return say(phrase(rest), map[string]string{"items": items, "count": strconv.Itoa(len(list)), "rest": strconv.Itoa(rest)})
	}
	today, early := "", ""
	if len(list.today) > 0 {
		times := s.nagTimesOn(s.today(at), quiet)
		// 那天的第一次说「今天要办」；到这时都已经过了点的，说的是还没办
		ahead := len(times) > 0 && at.Equal(times[0]) && slices.ContainsFunc(list.today, func(todo Todo) bool { return todo.Due.DateOnly || !todo.Due.At.Before(at) })
		today = sentence(list.today, func(Todo) string { return brain.PhraseTodoNagBy }, func(rest int) string {
			if rest > 0 {
				return nagPhrases[ahead][2]
			}
			return nagPhrases[ahead][min(len(list.today)-1, 1)]
		})
	}
	if len(list.early) > 0 {
		early = sentence(list.early, s.earlyPhrase, func(rest int) string {
			if rest > 0 {
				return brain.PhraseTodoNagEarlyMore
			}
			return brain.PhraseTodoNagEarly
		})
	}
	switch {
	case early == "":
		line.Text = today
	case today == "":
		line.Text = early
	default:
		line.Text = say(brain.PhraseTodoNagTodayAndEarly, map[string]string{"today": today, "early": early})
	}
	return line
}

// earlyPhrase 是前一天说的「几点前」：0 点整的说成今晚 12 点，免得听成还有一天。
func (s *Service) earlyPhrase(todo Todo) string {
	if at := todo.Due.At.In(s.location); at.Hour() == 0 && at.Minute() == 0 {
		return brain.PhraseTodoNagByMidnight
	}
	return brain.PhraseTodoNagByTomorrow
}

// nagPhrases 是今天到期的几种说法：true 今天要办的，false 还没办的；各分一件、几件、多得念不完。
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
