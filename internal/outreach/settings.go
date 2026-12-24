package outreach

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/quiethours"
)

// Store 是存每个账号的设置的地方（accounts.Store 实现）。
type Store interface {
	OutreachSettings(ctx context.Context) (map[string]accounts.OutreachSettings, error)
	ReplaceOutreachSettings(ctx context.Context, accountID string, settings accounts.OutreachSettings) (accounts.OutreachSettings, error)
}

// Settings 是每个账号怎么找他：安静时段（每天的、临时的）、每一类走哪条路、早晚简报几点出（briefings.go）。没定过的跟着默认（默认改了跟着变）。
// 存在账号库，内存里有一份：每次找他都要看。
// 实现 quiethours.Book。
//
// 安静时段一家一份，这个账号的人都照它；每一类走哪条路只管账号本人的事：家里别的人没有 App，换成只放 App 就等于谁都不知道。
type Settings struct {
	store     Store // nil = 没有账号库（App 的接口没开）：都用默认
	accountOf func(person string) (accountID string, owner bool)
	quiet     quiethours.Hours // 服务端的默认
	now       func() time.Time

	mu      sync.RWMutex
	saved   map[string]accounts.OutreachSettings
	changed []func()
	offered map[Kind]func(accountID string) bool // 只有一部分账号有的几类（kindRule.offeredTo）给谁
}

var _ quiethours.Book = (*Settings)(nil)

// OpenSettings 读出所有账号的设置。accountOf 说一个人在哪个账号、是不是账号本人；quiet 是服务端默认的安静时段；now 是现在几点（nil = time.Now）。
func OpenSettings(ctx context.Context, store Store, accountOf func(person string) (accountID string, owner bool), quiet quiethours.Hours,
	now func() time.Time) (*Settings, error) {
	if now == nil {
		now = time.Now
	}
	s := &Settings{store: store, accountOf: accountOf, quiet: quiet, now: now, saved: map[string]accounts.OutreachSettings{}}
	if store == nil {
		return s, nil
	}
	saved, err := store.OutreachSettings(ctx)
	if err != nil {
		return nil, err
	}
	s.saved = saved
	return s, nil
}

// OnChange 登记设置改了以后要做的事（例如让调度重新看几点催）；组装时调用。
func (s *Settings) OnChange(changed func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = append(s.changed, changed)
}

// OfferTo 定只有一部分账号有的一类（例如集群里的服务）给哪些账号：别的账号的设置里没有它，也改不了。组装时调用。
func (s *Settings) OfferTo(kind Kind, to func(accountID string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offered == nil {
		s.offered = map[Kind]func(string) bool{}
	}
	s.offered[kind] = to
}

// offers 判断这个账号有没有这一类。调用方持有 s.mu（读也行）。
func (s *Settings) offers(accountID string, kind Kind) bool {
	if rule, _ := ruleOf(kind); !rule.offeredTo {
		return true
	}
	to := s.offered[kind]
	return to != nil && to(accountID)
}

func (s *Settings) of(accountID string) accounts.OutreachSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.saved[accountID]
}

// hours 是一份设置实际用的安静时段。
func (s *Settings) hours(settings accounts.OutreachSettings) quiethours.Hours {
	hours := s.quiet
	if quiet := settings.Quiet; quiet != nil {
		hours = quiethours.Hours{Start: quiet.Start, End: quiet.End, Location: s.quiet.Location}
		if quiet.Off {
			hours.Start, hours.End = 0, 0
		}
	}
	hours.Silence = quiethours.Silence(settings.Silence)
	return hours
}

// Of 实现 quiethours.Book：这个人所在账号的安静时段。
func (s *Settings) Of(person string) quiethours.Hours {
	accountID, _ := s.accountOf(person)
	return s.hours(s.of(accountID))
}

// Every 实现 quiethours.Book。
func (s *Settings) Every() []quiethours.Hours {
	s.mu.RLock()
	defer s.mu.RUnlock()
	every := []quiethours.Hours{s.quiet}
	for _, settings := range s.saved {
		if hours := s.hours(settings); !slices.Contains(every, hours) {
			every = append(every, hours)
		}
	}
	return every
}

// RouteOf 是这个人的这一类走哪条路（还没看安静时段、有没有终端）。
func (s *Settings) RouteOf(person string, kind Kind) Route {
	rule, _ := ruleOf(kind)
	accountID, owner := s.accountOf(person)
	if !owner {
		return rule.fallback
	}
	if route := Route(s.of(accountID).Routes[string(kind)]); slices.Contains(Routes, route) {
		return route
	}
	return rule.fallback
}

// QuietView 是给主人看的安静时段。
type QuietView struct {
	Enabled    bool
	Start, End time.Duration // 从 0 点起多久；关着时是再打开会用的
	IsDefault  bool
}

// KindView 是给主人看的一类。
type KindView struct {
	Kind           Kind
	Route, Default Route
	IsDefault      bool
	RingsAtNight   bool
}

// View 是一个账号现在的设置。
type View struct {
	Quiet      QuietView
	QuietUntil time.Time // 临时安静到什么时候；没有、过了的是零值
	Kinds      []KindView
	Briefings  []BriefingView
}

// 服务端没设安静时段时，主人打开它先用这一段（和 HARO_QUIET_HOURS 的默认一样）。
const (
	usualQuietStart = 23 * time.Hour
	usualQuietEnd   = 7 * time.Hour
)

// ViewOf 是一个账号现在的设置。
func (s *Settings) ViewOf(accountID string) View { return s.viewOf(accountID, s.of(accountID)) }

func (s *Settings) viewOf(accountID string, settings accounts.OutreachSettings) View {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hours := s.hours(settings)
	view := View{Quiet: QuietView{Enabled: hours.Start != hours.End, Start: hours.Start, End: hours.End, IsDefault: settings.Quiet == nil}}
	if !view.Quiet.Enabled {
		view.Quiet.Start, view.Quiet.End = s.reopening(settings)
	}
	for _, rule := range kindRules {
		if !s.offers(accountID, rule.kind) {
			continue
		}
		chosen := Route(settings.Routes[string(rule.kind)])
		kind := KindView{Kind: rule.kind, Route: chosen, Default: rule.fallback, RingsAtNight: rule.ringsAtNight}
		if !slices.Contains(Routes, chosen) {
			kind.Route, kind.IsDefault = rule.fallback, true
		}
		view.Kinds = append(view.Kinds, kind)
	}
	for _, rule := range editionRules {
		view.Briefings = append(view.Briefings, briefingView(rule, settings.Briefings))
	}
	if s.now().Before(settings.Silence.Until) {
		view.QuietUntil = settings.Silence.Until
	}
	return view
}

// reopening 是关着的安静时段再打开时用几点到几点：他自己定过的 → 服务端的默认 → 平常的那段。
func (s *Settings) reopening(settings accounts.OutreachSettings) (start, end time.Duration) {
	switch quiet := settings.Quiet; {
	case quiet != nil && quiet.Start != quiet.End:
		return quiet.Start, quiet.End
	case s.quiet.Start != s.quiet.End:
		return s.quiet.Start, s.quiet.End
	}
	return usualQuietStart, usualQuietEnd
}

// HoursOf 是一个账号实际用的安静时段。
func (s *Settings) HoursOf(accountID string) quiethours.Hours { return s.hours(s.of(accountID)) }

// Change 是要改的几项；没写的不动。
type Change struct {
	Quiet      *QuietChange
	QuietUntil *time.Time // 临时安静到什么时候；EndQuiet = 现在就结束（不和它一起写）
	EndQuiet   bool
	Routes     map[Kind]Route // 空的 Route = 回到默认
	Briefings  map[Edition]BriefingChange
}

// QuietChange 改安静时段：UseDefault 回到服务端的默认，不和别的一起写。
type QuietChange struct {
	UseDefault bool
	Enabled    *bool
	Start, End *time.Duration
}

// Empty 判断是不是什么都没要改。
func (c Change) Empty() bool {
	return c.Quiet == nil && c.QuietUntil == nil && !c.EndQuiet && len(c.Routes) == 0 && len(c.Briefings) == 0
}

// 改不了的几种（errors.Is 判断）。
var (
	ErrSameTime       = errors.New("安静时段的开始和结束不能一样：不要安静时段就关掉它")
	ErrUnknownKind    = errors.New("没有这一类")
	ErrUnknownRoute   = errors.New("没有这条路")
	ErrUnknownEdition = errors.New("没有这一份简报")
	ErrSilencePast    = errors.New("临时安静要到以后的一个时间：这个时间已经过了")
	ErrSilenceTooLong = errors.New("临时安静不能这么久：更久的请改每天的安静时段")
	ErrNotOwner       = brain.NoRetry(errors.New("只有这个账号的本人能改怎么找他"))
	ErrNoAccounts     = brain.NoRetry(errors.New("没开 App 的接口：怎么找他只能在服务端的配置里改"))
)

// ChangeOf 改一个账号的设置，返回改后的；下一次找他就照新的。
func (s *Settings) ChangeOf(ctx context.Context, accountID string, change Change) (View, error) {
	if s.store == nil {
		return View{}, ErrNoAccounts
	}
	s.mu.Lock()
	settings := cloned(s.saved[accountID])
	err := s.apply(accountID, &settings, change)
	if err == nil {
		settings, err = s.store.ReplaceOutreachSettings(ctx, accountID, settings) // 在锁里存：两处同时改时后一处接着前一处的
	}
	if err == nil {
		s.saved[accountID] = settings
	}
	changed := s.changed
	s.mu.Unlock()
	if err != nil {
		return View{}, err
	}
	for _, tell := range changed {
		tell()
	}
	return s.ViewOf(accountID), nil
}

// cloned 是自己的一份，改它不动内存里存着的。
func cloned(settings accounts.OutreachSettings) accounts.OutreachSettings {
	settings.Routes, settings.Briefings = maps.Clone(settings.Routes), maps.Clone(settings.Briefings)
	return settings
}

// apply 把要改的几项写进 settings（cloned 的一份）。调用方持有 s.mu（读也行）。
func (s *Settings) apply(accountID string, settings *accounts.OutreachSettings, change Change) error {
	if quiet := change.Quiet; quiet != nil && quiet.UseDefault {
		settings.Quiet = nil
	} else if quiet != nil {
		next := accounts.QuietHours{Off: settings.Quiet == nil && s.quiet.Start == s.quiet.End || settings.Quiet != nil && settings.Quiet.Off}
		next.Start, next.End = s.reopening(*settings)
		if quiet.Start != nil {
			next.Start, next.Off = *quiet.Start, false
		}
		if quiet.End != nil {
			next.End, next.Off = *quiet.End, false
		}
		if quiet.Enabled != nil {
			next.Off = !*quiet.Enabled
		}
		if next.Start == next.End {
			return ErrSameTime
		}
		settings.Quiet = &next
	}
	for kind, route := range change.Routes {
		if _, known := ruleOf(kind); !known || !s.offers(accountID, kind) {
			return fmt.Errorf("%w：%s", ErrUnknownKind, kind)
		}
		if route == "" {
			delete(settings.Routes, string(kind))
			continue
		}
		if !slices.Contains(Routes, route) {
			return fmt.Errorf("%w：%s", ErrUnknownRoute, route)
		}
		if settings.Routes == nil {
			settings.Routes = map[string]string{}
		}
		settings.Routes[string(kind)] = string(route)
	}
	for edition, briefing := range change.Briefings {
		if settings.Briefings == nil {
			settings.Briefings = map[string]accounts.BriefingSchedule{}
		}
		if err := applyBriefing(settings.Briefings, edition, briefing); err != nil {
			return err
		}
	}
	if change.QuietUntil != nil || change.EndQuiet {
		return applySilence(settings, change.QuietUntil, change.EndQuiet, s.now())
	}
	return nil
}

// PreviewFor 是照这个人说的改了以后会变成什么样（要先问主人时给他看）：什么都不存。改不了的、不是账号本人的，和 ChangeFor 返回同样的错误。
func (s *Settings) PreviewFor(person string, change Change) (before, after View, err error) {
	accountID, owner := s.accountOf(person)
	switch {
	case !owner:
		return before, after, ErrNotOwner
	case s.store == nil:
		return before, after, ErrNoAccounts
	}
	settings := cloned(s.of(accountID))
	before = s.viewOf(accountID, settings)
	s.mu.RLock()
	err = s.apply(accountID, &settings, change)
	s.mu.RUnlock()
	if err != nil {
		return before, after, err
	}
	return before, s.viewOf(accountID, settings), nil
}

// ViewFor 是这个人看到的（对话里问）：他所在账号的设置。owner 是不是账号本人（只有本人能改）。
func (s *Settings) ViewFor(person string) (view View, owner bool) {
	accountID, owner := s.accountOf(person)
	return s.ViewOf(accountID), owner
}

// ChangeFor 照这个人说的改他账号的设置；不是账号本人返回 ErrNotOwner。
func (s *Settings) ChangeFor(ctx context.Context, person string, change Change) (View, error) {
	accountID, owner := s.accountOf(person)
	if !owner {
		return View{}, ErrNotOwner
	}
	return s.ChangeOf(ctx, accountID, change)
}
