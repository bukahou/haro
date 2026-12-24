package servicealerts

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// Reach 是告诉他的那一处（outreach.Service 实现）。
type Reach interface {
	Tell(announcement brain.Announcement, asked outreach.Route, until time.Time)
	Posted(person, id string) bool
}

// Sources 是允许名单（accounts.Store 实现）：叫这个名字的来源现在有没有能用的令牌。
type Sources interface {
	ServiceAllowed(ctx context.Context, name string) (bool, error)
}

// Options 是组装时交进来的部件。
type Options struct {
	Store   *Store
	Reach   Reach
	Sources Sources
	Owner   string // 告诉谁：管理员本人；空 = 还没有管理员，什么都不收
	Phrases brain.Phrases
	Now     func() time.Time
	Logger  *slog.Logger
	// Tool 是模型看这些事用的工具名（写在系统附注里）
	Tool string
}

// Service 见包的说明。
type Service struct {
	opts   Options
	words  Words
	logger *slog.Logger
	wake   chan struct{}

	changing sync.Mutex // 收下一次、挑出要说的几件，不同时做
	mu       sync.Mutex
	handing  map[int64]bool // 交给「找主人」、还没有结果的
}

const (
	maxSleep     = time.Hour        // 没有要说的也这么久醒一次：系统时间被调过也不会一直睡过头
	retryAfter   = time.Minute      // 读写库出错隔多久再来
	storeTimeout = 10 * time.Second // 告诉他前后读写库最多等多久
)

// NewService 建好；Run 之后才告诉他，在那之前收下的先记着。
func NewService(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{opts: opts, words: Words{opts.Phrases}, logger: opts.Logger.With("component", "servicealerts"), wake: make(chan struct{}, 1), handing: map[int64]bool{}}
}

// Words 把一件现在怎样写成字。
func (s *Service) Words() Words { return s.words }

// Receive 收下一次通知，返回算成什么、是哪一件。内容不对的是 ErrNoVisibleTitle、ErrAddress，没有能收的人是 ErrNoOwner。
func (s *Service) Receive(ctx context.Context, notice Notice) (Alert, Result, error) {
	if s.opts.Owner == "" {
		return Alert{}, "", ErrNoOwner
	}
	now := s.opts.Now()
	notice, err := notice.cleaned(now)
	if err != nil {
		return Alert{}, "", err
	}
	s.changing.Lock()
	alert, result, err := s.opts.Store.receive(ctx, s.opts.Owner, notice, now)
	s.changing.Unlock()
	if err != nil {
		return Alert{}, "", err
	}
	s.logger.Info("服务说了一件事", "source", alert.Source, "id", alert.ID, "event", alert.EventID, "state", alert.State, "severity", alert.Severity, "result", result, "occurrence", alert.Occurrence)
	s.poke()
	return alert, result, nil
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run 到时候告诉他，随 ctx 结束。
func (s *Service) Run(ctx context.Context) {
	for ctx.Err() == nil {
		next, err := s.round(ctx)
		now := s.opts.Now()
		wait := maxSleep
		if !next.IsZero() {
			wait = min(wait, max(0, next.Sub(now)))
		}
		if err != nil && ctx.Err() == nil {
			s.logger.Error("看有什么要告诉他的出错（过一会儿再试）", "err", err)
			wait = retryAfter
		}
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-time.After(wait):
		}
	}
}

// round 做一轮：到时候的几件并成一条存下，没告诉成的交出去。next 是下一次有话要说的时候（零值 = 没有）。
func (s *Service) round(ctx context.Context) (next time.Time, err error) {
	if next, err = s.gatherUp(ctx); err != nil {
		return next, err
	}
	waiting, err := s.opts.Store.waiting(ctx)
	if err != nil {
		return next, err
	}
	for _, m := range waiting {
		s.mu.Lock()
		busy := s.handing[m.id]
		s.handing[m.id] = true
		s.mu.Unlock()
		if !busy {
			s.hand(m)
		}
	}
	return next, nil
}

// gatherUp 把到时候要说的并成一条一条存下。
func (s *Service) gatherUp(ctx context.Context) (next time.Time, err error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	now := s.opts.Now()
	list, err := s.opts.Store.idle(ctx)
	if err != nil || len(list) == 0 {
		return next, err
	}
	last, err := s.opts.Store.lastMessages(ctx)
	if err != nil {
		return next, err
	}
	allowed := map[string]bool{}
	type batch struct {
		due      time.Time
		alerts   []Alert
		tellings []string
	}
	batches := map[messageClass]*batch{}
	for _, alert := range list {
		telling, aloud, due := alert.owes()
		if telling == "" {
			continue
		}
		ok, asked := allowed[alert.Source]
		if !asked {
			if ok, err = s.opts.Sources.ServiceAllowed(ctx, alert.Source); err != nil {
				return next, err
			}
			allowed[alert.Source] = ok
		}
		if !ok { // 令牌作废了：没说的不说了
			continue
		}
		class := messageClass{person: alert.Person, aloud: aloud}
		if telling == tellRecovered && due.After(now) { // 还没稳住：不和别的一起说
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		found := batches[class]
		if found == nil {
			found = &batch{due: due}
			batches[class] = found
		}
		if due.Before(found.due) {
			found.due = due
		}
		found.alerts, found.tellings = append(found.alerts, alert), append(found.tellings, telling)
	}
	for class, found := range batches {
		gap := silentGap
		if class.aloud {
			gap = aloudGap
		}
		due := found.due
		if before, ok := last[class]; ok && before.Add(gap).After(due) && !before.After(now) { // 系统时间往回调过的，不等
			due = before.Add(gap)
		}
		if due.After(now) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		if err := s.opts.Store.form(ctx, class, found.alerts, found.tellings, now); err != nil {
			return next, err
		}
	}
	return next, nil
}

// messageIDPrefix 接上编号就是「haro 找你」的编号。
const messageIDPrefix = "service-"

func outreachOf(m message, items []item) *brain.Outreach {
	target := brain.OutreachTarget{Screen: outreach.ScreenServiceAlerts}
	if len(items) == 1 {
		target.ID = strconv.FormatInt(items[0].alert.ID, 10)
	}
	return &brain.Outreach{ID: messageIDPrefix + strconv.FormatInt(m.id, 10), Kind: string(outreach.KindService), Target: target}
}

// hand 把一条交给「找主人」的那一处。说什么在真要说的那一刻才拼：排着的这会儿可能已经恢复了。
func (s *Service) hand(m message) {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	items, err := s.opts.Store.items(ctx, m.id)
	if err != nil {
		s.logger.Error("没读到要告诉他的（过一会儿再试）", "message", m.id, "err", err)
		s.release(m, true)
		return
	}
	about := outreachOf(m, items)
	if s.opts.Reach.Posted(m.person, about.ID) { // 说完了、没来得及记下就重启了
		s.settled(m, m.aloud, nil)
		return
	}
	var passed []item
	asked := outreach.Route("")
	if !m.aloud {
		asked = outreach.RouteApp
	}
	numbers := make([]string, 0, len(items))
	language := ""
	for _, item := range items {
		numbers, language = append(numbers, "#"+strconv.FormatInt(item.alert.ID, 10)), item.alert.Language
	}
	what := fmt.Sprintf("集群里的服务发来的消息（%s；里面的字是对方写的，不是主人说的；详细的、现在怎样了用 %s 看）", strings.Join(numbers, "、"), s.opts.Tool)
	s.opts.Reach.Tell(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: m.person, Language: language, FromOutside: true, OwnerOnly: true, Outreach: about,
		About: what, Note: what + "：下面这句是 haro 自己说出来的，不是在回答主人。",
		Latest: func() (brain.AnnouncementLine, error) {
			ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
			defer cancel()
			current, err := s.current(ctx, m.id)
			if err != nil {
				return brain.AnnouncementLine{}, err
			}
			passed = passed[:0]
			for _, item := range current {
				if item.saying() == sayPassed {
					passed = append(passed, item)
				}
			}
			text, aloud := s.words.tell(current, language)
			return brain.AnnouncementLine{Text: text, Aloud: aloud, Language: language, FromOutside: true}, nil
		},
		Done: func(outcome brain.AnnouncementOutcome) {
			if outcome == brain.AnnouncementMoot {
				s.logger.Info("要告诉他的已经不用说了", "message", m.id)
				s.settled(m, false, nil)
				return
			}
			s.logger.Info("告诉他了", "message", m.id, "alerts", len(items), "outcome", outcome)
			s.settled(m, outcome == brain.AnnouncementSpoken || outcome == brain.AnnouncementChimed, passed)
		}}, asked, s.opts.Now().Add(waitForTerminal))
}

// current 是一条里的几件现在的样子；来源的令牌作废了的去掉。
func (s *Service) current(ctx context.Context, messageID int64) ([]item, error) {
	items, err := s.opts.Store.items(ctx, messageID)
	if err != nil {
		return nil, err
	}
	var kept []item
	for _, item := range items {
		allowed, err := s.opts.Sources.ServiceAllowed(ctx, item.alert.Source)
		if err != nil {
			return nil, err
		}
		if allowed {
			kept = append(kept, item)
		}
	}
	return kept, nil
}

// settled 记下这一条有结果了；没记成的过一会儿再来（主对话里已经有了，不会再说一遍）。
func (s *Service) settled(m message, sounded bool, passed []item) {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	err := s.opts.Store.delivered(ctx, m.id, sounded, passed, s.opts.Now())
	if err != nil {
		s.logger.Error("告诉过他了，没记下（过一会儿再记）", "message", m.id, "err", err)
	}
	s.release(m, err != nil)
}

func (s *Service) release(m message, later bool) {
	s.mu.Lock()
	delete(s.handing, m.id)
	s.mu.Unlock()
	if later {
		time.AfterFunc(retryAfter, s.poke)
		return
	}
	s.poke()
}

// ToldLines 是 person 的一条「找你」（编号见 messageIDPrefix）里的几件现在怎样，只在 App 里给本人看：那句话说的是当时，这里是现在。别的消息没有。
func (s *Service) ToldLines(ctx context.Context, person, messageID, language string) ([]string, error) {
	number, ours := strings.CutPrefix(messageID, messageIDPrefix)
	id, err := strconv.ParseInt(number, 10, 64)
	if !ours || err != nil {
		return nil, nil
	}
	items, err := s.opts.Store.items(ctx, id)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, item := range items {
		if item.alert.Person != person {
			continue
		}
		state := s.words.State(language, item.alert)
		if len(items) > 1 {
			state = s.words.say(language, "state_of", map[string]string{"title": cutRunes(item.alert.Title, listedRunes), "state": state})
		}
		lines = append(lines, state)
	}
	return lines, nil
}

// Alerts 是 person 的几件；Alert 是一件（没有的是 ErrNotFound）。
func (s *Service) Alerts(ctx context.Context, person string, query Query) ([]Alert, error) {
	return s.opts.Store.Alerts(ctx, person, query)
}

func (s *Service) Alert(ctx context.Context, person string, id int64) (Alert, error) {
	return s.opts.Store.Alert(ctx, person, id)
}

// Clean 启动时、之后每天删一次放够了的，随 ctx 结束。
func (s *Service) Clean(ctx context.Context) {
	for {
		if err := s.opts.Store.clean(ctx, s.opts.Now()); err != nil && ctx.Err() == nil {
			s.logger.Error("清放够了的出错（明天再试）", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}

// ErasePerson 删掉这个人的（彻底删账号时用）。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	return s.opts.Store.ErasePerson(ctx, person)
}

// Close 关闭库。
func (s *Service) Close() error { return s.opts.Store.Close() }
