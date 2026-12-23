package todos

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/brain"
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
	list, err := s.nagging(ctx, "", at, now)
	if err != nil || list.empty() {
		return nil, err
	}
	nagged, err := s.store.nagged(ctx, at)
	if err != nil {
		return nil, err
	}
	var nags []reminders.Nag
	for _, todo := range slices.Concat(list.today, list.early) {
		nag := reminders.Nag{Person: todo.Person, At: at}
		if !nagged[todo.Person] && !slices.Contains(nags, nag) {
			nags = append(nags, nag)
		}
	}
	return nags, nil
}

// nagList 是一次催要说的几件，各自先到期的在前。
type nagList struct {
	today []Todo // 今天到期、还没办的
	early []Todo // 明天到期、不晚于明天第一次催的：今天最后一次先说
}

func (l nagList) empty() bool { return len(l.today)+len(l.early) == 0 }

// nagsAt 从没办的几件里挑出 at 这一次（定好的那个时刻）要说的，照 now 时的样子算。重复的忘了打勾、今天的还没办的只说今天的：
// 一件不在一句话里说两遍。
func (s *Service) nagsAt(open []Todo, at, now time.Time) nagList {
	day := s.today(at)
	times, tomorrow := s.nagTimesOn(day), day.AddDate(0, 0, 1)
	var first time.Time // 明天的第一次；零值 = 这一次不是今天的最后一次，不用看明天的
	if len(times) > 0 && at.Equal(times[len(times)-1]) {
		if times := s.nagTimesOn(tomorrow); len(times) > 0 {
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

// nagging 是 at 这一次现在要催的（person 的；空 = 所有人的）；at 之后才记下、才动过的不算：刚说过的事不马上催，等下一次。
func (s *Service) nagging(ctx context.Context, person string, at, now time.Time) (nagList, error) {
	today := s.today(now)
	if !s.today(at).Equal(today) {
		return nagList{}, nil
	}
	open, err := s.store.openDueBefore(ctx, today.AddDate(0, 0, 3)) // 各个时区的今天、明天都在里面，下面细看
	if err != nil {
		return nagList{}, err
	}
	open = slices.DeleteFunc(open, func(todo Todo) bool {
		justTouched := todo.UpdatedAt.After(at) && !todo.UpdatedAt.After(now) // 比现在还晚的是那时系统时间不对，不看它
		return justTouched || person != "" && todo.Person != person
	})
	return s.nagsAt(open, at, now), nil
}

// NagLine 实现 reminders.Nags。
func (s *Service) NagLine(ctx context.Context, nag reminders.Nag) (brain.AnnouncementLine, error) {
	list, err := s.nagging(ctx, nag.Person, nag.At, s.now())
	if err != nil || list.empty() {
		return brain.AnnouncementLine{}, err
	}
	return s.nagLine(latestLanguage(slices.Concat(list.today, list.early)), list, nag.At), nil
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
	open = slices.DeleteFunc(open, func(todo Todo) bool { return todo.Due.IsZero() })
	if len(open) == 0 {
		return nil, nil
	}
	now := s.now()
	var nags []UpcomingNag
	for day := s.today(now); !day.After(s.today(until)); day = day.AddDate(0, 0, 1) {
		for _, at := range s.nagTimesOn(day) {
			if !at.After(now) || at.After(until) {
				continue
			}
			if list := s.nagsAt(open, at, at); !list.empty() {
				nags = append(nags, UpcomingNag{At: at, Text: s.nagLine(language, list, at).Text})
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

// nagLine 是 at 这一次催的话：今天的一句，明天一早的一句。
func (s *Service) nagLine(language string, list nagList, at time.Time) brain.AnnouncementLine {
	say := func(key string, values map[string]string) string {
		return s.phrases(language, key, values)
	}
	var line brain.AnnouncementLine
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
		times := s.nagTimesOn(s.today(at))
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
