// Package briefing 是早晚的简报：到点把今天（晚上那份是明天）的安排、要办的、天气、昨晚留下的、等核对的小票拼成一份，经 internal/outreach 告诉他
// （默认只放 App），早上那份在他在家里第一次说话时由模型带出来（brief.go）；App 里随时能取现在的样子。
//
// 内容由代码从各处取来、用固定的话拼，不另调模型。哪一节都没有就不出。几点出、开没开在 outreach.Settings（按账号）。
// 一天里每一份最多出一次：编号只看哪天的哪一份（outreach.BriefingMessage），出过没有记在库里，改了时间、重启都不会再来一份。
package briefing

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/weather"
)

// Calendar 是日程（calendar.Service 实现）。
type Calendar interface {
	Occurrences(ctx context.Context, person string, from, to time.Time) ([]calendar.Occurrence, error)
}

// Todos 是要办的（todos.Service 实现）。
type Todos interface {
	DueAround(ctx context.Context, person string) (todos.Around, error)
}

// Receipts 是小票（expenses.Service 实现）。
type Receipts interface {
	AwaitingReceipts(ctx context.Context, person string) (int, error)
}

// Ledger 是记账替他操心的那几件事（ledgercare.Service 实现）。
type Ledger interface {
	// StatementOn 判断 day 这天出不出上月小结，是哪个月的
	StatementOn(ctx context.Context, person string, day time.Time) (month time.Time, due bool, err error)
}

// Messages 是「haro 找你」的消息（conversationstore.SQLiteStore 实现）。
type Messages interface {
	OutreachMessages(ctx context.Context, person string, query conversationstore.OutreachQuery) ([]conversationstore.OutreachMessage, error)
	UnconfirmedOutreach(ctx context.Context, person, except string) ([]conversationstore.OutreachMessage, error)
}

// Schedule 是每个账号的简报几点出（outreach.Settings 实现）。
type Schedule interface {
	BriefingOf(person string, edition outreach.Edition) outreach.BriefingView
	// Of 是这个人的安静时段：临时安静里早上那份不附在回答后面
	Of(person string) quiethours.Hours
}

// Reach 是告诉他的那一处（outreach.Service 实现）。
type Reach interface {
	Tell(announcement brain.Announcement, asked outreach.Route, until time.Time)
	Unseen(ctx context.Context, person, id string) (bool, error)
	MarkSeen(person string, message *brain.Outreach)
}

// Options 是组装时交进来的部件。
type Options struct {
	Store    *Store
	Calendar Calendar
	Todos    Todos
	Receipts Receipts // nil = 没开记账
	Ledger   Ledger   // 同上
	Messages Messages // nil = 没有对话库
	Home     weather.HomeLocator
	// Forecaster 查天气；nil = 没开天气
	Forecaster weather.Forecaster
	Settings   Schedule
	Reach      Reach
	Owners     func(ctx context.Context) ([]string, error) // 要出简报的人：每个用着的账号的本人
	Phrases    brain.Phrases
	Location   *time.Location // 家里的时区
	Now        func() time.Time
	Retry      time.Duration // 没读出来的隔多久再来；零值 = defaultRetry
	Logger     *slog.Logger
}

const (
	defaultRetry = 30 * time.Second
	// maxSleep：最长睡这么久就醒来看一眼（新的账号、系统时间被调过时不至于一直睡过头）。定值
	maxSleep = time.Hour
	// collectTimeout：读各处最多等多久（不含查天气）。定值
	collectTimeout = 10 * time.Second
)

// issue 是一个人某天的哪一份。
type issue struct {
	person  string
	day     string // YYYY-MM-DD
	edition outreach.Edition
}

// Service 见包的说明。
type Service struct {
	opts   Options
	logger *slog.Logger
	wake   chan struct{}
	// producing 是正在做、交出去还没有结果的
	producing sync.WaitGroup

	mu sync.Mutex
	// settled 是正在出、出过了的（出过了没写进库的也在里面）：不再来一份。值是那时没有要说的、照哪个钟点看的（之后改到更晚，到点再看一次）；
	// 零值 = 正在出、出过了
	settled       map[issue]time.Time
	weatherFailed map[string]time.Time
	cuts          brain.BriefingCuts[string]
}

// NewService 建好；Run 之后才会到点出，Current、Brief 随时能用。
func NewService(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Retry == 0 {
		opts.Retry = defaultRetry
	}
	if opts.Location == nil {
		opts.Location = time.Local
	}
	return &Service{opts: opts, logger: opts.Logger.With("component", "briefing"), wake: make(chan struct{}, 1), settled: map[issue]time.Time{},
		weatherFailed: map[string]time.Time{}}
}

// Wake 让它马上重新看一遍（设置改了）。不阻塞。
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run 到点出简报，直到 ctx 结束；返回时正在做的都停下了。
func (s *Service) Run(ctx context.Context) {
	defer s.producing.Wait()
	for {
		timer := time.NewTimer(s.check(ctx))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (s *Service) today() time.Time {
	now := s.opts.Now().In(s.opts.Location)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.opts.Location)
}

// check 出该出的，返回睡多久再看。
func (s *Service) check(ctx context.Context) time.Duration {
	owners, err := s.opts.Owners(ctx)
	if err != nil {
		s.logger.Warn("简报：没读到有哪些账号：过一会儿再看", "err", err)
		return s.opts.Retry
	}
	now, today, sleep := s.opts.Now(), s.today(), maxSleep
	for _, person := range owners {
		for _, edition := range outreach.Editions() {
			setting := s.opts.Settings.BriefingOf(person, edition)
			if !setting.Enabled {
				continue
			}
			due := clockOn(today, setting.At)
			switch {
			case now.Before(due):
				sleep = min(sleep, due.Sub(now))
				continue
			case now.Before(clockOn(today, edition.Expires())):
				if !s.begin(ctx, person, today, edition, due) {
					sleep = min(sleep, s.opts.Retry)
				}
			}
			sleep = min(sleep, clockOn(today.AddDate(0, 0, 1), setting.At).Sub(now))
		}
	}
	return sleep
}

// begin 开始出这一份；出过了的不出。没读出来出过没有时返回 false（过一会儿再看）。
func (s *Service) begin(ctx context.Context, person string, day time.Time, edition outreach.Edition, due time.Time) bool {
	key := issue{person: person, day: day.Format(time.DateOnly), edition: edition}
	s.mu.Lock()
	defer s.mu.Unlock()
	if empty, settled := s.settled[key]; settled && (empty.IsZero() || !empty.Before(due)) {
		return true
	}
	outcome, recorded, err := s.opts.Store.outcome(ctx, person, day, edition)
	if err != nil {
		s.logger.Warn("简报：没读到出过没有：过一会儿再看", "person", person, "edition", edition, "err", err)
		return false
	}
	for old := range s.settled { // 前几天的不用再记
		if old.day != key.day {
			delete(s.settled, old)
		}
	}
	if outcome == OutcomeEmpty && !recorded.Before(due) {
		s.settled[key] = due
		return true
	}
	s.settled[key] = time.Time{}
	if unissued(outcome, recorded, due) {
		s.producing.Go(func() { s.produce(ctx, key, day, due) })
	}
	return true
}

// unissued 判断 due 到点的这一份还没出：没出过，或者照更早的钟点看的时候没有要说的。
func unissued(outcome Outcome, recorded, due time.Time) bool {
	return outcome == OutcomeNone || outcome == OutcomeEmpty && recorded.Before(due)
}

// again 是这次没出成：过一会儿再来。
func (s *Service) again(key issue) {
	s.mu.Lock()
	delete(s.settled, key)
	s.mu.Unlock()
	time.AfterFunc(s.opts.Retry, s.Wake)
}

// produce 出一份：没有东西可说的只记下；有的交给「找主人」的那一处。到点后太久才出的（服务端停着）只放 App，家里不再出声。
func (s *Service) produce(ctx context.Context, key issue, day, due time.Time) {
	reading, cancel := context.WithTimeout(ctx, collectTimeout+producingWait)
	defer cancel()
	found, err := s.collect(reading, key.person, key.edition, day, lookupProducing)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("简报：没都读出来：过一会儿再来", "person", key.person, "edition", key.edition, "err", err)
			s.again(key)
		}
		return
	}
	if !s.opts.Now().Before(clockOn(day, key.edition.Expires())) { // 读着读着过了这一份的时候：里面的「今天」「明天」不对了
		s.logger.Info("简报：读完已经过了时候，不出", "person", key.person, "edition", key.edition)
		return
	}
	written := s.writer(found, found.language())
	if !worthSaying(written.sections()) {
		s.logger.Info("简报：没有要说的，不出", "person", key.person, "edition", key.edition)
		s.record(ctx, key, day, OutcomeEmpty)
		s.mu.Lock()
		s.settled[key] = due
		s.mu.Unlock()
		return
	}
	about := map[outreach.Edition]string{outreach.EditionMorning: "早上的简报", outreach.EditionEvening: "晚上的简报"}[key.edition]
	announcement := brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: key.person, Language: written.language, Text: written.text(), Aloud: written.aloud(),
		Outreach: outreach.BriefingMessage(day, key.edition), About: about, Note: about + "：下面这份是 haro 自己给的，不是在回答主人。",
		Done: func(outcome brain.AnnouncementOutcome) {
			how := map[brain.AnnouncementOutcome]Outcome{brain.AnnouncementSpoken: OutcomeSpoken, brain.AnnouncementChimed: OutcomeChimed}[outcome]
			if how == OutcomeNone {
				how = OutcomePosted
			}
			s.logger.Info("简报出了", "person", key.person, "edition", key.edition, "how", how)
			s.record(ctx, key, day, how)
		}}
	asked, until := outreach.Route(""), due.Add(outreach.CatchUpWindow)
	if !s.opts.Now().Before(until) {
		asked = outreach.RouteApp
	}
	s.opts.Reach.Tell(announcement, asked, until)
}

// record 记下出过了；写不进库的，这次运行里也不会再来一份（settled），重启以后可能再放一次（还是同一条）。
func (s *Service) record(ctx context.Context, key issue, day time.Time, outcome Outcome) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), collectTimeout) // 正在关也要记下：不然重启以后再来一份
	defer cancel()
	if err := s.opts.Store.record(ctx, key.person, day, key.edition, outcome, s.opts.Now()); err != nil {
		s.logger.Error("简报：没记下出过了", "person", key.person, "edition", key.edition, "err", err)
	}
}

// writer 照 language 写 found：App 里看的、主对话里的那种写法。
func (s *Service) writer(found facts, language string) writer {
	return writer{facts: found, phrases: s.opts.Phrases, language: language, location: s.opts.Location, titleWidth: shownTitle, lines: shownLines}
}

// ErasePerson 删掉这个人的（彻底删账号时用）。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	return s.opts.Store.ErasePerson(ctx, person)
}
