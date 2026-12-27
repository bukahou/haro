package calendar

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/retention"
)

// Scheduler 是终端那边说提醒的调度（reminders.Scheduler 实现）。
type Scheduler interface {
	ArmEvent(ctx context.Context, person, eventID string, alerts []reminders.EventAlert) error
	DisarmEvent(ctx context.Context, eventID string) error
	Unadopted(ctx context.Context) ([]reminders.Reminder, error)
	Adopt(ctx context.Context, id int64, eventID string) error
	EventReminders(ctx context.Context, eventID string) ([]reminders.Reminder, error)
	Armed(ctx context.Context) ([]reminders.Reminder, error)
	RearmLater(eventID string)
	Forget(ctx context.Context, eventIDs []string, before time.Time) error
}

// Phrases 给出到点说的固定的话（brain.Phrases.Say）。
type Phrases func(language, key string, values map[string]string) string

// Service 是日历。
type Service struct {
	store     *Store
	scheduler Scheduler // nil = 不在终端响（没开提醒那组工具）
	say       Phrases   // nil = 只念标题
	location  *time.Location
	defaults  DefaultAlerts
	limits    ConflictLimits
	now       func() time.Time
	logger    *slog.Logger
	log       *changes.Log // 改动记录，和日程在同一个库
	changed   func(eventID string)
	kept      *retention.Window // 见 Options.Retention

	// changing：改、删都是先读、改好再整条写回，一个接一个来，免得同时改的盖掉对方
	changing sync.Mutex
}

// Options 是日历的部件。
type Options struct {
	Scheduler Scheduler
	Phrases   Phrases
	Defaults  DefaultAlerts
	Conflicts ConflictLimits
	Location  *time.Location // 重复规则里的钟点、全天的日程按哪个时区；nil = time.Local
	Now       func() time.Time
	Logger    *slog.Logger
	// Retention：删掉的日程留多久再彻底删（Purge 的调用方也按它算），这期间能找回；nil = 一直留着
	Retention *retention.Window
	// Changed 在一条日程存下改动（新建、改、删、撤销、恢复）以后调用，不能阻塞；nil = 没人要知道
	Changed func(eventID string)
}

// NewService 建日历。
func NewService(store *Store, opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	s := &Service{store: store, scheduler: opts.Scheduler, say: opts.Phrases, defaults: opts.Defaults, limits: opts.Conflicts,
		location: cmp.Or(opts.Location, time.Local), now: now, changed: opts.Changed, kept: opts.Retention, logger: opts.Logger.With("component", "calendar")}
	s.log = changes.NewLog(store.db, now, changeKinds, changes.Register(eventItem, changes.Subject[eventState](eventSubject{s})))
	return s
}

// Input 是新建、改一条日程时给的内容。
type Input struct {
	Title, Location, Notes    string
	Start, End                time.Time
	AllDay                    bool
	Rule                      string
	Alerts                    []time.Duration
	AlertTerminal, AlertPhone bool
	// DefaultAlerts：主人没说要不要提醒，按默认的补上（终端、手机都响）；Alerts 是另外要加的
	DefaultAlerts bool
	Important     *bool // 要不要紧（见 Event.Important）；nil = 照原来的，新建的不要紧
	Language      string
	// FromOutside：这次写的字可能来自别人写的内容（见 Event.FromOutside）。改的时候字没变的，照原来的（见 Service.plan）
	FromOutside bool
}

// validate 校验内容；全天的按日期对齐。
func (s *Service) validate(input *Input) error {
	input.Title = strings.TrimSpace(input.Title)
	textLimit := map[string]string{"limit": strconv.Itoa(MaxTextRunes)}
	switch {
	case input.Title == "":
		return fieldissue.InBody(ErrInvalid, "required", nil, "标题不能为空", "title")
	case utf8.RuneCountInString(input.Title) > MaxTitleRunes:
		return fieldissue.InBody(ErrInvalid, "maxLength", map[string]string{"limit": strconv.Itoa(MaxTitleRunes)},
			fmt.Sprintf("标题最多 %d 字", MaxTitleRunes), "title")
	case utf8.RuneCountInString(input.Location) > MaxTextRunes:
		return fieldissue.InBody(ErrInvalid, "maxLength", textLimit, fmt.Sprintf("地点最多 %d 字", MaxTextRunes), "location")
	case utf8.RuneCountInString(input.Notes) > MaxTextRunes:
		return fieldissue.InBody(ErrInvalid, "maxLength", textLimit, fmt.Sprintf("备注最多 %d 字", MaxTextRunes), "notes")
	case len(input.Alerts) > MaxAlerts:
		return fieldissue.InBody(ErrInvalid, "maxItems", map[string]string{"limit": strconv.Itoa(MaxAlerts)},
			fmt.Sprintf("提醒最多 %d 个", MaxAlerts), "alerts")
	}
	for i, lead := range input.Alerts {
		switch {
		case lead < 0:
			return fieldissue.InBody(ErrInvalid, "minimum", map[string]string{"limit": "0"}, "提醒不能在开始之后", "alerts", strconv.Itoa(i))
		case lead > MaxAlertLead:
			return fieldissue.InBody(ErrInvalid, "maximum", map[string]string{"limit": strconv.Itoa(int(MaxAlertLead.Seconds()))},
				fmt.Sprintf("提醒最多提前 %d 天", int(MaxAlertLead.Hours()/24)), "alerts", strconv.Itoa(i))
		}
	}
	if input.AllDay {
		input.Start = dateOf(input.Start)
		input.End = dateOf(input.End)
		if !input.End.After(input.Start) {
			input.End = input.Start.AddDate(0, 0, 1)
		}
	} else {
		input.Start, input.End = input.Start.UTC().Truncate(time.Second), input.End.UTC().Truncate(time.Second)
		if input.End.Before(input.Start) {
			return fieldissue.InBody(ErrInvalid, "not_before", map[string]string{"other": "start"}, "结束不能早于开始", "end")
		}
	}
	if err := ruleFields.CheckTime(input.Start); err != nil {
		return err
	}
	slices.Sort(input.Alerts)
	input.Alerts = slices.Compact(input.Alerts)
	if input.Rule != "" {
		return ruleFields.Check(input.Rule, input.Start, s.ruleLocation(Event{AllDay: input.AllDay}), s.now())
	}
	return nil
}

// dateOf 是那一天 00:00 UTC（全天的只当日期用；取的是 t 在 UTC 里的日期 —— App 交的就是那一天的 00:00 UTC）。
func dateOf(t time.Time) time.Time {
	year, month, day := t.UTC().Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func (s *Service) newEvent(person string, input Input) (Event, error) {
	id, err := randomID()
	if err != nil {
		return Event{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	return Event{ID: id, Person: person, Title: input.Title, Location: input.Location, Notes: input.Notes, Start: input.Start, End: input.End,
		AllDay: input.AllDay, Rule: input.Rule, Alerts: input.Alerts, AlertTerminal: input.AlertTerminal, AlertPhone: input.AlertPhone,
		Source: SourceHaro, Language: input.Language, FromOutside: input.FromOutside,
		Important: input.Important != nil && *input.Important, CreatedAt: now, UpdatedAt: now}, nil
}

// Saved 是记下、改好的一条日程：现在的样子，和它撞上的，在终端、手机接下来各在什么时候响一次（每个提醒的下一次，时间先后）。
type Saved struct {
	Event      Event
	Conflicts  []Conflict
	NextAlerts []time.Time
}

// Create 新建一条 haro 自己的日程。
func (s *Service) Create(ctx context.Context, person string, input Input) (Event, error) {
	saved, err := s.Add(ctx, person, input)
	return saved.Event, err
}

// Add 同 Create，另外交回和哪些撞了、接下来什么时候响。
func (s *Service) Add(ctx context.Context, person string, input Input) (Saved, error) {
	if err := s.validate(&input); err != nil {
		return Saved{}, err
	}
	if input.DefaultAlerts {
		input = s.withDefaults(input)
		if err := s.validate(&input); err != nil { // 补上以后也不能太多
			return Saved{}, err
		}
	}
	event, err := s.newEvent(person, input)
	if err != nil {
		return Saved{}, err
	}
	event.AlertsDefaulted = input.DefaultAlerts
	s.changing.Lock()
	defer s.changing.Unlock()
	conflicts, err := s.conflicts(ctx, event)
	if err != nil {
		return Saved{}, err
	}
	if _, err := s.save(ctx, person, changes.ActionCreated, event, Scope{}, conflicts, event); err != nil {
		return Saved{}, err
	}
	s.arm(ctx, event)
	return s.saved(event, conflicts), nil
}

func (s *Service) saved(event Event, conflicts []Conflict) Saved {
	saved := Saved{Event: event, Conflicts: conflicts}
	now := s.now()
	for _, lead := range event.Alerts {
		if at, ok, err := s.nextAlert(event, lead, now); err == nil && ok { // 存之前核对过规则，算不出来只是不写
			saved.NextAlerts = append(saved.NextAlerts, at)
		}
	}
	slices.SortFunc(saved.NextAlerts, time.Time.Compare)
	return saved
}

// Get 是这个人的一条日程（删了的当成没有）。
func (s *Service) Get(ctx context.Context, person, id string) (Event, error) {
	event, err := s.store.get(ctx, id)
	if err != nil {
		return Event{}, err
	}
	if event.Person != person || event.DeletedAt != nil {
		return Event{}, ErrNotFound
	}
	return event, nil
}

// Scope 是改、删重复日程时管到哪：All 整个系列；This 只这一次（At 是那一次的开始）；Future 这一次和以后。一次的日程只认 All。
// 改整个系列时也可以带 At：交来的内容是那一次改成的样子，整个系列跟着挪同样多（见 Service.forSeries）。
type Scope struct {
	Kind string
	At   time.Time
}

// 管到哪。
const (
	ScopeAll    = "all"
	ScopeThis   = "this"
	ScopeFuture = "future"
)

// dateOnly 是 t 在它自己时区里的那一天（只用来数差几天）。
func dateOnly(t time.Time) time.Time {
	year, month, day := t.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// Delete 删一条 haro 自己的日程（整个系列 / 这一次 / 这一次和以后）。
func (s *Service) Delete(ctx context.Context, person, id string, scope Scope) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	event, err := s.Get(ctx, person, id)
	if err != nil {
		return err
	}
	if !event.Editable() {
		return ErrReadOnly
	}
	kind, err := s.scopeKind(event, scope)
	if err != nil {
		return err
	}
	now, original := s.now().UTC().Truncate(time.Second), event
	switch kind {
	case ScopeThis:
		event.Exdates = append(event.Exdates, scope.At.UTC())
	case ScopeFuture:
		if event.Rule, err = untilBefore(event.Rule, scope.At, s.ruleLocation(event)); err != nil {
			return err
		}
	default:
		event.DeletedAt = &now
	}
	event.UpdatedAt = now
	if _, err := s.save(ctx, person, changes.ActionDeleted, original, Scope{Kind: kind, At: scope.At}, nil, event); err != nil {
		return err
	}
	s.arm(ctx, event)
	return nil
}

// Removing 核对 person 要删的是哪一条、管到哪（什么都不动）：重复的要说清删哪几次，没说时 ErrScopeNeeded，不当成整个系列；
// 交回的范围是核对过的（选了第一次和以后的就是整个系列）。
func (s *Service) Removing(ctx context.Context, person, id string, scope Scope) (Event, Scope, error) {
	event, err := s.editable(ctx, person, id)
	if err != nil {
		return Event{}, scope, err
	}
	if event.Rule != "" && scope.Kind == "" {
		return Event{}, scope, ErrScopeNeeded
	}
	scope.Kind, err = s.scopeKind(event, scope)
	return event, scope, err
}

// scopeKind 核对改、删管到哪：一次的日程、或者选的是系列的第一次的「以后」都当成整个系列；这一次 / 以后要是系列里真有的一次。
func (s *Service) scopeKind(event Event, scope Scope) (string, error) {
	if event.Rule == "" || (scope.Kind == "" || scope.Kind == ScopeAll) && scope.At.IsZero() {
		return ScopeAll, nil
	}
	if scope.Kind != "" && scope.Kind != ScopeAll && scope.Kind != ScopeThis && scope.Kind != ScopeFuture {
		return "", fieldissue.InQuery(ErrInvalid, "scope", "enum", map[string]string{"allowed": ScopeAll + " / " + ScopeThis + " / " + ScopeFuture},
			"scope 只能是 all、this、future")
	}
	if scope.At.IsZero() { // 没说是哪一次：不能当成整个系列
		return "", fieldissue.InQuery(ErrInvalid, "occurrence", "required", nil, "要说清是哪一次（那一次的开始时间）")
	}
	if scope.Kind == ScopeFuture && !scope.At.After(event.Start) {
		return ScopeAll, nil
	}
	ex, err := newExpander(event, s.location)
	if err != nil {
		return "", err
	}
	if next, ok := ex.after(scope.At.Add(-time.Second)); !ok || !next.Equal(scope.At.UTC()) {
		return "", fieldissue.InQuery(ErrInvalid, "occurrence", "occurrence", nil, "这条日程在那个时间没有一次")
	}
	return cmp.Or(scope.Kind, ScopeAll), nil
}

func (s *Service) ruleLocation(event Event) *time.Location {
	if event.AllDay {
		return time.UTC
	}
	return s.location
}

// Occurrences 是这个人和 [from, to) 有交集的每一次（haro 自己的和同步进来的，开始的先后）。平常的日程（一天一次以内的）总是
// 全给；太多时只截次数多的那几条，截到哪一次标在那一次上（RestOmitted）。
func (s *Service) Occurrences(ctx context.Context, person string, from, to time.Time) ([]Occurrence, error) {
	return s.occurrences(ctx, person, from, to, maxListed, daysIn(from, to))
}

// OccurrencesWithin 同 Occurrences，一共最多给 total 次（给模型看的要短）：次数多的几条平分，次数少的照样全给。
func (s *Service) OccurrencesWithin(ctx context.Context, person string, from, to time.Time, total int) ([]Occurrence, error) {
	return s.occurrences(ctx, person, from, to, total, 1)
}

func (s *Service) occurrences(ctx context.Context, person string, from, to time.Time, total, atLeast int) ([]Occurrence, error) {
	events, err := s.expand(ctx, person, from, to)
	if err != nil {
		return nil, err
	}
	var out []Occurrence
	share := evenShare(events, total, atLeast)
	for _, occurrences := range events {
		if len(occurrences) > share {
			s.logger.Info("这条日程重复得很密：只列前面的", "event", occurrences[0].Event.ID, "count", len(occurrences), "listed", share)
			occurrences = occurrences[:share]
			occurrences[share-1].RestOmitted = true
		}
		out = append(out, occurrences...)
	}
	slices.SortStableFunc(out, func(a, b Occurrence) int { return a.Start.Compare(b.Start) })
	return out, nil
}

// expand 是每条日程和 [from, to) 有交集的每一次（一条日程一组，各按开始的先后）。
func (s *Service) expand(ctx context.Context, person string, from, to time.Time) ([][]Occurrence, error) {
	events, err := s.store.live(ctx, person, from, to)
	if err != nil {
		return nil, err
	}
	var out [][]Occurrence
	for _, event := range events {
		ex, err := newExpander(event, s.location)
		if err != nil {
			s.logger.Warn("日程的重复规则解不开：先不展开", "event", event.ID, "err", err)
			continue
		}
		if occurrences := ex.between(from, to); len(occurrences) > 0 {
			out = append(out, occurrences)
		}
	}
	return out, nil
}

// evenShare 是一共只给 total 个时每组最多给几个：放得下就不截；放不下时少的组全给，多的几组平分剩下的（每组至少 atLeast 个）。
func evenShare[T any](groups [][]T, total, atLeast int) int {
	counts := make([]int, len(groups))
	for i, group := range groups {
		counts[i] = len(group)
	}
	slices.Sort(counts)
	for i, count := range counts {
		if share := total / (len(counts) - i); count > share {
			return max(share, atLeast, 1)
		}
		total -= count
	}
	return math.MaxInt
}

// daysIn 是一段时间碰到几天（两头不满一天的也算）。
func daysIn(from, to time.Time) int { return int(to.Sub(from)/(24*time.Hour)) + 2 }

// Location 是日程按哪个时区算（家里的）。
func (s *Service) Location() *time.Location { return s.location }

// AllDayAlertBaseNote 是全天的日程提醒从哪往前算，写给模型看（alertBase 改了跟着改）。
const AllDayAlertBaseNote = "全天的从那天 0 点往前算，例如前一天晚上八点是 240"

// alertBase 是提醒「提前多久」从哪个时刻往前算：定时的是开始；全天的是那一天在本地时区的 0 点。基准只在这里定一处。
func (s *Service) alertBase(event Event, start time.Time) time.Time {
	if !event.AllDay {
		return start
	}
	year, month, day := start.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, s.location).UTC()
}

// AllDayAlertAt 是全天的日程提前 lead 的提醒落在哪：前几天的几点（从 0 点起多久）。和 alertBase 一起改。
func AllDayAlertAt(lead time.Duration) (daysBefore int, clock time.Duration) {
	const day = 24 * time.Hour
	daysBefore = int((lead + day - 1) / day)
	return daysBefore, time.Duration(daysBefore)*day - lead
}

// PhoneAlert 是一次要在手机上响的提醒。
type PhoneAlert struct {
	Occurrence Occurrence
	Lead       time.Duration
	At         time.Time
}

// PhoneAlerts 是这个人从现在到 until 要在手机上响的提醒（时间先后）。太多时和 Occurrences 一样，只截提醒得很密的那几条（App 过一阵
// 再来要，后面的就有了）。
func (s *Service) PhoneAlerts(ctx context.Context, person string, until time.Time) ([]PhoneAlert, error) {
	now := s.now()
	events, err := s.expand(ctx, person, now, until.Add(MaxAlertLead+24*time.Hour))
	if err != nil {
		return nil, err
	}
	byTime := func(a, b PhoneAlert) int { return a.At.Compare(b.At) }
	var perEvent [][]PhoneAlert
	for _, occurrences := range events {
		if event := occurrences[0].Event; event.AlertPhone && event.Editable() {
			perEvent = append(perEvent, s.alertsOf(event, occurrences, now, until))
		}
	}
	share := evenShare(perEvent, maxListed, daysIn(now, until))
	var alerts []PhoneAlert
	for _, group := range perEvent {
		slices.SortFunc(group, byTime) // 同一条日程可以有几个提前量，先后要重排
		alerts = append(alerts, group[:min(len(group), share)]...)
	}
	slices.SortStableFunc(alerts, byTime)
	return alerts, nil
}

// alertsOf 是一条日程从 now 到 until 的每一次提醒。
func (s *Service) alertsOf(event Event, occurrences []Occurrence, now, until time.Time) []PhoneAlert {
	var alerts []PhoneAlert
	for _, occurrence := range occurrences {
		for _, lead := range event.Alerts {
			at := s.alertBase(event, occurrence.Start).Add(-lead)
			if !at.Before(now) && !at.After(until) {
				alerts = append(alerts, PhoneAlert{Occurrence: occurrence, Lead: lead, At: at})
			}
		}
	}
	return alerts
}

// NextAlert 实现 reminders.EventAlerts：这条日程、提前 lead 的提醒在 after 之后的下一次到点（终端那边）。
func (s *Service) NextAlert(ctx context.Context, eventID string, lead time.Duration, after time.Time) (time.Time, bool, error) {
	event, err := s.store.get(ctx, eventID)
	if err != nil {
		if err == ErrNotFound {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	if event.DeletedAt != nil || !event.AlertTerminal || !event.Editable() {
		return time.Time{}, false, nil
	}
	return s.nextAlert(event, lead, after)
}

func (s *Service) nextAlert(event Event, lead time.Duration, after time.Time) (time.Time, bool, error) {
	at, _, ok, err := s.nextOccurrence(event, lead, after)
	return at, ok, err
}

// nextOccurrence 是提前 lead 的提醒在 after 之后（不含）的下一次到点 at，和它说的是哪一次（那一次的开始）；到头了 ok 为 false。
func (s *Service) nextOccurrence(event Event, lead time.Duration, after time.Time) (at, start time.Time, ok bool, err error) {
	ex, err := newExpander(event, s.location)
	if err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	// 往后找第一次「提醒时刻在 after 之后」的：提醒时刻 = 那一次的基准 - lead
	cursor := after.Add(lead).Add(-25 * time.Hour) // 全天的基准是本地 0 点，和 UTC 的日期差不到一天
	for range maxListed {
		start, ok := ex.after(cursor)
		if !ok {
			return time.Time{}, time.Time{}, false, nil
		}
		if at := s.alertBase(event, start).Add(-lead); at.After(after) {
			return at, start, true, nil
		}
		cursor = start
	}
	return time.Time{}, time.Time{}, false, nil
}

// arm 按日程重新挂终端那边的提醒。出错只记日志：日程照样存下了，提醒由调度过一会儿再挂，启动时也会核对（Reconcile）。
func (s *Service) arm(ctx context.Context, event Event) {
	if err := s.rearm(ctx, event); err != nil {
		s.logger.Error("挂终端那边的提醒出错：挂上之前，这条日程到点可能不会在终端响", "event", event.ID, "err", err)
		s.rearmLater(event.ID)
	}
}

// rearmLater 让调度过一会儿再挂这条日程的提醒。
func (s *Service) rearmLater(eventID string) {
	if s.scheduler != nil {
		s.scheduler.RearmLater(eventID)
	}
}

// Rearm 实现 reminders.EventAlerts：按现在的日程把它在终端的提醒重新挂一遍（上次没问到下一次到点、没挂成时）。
func (s *Service) Rearm(ctx context.Context, eventID string) error {
	s.changing.Lock() // 读到的要是最新的：不能把正在改的那条按旧的样子挂回去
	defer s.changing.Unlock()
	event, err := s.store.get(ctx, eventID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.rearm(ctx, event)
}

// Reconcile 在启动时核对：终端那边挂着的提醒和现在的日程逐条比（提前多久、下一次到点、要说的话），对不上的（上次没挂成、
// 改了日程还没重新挂就断了、换了时区、系统时间跳过）按日程重新挂；日程删了、不在终端响了的，挂着的去掉。
// 有一条核对不了不耽误别的，最后一起返回错误。
func (s *Service) Reconcile(ctx context.Context) error {
	if s.scheduler == nil {
		return nil
	}
	armed, err := s.scheduler.Armed(ctx)
	if err != nil {
		return err
	}
	events, err := s.store.armed(ctx)
	if err != nil {
		return err
	}
	hung := map[string][]reminders.Reminder{} // 日程 → 挂着的提醒
	for _, reminder := range armed {
		hung[reminder.EventID] = append(hung[reminder.EventID], reminder)
	}
	var problems []error
	for eventID, stale := range hung { // 挂着提醒、却不在「要在终端响」的里面的也要核对
		if slices.ContainsFunc(events, func(event Event) bool { return event.ID == eventID }) {
			continue
		}
		event, err := s.store.get(ctx, eventID)
		switch {
		case errors.Is(err, ErrNotFound): // 说不清是怎么回事：照旧响，比悄悄不响好
			s.logger.Warn("有提醒挂在一条找不到的日程上：先留着", "event", eventID, "count", len(stale))
		case err != nil:
			problems = append(problems, err)
		default:
			events = append(events, event)
		}
	}
	mended := 0
	for _, event := range events {
		changed, err := s.mend(ctx, event, hung[event.ID])
		if err != nil {
			problems = append(problems, fmt.Errorf("日程 %s: %w", event.ID, err))
		} else if changed {
			mended++
		}
	}
	if mended > 0 {
		s.logger.Warn("有日程在终端的提醒和日程对不上：按日程重新挂了", "count", mended)
	}
	return errors.Join(problems...)
}

// mend 核对一条日程在终端挂着的提醒（hung），对不上就按日程重新挂；动过返回 true。
func (s *Service) mend(ctx context.Context, event Event, hung []reminders.Reminder) (bool, error) {
	wanted, err := s.terminalAlerts(event, s.keepPending(event, hung))
	if err != nil {
		return false, err
	}
	same := len(hung) == len(wanted)
	for _, alert := range wanted {
		same = same && slices.ContainsFunc(hung, func(reminder reminders.Reminder) bool {
			return reminder.Lead == alert.Lead && reminder.NextAt.Equal(alert.Next) && reminder.Text == strings.TrimSpace(alert.Text)
		})
	}
	if same {
		return false, nil
	}
	return true, s.hang(ctx, event, wanted)
}

// rearm 按日程现在的内容重新挂它在终端的提醒（删了的、不在终端响的、没有提醒的、同步进来的：只取消）。
func (s *Service) rearm(ctx context.Context, event Event) error {
	if s.changed != nil { // 每次存下改动以后都要重新挂：从这里告诉别处，不会漏
		s.changed(event.ID)
	}
	if s.scheduler == nil {
		return nil
	}
	hung, err := s.scheduler.EventReminders(ctx, event.ID)
	if err != nil {
		return err
	}
	alerts, err := s.terminalAlerts(event, s.keepPending(event, hung))
	if err != nil {
		return err
	}
	return s.hang(ctx, event, alerts)
}

// keepPending 是每个提前量从什么时候起找下一次到点：一般是现在；挂着的那条到了点、还没说（正等终端连上补说），而且真是这条
// 日程的一次，就留着它（补说还是算错过，由调度定）—— 改了时间的，那一次不再是，按新的来。
func (s *Service) keepPending(event Event, hung []reminders.Reminder) func(lead time.Duration) time.Time {
	now := s.now()
	hungAt := map[time.Duration]time.Time{}
	for _, reminder := range hung {
		if !reminder.NextAt.IsZero() && !reminder.NextAt.After(now) {
			hungAt[reminder.Lead] = reminder.NextAt
		}
	}
	return func(lead time.Duration) time.Time {
		pending, ok := hungAt[lead]
		if !ok {
			return now
		}
		justBefore := pending.Add(-time.Second)
		if at, ok, err := s.nextAlert(event, lead, justBefore); err == nil && ok && at.Equal(pending) {
			return justBefore
		}
		return now
	}
}

// terminalAlerts 是这条日程该在终端响的提醒，每个提前量一条、在 after(提前量) 之后的下一次（删了的、不在终端响的、同步进来的没有）。
func (s *Service) terminalAlerts(event Event, after func(lead time.Duration) time.Time) ([]reminders.EventAlert, error) {
	if event.DeletedAt != nil || !event.AlertTerminal || !event.Editable() {
		return nil, nil
	}
	var alerts []reminders.EventAlert
	for _, lead := range event.Alerts {
		next, ok, err := s.nextAlert(event, lead, after(lead))
		if err != nil {
			return nil, fmt.Errorf("算下一次提醒: %w", err)
		}
		if ok {
			alerts = append(alerts, reminders.EventAlert{Lead: lead, Next: next, Text: s.alertText(event, lead, next, next)})
		}
	}
	return alerts, nil
}

// hang 把这条日程在终端的提醒换成 alerts（空 = 只去掉）。
func (s *Service) hang(ctx context.Context, event Event, alerts []reminders.EventAlert) error {
	if len(alerts) == 0 {
		return s.scheduler.DisarmEvent(ctx, event.ID)
	}
	return s.scheduler.ArmEvent(ctx, event.Person, event.ID, alerts)
}

// SyncedEvent 是 App 交来的系统日历里的一次（重复的由系统展开好了，每次一条，编号各不相同）。
type SyncedEvent struct {
	ExternalID             string
	Title, Location, Notes string
	Start, End             time.Time
	AllDay                 bool
}

// SyncResult 是同步的结果：新增、改了、删了几条。
type SyncResult struct{ Added, Updated, Removed int }

// Sync 收下一个系统日历在同步范围内的全部日程：按系统的编号增、改；这个日历原来有、这次没交来的删掉（只读，不在终端响）。
// haro 自己写出去、又跟着手机的日历回来的跳过，当成没交来：不然每件两份，还和自己撞。
func (s *Service) Sync(ctx context.Context, person, calendar, name string, events []SyncedEvent) (SyncResult, error) {
	var result SyncResult
	now := s.now().UTC().Truncate(time.Second)
	seen := map[string]bool{}
	for _, synced := range events {
		if synced.ExternalID == "" || seen[synced.ExternalID] {
			continue
		}
		if own, err := s.writtenByHaro(ctx, person, synced.ExternalID); err != nil {
			return result, err
		} else if own {
			continue
		}
		seen[synced.ExternalID] = true
		input := Input{Title: synced.Title, Location: synced.Location, Notes: synced.Notes, Start: synced.Start, End: synced.End, AllDay: synced.AllDay}
		if strings.TrimSpace(input.Title) == "" {
			input.Title = "—"
		}
		if err := s.validate(&input); err != nil {
			continue // 系统日历里写得不合规的那一条跳过，不让整批失败
		}
		existing, err := s.store.syncedOne(ctx, person, calendar, synced.ExternalID)
		switch {
		case err == ErrNotFound:
			id, err := randomID()
			if err != nil {
				return result, err
			}
			event := Event{ID: id, Person: person, Title: input.Title, Location: input.Location, Notes: input.Notes, Start: input.Start,
				End: input.End, AllDay: input.AllDay, Source: SourceSystem, Calendar: calendar, CalendarName: name,
				ExternalID: synced.ExternalID, CreatedAt: now, UpdatedAt: now}
			if err := s.store.put(ctx, event); err != nil {
				return result, err
			}
			result.Added++
		case err != nil:
			return result, err
		default:
			changed := existing.Title != input.Title || existing.Location != input.Location || existing.Notes != input.Notes ||
				!existing.Start.Equal(input.Start) || !existing.End.Equal(input.End) || existing.AllDay != input.AllDay ||
				existing.DeletedAt != nil || existing.CalendarName != name
			if !changed {
				continue
			}
			existing.Title, existing.Location, existing.Notes = input.Title, input.Location, input.Notes
			existing.Start, existing.End, existing.AllDay, existing.CalendarName = input.Start, input.End, input.AllDay, name
			existing.DeletedAt, existing.UpdatedAt = nil, now
			if err := s.store.put(ctx, existing); err != nil {
				return result, err
			}
			result.Updated++
		}
	}
	current, err := s.store.synced(ctx, person, calendar)
	if err != nil {
		return result, err
	}
	for _, event := range current {
		if seen[event.ExternalID] {
			continue
		}
		event.DeletedAt, event.UpdatedAt = &now, now
		if err := s.store.put(ctx, event); err != nil {
			return result, err
		}
		result.Removed++
	}
	if err := s.store.recordSync(ctx, person, calendar, name, now); err != nil {
		return result, err
	}
	s.logger.Info("系统日历同步了", "person", person, "added", result.Added, "updated", result.Updated, "removed", result.Removed)
	return result, nil
}

// Unsync 不再同步这个系统日历：它同步进来的日程去掉（软删除），同步记录也删掉；没同步过时返回 ErrNotFound。
func (s *Service) Unsync(ctx context.Context, person, calendar string) error {
	removed, err := s.store.unsync(ctx, person, calendar, s.now().UTC().Truncate(time.Second))
	if err != nil {
		return err
	}
	s.logger.Info("不再同步系统日历", "person", person, "removed", removed)
	return nil
}

// Syncs 是这个人同步过的系统日历（上次同步的时间）。
func (s *Service) Syncs(ctx context.Context, person string) ([]Sync, error) {
	return s.store.syncs(ctx, person)
}

// Adopt 把还没挂到日程上的旧提醒收编成日程（标题 = 原来到点要说的话、开始 = 第一次到点、规则照搬），幂等：启动时做一次。
func (s *Service) Adopt(ctx context.Context) error {
	if s.scheduler == nil {
		return nil
	}
	old, err := s.scheduler.Unadopted(ctx)
	if err != nil {
		return err
	}
	var failed error
	adopted := 0
	for _, reminder := range old {
		if err := s.adopt(ctx, reminder); err != nil {
			failed = errors.Join(failed, fmt.Errorf("提醒 #%d: %w", reminder.ID, err))
			continue
		}
		adopted++
	}
	if adopted > 0 {
		s.logger.Info("原来的提醒收编成了日程", "count", adopted)
	}
	return failed
}

func (s *Service) adopt(ctx context.Context, reminder reminders.Reminder) error {
	eventID, err := s.eventAwaiting(ctx, reminder)
	if err != nil {
		return err
	}
	if eventID == "" {
		event, err := s.eventForReminder(reminder.Person, reminder.Text, reminder.StartsAt, reminder.Rule)
		if err != nil {
			return err
		}
		if err := s.store.put(ctx, event); err != nil {
			return err
		}
		eventID = event.ID
	}
	return s.scheduler.Adopt(ctx, reminder.ID, eventID)
}

// eventAwaiting 是给这条提醒建好了、还没把提醒挂上去的日程（定提醒做到一半断了）；没有返回空。
func (s *Service) eventAwaiting(ctx context.Context, reminder reminders.Reminder) (string, error) {
	events, err := s.store.fromReminder(ctx, reminder)
	if err != nil {
		return "", err
	}
	for _, event := range events {
		hung, err := s.scheduler.EventReminders(ctx, event.ID)
		if err != nil {
			return "", err
		}
		if len(hung) == 0 { // 挂过的（说过了的也留着一行）是以前定的另一条
			return event.ID, nil
		}
	}
	return "", nil
}

// eventForReminder 是语音定的一条提醒对应的日程：标题是到点要说的话，开始就是到点，终端、手机都响（提前 0）。
func (s *Service) eventForReminder(person, text string, at time.Time, rule string) (Event, error) {
	id, err := randomID()
	if err != nil {
		return Event{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	return Event{ID: id, Person: person, Title: text, Start: at.UTC(), End: at.UTC(), Rule: rule, Alerts: []time.Duration{0},
		AlertTerminal: true, AlertPhone: true, Source: SourceHaro, Origin: OriginReminder, CreatedAt: now, UpdatedAt: now}, nil
}

// OriginReminder 是语音定提醒时建的日程（取消提醒时跟着删、恢复时跟着恢复）。
const OriginReminder = "reminder"

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// Purge 彻底删掉 before 或更早删的日程（系统日历同步进来的也是）、它们在终端的提醒、改动记录里存着的内容；找不回来。返回删了几条。
// 先删提醒再删日程：中间断了，下次还找得到是哪几条。
func (s *Service) Purge(ctx context.Context, before time.Time) (int, error) {
	s.changing.Lock() // 和撤销、恢复提醒排开
	defer s.changing.Unlock()
	due, err := s.store.deletedBefore(ctx, before)
	if err != nil {
		return 0, err
	}
	if s.scheduler != nil {
		if err := s.scheduler.Forget(ctx, due, before); err != nil {
			return 0, err
		}
	}
	if len(due) == 0 {
		return 0, nil
	}
	return len(due), s.store.purge(ctx, before, due)
}

// Full 数 before 或更早删的有几条、最早是什么时候删的（第一次彻底删之前先只数不删，见 retention）；WaitedToPurge 数等了多久。
func (s *Service) Full(ctx context.Context, before time.Time) (retention.Full, error) {
	return s.store.Full(ctx, before)
}
func (s *Service) WaitedToPurge(ctx context.Context, now time.Time) (time.Duration, error) {
	return retention.WaitedIn(ctx, s.store.db, now)
}

// expired 判断一条删掉的日程到期没有（还没清到的也不给找回）。
func (s *Service) expired(event Event) bool {
	return event.DeletedAt != nil && s.kept.Expired(*event.DeletedAt)
}

// ErasePerson 删掉这个人的全部日程、同步记录和订阅地址（彻底删账号时用；终端那边的提醒由提醒的调度自己删）。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	return s.store.ErasePerson(ctx, person)
}
