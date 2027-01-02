package watches

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/mailbox"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/weather"
)

// Reach 是告诉他的那一处（outreach.Service 实现）。
type Reach interface {
	Tell(announcement brain.Announcement, asked outreach.Route, until time.Time)
	// Posted 判断主对话里已经有这一条
	Posted(person, id string) bool
}

// Options 是组装时交进来的部件。
type Options struct {
	Reader     Reader
	Judge      Judge
	Home       weather.HomeLocator
	Forecaster weather.Forecaster // nil = 没开天气：盯不了天气
	Searcher   Searcher           // nil = 没开联网搜索：盯不了话题
	Mailbox    mailbox.Mailbox    // nil = 没开连接器：盯不了邮箱
	// CredentialsRequired：家里的终端都要凭证才连得上。不要的时候不盯邮箱：谁的设备都能把自己的声音加进主人的声纹，再来问信里写了什么
	CredentialsRequired bool
	Reach               Reach
	Quiet               quiethours.Book // 每个人的安静时段：一天看一次的不排在里面
	Phrases             brain.Phrases
	Location            *time.Location // 家里的时区
	// Allow 在每次问模型之前判断今天还能不能花；OverBudget 认得出「钱用完了」的错误（Allow 的、模型自己报的）
	Allow      func(ctx context.Context) error
	OverBudget func(err error) bool
	// Serves 判断这个人现在还给不给看：账号停用了、等着彻底删的不去看、不告诉，恢复了再接着；nil = 都看
	Serves func(ctx context.Context, person string) bool
	// Private 判断这个人盯的是什么写不写进日志：别的账号的不写（盯的网址、没看成的原因里可能有）；nil = 都写
	Private func(person string) bool
	Now     func() time.Time
	SiteGap time.Duration // 同一个网站两次之间至少隔多久；零值 = defaultSiteGap
	Retry   time.Duration // 库读不出来的隔多久再来；零值 = defaultRetry
	Logger  *slog.Logger
}

// Service 是盯着的。可以并发使用。
type Service struct {
	opts   Options
	store  *Store
	log    *changes.Log
	words  Words
	judge  Judge // 每次问之前先看还能不能花
	pages  pageEye
	skies  weatherEye
	topics topicEye
	mails  mailEye
	logger *slog.Logger
	wake   chan struct{}
	// looking 是正在看的几件
	looking sync.WaitGroup

	mu       sync.Mutex
	busy     map[int64]bool       // 正在看的
	telling  map[int64]bool       // 交给「找主人」的那一处、还没有结果的
	alone    bool                 // 正在单独看一件上次没看完的：这会儿不看别的
	siteNext map[string]time.Time // 每个网站最早什么时候能再去
}

// NewService 建好；Run 之后才会自己去看，别的随时能用。
func NewService(store *Store, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Quiet == nil {
		opts.Quiet = quiethours.Hours{}
	}
	if opts.Allow == nil {
		opts.Allow = func(context.Context) error { return nil }
	}
	if opts.Serves == nil {
		opts.Serves = func(context.Context, string) bool { return true }
	}
	if opts.Private == nil {
		opts.Private = func(string) bool { return false }
	}
	if opts.OverBudget == nil {
		opts.OverBudget = func(error) bool { return false }
	}
	opts.Location = cmp.Or(opts.Location, time.Local)
	opts.SiteGap, opts.Retry = cmp.Or(opts.SiteGap, defaultSiteGap), cmp.Or(opts.Retry, defaultRetry)
	s := &Service{opts: opts, store: store, words: Words{Phrases: opts.Phrases}, logger: opts.Logger.With("component", "watches"), wake: make(chan struct{}, 1),
		busy: map[int64]bool{}, telling: map[int64]bool{}, siteNext: map[string]time.Time{}}
	judge := budgeted{judge: opts.Judge, allow: opts.Allow}
	s.judge = judge
	s.pages = pageEye{reader: opts.Reader, judge: judge}
	s.topics = topicEye{searcher: opts.Searcher, judge: judge, now: opts.Now, location: opts.Location}
	s.mails = mailEye{mailbox: opts.Mailbox, homeOpen: !opts.CredentialsRequired, judge: judge, now: opts.Now, logger: s.logger}
	s.skies = weatherEye{home: opts.Home, forecaster: opts.Forecaster, location: opts.Location, now: opts.Now}
	s.log = changes.NewLog(store.db, opts.Now, []changes.Kind{changes.KindWatch}, changes.Register(watchItem, changes.Subject[watchState](watchSubject{opts.Now})))
	return s
}

// budgeted 每次问模型之前先看今天还能不能花。
type budgeted struct {
	judge Judge
	allow func(ctx context.Context) error
}

func (b budgeted) Locate(ctx context.Context, request LocateRequest) (Location, error) {
	if err := b.allow(ctx); err != nil {
		return Location{}, err
	}
	return b.judge.Locate(ctx, request)
}

func (b budgeted) Judge(ctx context.Context, request JudgeRequest) (Verdict, error) {
	if err := b.allow(ctx); err != nil {
		return Verdict{}, err
	}
	return b.judge.Judge(ctx, request)
}

func (b budgeted) Ends(ctx context.Context, what string) (bool, error) {
	if err := b.allow(ctx); err != nil {
		return false, err
	}
	return b.judge.Ends(ctx, what)
}

func (b budgeted) News(ctx context.Context, request NewsRequest) (Picked, error) {
	if err := b.allow(ctx); err != nil {
		return Picked{}, err
	}
	return b.judge.News(ctx, request)
}

func (b budgeted) Letters(ctx context.Context, request LettersRequest) (PickedLetters, error) {
	if err := b.allow(ctx); err != nil {
		return PickedLetters{}, err
	}
	return b.judge.Letters(ctx, request)
}

// Closed 是这个服务端现在盯不了这一种的原因；盯得了的为空。还没接邮箱、授权过期的要去看了才知道，不在这里。
func (s *Service) Closed(ctx context.Context, person string, kind Kind) Problem {
	switch {
	case kind == KindTopic && s.opts.Searcher == nil:
		return ProblemNoSearch
	case kind == KindWeather && s.opts.Forecaster == nil:
		return ProblemWeather
	case kind == KindMail && s.opts.Mailbox == nil:
		return ProblemNoConnectors
	case kind == KindMail && !s.opts.CredentialsRequired:
		return ProblemHomeOpen
	case kind == KindMail:
		var unready *UnwatchableError
		if err := s.opts.Mailbox.Ready(ctx, person); err != nil && errors.As(mailProblem(err), &unready) && unready.Problem.needsOwner() { // 一时查不出来的不算
			return unready.Problem
		}
	}
	return ""
}

// Words 把看到的写成字。
func (s *Service) Words() Words { return s.words }

// Now 是现在几点（判断 Watch.StateAt 用）。
func (s *Service) Now() time.Time { return s.opts.Now() }

func (s *Service) moment() time.Time { return s.opts.Now().UTC().Truncate(time.Second) }

func (s *Service) today() string { return dayText(s.opts.Now().In(s.opts.Location)) }

// reading 是看了一次看到的。first：这是拿来比的第一次，没有变化可言。earlier：这一次一起看到的另外几条新的，旧的在前，各记一条。
type reading struct {
	earlier       []reading
	first         bool
	value, memo   string
	previous      string
	change        Change
	wanted        bool
	note          string
	evidence, url string
}

// LookTimeout：看一次最多等多久（读网页加上问模型），建、改盯什么的时候要等这么久。定值：读网页最多 20 秒，问一次模型平常几秒
const LookTimeout = time.Minute

// forLog 标明 person 的内容写不写进日志。
func (s *Service) forLog(ctx context.Context, person string) context.Context {
	if s.opts.Private(person) {
		return brain.WithPrivateLog(ctx)
	}
	return ctx
}

// look 去看一次。盯不了的返回 *UnwatchableError，别的错误是模型那边的。
func (s *Service) look(ctx context.Context, w Watch) (reading, error) {
	ctx, cancel := context.WithTimeout(brain.WithBillingPerson(ctx, w.Person), LookTimeout)
	defer cancel()
	switch w.Kind {
	case KindWeather:
		return s.skies.look(ctx, w)
	case KindTopic:
		return s.topics.look(ctx, w)
	case KindMail:
		return s.mails.look(ctx, w)
	}
	return s.pages.look(ctx, w)
}

// lookNow 是建、改的时候当场看的那一次：不怪这一件的换成 ErrBusy、ErrOverBudget。
func (s *Service) lookNow(ctx context.Context, w Watch) (reading, error) {
	ctx = s.forLog(ctx, w.Person)
	seen, err := s.look(ctx, w)
	if err == nil {
		return seen, nil
	}
	problem := s.problemOf(err)
	s.logger.Info("盯着的：当场看了一次，没看成", "kind", w.Kind, "problem", problem, "err", brain.LogError(ctx, err))
	switch {
	case problem == ProblemBudget:
		return reading{}, errors.Join(ErrOverBudget, err)
	case problem == ProblemSearchesUsed: // 照原因说，不说成钱用完了
		return reading{}, err
	case problem.passing():
		return reading{}, errors.Join(ErrBusy, err)
	}
	return reading{}, err
}

// problemOf 是没看成的原因：不是 *UnwatchableError 的，都是问模型时出的错。
func (s *Service) problemOf(err error) Problem {
	var known *UnwatchableError
	isKnown := errors.As(err, &known)
	switch {
	case isKnown && known.Problem == ProblemSearchesUsed: // 也算一种「额度用完了」，说得更具体
		return known.Problem
	case s.opts.OverBudget(err):
		return ProblemBudget
	case isKnown:
		return known.Problem
	case errors.Is(err, brain.ErrAnswerRefused), errors.Is(err, brain.ErrTruncated), errors.Is(err, brain.ErrUnusableAnswer):
		return ProblemUnanswered
	}
	return ProblemModel
}

// Create 当场看一次，看得到的才建，返回带着现在的值的那一件。看不了的返回 *UnwatchableError（原因）、ErrBusy、ErrOverBudget，什么都没建。
func (s *Service) Create(ctx context.Context, person string, input Input) (Watch, error) {
	now := s.moment()
	w := Watch{Person: person, What: input.What, Target: input.Target, Every: input.Every, TellNow: input.TellNow, Source: input.Source,
		Language: input.Language, FromOutside: input.FromOutside, CreatedAt: now, UpdatedAt: now}
	if err := w.normalize(s.today()); err != nil {
		return Watch{}, err
	}
	if input.Days != 0 {
		if err := checkDays(input.Days); err != nil {
			return Watch{}, err
		}
	}
	w.Until = s.untilAfter(w, now, input.Days)
	if active, err := activeWatches(ctx, s.store.db, person); err != nil {
		return Watch{}, err
	} else if active >= MaxPerPerson { // 先看一眼：满了的不用白跑一趟
		return Watch{}, ErrFull
	}
	asking, stop := context.WithCancel(ctx) // 没建成的不用等它答
	defer stop()
	ends := s.endsFor(asking, w, input.Once)
	seen, err := s.lookNow(ctx, w)
	if err != nil {
		return Watch{}, err
	}
	w.Once = ends()
	err = s.change(ctx, person, changes.ActionCreated, func(tx *sql.Tx, recorder *changes.Recorder) error {
		if active, err := activeWatches(ctx, tx, person); err != nil {
			return err
		} else if active >= MaxPerPerson {
			return ErrFull
		}
		if w.ID, err = insertWatch(ctx, tx, w); err != nil {
			return err
		}
		recorder.WatchNew(watchItem, strconv.FormatInt(w.ID, 10))
		return s.keepFirst(ctx, tx, &w, seen)
	})
	if err != nil {
		return Watch{}, err
	}
	s.logger.Info("盯上了", "id", w.ID, "person", person, "kind", w.Kind, "every", w.Every, "until", w.Until, "tell_now", w.TellNow, "once", w.Once)
	s.Wake()
	return w, nil
}

// endsFor 是这一件等到了就停（Watch.Once）还是一直盯：主人说了的照他的；没说的问模型，和去看那一次同时问，取结果时等它。
// 来信的没有终点。问不成的当没有终点：多说几次，不会漏。
func (s *Service) endsFor(ctx context.Context, w Watch, asked *bool) func() bool {
	if asked != nil || w.Kind == KindMail {
		return func() bool { return deref(asked, false) }
	}
	ctx, cancel := context.WithTimeout(s.forLog(brain.WithBillingPerson(ctx, w.Person), w.Person), LookTimeout)
	answered := make(chan bool, 1)
	go func() {
		defer cancel()
		ends, err := s.judge.Ends(ctx, w.What)
		if err != nil {
			s.logger.Warn("盯着的：没判断出有没有终点，当没有", "err", brain.LogError(ctx, err))
		}
		answered <- ends && err == nil
	}()
	return func() bool { return <-answered }
}

// untilAfter 是从 now 起盯 days 天到什么时候；days 为 0 是默认的：网页 DefaultDays 天，天气到那几天过完（最多 MaxDays 天）。
func (s *Service) untilAfter(w Watch, now time.Time, days int) time.Time {
	if days == 0 && w.Target.Weather != nil {
		return earlier(w.Target.Weather.over(s.opts.Location), now.AddDate(0, 0, MaxDays)).UTC()
	}
	until := now.AddDate(0, 0, cmp.Or(days, DefaultDays))
	if w.Target.Weather != nil {
		until = earlier(until, w.Target.Weather.over(s.opts.Location))
	}
	return until.UTC()
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// keepFirst 存下当场看到的那一次：之后拿它比。
func (s *Service) keepFirst(ctx context.Context, tx *sql.Tx, w *Watch, seen reading) error {
	seen.first = true
	w.Progress = Progress{}
	return s.settle(ctx, tx, w, seen, nil)
}

// change 做一次改动（person 改自己的），连同改动记录一个事务。
func (s *Service) change(ctx context.Context, person string, action changes.Action, run func(tx *sql.Tx, recorder *changes.Recorder) error) error {
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		return changes.About{Person: person, Actor: person, Kind: changes.KindWatch, Action: action}, run(tx, recorder)
	})
	return err
}

// CountActive 是 person 正盯着的有几件（和 Watch.Active 同一个口径）。
func (s *Service) CountActive(ctx context.Context, person string) (int, error) {
	return activeWatches(ctx, s.store.db, person)
}

// List 是 person 的全部：还在盯的在前，新建的在前。
func (s *Service) List(ctx context.Context, person string) ([]Watch, error) {
	list, err := queryWatches(ctx, s.store.db, live+`w.person = ? ORDER BY w.id DESC`, person)
	slices.SortStableFunc(list, func(a, b Watch) int {
		switch {
		case a.Active() == b.Active():
			return 0
		case a.Active():
			return -1
		}
		return 1
	})
	return list, err
}

// Get 是 person 的一件（删了的当成没有）。
func (s *Service) Get(ctx context.Context, person string, id int64) (Watch, error) {
	return getWatch(ctx, s.store.db, person, id)
}

// ExpiredAsk：到期了的问主人要不要接着盯，最多问这么久（用户在 App 的方案里定的），没理就算了，那一件停着。
const ExpiredAsk = 7 * 24 * time.Hour

// CanLetGo 判断 w 是不是到期了、还在等主人说接不接着盯：到期停下的，他没说过不盯了，也没过 ExpiredAsk。那几天已经过完的天气不算：没有东西可以接着盯了。
// 问不问（AskToGoOn）、给 App 的那一件能不能点「不盯了」都看这里。
func (s *Service) CanLetGo(w Watch) bool {
	now := s.opts.Now()
	return !w.Paused && w.Progress.Stopped == StoppedExpired && !w.Progress.LetGo && w.Progress.StoppedAt.After(now.Add(-ExpiredAsk)) &&
		(w.Target.Weather == nil || w.Target.Weather.over(s.opts.Location).After(now))
}

// AskToGoOn 是 person 的到期了、等他说还盯不盯的几件（CanLetGo），先到期的在前。
func (s *Service) AskToGoOn(ctx context.Context, person string) ([]Watch, error) {
	list, err := queryWatches(ctx, s.store.db, live+`w.person = ? ORDER BY w.stopped_at, w.id`, person)
	return slices.DeleteFunc(list, func(w Watch) bool { return !s.CanLetGo(w) }), err
}

// Checks 是 person 的一件每次看到了什么，新的在前；before 为 0 = 从最近一次开始。
func (s *Service) Checks(ctx context.Context, person string, id, before int64, changedOnly bool, limit int) ([]Check, error) {
	if _, err := s.Get(ctx, person, id); err != nil {
		return nil, err
	}
	return s.store.checks(ctx, id, before, changedOnly, limit)
}

// differs 判断盯的是不是和 other 不一样了：要从头看。天气的那句话只是标题，别的是给模型看的要求。
func (w Watch) differs(other Watch) bool {
	return !w.Target.same(other.Target) || w.Kind != KindWeather && w.What != other.What
}

// TargetChanged 判断盯的是哪里、什么条件变了没有。
func (w Watch) TargetChanged(other Watch) bool { return !w.Target.same(other.Target) }

// reopened 是重开以后：停下来的、连着几次没看成的都不算了。
func (p Progress) reopened() Progress {
	p.Stopped, p.StoppedAt, p.StopUnsaid, p.HeldUntil, p.Failures, p.Unfinished, p.Problem = "", time.Time{}, false, time.Time{}, 0, 0, ""
	p.LetGo = false
	return p
}

// patched 是照 patch 改完的样子（还没去看）。
func (s *Service) patched(original Watch, patch Patch) (Watch, error) {
	w, now := original, s.moment()
	if patch.What != nil {
		w.What = *patch.What
	}
	if patch.Target != nil {
		w.Target = *patch.Target
	}
	w.Every, w.TellNow, w.Once = deref(patch.Every, w.Every), deref(patch.TellNow, w.TellNow), deref(patch.Once, w.Once)
	if err := w.normalize(s.today()); err != nil && (patch.What != nil || patch.Target != nil || patch.Every != nil || !deref(patch.Paused, true)) {
		return Watch{}, err // 只是停下、改别的：那几天已经过去了也改得了
	}
	if w.What != original.What {
		w.FromOutside = !patch.ByOwner && (original.FromOutside || patch.FromOutside)
	}
	switch {
	case patch.Days != nil:
		if err := checkDays(*patch.Days); err != nil {
			return Watch{}, err
		}
		w.Until = s.untilAfter(w, now, *patch.Days)
	case patch.Target != nil && w.Target.Weather != nil: // 换了盯哪几天：到那几天过完
		w.Until = s.untilAfter(w, now, 0)
	}
	w.Paused = deref(patch.Paused, w.Paused)
	w.Progress.LetGo = w.Progress.LetGo || patch.LetGo && w.Progress.Stopped == StoppedExpired
	if patch.Paused != nil && !*patch.Paused || patch.Days != nil && w.Progress.Stopped == StoppedExpired || !deref(patch.Once, true) && w.Progress.Stopped == StoppedDone {
		w.Progress = w.Progress.reopened()
		if !w.Until.After(now) {
			w.Until = s.untilAfter(w, now, 0)
		}
	}
	w.Progress.NextCheck = time.Time{}
	if w.Active() {
		w.Progress.NextCheck = now
		if original.Active() {
			w.Progress.NextCheck = s.nextCheck(w, now)
		}
	}
	w.UpdatedAt = now
	return w, nil
}

func deref[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

// Preview 是照 Edit 改会变成什么样（什么都不动，也不去看）。
func (s *Service) Preview(ctx context.Context, person string, id int64, patch Patch) (before, after Watch, err error) {
	if before, err = s.Get(ctx, person, id); err != nil {
		return Watch{}, Watch{}, err
	}
	after, err = s.patched(before, patch)
	return before, after, err
}

// Edit 改 person 的一件，返回改完的样子。换了盯什么的当场再看一次，看不了的整个不改（错误同 Create）。
func (s *Service) Edit(ctx context.Context, person string, id int64, patch Patch) (Watch, error) {
	before, after, err := s.Preview(ctx, person, id, patch)
	if err != nil {
		return Watch{}, err
	}
	var seen reading
	if again := after.differs(before); again {
		after.Progress.Memo = ""
		if seen, err = s.lookNow(ctx, after); err != nil {
			return Watch{}, err
		}
	}
	var updated Watch
	err = s.change(ctx, person, changes.ActionUpdated, func(tx *sql.Tx, recorder *changes.Recorder) error {
		stored, err := getWatch(ctx, tx, person, id)
		if err != nil {
			return err
		}
		if err := recorder.Watch(ctx, watchItem, strconv.FormatInt(id, 10)); err != nil {
			return err
		}
		if updated, err = s.patched(stored, patch); err != nil {
			return err
		}
		if updated.Active() && !stored.Active() {
			if active, err := activeWatches(ctx, tx, person); err != nil {
				return err
			} else if active >= MaxPerPerson {
				return ErrFull
			}
		}
		if err := saveSettings(ctx, tx, updated); err != nil {
			return err
		}
		if updated.differs(stored) {
			return s.keepFirst(ctx, tx, &updated, seen)
		}
		return saveProgress(ctx, tx, id, updated.Progress)
	})
	if err != nil {
		return Watch{}, err
	}
	s.logger.Info("改盯着的", "id", id, "state", updated.StateAt(s.opts.Now()), "looked_again", updated.differs(before))
	s.Wake()
	return updated, nil
}

// Delete 删 person 的一件（能找回），返回删掉的样子。
func (s *Service) Delete(ctx context.Context, person string, id int64) (Watch, error) {
	var w Watch
	err := s.change(ctx, person, changes.ActionDeleted, func(tx *sql.Tx, recorder *changes.Recorder) error {
		var err error
		if w, err = getWatch(ctx, tx, person, id); err != nil {
			return err
		}
		if err := recorder.Watch(ctx, watchItem, strconv.FormatInt(id, 10)); err != nil {
			return err
		}
		return deleteWatch(ctx, tx, id, s.moment())
	})
	if err != nil {
		return Watch{}, err
	}
	s.logger.Info("删盯着的", "id", id)
	return w, nil
}

// ErasePerson 删掉这个人的全部（彻底删账号时用）。正在看的那几次看完了也不会写回来：那一件已经没有了。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	return s.store.ErasePerson(ctx, person)
}
