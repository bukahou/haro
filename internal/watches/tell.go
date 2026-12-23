package watches

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/reminders"
)

// 有他要的变化、停下来了，告诉他。走哪条路由 internal/outreach 定，这里定什么时候说：
//
//   - 说过「马上告诉我」的（TellNow）：每次有他要的变化都说，说出来。
//   - 别的：同一件一天最多告诉一次。今天告诉过、又变了的先记着（App 里点开那一件看得到），到第二天、安静时段过了，合成一条，从上次告诉的说到最新的；
//     又变回上次告诉的那样了就不说。
//   - 停下来（到期、连着几次读不到）：告诉一次，只放 App。
//
// 恰好一条靠编号：说的是哪一次看到的变化（outreach.WatchMessage）。说完、没来得及记下就重启的，主对话里已经有那一条，不再说。

// tellAt 是这一件什么时候告诉他；没有要告诉的 pending 为 false。
func (s *Service) tellAt(w Watch) (at time.Time, pending bool) {
	p := w.Progress
	switch {
	case p.StopUnsaid:
		return time.Time{}, true
	case p.Unsaid == 0:
		return time.Time{}, false
	case w.TellNow || p.ToldAt.IsZero():
		return time.Time{}, true
	}
	told := p.ToldAt.In(s.opts.Location)
	next := time.Date(told.Year(), told.Month(), told.Day()+1, 0, 0, 0, 0, s.opts.Location)
	if quiet, ends := s.opts.Quiet.Of(w.Person).Daily().At(next); quiet {
		next = ends
	}
	return next, true
}

// tell 交给「找主人」的那一处；已经交出去、还没有结果的不重复交。
func (s *Service) tell(w Watch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.telling[w.ID] {
		return
	}
	s.telling[w.ID] = true
	done := func(record func(p *Progress)) {
		s.mu.Lock()
		delete(s.telling, w.ID)
		s.mu.Unlock()
		if err := s.record(w.ID, record); err != nil {
			s.logger.Error("盯着的：没记下告诉过他了，会再告诉一次", "id", w.ID, "err", err)
			time.AfterFunc(s.opts.Retry, s.Wake)
			return
		}
		s.Wake()
	}
	if w.Progress.Unsaid != 0 { // 有变化的先说，停了的后说
		s.tellChange(w, done)
	} else {
		s.tellStopped(w, done)
	}
}

// tellChange 告诉他有变化：说的是真要说的那一刻最新的。
func (s *Service) tellChange(w Watch, done func(func(*Progress))) {
	message := outreach.WatchMessage(w.ID, w.Progress.Unsaid)
	said := w
	told := func(p *Progress) {
		if p.Unsaid <= said.Progress.Unsaid { // 说的这会儿又变了的，留着下次说
			p.Unsaid = 0
		}
		p.Baseline, p.ToldAt = said.Progress.Value, s.moment()
	}
	if s.opts.Reach.Posted(w.Person, message.ID) {
		s.looking.Go(func() { done(told) })
		return
	}
	about := fmt.Sprintf("盯着的 #%d 有变化", w.ID)
	asked := outreach.Route("")
	if w.TellNow {
		asked = outreach.RouteSpeak
	}
	s.opts.Reach.Tell(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: w.Person, Language: w.Language, Outreach: message,
		About: about, Note: about + "：下面这句是 haro 自己说出来的，不是在回答主人。",
		Latest: func() (brain.AnnouncementLine, error) {
			latest, err := s.latest(w.ID)
			if errors.Is(err, ErrNotFound) { // 删了
				return brain.AnnouncementLine{}, nil
			}
			if err != nil {
				return brain.AnnouncementLine{}, err
			}
			said = latest
			return brain.AnnouncementLine{Text: s.words.Change(latest.Language, latest), Language: latest.Language, FromOutside: latest.Kind == KindPage || latest.FromOutside}, nil
		},
		Done: func(outcome brain.AnnouncementOutcome) {
			if outcome == brain.AnnouncementMoot { // 又变回去了、删了：不用说
				done(func(p *Progress) {
					if p.Unsaid <= said.Progress.Unsaid {
						p.Unsaid = 0
					}
				})
				return
			}
			s.logger.Info("盯着的有变化，告诉他了", "id", w.ID, "check", said.Progress.Unsaid)
			done(told)
		}}, asked, s.opts.Now().Add(reminders.CatchUpWindow))
}

// tellStopped 告诉他停下来了，只放 App。
func (s *Service) tellStopped(w Watch, done func(func(*Progress))) {
	message := outreach.WatchStoppedMessage(w.ID, w.Progress.StoppedAt)
	told := func(p *Progress) { p.StopUnsaid = p.StopUnsaid && !p.StoppedAt.Equal(w.Progress.StoppedAt) }
	if s.opts.Reach.Posted(w.Person, message.ID) {
		s.looking.Go(func() { done(told) })
		return
	}
	about := fmt.Sprintf("盯着的 #%d 停了", w.ID)
	s.opts.Reach.Tell(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: w.Person, Language: w.Language, Outreach: message, About: about,
		Text: s.words.StoppedNotice(w.Language, w), FromOutside: w.FromOutside,
		Done: func(brain.AnnouncementOutcome) { done(told) }}, outreach.RouteApp, s.opts.Now())
}

// recordTimeout：告诉他前后读写库最多等多久。定值
const recordTimeout = 10 * time.Second

func (s *Service) latest(id int64) (Watch, error) {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	return watchByID(ctx, s.store.db, id)
}

// record 改看到哪了的几项；那一件已经没有了的不用记。
func (s *Service) record(id int64, change func(p *Progress)) error {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	return s.within(ctx, func(tx *sql.Tx) error {
		stored, err := oneWatch(queryWatches(ctx, tx, `w.id = ?`, id)) // 刚删的也记：找回来以后不再说一遍
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		change(&stored.Progress)
		return saveProgress(ctx, tx, id, stored.Progress)
	})
}

// news 是从上次告诉他的到现在，还有没有要说的，说哪一种。
func (w Watch) news() Change {
	p := w.Progress
	if p.Unsaid == 0 || p.Changed == nil {
		return ChangeNone
	}
	if w.Kind == KindWeather {
		var now, before weatherReading
		if json.Unmarshal([]byte(p.Value), &now) != nil {
			return ChangeNone
		}
		_ = json.Unmarshal([]byte(p.Baseline), &before) // 还没告诉过、那时没有预报的是空的：当成不符合
		switch {
		case !w.Target.Weather.All && !now.Met, w.Target.Weather.All && now.Met == before.Met: // 说之前又不符合了、又和上次告诉的一样了
			return ChangeNone
		case now.Met:
			return ChangeMet
		}
		return ChangeUnmet
	}
	if sameText(p.Value, p.Baseline) {
		return ChangeNone
	}
	return p.Changed.Change
}
