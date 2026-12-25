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
//     又变回上次告诉的那样了就不说（话题、邮箱来的每一条都是新的，没有变回去的事）；说之前又变成他不要的样子了的（降到过 9,500，又涨回去了），两样都说。
//   - 邮箱的（Kind.OwnerOnly）：家里最多响一声；告诉他的那句只说来了几封，发件人、标题都不写 —— 主对话里谁问起来都说不出内容，要看过这一件
//     （list_watches，认出本人才给）才知道；App 里另外给（ToldLines）。
//   - 等到了就停的（Watch.Once）：等到的那次马上说，那句里写着不再盯了。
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
	case w.TellNow || p.Stopped == StoppedDone || p.ToldAt.IsZero():
		return time.Time{}, true
	}
	told := p.ToldAt.In(s.opts.Location)
	next := time.Date(told.Year(), told.Month(), told.Day()+1, 0, 0, 0, 0, s.opts.Location)
	if quiet, ends := s.opts.Quiet.Of(w.Person).Daily().At(next); quiet {
		next = ends
	}
	return next, true
}

// tell 交给「找主人」的那一处；已经交出去、还没有结果的不重复交。listed 是刚才读出来的，可能是告诉过他、还没存下之前的样子：真要说之前照存着的再看一次，
// 不然同一天会说两遍。
func (s *Service) tell(listed Watch) {
	id := listed.ID
	s.mu.Lock()
	taken := s.telling[id]
	s.telling[id] = true
	s.mu.Unlock()
	if taken {
		return
	}
	release := func() {
		s.mu.Lock()
		delete(s.telling, id)
		s.mu.Unlock()
	}
	w, err := s.stored(id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.logger.Warn("盯着的：没读出来，过一会儿再告诉他", "id", id, "err", err)
		release()
		time.AfterFunc(s.opts.Retry, s.Wake)
		return
	}
	if at, pending := s.tellAt(w); err != nil || !pending || at.After(s.opts.Now()) {
		release()
		s.Wake()
		return
	}
	done := func(record func(p *Progress), upTo int64) {
		err := s.record(id, record, upTo, w.Progress.Unsaid)
		release() // 存下了才放开
		if err != nil {
			s.logger.Error("盯着的：没记下告诉过他了，会再告诉一次", "id", id, "err", err)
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
func (s *Service) tellChange(w Watch, done func(func(*Progress), int64)) {
	message := outreach.WatchMessage(w.ID, w.Progress.Unsaid)
	said := w
	told := func(p *Progress) {
		if p.Unsaid <= said.Progress.Unsaid { // 说的这会儿又变了的，留着下次说
			p.Unsaid = 0
		}
		p.Baseline, p.ToldAt = said.Progress.Value, s.moment()
		if w.anyDay() {
			p.Memo = withTold(p.Memo, daysIn(said.Progress.Value))
		}
	}
	if s.opts.Reach.Posted(w.Person, message.ID) {
		s.looking.Go(func() { done(told, w.Progress.Unsaid) })
		return
	}
	about := fmt.Sprintf("盯着的 #%d 有变化", w.ID)
	if w.Kind.OwnerOnly() {
		about = fmt.Sprintf("盯着的 #%d（邮箱）来了新的信，内容没有写在这里：主人问起来，先看盯着的这一件", w.ID)
	}
	asked := outreach.Route("")
	if w.TellNow {
		asked = outreach.RouteSpeak
	}
	s.opts.Reach.Tell(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: w.Person, Language: w.Language, Outreach: message, OwnerOnly: w.Kind.OwnerOnly(), NoContent: w.Kind.OwnerOnly(),
		About: about, Note: about + "：下面这句是 haro 自己说出来的，不是在回答主人。",
		Latest: func() (brain.AnnouncementLine, error) {
			latest, unsaid, err := s.latest(w.ID)
			if errors.Is(err, ErrNotFound) { // 删了
				return brain.AnnouncementLine{}, nil
			}
			if err != nil {
				return brain.AnnouncementLine{}, err
			}
			said = latest
			return brain.AnnouncementLine{Text: s.words.Change(latest.Language, latest, unsaid), Language: latest.Language,
				FromOutside: latest.tellsOutside(unsaid) || latest.FromOutside}, nil
		},
		Done: func(outcome brain.AnnouncementOutcome) {
			if outcome == brain.AnnouncementMoot { // 又变回去了、删了：不用说
				done(func(p *Progress) {
					if p.Unsaid <= said.Progress.Unsaid {
						p.Unsaid = 0
					}
				}, 0)
				return
			}
			s.logger.Info("盯着的有变化，告诉他了", "id", w.ID, "check", said.Progress.Unsaid)
			done(told, said.Progress.Unsaid)
		}}, asked, s.opts.Now().Add(reminders.CatchUpWindow))
}

// tellsOutside 判断告诉他的那句里有没有别人写的字：邮箱的只说来了几封；网页、话题的带着看到的值，每一个都只是一个数时不算（onlyAmount）。
func (w Watch) tellsOutside(unsaid Unsaid) bool {
	if !w.Kind.Outside() || w.Kind.OwnerOnly() {
		return false
	}
	return !onlyAmount(w.Progress.Value) || w.news() == ChangeValue && !onlyAmount(w.Progress.Baseline) || unsaid.Latest != "" && !onlyAmount(unsaid.Latest)
}

// tellStopped 告诉他停下来了，只放 App。
func (s *Service) tellStopped(w Watch, done func(func(*Progress), int64)) {
	message := outreach.WatchStoppedMessage(w.ID, w.Progress.StoppedAt)
	told := func(p *Progress) { p.StopUnsaid = p.StopUnsaid && !p.StoppedAt.Equal(w.Progress.StoppedAt) }
	if s.opts.Reach.Posted(w.Person, message.ID) {
		s.looking.Go(func() { done(told, 0) })
		return
	}
	about := fmt.Sprintf("盯着的 #%d 停了", w.ID)
	s.opts.Reach.Tell(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: w.Person, Language: w.Language, Outreach: message, About: about,
		Text: s.words.StoppedNotice(w.Language, w), FromOutside: w.FromOutside,
		Done: func(brain.AnnouncementOutcome) { done(told, 0) }}, outreach.RouteApp, s.opts.Now())
}

// recordTimeout：告诉他前后读写库最多等多久。定值
const recordTimeout = 10 * time.Second

// Unsaid 是从上次告诉他以后他要的变化：一共几条，最新的那条看到的是什么（Check.Value）。
type Unsaid struct {
	Count  int
	Latest string
}

// stored 是库里存着的这一件；删了的返回 ErrNotFound。
func (s *Service) stored(id int64) (Watch, error) {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	return watchByID(ctx, s.store.db, id)
}

// latest 是这一件现在的样子，和还没告诉他的。
func (s *Service) latest(id int64) (w Watch, unsaid Unsaid, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	if w, err = watchByID(ctx, s.store.db, id); err != nil {
		return w, unsaid, err
	}
	unsaid, err = s.store.unsaid(ctx, id, w.Progress.Unsaid)
	return w, unsaid, err
}

// maxToldLines：一条消息里只在 App 给看的内容最多几行。定值
const maxToldLines = 10

// ToldLines 是 person 的一条「找你」（编号见 outreach.WatchMessage）里没写出来、只在 App 里给本人看的：盯邮箱告诉他来信的那条，每封的发件人和标题，新的在前。
// 别的消息没有。
func (s *Service) ToldLines(ctx context.Context, person, messageID, language string) ([]string, error) {
	id, check, ok := outreach.WatchCheckIn(messageID)
	if !ok {
		return nil, nil
	}
	w, err := s.Get(ctx, person, id)
	if errors.Is(err, ErrNotFound) || err == nil && !w.Kind.OwnerOnly() { // 删了的不再给看
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	checks, err := s.store.toldTogether(ctx, id, check, maxToldLines)
	lines := make([]string, 0, len(checks))
	for _, told := range checks {
		lines = append(lines, s.words.Value(language, w, told.Value))
	}
	return lines, err
}

// record 改看到哪了的几项；那一件已经没有了的不用记。upTo 不为 0 时记下到这一条为止都告诉过了，with 是哪条消息。
func (s *Service) record(id int64, change func(p *Progress), upTo, with int64) error {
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
		if err := markTold(ctx, tx, id, upTo, with); err != nil {
			return err
		}
		return saveProgress(ctx, tx, id, stored.Progress)
	})
}

// news 是从上次告诉他的到现在，还有没有要说的，说哪一种。
func (w Watch) news() Change {
	p := w.Progress
	if p.Unsaid == 0 || p.Changed == nil {
		return ChangeNone
	}
	if w.Kind.arrivals() {
		return ChangeEntries
	}
	if w.Kind == KindWeather {
		var now, before weatherReading
		if json.Unmarshal([]byte(p.Value), &now) != nil {
			return ChangeNone
		}
		_ = json.Unmarshal([]byte(p.Baseline), &before) // 还没告诉过、那时没有预报的是空的：当成不符合
		switch {
		case w.anyDay() && !(now.Met && p.untold()), !w.anyDay() && now.Met == before.Met: // 说之前又不符合了、又和上次告诉的一样了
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
