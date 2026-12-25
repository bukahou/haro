package outreach

import (
	"cmp"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// Voice 让家里的终端出声（brain.NoticeHub 实现）。
type Voice interface {
	Announce(announcement brain.Announcement) bool
	Notify(person string, notice realtimeproto.HaroNotice) int
}

// Conversations 是主对话（brain.ConversationBook 实现）：每找一次在里面留一轮。
type Conversations interface {
	PutOutreach(ctx context.Context, person string, message brain.OutreachMessage) error
	HasOutreach(person, id string) bool
}

// Options 是组装时交进来的部件。
type Options struct {
	Voice    Voice
	Settings *Settings
	// HasTerminal 判断这个人的账号名下有没有终端；nil = 都算有（没开 App 的接口时只有管理员一家）
	HasTerminal func(person string) bool
	Phrases     brain.Phrases
	Retry       time.Duration // 没说成、没存进对话库的，隔多久再试；零值 = defaultRetry
	Now         func() time.Time
	Logger      *slog.Logger
}

// defaultRetry：隔多久再试；recordTries：响过、说过了却存不进对话库的，最多再试几次（之后不再等它：它自己的「说过了」也得记下，
// 不能因为主对话存不进，下一次就不响了）。定值
const (
	defaultRetry = 30 * time.Second
	recordTries  = 5
)

// Service 见包的说明。Announce、PostMissed 给调度用（reminders.Announcer、reminders.MissedPoster）。
type Service struct {
	opts   Options
	logger *slog.Logger

	lifetime context.Context
	stop     context.CancelFunc
	running  sync.WaitGroup

	mu            sync.Mutex
	conversations Conversations // 接上以后才有（大脑在提醒、调查之后组装）
	records       Records
	changed       chan struct{} // 有终端连上了、接上主对话了、开始等他应了：关掉它叫醒等着的（Tell、followAnswers），再换一个新的

	// 要紧的提醒等他应（answers.go）
	events  Events
	pending PendingReminders
	started time.Time                // 从什么时候起在看着
	posting map[string]chan struct{} // 每个人正排着放进主对话的最后一条：它放完了关掉
	spoken  map[string]int           // 每个人在终端上说过几次话
	again   map[string]bool          // 正在说第二遍的
	cuts    brain.BriefingCuts[string]
	seen    func(person string, messages []brain.Outreach)
}

// NewService 建好以后要 Connect 才开始找人：在那之前到点的，照没有在线的终端处理（过一会儿再试）。
func NewService(opts Options) *Service {
	opts.Retry = cmp.Or(opts.Retry, defaultRetry)
	if opts.Now == nil {
		opts.Now = time.Now
	}
	lifetime, stop := context.WithCancel(context.Background())
	return &Service{opts: opts, logger: opts.Logger.With("component", "outreach"), lifetime: lifetime, stop: stop, changed: make(chan struct{}),
		posting: map[string]chan struct{}{}, spoken: map[string]int{}, again: map[string]bool{}}
}

// Connect 接上主对话；records 为 nil = 没有对话库（不记看没看过，要紧的也不等他应）。
func (s *Service) Connect(conversations Conversations, records Records) {
	s.mu.Lock()
	following := !s.started.IsZero()
	s.conversations, s.records = conversations, records
	if records != nil && !following {
		s.started = s.opts.Now()
	}
	s.mu.Unlock()
	s.Wake()
	if records != nil && !following {
		s.begin(s.followAnswers)
	}
}

// Wake 叫醒等着的（有终端连上了）。不阻塞。
func (s *Service) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.changed)
	s.changed = make(chan struct{})
}

// Close 停下等着的、正在存的，等它们退出；之后才能关对话库。没告诉成的，各处自己还记着，下次启动再来。
func (s *Service) Close() error {
	s.mu.Lock() // 和 begin 排开：开始等之后不再有新的
	s.stop()
	s.mu.Unlock()
	s.running.Wait()
	return nil
}

// begin 在后台做一件事；已经在关了返回 false。
func (s *Service) begin(work func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifetime.Err() != nil {
		return false
	}
	s.running.Go(work)
	return true
}

// beginInTurn 同 begin，但同一个人的几件照交来的先后一件做完再做下一件：同时到点、同时错过的几条，主对话里的先后不能是乱的。
func (s *Service) beginInTurn(person string, work func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifetime.Err() != nil {
		return false
	}
	before, done := s.posting[person], make(chan struct{})
	s.posting[person] = done
	s.running.Go(func() {
		if before != nil {
			<-before
		}
		work()
		s.mu.Lock()
		if s.posting[person] == done {
			delete(s.posting, person)
		}
		s.mu.Unlock()
		close(done)
	})
	return true
}

func (s *Service) connected() (Conversations, Records, chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversations, s.records, s.changed
}

// Plan 是一件事在某个时候会怎么告诉他。
type Plan struct {
	Route Route
	// QuietUntil：本来会出声，因为那时是安静时段才不出声；到什么时候为止。零值 = 不是因为它
	QuietUntil time.Time
}

// PlanAt 定这个人的一件事在 at 那时走哪条路：asked 是这一件单独说过的（空 = 没说过）。整个程序只有这里定。
func (s *Service) PlanAt(person string, kind Kind, asked Route, at time.Time) Plan {
	plan := Plan{Route: cmp.Or(asked, s.opts.Settings.RouteOf(person, kind))}
	if plan.Route == RouteApp {
		return plan
	}
	if s.opts.HasTerminal != nil && !s.opts.HasTerminal(person) {
		return Plan{Route: RouteApp}
	}
	if rule, _ := ruleOf(kind); !rule.ringsAtNight {
		if quiet, ends := s.opts.Settings.Of(person).At(at); quiet {
			return Plan{Route: RouteApp, QuietUntil: ends}
		}
	}
	return plan
}

// routeFor 是这一件现在走哪条路：只能跟本人说的（brain.Announcement.OwnerOnly）家里最多响一声，单独说过「说出来」的也一样；
// 例外是 kindRule.saidThoughOwnerOnly 的。
func (s *Service) routeFor(a brain.Announcement, asked Route) Route {
	route := s.PlanAt(a.Person, Kind(a.Outreach.Kind), asked, s.opts.Now()).Route
	if rule, _ := ruleOf(Kind(a.Outreach.Kind)); route == RouteSpeak && a.OwnerOnly && !rule.saidThoughOwnerOnly {
		return RouteChime
	}
	return route
}

// Announce 实现 reminders.Announcer：照这一类走的路告诉他，结果经 announcement.Done 交回。要出声而没有在线的终端时返回 false
// （不调用 Done），由调度过一会儿再交来。
func (s *Service) Announce(announcement brain.Announcement) bool { return s.hand(announcement, "") }

func (s *Service) hand(a brain.Announcement, asked Route) bool {
	conversations, records, _ := s.connected()
	if conversations == nil {
		return false
	}
	if records != nil {
		switch told, answered := s.standing(records, a); {
		case told: // 上次说完了，调度还没来得及记下就重启了：不再说一遍
			return s.begin(func() { a.Done(brain.AnnouncementSpoken) })
		case answered:
			return s.post(a, howAnswered, nil)
		}
	}
	switch s.routeFor(a, asked) {
	case RouteSpeak:
		return s.speak(a)
	case RouteChime:
		return s.chime(a)
	default:
		return s.post(a, howApp, nil)
	}
}

// standing 是这一条第一遍告诉成了没有（只有要紧的记着）、他应过没有（不要紧的，手机上的通知也能点「知道了」）。读不出来的当都没有：宁可多说一遍。
func (s *Service) standing(records Records, a brain.Announcement) (told, answered bool) {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	told, answered, err := records.OutreachStanding(ctx, a.Person, a.Outreach.ID)
	if err != nil {
		s.logger.Warn("没读到这一条应过没有：照样告诉他", "id", a.Outreach.ID, "err", err)
	}
	return told, answered
}

// PostMissed 实现 reminders.MissedPoster：due 那时该告诉他、家里一直没说成的，只放进主对话。结果是 brain.AnnouncementPosted，
// 没存成是 AnnouncementDropped（过一会儿再交来，不会多出一轮）。还没接上主对话时返回 false。
func (s *Service) PostMissed(announcement brain.Announcement, due time.Time) bool {
	if conversations, _, _ := s.connected(); conversations == nil {
		return false
	}
	return s.post(announcement, howMissed, func(line brain.AnnouncementLine) string {
		clock, now := due.Local().Format("15:04"), s.opts.Now()
		if due.Local().Format(time.DateOnly) != now.Local().Format(time.DateOnly) {
			clock = s.opts.Phrases.TimeText(line.Language, due, due, false)
		}
		return s.opts.Phrases.Say(line.Language, brain.PhraseOutreachMissed, map[string]string{"time": clock, "text": line.Text})
	})
}

// postNotes 是没念出来的那一轮前面的系统附注：接在「这是什么」（Announcement.About）后面。
var postNotes = map[string]string{
	howApp:      "：家里没有出声，下面这句只写在主对话里，主人可能还没看到。",
	howChimed:   "：终端只响了一声，没有念出来。下面这句写在主对话里，主人可能还没看到。",
	howMissed:   "：那时没有能说话的终端，没能说出来。下面这句只写在主对话里，主人可能还没看到。",
	howAnswered: "：主人先在手机上点了「知道了」，家里就没有再说。下面这句只写在主对话里。",
}

// settle 定下现在要说的话（要现问的在这里问）。done 为 true 时不用往下走：已经把结果交回去了（不用说了、没问到）。
func (s *Service) settle(a brain.Announcement) (settled brain.Announcement, line brain.AnnouncementLine, done bool) {
	line = brain.AnnouncementLine{Text: a.Text, FromOutside: a.FromOutside, Language: a.Language}
	if a.Latest == nil {
		return a, line, false
	}
	line, err := a.Latest()
	switch {
	case err != nil:
		s.logger.Warn("没问到这会儿该说什么：过一会儿再试", "id", a.Outreach.ID, "err", err)
		a.Done(brain.AnnouncementDropped)
		return a, line, true
	case line.Text == "":
		a.Done(brain.AnnouncementMoot)
		return a, line, true
	}
	a.Settle(line)
	return a, line, false
}

func messageOf(a brain.Announcement, note, text string) brain.OutreachMessage {
	return brain.OutreachMessage{Outreach: *a.Outreach, Note: a.About + note, Text: text, FromOutside: a.FromOutside, OwnerOnly: a.OwnerOnly, NoContent: a.NoContent}
}

// post 不出声，只放进主对话（几条一起来的照交来的先后）；how 是怎么回事（postNotes 里的一种）。word 换一种写法（nil = 就是那句话）。
func (s *Service) post(a brain.Announcement, how string, word func(brain.AnnouncementLine) string) bool {
	return s.beginInTurn(a.Person, func() {
		a, line, done := s.settle(a)
		if done {
			return
		}
		text := line.Text
		if word != nil {
			text = word(line)
		}
		conversations, _, _ := s.connected()
		if err := conversations.PutOutreach(s.lifetime, a.Person, messageOf(a, postNotes[how], text)); err != nil {
			if s.lifetime.Err() == nil {
				s.logger.Warn("「找你」没能放进主对话：过一会儿再试", "id", a.Outreach.ID, "person", a.Person, "err", err)
			}
			a.Done(brain.AnnouncementDropped)
			return
		}
		s.logger.Info("「找你」：没出声，放进了主对话", "id", a.Outreach.ID, "person", a.Person, "how", how)
		s.awaitAnswer(a, how, 0)
		a.Done(brain.AnnouncementPosted)
	})
}

// chime 让终端响一声，再放进主对话。没有在线的终端时返回 false：什么都没做。
func (s *Service) chime(a brain.Announcement) bool {
	a, line, done := s.settle(a)
	if done {
		return true
	}
	before := s.timesSpoken(a.Person)
	if s.opts.Voice.Notify(a.Person, realtimeproto.HaroNotice{Kind: noticeOf(a)}) == 0 {
		return false
	}
	return s.begin(func() {
		outcome := s.keep(a, messageOf(a, postNotes[howChimed], line.Text), brain.AnnouncementChimed)
		if outcome != brain.AnnouncementDropped {
			s.awaitAnswer(a, howChimed, before)
		}
		a.Done(outcome)
	})
}

// noticeOf 是响哪种提示音。
func noticeOf(a brain.Announcement) string {
	switch Kind(a.Outreach.Kind) {
	case KindResearch, KindWatch, KindLedger: // 平常的一声；提醒的那种是「到点了」
		return realtimeproto.NoticeResearchDone
	}
	return realtimeproto.NoticeReminder
}

// speak 让终端说出来：说的那一轮就是主对话里的那一轮。改成响一声的（合成用不了）、说了却没存进对话库的，这里补上。
func (s *Service) speak(a brain.Announcement) bool {
	line := brain.AnnouncementLine{Text: a.Text, FromOutside: a.FromOutside, Language: a.Language, Aloud: a.Aloud}
	latest, before, answered := a.Latest, 0, false
	a.Latest = func() (brain.AnnouncementLine, error) { // 真要开口的那一刻
		before = s.timesSpoken(a.Person)
		if _, records, _ := s.connected(); records != nil {
			if _, answered = s.standing(records, a); answered { // 排着等他说完的那会儿，他在手机上点了「知道了」
				return brain.AnnouncementLine{}, nil
			}
		}
		if latest == nil {
			return line, nil
		}
		said, err := latest()
		line = said
		return said, err
	}
	whole, finish := false, a.Done
	a.Heard = func() { whole = true } // 和 Done 在同一个 goroutine，在它之前
	a.Done = func(outcome brain.AnnouncementOutcome) {
		if outcome == brain.AnnouncementMoot && answered {
			said := a
			said.Settle(line)
			if said.Done = finish; !s.post(said, howAnswered, nil) {
				finish(brain.AnnouncementDropped)
			}
			return
		}
		if outcome != brain.AnnouncementSpoken && outcome != brain.AnnouncementChimed {
			finish(outcome)
			return
		}
		said := a
		said.Settle(line)
		started := s.begin(func() {
			conversations, records, _ := s.connected()
			how := howSpoken
			switch {
			case outcome == brain.AnnouncementChimed:
				how, outcome = howChimed, s.keep(said, messageOf(said, postNotes[howChimed], line.Text), outcome)
			case !conversations.HasOutreach(said.Person, said.Outreach.ID):
				message := messageOf(said, "", line.Text)
				message.Note = said.Note
				outcome = s.keep(said, message, outcome)
			}
			if outcome == brain.AnnouncementSpoken && whole && records != nil {
				s.markSeen(records, said.Person, said.Outreach.ID)
			}
			if outcome != brain.AnnouncementDropped {
				s.awaitAnswer(said, how, before)
			}
			finish(outcome)
		})
		if !started { // 正在关：没记下的，重启以后再来一次（改的还是那一轮）
			finish(brain.AnnouncementDropped)
		}
	}
	return s.opts.Voice.Announce(a)
}

// keep 把已经响过、说过的一次放进主对话，放不进去就再试几次；一直放不进去只记错误，照样交回 outcome：家里已经告诉过了，不能反复响。
// 正在关时交回 AnnouncementDropped：没留下记录的，重启以后再来一次。
func (s *Service) keep(a brain.Announcement, message brain.OutreachMessage, outcome brain.AnnouncementOutcome) brain.AnnouncementOutcome {
	conversations, _, _ := s.connected()
	for try := 1; ; try++ {
		err := conversations.PutOutreach(s.lifetime, a.Person, message)
		switch {
		case err == nil:
			return outcome
		case s.lifetime.Err() != nil:
			return brain.AnnouncementDropped
		case try == recordTries:
			s.logger.Error("「找你」一直放不进主对话：家里已经出过声，不再试", "id", a.Outreach.ID, "person", a.Person, "err", err)
			return outcome
		}
		s.logger.Warn("「找你」没能放进主对话：过一会儿再试", "id", a.Outreach.ID, "person", a.Person, "err", err)
		select {
		case <-time.After(s.opts.Retry):
		case <-s.lifetime.Done():
			return brain.AnnouncementDropped
		}
	}
}

// Tell 告诉他一件没有调度管着的事（调查查完了），直到告诉成了才调用一次 announcement.Done：要说出来而没有在线的终端时等它连上，到 until 还没有
// 就只放进主对话；要响一声而没有在线的终端时不等。正在关时不调用 Done：交来的一方还记着没告诉，下次启动再交来。
func (s *Service) Tell(announcement brain.Announcement, asked Route, until time.Time) {
	s.begin(func() {
		for s.lifetime.Err() == nil {
			conversations, _, changed := s.connected()
			results := make(chan brain.AnnouncementOutcome, 1)
			attempt := announcement
			attempt.Done = func(outcome brain.AnnouncementOutcome) { results <- outcome }
			taken := conversations != nil && s.hand(attempt, asked)
			if !taken && conversations != nil {
				speaking := s.routeFor(announcement, asked) == RouteSpeak
				if !speaking || !s.opts.Now().Before(until) {
					taken = s.post(attempt, howMissed, nil)
				}
			}
			if taken {
				select {
				case outcome := <-results:
					if outcome != brain.AnnouncementDropped {
						announcement.Done(outcome)
						return
					}
				case <-s.lifetime.Done():
					return
				}
			}
			select {
			case <-changed:
			case <-time.After(s.opts.Retry):
			case <-s.lifetime.Done():
			}
		}
	})
}

// Unseen 判断这一条在主对话里、还没看过。没有对话库的（不记看没看过）、没有这一条的是 false。
func (s *Service) Unseen(ctx context.Context, person, id string) (bool, error) {
	_, records, _ := s.connected()
	if records == nil {
		return false, nil
	}
	message, ok, err := records.OutreachMessageOf(ctx, person, id)
	return ok && !message.Seen(), err
}

// Posted 判断主对话里已经有这一条：说完、放完了，交来的一方还没记下就重启了的，不用再说一遍。
func (s *Service) Posted(person, id string) bool {
	conversations, _, _ := s.connected()
	return conversations != nil && conversations.HasOutreach(person, id)
}

// MarkSeen 记下这一条看过了（在家里已经告诉过他）。
func (s *Service) MarkSeen(person string, message *brain.Outreach) {
	if _, records, _ := s.connected(); records != nil {
		s.markSeen(records, person, message.ID)
	}
}

func (s *Service) markSeen(records Records, person, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	if _, err := records.MarkOutreachSeen(ctx, person, []string{id}, s.opts.Now()); err != nil {
		s.logger.Warn("记「找你」看过了失败：App 里还显示没看过", "id", id, "err", err)
	}
}

// recordTimeout：写对话库最多等多久；定值
const recordTimeout = 5 * time.Second
