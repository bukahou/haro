package reminders

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/telemetry"
)

// Announcer 把一句话告诉这个人（internal/outreach 实现：说出来、响一声还是只放 App 由它定）。交出去了返回 true，
// 之后恰好调用一次 Done；要出声而没有在线的终端时返回 false。
type Announcer interface {
	Announce(announcement brain.Announcement) bool
}

// MissedPoster 把 due 那时该说、一直没说成的放进主对话（internal/outreach 实现）：不出声，结果经 Done 交回；现在还放不了时返回 false。
// EarlierMisses 是同一个提醒在这一次之前也没说成、还没告诉他的，写成接在后面的半句（没有时为空）；MissedTold 是错过的这几条，之后在对话里
// 告诉过他了（之前的那几次一起算）。
type MissedPoster interface {
	PostMissed(announcement brain.Announcement, due time.Time) bool
	EarlierMisses(person string, missed *brain.Outreach) string
	MissedTold(person string, messages []*brain.Outreach)
}

// EventAlerts 是日历（internal/calendar 实现）：挂在日程上的提醒，下一次到点由它按日程的重复规则算
// （重复规则、改过的某一次都只在日历一处）。
type EventAlerts interface {
	// NextAlert 是这条日程、提前 lead 的提醒在 after 之后（不含）的下一次到点；日程没了、到头了返回 false。
	NextAlert(ctx context.Context, eventID string, lead time.Duration, after time.Time) (time.Time, bool, error)
	// AlertText 是 at 该响的那次提醒（提前 lead）现在说的话：晚了补说时「还有多久」按现在重新算；日程没了返回 false。
	AlertText(ctx context.Context, eventID string, lead time.Duration, at time.Time) (brain.AnnouncementLine, bool, error)
	// Rearm 按现在的日程把它的提醒重新挂一遍（说完以后没问到下一次时）。
	Rearm(ctx context.Context, eventID string) error
}

// Scheduler 管提醒：定、查、取消、恢复（给工具用），到点交给 Announcer 说出来（Run），
// 错过的在主人下次开口时附在情况说明里（Brief，实现 brain.Briefer）。
type Scheduler struct {
	store     Store
	announcer Announcer
	location  *time.Location
	now       func() time.Time
	retry     time.Duration
	logger    *slog.Logger

	wake chan struct{} // 有变化（定了、取消、恢复、开口有了结果、有终端连上）：调度循环重新看一遍

	eventsMu sync.RWMutex
	events   EventAlerts // 日历（UseEvents 之后才有：日历建在调度之后）

	mu       sync.Mutex
	inFlight map[int64]time.Time // 已经交出去、还没有结果的提醒 → 交出去的是哪一次到点
	unasked  map[string]bool     // 说完（或错过）以后没问到下一次到点、或者改了没挂成的日程：之后重新挂，免得从此不响
	waiting  map[int64]bool      // 到点了、交不出去（没有在线的终端）的提醒：之后说出来算补说；日志只记第一次
	// unrecorded：说出来了、「说过了」还没写进库的（盘满、库只读）：之后只补写，不再开口
	unrecorded map[int64]spokenRecord

	poster MissedPoster         // 错过了的放进主对话；nil = 不放（只在主人下次开口时告诉他）
	posted map[missedAlert]bool // 错过了、正在放或放好了的：还没告诉主人的几条每次都会读到，不反复放

	nags nagDesk // 要办的到期那天催（UseNags 之后才有）

	cuts brain.BriefingCuts[int64] // 附上「错过了」的那一轮被主人打断了几次：被打断后最多再附上一次
}

// missedAlert 是错过了的哪一条、哪一次。
type missedAlert struct {
	id int64
	at int64 // 那一次到点（Unix 秒）
}

// spokenRecord 是一次还没写进库的「说过了」。
type spokenRecord struct {
	stored time.Time // 库里还写着的那一次到点
	at     time.Time // 说出来的时间
	next   time.Time // 下一次到点；零值 = 不会再到点
}

// SchedulerOptions 是调度的可调部分；零值的字段用默认值。
type SchedulerOptions struct {
	Location *time.Location   // 推算钟点用的时区；nil = time.Local（服务端的 TZ）
	Now      func() time.Time // 现在几点；nil = time.Now（测试用）
	// Retry：到点了却交不出去时，隔多久再试一次（终端连上时会马上再试，这个只兜底）；零值 = defaultRetry
	Retry time.Duration
}

// defaultRetry：交不出去的提醒隔这么久再试。终端连上时 NoticeHub 会马上叫醒调度，这里只兜底；定值
const defaultRetry = 30 * time.Second

// maxSleep：调度循环最长睡这么久就醒来看一眼（系统时间被调过时不至于一直睡过头）；定值
const maxSleep = time.Hour

// NewScheduler 创建调度。Run 之后才会到点开口；定、查、取消、恢复随时可用。
func NewScheduler(store Store, announcer Announcer, opts SchedulerOptions, logger *slog.Logger) *Scheduler {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Scheduler{store: store, announcer: announcer, location: cmp.Or(opts.Location, time.Local),
		now: now, retry: cmp.Or(opts.Retry, defaultRetry),
		logger: logger.With("component", "reminders"), wake: make(chan struct{}, 1),
		inFlight: map[int64]time.Time{}, waiting: map[int64]bool{}, unasked: map[string]bool{}, unrecorded: map[int64]spokenRecord{}}
}

// UseMissedPoster 接上主对话：错过了的提醒、催，在里面留一条。Run 之前调用。
func (s *Scheduler) UseMissedPoster(poster MissedPoster) { s.poster = poster }

// UseEvents 接上日历：挂在日程上的提醒之后问它要下一次到点。
func (s *Scheduler) UseEvents(events EventAlerts) {
	s.eventsMu.Lock()
	s.events = events
	s.eventsMu.Unlock()
}

// EventAlert 是一条日程要在终端响的一个提醒：提前多久、下一次到点、准时说的话。
type EventAlert struct {
	Lead time.Duration
	Next time.Time
	Text string
}

// ArmEvent 把一条日程在终端响的提醒换成 alerts（日程新建、改了、恢复了时）：提前量没变的还是原来那一条（编号不变），
// 不在里面的去掉；同一个提前量以前取消过的，又挂上就不算取消了。
func (s *Scheduler) ArmEvent(ctx context.Context, person, eventID string, alerts []EventAlert) error {
	armed := make([]Reminder, 0, len(alerts))
	for _, alert := range alerts {
		next := alert.Next.UTC().Truncate(time.Second)
		armed = append(armed, Reminder{Person: person, Text: alert.Text, StartsAt: next, NextAt: next, Lead: alert.Lead})
	}
	if err := s.store.ReplaceForEvent(ctx, eventID, armed); err != nil {
		return err
	}
	s.Poke()
	return nil
}

// DisarmEvent 去掉一条日程在终端响的提醒（日程删了）。
func (s *Scheduler) DisarmEvent(ctx context.Context, eventID string) error {
	if err := s.store.ReplaceForEvent(ctx, eventID, nil); err != nil {
		return err
	}
	s.Poke()
	return nil
}

// RearmLater：这条日程的提醒这次没挂成，过一会儿由调度按现在的日程再挂（EventAlerts.Rearm），直到挂上。
func (s *Scheduler) RearmLater(eventID string) {
	s.mu.Lock()
	s.unasked[eventID] = true
	s.mu.Unlock()
	s.Poke()
}

// EventReminders 是一条日程在用的提醒。
func (s *Scheduler) EventReminders(ctx context.Context, eventID string) ([]Reminder, error) {
	return s.store.ForEvent(ctx, eventID)
}

// Armed 是所有人挂在日程上、还会到点（或到了点还没说）的提醒。日历启动时核对用。
func (s *Scheduler) Armed(ctx context.Context) ([]Reminder, error) { return s.store.Armed(ctx) }

// Unadopted 是还没挂到日程上的在用提醒（旧的）。日历启动时收编用。
func (s *Scheduler) Unadopted(ctx context.Context) ([]Reminder, error) { return s.store.Unadopted(ctx) }

// Adopt 把一条旧提醒挂到日程上（规则清掉，之后下一次到点问日历）。
func (s *Scheduler) Adopt(ctx context.Context, id int64, eventID string) error {
	return s.store.Adopt(ctx, id, eventID)
}

// Poke 让调度循环马上重新看一遍（不阻塞）。例如有终端连上了：等着终端的提醒可以说了。
func (s *Scheduler) Poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Request 是定一条提醒：After 和 At 恰好给一个；Rule 可选（重复规则，从第一次到点起算）。
type Request struct {
	Text  string
	After time.Duration // 多久以后（> 0）
	At    time.Time     // 什么时候（带时区）
	Rule  string        // RFC 5545 RRULE；空 = 一次性
	// FromOutside：见 Reminder.FromOutside（由日历存在日程上）
	FromOutside bool
	Important   bool // 见 Reminder.Important（由日历存在日程上）
}

// Prepare 校验一条要定的提醒、算出第一次到点，还不存：要说的话不空、不太长；时间二选一、在将来、不超过 MaxAhead；重复规则合法。
// 不对的都标成 brain.ErrInvalidArguments：改了参数再定就行。
func (s *Scheduler) Prepare(request Request) (Reminder, error) {
	now := s.now()
	text := strings.TrimSpace(request.Text)
	if text == "" {
		return Reminder{}, brain.InvalidArguments(errors.New("text 不能为空：写到点时要说的那句话"))
	}
	if runes := utf8.RuneCountInString(text); runes > MaxTextRunes {
		return Reminder{}, brain.InvalidArguments(fmt.Errorf("text 太长（%d 字），到点要说的话最多 %d 字", runes, MaxTextRunes))
	}
	var first time.Time
	switch {
	case request.After > 0 && !request.At.IsZero(), request.After <= 0 && request.At.IsZero():
		return Reminder{}, brain.InvalidArguments(errors.New("after_seconds 和 at 要恰好给一个"))
	case request.After > 0:
		first = now.Add(request.After)
	default:
		first = request.At
	}
	first = first.UTC().Truncate(time.Second)
	switch {
	case !first.After(now):
		return Reminder{}, brain.InvalidArguments(errors.New("这个时间已经过了：按现在的时间重新算"))
	case first.Sub(now) > MaxAhead:
		return Reminder{}, brain.InvalidArguments(fmt.Errorf("最远只能定到 %d 天以后", int(MaxAhead.Hours()/24)))
	}
	if request.Rule != "" {
		if _, err := parseRecurrence(request.Rule, first, s.location); err != nil {
			return Reminder{}, brain.InvalidArguments(err)
		}
	}
	return Reminder{Text: text, Rule: request.Rule, StartsAt: first, NextAt: first}, nil
}

// RoomFor 判断已经有 inUse 条在用的提醒时还能不能再定一条（最多 MaxActivePerPerson 条）。
func RoomFor(inUse int) error {
	if inUse >= MaxActivePerPerson {
		return fmt.Errorf("在用的提醒已经有 %d 条（最多 %d 条）：先取消用不着的", inUse, MaxActivePerPerson)
	}
	return nil
}

// Set 给 person 定一条不挂在日程上的提醒（接着日历时由 calendar.ReminderDesk 定，会同时建日程）。
func (s *Scheduler) Set(ctx context.Context, person string, request Request) (Reminder, error) {
	reminder, err := s.Prepare(request)
	if err != nil {
		return Reminder{}, err
	}
	if count, err := s.store.CountActive(ctx, person); err != nil {
		return Reminder{}, err
	} else if err := RoomFor(count); err != nil {
		return Reminder{}, err
	}
	reminder.Person = person
	if reminder, err = s.store.Add(ctx, reminder); err != nil {
		return Reminder{}, err
	}
	s.logger.Info("定了提醒", "id", reminder.ID, "person", person, "next", reminder.NextAt.In(s.location), "rule", reminder.Rule)
	s.Poke()
	return reminder, nil
}

// Listing 是一个人的提醒：在用的（按下一次到点），和最近取消的（要的时候才列）。
type Listing struct {
	Active    []Reminder
	Cancelled []Reminder
}

// List 列出 person 在用的提醒；withCancelled 时再列出最近取消的（找回用）。
func (s *Scheduler) List(ctx context.Context, person string, withCancelled bool) (Listing, error) {
	active, err := s.store.Active(ctx, person)
	if err != nil {
		return Listing{}, err
	}
	listing := Listing{Active: active}
	if withCancelled {
		listing.Cancelled, err = s.store.Cancelled(ctx, person, cancelledListLimit)
	}
	return listing, err
}

// Cancel 取消 person 的一条提醒（软删除，可以恢复）。没有这一条（或已经取消了）返回 ErrNotFound。
func (s *Scheduler) Cancel(ctx context.Context, person string, id int64) (Reminder, error) {
	reminder, err := s.store.Cancel(ctx, person, id, s.now())
	if err == nil {
		s.logger.Info("取消了提醒", "id", id, "person", person)
		s.Poke()
	}
	return reminder, err
}

// Restore 恢复 person 取消了的一条提醒：一次性的时间已经过了就不能恢复（要重新定）；重复的从现在起按规则接着算。
func (s *Scheduler) Restore(ctx context.Context, person string, id int64) (Reminder, error) {
	reminder, err := s.store.Get(ctx, person, id)
	if err != nil {
		return Reminder{}, err
	}
	if reminder.CancelledAt.IsZero() {
		return Reminder{}, ErrNotFound
	}
	now := s.now()
	next := reminder.NextAt
	if (next.IsZero() || !next.After(now)) && reminder.EventID != "" { // 挂在日程上的：下一次问日历
		if next = s.nextAfter(ctx, reminder, now, now); next.IsZero() {
			return Reminder{}, errors.New("这个提醒的日程已经没有下一次了，不能恢复：要的话重新定一个")
		}
	}
	if next.IsZero() || !next.After(now) {
		if !reminder.Repeats() {
			return Reminder{}, errors.New("这个提醒的时间已经过了，不能恢复：要的话重新定一个")
		}
		rule, err := parseRecurrence(reminder.Rule, reminder.StartsAt, s.location)
		if err != nil {
			return Reminder{}, err
		}
		var ok bool
		if next, ok = rule.after(now); !ok {
			return Reminder{}, errors.New("这个重复的提醒已经到头了，不能恢复：要的话重新定一个")
		}
	}
	if count, err := s.store.CountActive(ctx, person); err != nil {
		return Reminder{}, err
	} else if err := RoomFor(count); err != nil {
		return Reminder{}, err
	}
	reminder, err = s.store.Restore(ctx, person, id, next)
	if err == nil {
		s.logger.Info("恢复了提醒", "id", id, "person", person, "next", next.In(s.location))
		s.Poke()
	}
	return reminder, err
}

// Get 取 person 的一条提醒（取消了的也算）；没有返回 ErrNotFound。
func (s *Scheduler) Get(ctx context.Context, person string, id int64) (Reminder, error) {
	return s.store.Get(ctx, person, id)
}

// Location 是推算钟点、给模型看时间用的时区。
func (s *Scheduler) Location() *time.Location { return s.location }

// Now 是调度眼里的现在（测试里可以换）。
func (s *Scheduler) Now() time.Time { return s.now() }

// Run 到点开口，直到 ctx 结束。服务端重启后先把到了点的处理掉（CatchUpWindow 以内的补说，更早的记成错过）。
func (s *Scheduler) Run(ctx context.Context) {
	for {
		timer := time.NewTimer(s.handle(ctx))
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

// handle 处理到了点的提醒、该催的，再把错过了的放进主对话；返回睡多久再看。
func (s *Scheduler) handle(ctx context.Context) time.Duration {
	sleep := min(s.handleDue(ctx), s.handleNags(ctx))
	if !s.postMissed(ctx) {
		sleep = min(sleep, s.retry)
	}
	return sleep
}

// handleDue 处理到了点的提醒，返回睡多久再看。读库出错时记警告，过 retry 再试。
func (s *Scheduler) handleDue(ctx context.Context) time.Duration {
	now := s.now()
	due, err := s.store.Due(ctx, now)
	if err != nil {
		s.logger.Warn("读到点的提醒失败：过一会儿再试", "err", err)
		return s.retry
	}
	waiting := false
	sleep := maxSleep
	for _, reminder := range due {
		occurrence, pending := s.pendingOccurrence(reminder)
		if !pending {
			continue
		}
		if early := occurrence.Sub(now); early > 0 { // 这一次说过了（还没写进库），下一次还没到
			sleep = min(sleep, early)
			continue
		}
		if late := now.Sub(occurrence); late > CatchUpWindow {
			s.missed(ctx, reminder, occurrence, now)
			continue
		}
		if !s.announce(ctx, reminder, occurrence) {
			waiting = true
		}
	}
	// 「说过了」先都写进去，再重新挂：没写进去的那条看着还没说，重新挂会照旧留着它
	if !s.recordSpoken(ctx) || !s.rearmUnasked(ctx) {
		waiting = true
	}
	next, ok, err := s.store.NextDue(ctx, now) // 只看还没到的：已经交出去、正在等结果的不算，不然会一直睡过后面几条
	switch {
	case err != nil:
		s.logger.Warn("读下一次到点失败：过一会儿再试", "err", err)
		return s.retry
	case ok:
		nextDue.Record(ctx, float64(next.Unix()))
	default:
		nextDue.Record(ctx, 0)
	}
	if ok && next.After(now) {
		sleep = min(sleep, next.Sub(now))
	}
	if waiting {
		sleep = min(sleep, s.retry)
	}
	return sleep
}

// pendingOccurrence 是这条到了点的提醒该说哪一次：一般就是库里写的那一次；那一次说过了、还没写进库的，看内存里的下一次。
// 正在说的、没有下一次的返回 false。
func (s *Scheduler) pendingOccurrence(reminder Reminder) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.inFlight[reminder.ID]; busy {
		return time.Time{}, false
	}
	if record, ok := s.unrecorded[reminder.ID]; ok && record.stored.Equal(reminder.NextAt) {
		return record.next, !record.next.IsZero()
	}
	return reminder.NextAt, true
}

// recordSpoken 补写还没记下的「说过了」；还有没写进去的返回 false（过 retry 再试）。正在说下一次的先不写：说完一起记。
func (s *Scheduler) recordSpoken(ctx context.Context) bool {
	s.mu.Lock()
	records := maps.Clone(s.unrecorded)
	maps.DeleteFunc(records, func(id int64, _ spokenRecord) bool { _, busy := s.inFlight[id]; return busy })
	s.mu.Unlock()
	for id, record := range records {
		if err := s.store.Spoken(ctx, id, record.stored, record.at, record.next); err != nil {
			return false // 库还写不进：别的也一样
		}
		s.forgetUnrecorded(id)
		s.logger.Info("补记下提醒已说出", "id", id, "spoken", record.at.In(s.location), "next", formatNext(record.next, s.location))
	}
	return true
}

// rearmUnasked 把没问到下一次到点的日程重新挂一遍；还有没挂成的返回 false（过 retry 再试）。
func (s *Scheduler) rearmUnasked(ctx context.Context) bool {
	s.mu.Lock()
	pending := slices.Collect(maps.Keys(s.unasked))
	s.mu.Unlock()
	if len(pending) == 0 {
		return true
	}
	events := s.calendar()
	if events == nil {
		return true
	}
	done := true
	for _, eventID := range pending {
		if err := events.Rearm(ctx, eventID); err != nil {
			s.logger.Warn("重新挂日程的提醒还没成：过一会儿再试", "event", eventID, "err", err)
			done = false
			continue
		}
		s.mu.Lock()
		delete(s.unasked, eventID)
		s.mu.Unlock()
		s.logger.Info("日程的提醒重新挂上了", "event", eventID)
	}
	return done
}

// calendar 是接上的日历（没接时为 nil）。
func (s *Scheduler) calendar() EventAlerts {
	s.eventsMu.RLock()
	defer s.eventsMu.RUnlock()
	return s.events
}

// announce 把到了点的这一次（occurrence）交给 Announcer；交不出去（没有在线的终端）返回 false，之后再试。
func (s *Scheduler) announce(ctx context.Context, reminder Reminder, occurrence time.Time) bool {
	line := s.textNow(ctx, reminder, occurrence)
	s.mu.Lock()
	s.inFlight[reminder.ID] = occurrence
	s.mu.Unlock()
	announcement := s.announcement(reminder, occurrence, line)
	announcement.Done = func(outcome brain.AnnouncementOutcome) { s.finished(reminder, occurrence, outcome) }
	if s.announcer.Announce(announcement) {
		return true
	}
	s.mu.Lock()
	delete(s.inFlight, reminder.ID)
	first := !s.waiting[reminder.ID]
	s.waiting[reminder.ID] = true
	s.mu.Unlock()
	if first {
		s.logger.Warn("提醒到点了，没有在线的终端：终端连上就补说", "id", reminder.ID, "person", reminder.Person,
			"due", occurrence.In(s.location), "catch_up_until", occurrence.Add(CatchUpWindow).In(s.location))
	}
	return false
}

// announcement 是这一次要告诉他的。
func (s *Scheduler) announcement(reminder Reminder, occurrence time.Time, line brain.AnnouncementLine) brain.Announcement {
	about := fmt.Sprintf("到点提醒 #%d（定的时间是 %s）", reminder.ID, occurrence.In(s.location).Format("1月2日 15:04"))
	outreach := messageFor(reminder, occurrence)
	outreach.Target.OccurrenceStart, outreach.Important = line.OccurrenceStart, line.Important
	return brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: reminder.Person, Text: line.Text, Language: line.Language,
		FromOutside: line.FromOutside, Outreach: outreach, About: about, Note: about + "：下面这句是 haro 自己说出来的提醒，不是在回答主人。"}
}

// messageFor 是这一次对着哪一条「找你」。没挂在日程上的（很早以前、日历没接上时定的）没有日程可以点开。
func messageFor(reminder Reminder, occurrence time.Time) *brain.Outreach {
	event := reminder.EventID
	if event == "" {
		event = fmt.Sprintf("r%d", reminder.ID)
	}
	message := outreach.ReminderMessage(event, reminder.Lead, occurrence)
	message.Target.ID = reminder.EventID
	return message
}

// earlyBy：手机的钟比服务端快一点时，通知可能比到点早响这么多。定值
const earlyBy = time.Minute

// Pending 判断编号是 messageID 的那条「找你」，是不是这个人到了点（差不多到了）、家里还没说完的一次提醒：手机上的通知先响了、他先点了
// 「知道了」时用。还早的、改了时间的、删了的都不算。
func (s *Scheduler) Pending(ctx context.Context, person, messageID string) (bool, error) {
	active, err := s.store.Active(ctx, person)
	if err != nil {
		return false, err
	}
	latest := s.now().Add(earlyBy)
	return slices.ContainsFunc(active, func(reminder Reminder) bool {
		return !reminder.NextAt.After(latest) && messageFor(reminder, reminder.NextAt).ID == messageID
	}), nil
}

// postMissedWithin：错过了这么久以内的提醒才放进主对话，更早的只在他下次开口时说（Brief）。主对话按放进去的先后排：几天、几个月前该说的
// 混在今天的话里，看着像刚发生的，「找你的」也一下子多出一堆。一天：昨天这时候以后的事，今天看到还有用。定值
const postMissedWithin = 24 * time.Hour

// missedPost 是要放进主对话的一件错过了的事。
type missedPost struct {
	due  time.Time   // 本该什么时候说
	post func() bool // 现在还放不了时返回 false
}

// postMissed 把错过了的提醒、催放进主对话，先该说的在前；现在还放不了的返回 false。
func (s *Scheduler) postMissed(ctx context.Context) bool {
	if s.poster == nil {
		return true
	}
	missed, done := s.missedReminders(ctx)
	nags, nagsRead := s.missedNags(ctx)
	missed, done = append(missed, nags...), done && nagsRead
	slices.SortStableFunc(missed, func(a, b missedPost) int { return a.due.Compare(b.due) })
	for _, one := range missed {
		if !one.post() {
			done = false
		}
	}
	return done
}

// missedReminders 是错过了、还没告诉主人、也没放进主对话的提醒（每一次只放一条）；没读出来返回 false。每次都从库里读：放之前重启了也不丢。
func (s *Scheduler) missedReminders(ctx context.Context) ([]missedPost, bool) {
	missed, err := s.store.AllUnannounced(ctx)
	if err != nil {
		s.logger.Warn("读错过的提醒失败：过一会儿再放进主对话", "err", err)
		return nil, false
	}
	now := s.now()
	s.mu.Lock()
	known := make(map[missedAlert]bool, len(missed))
	var pending []Reminder
	for _, reminder := range missed {
		alert := missedAlert{reminder.ID, reminder.MissedAt.Unix()}
		if known[alert] = true; !s.posted[alert] && now.Sub(reminder.MissedAt) <= postMissedWithin {
			pending = append(pending, reminder)
		}
	}
	s.posted = known // 告诉过主人的不用再记着
	s.mu.Unlock()
	posts := make([]missedPost, 0, len(pending))
	for _, reminder := range pending {
		posts = append(posts, missedPost{due: reminder.MissedAt, post: func() bool {
			alert := missedAlert{reminder.ID, reminder.MissedAt.Unix()}
			announcement := s.announcement(reminder, reminder.MissedAt, s.textNow(ctx, reminder, reminder.MissedAt))
			announcement.Done = func(outcome brain.AnnouncementOutcome) {
				if outcome == brain.AnnouncementDropped {
					s.forgetPosted(alert)
					time.AfterFunc(s.retry, s.Poke)
				}
			}
			if s.poster.PostMissed(announcement, reminder.MissedAt) {
				return true
			}
			s.forgetPosted(alert)
			return false
		}})
	}
	return posts, true
}

func (s *Scheduler) forgetPosted(alert missedAlert) {
	s.mu.Lock()
	delete(s.posted, alert)
	s.mu.Unlock()
}

// textNow 是现在说的话：挂在日程上的问日历（「还有多久」按现在算）；问不到时用挂的时候存下的那句，总比不说好。
func (s *Scheduler) textNow(ctx context.Context, reminder Reminder, occurrence time.Time) brain.AnnouncementLine {
	events := s.calendar()
	if reminder.EventID == "" || events == nil {
		return brain.AnnouncementLine{Text: reminder.Text, FromOutside: reminder.FromOutside}
	}
	line, ok, err := events.AlertText(ctx, reminder.EventID, reminder.Lead, occurrence)
	if err != nil {
		s.logger.Warn("没问到日历现在该说的话：照挂的时候存下的说", "id", reminder.ID, "event", reminder.EventID, "err", err)
	}
	if err != nil || !ok { // 是谁写的、要不要紧也问不到：从严（日程没了的不算要紧）
		return brain.AnnouncementLine{Text: reminder.Text, FromOutside: true, Important: err != nil}
	}
	return line
}

// finished 是一次开口的结果（在会话的 goroutine 里调用）：说出来了（或响了一声、照他定的只放进主对话）就记下、算下一次；
// 没能说就留着，调度循环之后再试（还在 CatchUpWindow 以内的话）。
func (s *Scheduler) finished(reminder Reminder, occurrence time.Time, outcome brain.AnnouncementOutcome) {
	s.mu.Lock()
	caughtUp := s.waiting[reminder.ID]
	if outcome != brain.AnnouncementDropped {
		delete(s.waiting, reminder.ID)
	}
	s.mu.Unlock()
	defer s.Poke()
	// 记下「说过了」（或者没记成）之后才从「交出去了」里拿掉：先拿掉的话，这期间调度被叫醒会看到它到了点、没说过，再交一遍
	defer func() {
		s.mu.Lock()
		delete(s.inFlight, reminder.ID)
		s.mu.Unlock()
	}()
	if outcome == brain.AnnouncementDropped {
		s.logger.Warn("提醒没能说出来：之后再试", "id", reminder.ID)
		return
	}
	now := s.now()
	caughtUp = caughtUp || now.Sub(occurrence) > caughtUpLate
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	next := s.nextAfter(ctx, reminder, occurrence, now)
	if err := s.store.Spoken(ctx, reminder.ID, reminder.NextAt, now, next); err != nil {
		// 写不进库就记在内存里，之后只补写；补上之前重启了的话会再说一遍（宁可多说一遍，不能悄悄不说）
		s.logger.Error("记下提醒已说出失败：之后补写", "id", reminder.ID, "retry", s.retry, "err", err)
		s.mu.Lock()
		s.unrecorded[reminder.ID] = spokenRecord{stored: reminder.NextAt, at: now, next: next}
		s.mu.Unlock()
	} else {
		s.forgetUnrecorded(reminder.ID)
	}
	if outcome == brain.AnnouncementPosted {
		s.logger.Info("提醒没出声，放进了主对话", "id", reminder.ID, "next", formatNext(next, s.location))
		return
	}
	spoken.Add(ctx, 1, metric.WithAttributes(attribute.Bool("haro.reminder.chimed", outcome == brain.AnnouncementChimed),
		attribute.Bool("haro.reminder.caught_up", caughtUp)))
	s.logger.Info("提醒说出来了", "id", reminder.ID, "chimed", outcome == brain.AnnouncementChimed, "caught_up", caughtUp,
		"next", formatNext(next, s.location))
}

// forgetUnrecorded：这条的「说过了」不用再补写了（写进去了更新的）。
func (s *Scheduler) forgetUnrecorded(id int64) {
	s.mu.Lock()
	delete(s.unrecorded, id)
	s.mu.Unlock()
}

// missed 记下这一次（occurrence）错过了（到点后超过 CatchUpWindow 还没说出来）：主人下次开口时告诉他；重复的接着算下一次。
func (s *Scheduler) missed(ctx context.Context, reminder Reminder, occurrence, now time.Time) {
	next := s.nextAfter(ctx, reminder, occurrence, now)
	if err := s.store.Missed(ctx, reminder.ID, occurrence, next); err != nil {
		s.logger.Error("记下提醒错过了失败", "id", reminder.ID, "err", err)
		return
	}
	s.forgetUnrecorded(reminder.ID)
	s.mu.Lock()
	delete(s.waiting, reminder.ID)
	s.mu.Unlock()
	missedCount.Add(ctx, 1)
	s.logger.Warn("提醒错过了（一直没有在线的终端）：主人下次开口时告诉他", "id", reminder.ID, "person", reminder.Person,
		"due", occurrence.In(s.location), "next", formatNext(next, s.location))
}

// nextAfter 是这一次（occurrence）之后、现在之后的下一次到点；一次性的、或规则到头了为零值。
// 挂在日程上的问日历（重复规则在日历那边）。
func (s *Scheduler) nextAfter(ctx context.Context, reminder Reminder, occurrence, now time.Time) time.Time {
	from := occurrence
	if now.After(from) {
		from = now
	}
	if reminder.EventID != "" {
		events := s.calendar()
		if events == nil {
			return time.Time{}
		}
		next, ok, err := events.NextAlert(ctx, reminder.EventID, reminder.Lead, from)
		if err != nil {
			s.logger.Warn("没问到日历下一次到点：过一会儿重新挂这条日程的提醒", "id", reminder.ID, "event", reminder.EventID, "err", err)
			s.mu.Lock()
			s.unasked[reminder.EventID] = true
			s.mu.Unlock()
			return time.Time{}
		}
		if !ok {
			return time.Time{}
		}
		return next
	}
	if !reminder.Repeats() {
		return time.Time{}
	}
	rule, err := parseRecurrence(reminder.Rule, reminder.StartsAt, s.location)
	if err != nil { // 定的时候校验过：只会是库里的数据坏了
		s.logger.Error("提醒的重复规则解析失败：不再重复", "id", reminder.ID, "rule", reminder.Rule, "err", err)
		return time.Time{}
	}
	next, ok := rule.after(from)
	if !ok {
		return time.Time{}
	}
	return next
}

// Brief 实现 brain.Briefer：这个人错过了的提醒，附在这一轮的情况说明里；他听完这一轮才标成已告诉。
// 附上的那一轮被打断，最多再附上一次（brain.BriefingCuts），之后当告诉过了。
// 话是看得到别人写的内容时写下的（问不到是谁写的也算）只写编号和时间：情况说明不算看过别人写的内容，不能带着那些字。
func (s *Scheduler) Brief(person string) brain.Briefing {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	missed, err := s.store.Unannounced(ctx, person)
	if err != nil {
		s.logger.Warn("读错过的提醒失败：这一轮不提", "person", person, "err", err)
		return brain.Briefing{}
	}
	var lines, basis []string
	var ids, givenUp []int64
	var told, dropped []*brain.Outreach
	for _, reminder := range missed {
		message := messageFor(reminder, reminder.MissedAt)
		if s.cuts.Exhausted(reminder.ID) {
			givenUp, dropped = append(givenUp, reminder.ID), append(dropped, message)
			continue
		}
		words := "「" + reminder.Text + "」"
		if s.textNow(ctx, reminder, reminder.MissedAt).FromOutside {
			words = "（照网页、邮件之类定的，要说是什么先查那时候的日程）"
		}
		earlier := ""
		if s.poster != nil {
			earlier = s.poster.EarlierMisses(person, message)
		}
		fact := fmt.Sprintf("提醒 #%d%s本该在 %s 说，那时没有在线的终端，没能说出来%s。", reminder.ID, words, reminder.MissedAt.In(s.location).Format("1月2日 15:04"), earlier)
		line := fact + "先回答主人这次说的话，再顺便告诉他一声。"
		if s.cuts.Count(reminder.ID) > 0 {
			line += brain.CutNote
		}
		lines, basis = append(lines, line), append(basis, fact)
		ids, told = append(ids, reminder.ID), append(told, message)
	}
	if len(givenUp) > 0 {
		s.logger.Info("错过的提醒附上了几次都被打断：当告诉过了", "ids", givenUp)
		s.missTold(person, givenUp, dropped)
	}
	if len(lines) == 0 {
		return brain.Briefing{}
	}
	return brain.Briefing{Lines: lines, Basis: basis, Delivered: func() { s.missTold(person, ids, told) }, Interrupted: func() { s.cuts.Add(ids) }}
}

// missTold 记下这几条错过的提醒（主对话里对着 messages）已经告诉主人了。
func (s *Scheduler) missTold(person string, ids []int64, messages []*brain.Outreach) {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	if err := s.store.MissTold(ctx, ids...); err != nil {
		s.logger.Warn("标记错过的提醒已告诉失败：之后会再说一次", "ids", ids, "err", err)
		return
	}
	s.cuts.Forget(ids)
	if s.poster != nil {
		s.poster.MissedTold(person, messages)
	}
}

func formatNext(next time.Time, location *time.Location) string {
	if next.IsZero() {
		return "不再到点"
	}
	return next.In(location).Format(time.RFC3339)
}

// storeTimeout：结果回调和情况说明里读写库最多等这么久（库在本机，正常几毫秒）；定值
const storeTimeout = 2 * time.Second

// caughtUpLate：到点后超过这么久才说出来的算补说（指标用）：正常等主人说完、终端播完一般不到一分钟；定值
const caughtUpLate = time.Minute

var (
	meter       = otel.Meter("github.com/bukahou/haro/reminders")
	nextDue     = telemetry.MustGauge(meter, "haro.reminders.next_due", "最近一次到点的提醒是什么时候（Unix 秒；0 = 没有在用的）", "s")
	spoken      = telemetry.MustCounter(meter, "haro.reminders.spoken", "到点说出来的提醒（chimed = 合成用不了改播提示音；caught_up = 晚了才补说）")
	missedCount = telemetry.MustCounter(meter, "haro.reminders.missed", "错过的提醒（到点后一直没有在线的终端，超过补说的时间）")
)

// Forget 彻底删掉到期的日程的提醒（见 Store.Forget）。
func (s *Scheduler) Forget(ctx context.Context, eventIDs []string, before time.Time) error {
	return s.store.Forget(ctx, eventIDs, before)
}

// ErasePerson 删掉这个人的全部提醒（彻底删账号时用），调度马上重新看一遍（不会再响）。
func (s *Scheduler) ErasePerson(ctx context.Context, person string) error {
	if err := s.store.ErasePerson(ctx, person); err != nil {
		return err
	}
	s.Poke()
	return nil
}
