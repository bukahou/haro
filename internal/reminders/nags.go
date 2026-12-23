package reminders

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/telemetry"
)

// 催：到期那天还没办的事（明天一早就到期的，前一天晚上先说），几件并成一句说出来（internal/todos 实现 Nags）。什么时候催、催谁、说什么由它每次现算，这里没有存着的
// 一条提醒；怎么说出来和提醒一样：同一个调度循环、同一个 Announcer（只在本人账号的终端上，没有音箱的不算，正说着话的等一等），
// 到点后 CatchUpWindow 以内终端连上就补说，说过了写不进库的只补写。过了那半小时家里就不说了，只放进主对话：不记成错过（清单、情况说明里一直有）。

// Nags 是要办的（internal/todos 实现）。
type Nags interface {
	// DueNags 是 now 时该催、还没催过的：到了点、在 CatchUpWindow 以内，一个人最多一次。
	DueNags(ctx context.Context, now time.Time) ([]Nag, error)
	// MissedNags 是今天到了点、过了 CatchUpWindow 还没催成的，一个人最多一次。
	MissedNags(ctx context.Context, now time.Time) ([]Nag, error)
	// NextNag 是 after 之后（不含）最早可能要催的时候；不催的返回 false。
	NextNag(after time.Time) (time.Time, bool)
	// NagLine 是这一次现在说的话；都办完了、删了，过了那天的，话是空的（不用说了）。
	NagLine(ctx context.Context, nag Nag) (brain.AnnouncementLine, error)
	// NagSpoken 记下这一次在 at 说过了：重启以后也不再说。
	NagSpoken(ctx context.Context, nag Nag, at time.Time) error
}

// Nag 是要催一个人的一次；At 是定好的那个时刻（UTC）。
type Nag struct {
	Person string
	At     time.Time
}

// nagDesk 是催说到哪了：和提醒的 inFlight、waiting、unrecorded 是同样的意思，按人和时刻记。
type nagDesk struct {
	mu         sync.Mutex
	source     Nags // nil = 没接
	inFlight   map[Nag]bool
	waiting    map[Nag]bool
	unrecorded map[Nag]time.Time // 说过了、还没写进库的 → 什么时候说的
}

// UseNags 接上要办的：到期那天没办的按它说的时候催。Run 之前调用。
func (s *Scheduler) UseNags(nags Nags) {
	s.nags.mu.Lock()
	defer s.nags.mu.Unlock()
	s.nags.source, s.nags.inFlight, s.nags.waiting, s.nags.unrecorded = nags, map[Nag]bool{}, map[Nag]bool{}, map[Nag]time.Time{}
}

// begin 开始说这一次；正在说的、说过了只差写进库的返回 false。
func (d *nagDesk) begin(nag Nag) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, spoken := d.unrecorded[nag]; spoken || d.inFlight[nag] {
		return false
	}
	d.inFlight[nag] = true
	return true
}

// undelivered：没有能说的终端，之后再试；第一次返回 true。
func (d *nagDesk) undelivered(nag Nag) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	first := !d.waiting[nag]
	delete(d.inFlight, nag)
	d.waiting[nag] = true
	return first
}

// forgetOld 去掉早就过了的：不会再说，也不用再记了。
func (d *nagDesk) forgetOld(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for nag := range d.waiting {
		if now.Sub(nag.At) > CatchUpWindow {
			delete(d.waiting, nag)
		}
	}
	for nag := range d.unrecorded {
		if now.Sub(nag.At) > CatchUpWindow {
			delete(d.unrecorded, nag)
		}
	}
}

// handleNags 说该催的，返回睡多久再看。
func (s *Scheduler) handleNags(ctx context.Context) time.Duration {
	source := s.nags.source
	if source == nil {
		return maxSleep
	}
	now := s.now()
	s.nags.forgetOld(now)
	retry := !s.recordNags(ctx)
	due, err := source.DueNags(ctx, now)
	if err != nil {
		s.logger.Warn("看有没有要催的失败：过一会儿再试", "err", err)
		retry = true
	}
	for _, nag := range due {
		if s.nags.begin(nag) && !s.announceNag(nag) {
			retry = true
		}
	}
	sleep := maxSleep
	if next, ok := source.NextNag(now); ok {
		sleep = min(sleep, next.Sub(now))
	}
	if retry {
		sleep = min(sleep, s.retry)
	}
	return sleep
}

// nagAnnouncement 是这一次要告诉他的：话到真的要说时才定。
func (s *Scheduler) nagAnnouncement(nag Nag) brain.Announcement {
	latest := func() (brain.AnnouncementLine, error) {
		ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
		defer cancel()
		return s.nags.source.NagLine(ctx, nag)
	}
	return brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: nag.Person, Latest: latest, Outreach: outreach.TodoMessage(nag.At),
		About: "到点的催办（到期了、明天一早就到期的，还没打勾的事）",
		Note:  "到点的催办：下面这句是 haro 自己说出来的（到期了、明天一早就到期的，还没打勾的事），不是在回答主人。",
		Done:  func(outcome brain.AnnouncementOutcome) { s.nagFinished(nag, outcome) }}
}

// missedNags 是过了半小时还没催成的：放进主对话，记成催过了；没问到返回 false。
func (s *Scheduler) missedNags(ctx context.Context) ([]missedPost, bool) {
	if s.nags.source == nil {
		return nil, true
	}
	missed, err := s.nags.source.MissedNags(ctx, s.now())
	if err != nil {
		s.logger.Warn("看有没有没催成的失败：过一会儿再看", "err", err)
		return nil, false
	}
	var posts []missedPost
	for _, nag := range missed {
		if !s.nags.begin(nag) {
			continue
		}
		posts = append(posts, missedPost{due: nag.At, post: func() bool {
			if s.poster.PostMissed(s.nagAnnouncement(nag), nag.At) {
				return true
			}
			s.nags.mu.Lock()
			delete(s.nags.inFlight, nag)
			s.nags.mu.Unlock()
			return false
		}})
	}
	return posts, true
}

// announceNag 把这一次交给 Announcer；交不出去返回 false，之后再试。
func (s *Scheduler) announceNag(nag Nag) bool {
	if s.announcer.Announce(s.nagAnnouncement(nag)) {
		return true
	}
	if s.nags.undelivered(nag) {
		s.logger.Warn("该催了，没有能说的终端：终端连上就补说", "person", nag.Person, "due", nag.At.In(s.location),
			"catch_up_until", nag.At.Add(CatchUpWindow).In(s.location))
	}
	return false
}

// nagFinished 是一次催的结果（在会话的 goroutine 里调用）。
func (s *Scheduler) nagFinished(nag Nag, outcome brain.AnnouncementOutcome) {
	if outcome == brain.AnnouncementDropped {
		defer time.AfterFunc(s.retry, s.Poke) // 会话断了、没问到该说什么：等一会儿再试，不马上反复试（终端再连上时照样马上看）
	} else {
		defer s.Poke()
	}
	now, spokenNow := s.now(), outcome != brain.AnnouncementDropped && outcome != brain.AnnouncementMoot
	var err error
	if spokenNow {
		ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
		defer cancel()
		err = s.nags.source.NagSpoken(ctx, nag, now)
	}
	s.nags.mu.Lock()
	caughtUp := s.nags.waiting[nag] || now.Sub(nag.At) > caughtUpLate
	if outcome != brain.AnnouncementDropped {
		delete(s.nags.waiting, nag)
	}
	if err != nil {
		s.nags.unrecorded[nag] = now
	}
	delete(s.nags.inFlight, nag) // 记下（或者没记成）之后才拿掉：先拿掉的话，这期间调度醒来会再说一遍
	s.nags.mu.Unlock()
	switch {
	case outcome == brain.AnnouncementDropped:
		s.logger.Warn("催没能说出来：之后再试", "person", nag.Person, "due", nag.At.In(s.location))
		return
	case !spokenNow:
		s.logger.Info("要催的都办完了：不说了", "person", nag.Person, "due", nag.At.In(s.location))
		return
	case err != nil:
		s.logger.Error("记下催过了失败：之后补写", "person", nag.Person, "retry", s.retry, "err", err)
	}
	if outcome == brain.AnnouncementPosted {
		s.logger.Info("催没出声，放进了主对话", "person", nag.Person, "due", nag.At.In(s.location))
		return
	}
	nagsSpoken.Add(context.Background(), 1, metric.WithAttributes(attribute.Bool("haro.reminder.chimed", outcome == brain.AnnouncementChimed),
		attribute.Bool("haro.reminder.caught_up", caughtUp)))
	s.logger.Info("催过了", "person", nag.Person, "due", nag.At.In(s.location), "chimed", outcome == brain.AnnouncementChimed, "caught_up", caughtUp)
}

// recordNags 补写还没记下的「催过了」；还有没写进去的返回 false。
func (s *Scheduler) recordNags(ctx context.Context) bool {
	s.nags.mu.Lock()
	records := make(map[Nag]time.Time, len(s.nags.unrecorded))
	for nag, at := range s.nags.unrecorded {
		records[nag] = at
	}
	s.nags.mu.Unlock()
	var failed error
	for nag, at := range records {
		if err := s.nags.source.NagSpoken(ctx, nag, at); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		s.nags.mu.Lock()
		delete(s.nags.unrecorded, nag)
		s.nags.mu.Unlock()
		s.logger.Info("补记下催过了", "person", nag.Person, "due", nag.At.In(s.location))
	}
	return failed == nil
}

var nagsSpoken = telemetry.MustCounter(meter, "haro.reminders.nags", "催过几次（到期那天没办完的；chimed、caught_up 同 haro.reminders.spoken）")
