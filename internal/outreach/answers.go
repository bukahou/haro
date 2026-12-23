package outreach

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
)

// 要紧的提醒（calendar.Event.Important）要有人应：说完（响完）AnswerWait 没人应就再说一遍，再过 AnswerWait 还没人应就标「没确认」，
// 他下次开口时告诉他（Brief）。
//
// 什么算应了，只看结构，不看说了什么：
//   - 在 App、手机的通知上点了「知道了」（Acknowledge；家里还没说就先点了的，家里不再出声）；
//   - 从开口那一刻起，本人在这个账号任一台终端上说了话（Spoke）。只放进 App 的那种家里没人听见，不算；
//   - 那条日程删了、改了时间、去掉了这个提醒、改成不要紧了（EventChanged，再说、标没确认之前也各看一遍）。
//
// 该再说、该标的时刻都在对话库的 outreach 表里：重启以后接着等。写在哪一步之间重启：
//   - 说完、还没记下在等：调度那边也还没记下说过了，重启以后从头来一遍；
//   - 记下在等了、调度还没记下说过了：重启以后调度再交来，这里认得已经告诉过，不再说；
//   - 第二遍说完、还没记下：重启以后再说一次（宁可多说）；
//   - 该再说的时候服务端停着：起来以后 AnswerWait 以内终端连上就说，停了 CatchUpWindow 以上的不再说，直接标没确认。
//
// 第二遍还是同一条：不多一轮，也不改原来那一轮（brain.Announcement.Again）；只有第一遍没说完整的，改成说完整的样子。

// AnswerWait：说完、响完以后等他多久。来历：用户 2026-12-22 定的「没人应过 5 分钟再说一次」（D43）
const AnswerWait = 5 * time.Minute

// CatchUpWindow：该出声的时候出不了声（服务端重启、终端断线），这么久以内补上，更晚的不再出声。
// 来历：用户 2026-11-22 裁定 D6（例子即 30 分钟）
const CatchUpWindow = 30 * time.Minute

// 第一遍是怎么告诉的（存进 outreach.told_how）。
const (
	howSpoken   = "speak"
	howChimed   = "chime"
	howApp      = "app"      // 家里没出声，只放进主对话
	howMissed   = "missed"   // 那时没能说成，过后只放进主对话
	howAnswered = "answered" // 家里还没说，他先点了「知道了」；不存
)

// Records 是对话库里「找你」的记录（conversationstore.SQLiteStore 实现）：看没看过、要紧的有没有人应。
type Records interface {
	MarkOutreachSeen(ctx context.Context, person string, ids []string, at time.Time) ([]brain.Outreach, error)
	OutreachMessageOf(ctx context.Context, person, id string) (conversationstore.OutreachMessage, bool, error)
	OutreachStanding(ctx context.Context, person, id string) (told, answered bool, err error)
	AwaitOutreachAnswer(ctx context.Context, person, id, how string, again, giveUp time.Time) error
	OutreachSaidAgain(ctx context.Context, person, id string, at, giveUp time.Time) error
	GiveUpOutreachAnswer(ctx context.Context, person, id, how string, at time.Time) error
	AcknowledgeOutreach(ctx context.Context, person, id string, at time.Time, seen bool) (bool, error)
	AcknowledgeEarly(ctx context.Context, person, id string, at time.Time) error
	AcknowledgeHeard(ctx context.Context, person string, at time.Time, hows ...string) ([]string, error)
	AwaitingOutreach(ctx context.Context) ([]conversationstore.OutreachMessage, error)
	UnconfirmedOutreach(ctx context.Context, person, except string) ([]conversationstore.OutreachMessage, error)
	OpenOutreachFor(ctx context.Context, screen, target string) ([]conversationstore.OutreachMessage, error)
}

// Events 是日历（calendar.Service 实现）：那一次提醒还在不在、现在该怎么说。
type Events interface {
	AlertStands(ctx context.Context, eventID string, lead time.Duration, at time.Time) (bool, error)
	AlertText(ctx context.Context, eventID string, lead time.Duration, at time.Time) (brain.AnnouncementLine, bool, error)
}

// PendingReminders 说一个编号是不是到了点、家里还没说完的一次提醒（reminders.Scheduler 实现）。
type PendingReminders interface {
	Pending(ctx context.Context, person, messageID string) (bool, error)
}

// ErrNotFound 表示没有这一条：日程删了、改了时间，或者不是现在要响的。
var ErrNotFound = errors.New("没有这一条「找你」")

// UseReminders 接上日历和提醒的调度；Connect 之前调用。
func (s *Service) UseReminders(events Events, pending PendingReminders) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events, s.pending = events, pending
}

// timesSpoken 是这个人在终端上说过几次话（从服务端起来算）：开口之前记下，之后变多了就是他应了。
func (s *Service) timesSpoken(person string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spoken[person]
}

// Spoke 是这个人在终端上说了话（brain.NoticeHub.OnSpoke）：正等着他应的都算应了。不阻塞。
func (s *Service) Spoke(person string) {
	s.mu.Lock()
	s.spoken[person]++
	s.mu.Unlock()
	s.begin(func() { s.heardFrom(person) })
}

func (s *Service) heardFrom(person string) {
	_, records, _ := s.connected()
	if records == nil {
		return
	}
	s.record("记下他应过了", person, func(ctx context.Context) error {
		ids, err := records.AcknowledgeHeard(ctx, person, s.opts.Now(), howSpoken, howChimed)
		if len(ids) > 0 {
			s.logger.Info("要紧的提醒：他说话了，算应了", "ids", ids, "person", person)
		}
		return err
	})
}

// Acknowledge 是他在 App、手机的通知上点了「知道了」；家里还没说的先记着，到时候不出声。没有这一条时是 ErrNotFound。
func (s *Service) Acknowledge(ctx context.Context, person, id string) error {
	_, records, _ := s.connected()
	if records == nil {
		return ErrNotFound
	}
	found, err := records.AcknowledgeOutreach(ctx, person, id, s.opts.Now(), true)
	if err != nil || found {
		return err
	}
	s.mu.Lock()
	pending := s.pending
	s.mu.Unlock()
	if pending == nil {
		return ErrNotFound
	}
	if known, err := pending.Pending(ctx, person, id); err != nil {
		return err
	} else if !known {
		return ErrNotFound
	}
	s.logger.Info("要紧的提醒：家里还没说，他先点了「知道了」", "id", id, "person", person)
	return records.AcknowledgeEarly(ctx, person, id, s.opts.Now())
}

// EventChanged 是这条日程有变化（改了、删了、撤销了）：等着他应的、没确认的那几次提醒已经不在了，就算应过了。不阻塞。
func (s *Service) EventChanged(eventID string) {
	s.begin(func() {
		_, records, _ := s.connected()
		if records == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
		defer cancel()
		open, err := records.OpenOutreachFor(ctx, ScreenCalendarEvent, eventID)
		for _, message := range open {
			if _, stands, standsErr := s.stands(ctx, message); standsErr != nil || stands {
				err = errors.Join(err, standsErr)
			} else {
				err = errors.Join(err, s.settled(ctx, records, message, false, "日程变了，不用应了"))
			}
		}
		if err != nil { // 之后再说、标没确认之前还会看一遍
			s.logger.Warn("日程变了，没能看它的提醒还在不在", "event", eventID, "err", err)
		}
	})
}

// stands 判断这一次提醒还在不在、还是不是要紧的；在的话 line 是现在该说的话。
func (s *Service) stands(ctx context.Context, message conversationstore.OutreachMessage) (line brain.AnnouncementLine, stands bool, err error) {
	s.mu.Lock()
	events := s.events
	s.mu.Unlock()
	if events == nil || message.Target.ID == "" {
		return brain.AnnouncementLine{Text: message.Text, FromOutside: message.FromOutside}, true, nil
	}
	if stands, err = events.AlertStands(ctx, message.Target.ID, message.Lead, message.Due); err != nil || !stands {
		return line, false, err
	}
	line, found, err := events.AlertText(ctx, message.Target.ID, message.Lead, message.Due)
	return line, found && line.Important, err
}

// settled 记下这一条不用再等他应了；seen 时他已经知道是什么事，也算看过。
func (s *Service) settled(ctx context.Context, records Records, message conversationstore.OutreachMessage, seen bool, why string) error {
	_, err := records.AcknowledgeOutreach(ctx, message.Person, message.ID, s.opts.Now(), seen)
	if err == nil {
		s.logger.Info("要紧的提醒："+why, "id", message.ID, "person", message.Person)
	}
	return err
}

// awaitAnswer 是要紧的提醒告诉过一遍了：从现在起等他应。before 是开口之前他说过几次话：说着的时候、记下之前他就应了的，也算。
func (s *Service) awaitAnswer(a brain.Announcement, how string, before int) {
	_, records, _ := s.connected()
	if records == nil || !a.Outreach.Important || how == howAnswered {
		return
	}
	now := s.opts.Now()
	again, giveUp := now.Add(AnswerWait), now.Add(2*AnswerWait)
	if how == howApp { // 家里不出声的没有第二遍，等同样久
		again = time.Time{}
	}
	s.record("记下在等他应", a.Outreach.ID, func(ctx context.Context) error {
		if how == howMissed {
			return records.GiveUpOutreachAnswer(ctx, a.Person, a.Outreach.ID, how, now)
		}
		return records.AwaitOutreachAnswer(ctx, a.Person, a.Outreach.ID, how, again, giveUp)
	})
	if (how == howSpoken || how == howChimed) && s.timesSpoken(a.Person) > before {
		s.heardFrom(a.Person)
	}
	s.Wake()
}

// record 写对话库，写不进就隔一会儿再试，最多 recordTries 次；还不行、正在关返回 false。
func (s *Service) record(what, about string, write func(ctx context.Context) error) bool {
	for try := 1; ; try++ {
		ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
		err := write(ctx)
		cancel()
		if err == nil {
			return true
		}
		s.logger.Warn(what+"没写进对话库", "about", about, "try", try, "err", err)
		if try == recordTries {
			return false
		}
		select {
		case <-time.After(s.opts.Retry):
		case <-s.lifetime.Done():
			return false
		}
	}
}

// Brief 实现 brain.Briefer：说过、一直没人应的要紧提醒，附在他下次开口的情况说明里；他听完那一轮就算应过了。附上的那一轮被打断，最多再附上一次
// （brain.BriefingCuts）。那时没能说成的由提醒的调度说（reminders.Scheduler.Brief 的「错过了」），这里不重复。
func (s *Service) Brief(person string) brain.Briefing {
	_, records, _ := s.connected()
	if records == nil {
		return brain.Briefing{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	unconfirmed, err := records.UnconfirmedOutreach(ctx, person, howMissed)
	if err != nil {
		s.logger.Warn("读没确认的提醒失败：这一轮不提", "person", person, "err", err)
		return brain.Briefing{}
	}
	var lines, keys []string
	var told []conversationstore.OutreachMessage
	for _, message := range unconfirmed {
		key := answerKey(message)
		if s.cuts.Exhausted(key) {
			if err := s.settled(ctx, records, message, true, "附上了几次都被打断，当告诉过了"); err == nil {
				s.cuts.Forget([]string{key})
			}
			continue
		}
		words := "「" + brain.WithoutEmotionTags(message.Text) + "」"
		if message.FromOutside {
			words = "（照网页、邮件之类定的，要说是什么先查那时候的日程）"
		}
		how := "主人一直没应"
		if !message.Answer.SaidAgainAt.IsZero() {
			how = "说了两遍，" + how
		}
		line := fmt.Sprintf("要紧的提醒%s（%s 的）%s，不知道他听到没有。先回答主人这次说的话，再顺便告诉他一声。", words,
			message.Due.Local().Format("1月2日 15:04"), how)
		if s.cuts.Count(key) > 0 {
			line += brain.CutNote
		}
		lines, keys, told = append(lines, line), append(keys, key), append(told, message)
	}
	if len(lines) == 0 {
		return brain.Briefing{}
	}
	return brain.Briefing{Lines: lines, Interrupted: func() { s.cuts.Add(keys) }, Delivered: func() {
		ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
		defer cancel()
		for _, message := range told {
			if err := s.settled(ctx, records, message, true, "他开口时告诉过他了"); err != nil {
				s.logger.Warn("记没确认的提醒告诉过了失败：之后会再说一次", "id", message.ID, "err", err)
			}
		}
		s.cuts.Forget(keys)
	}}
}

// MissedTold 实现 reminders.MissedPoster：错过的这几条在对话里告诉过他了，里面要紧的不用再标着没确认。
func (s *Service) MissedTold(person string, messages []*brain.Outreach) {
	_, records, _ := s.connected()
	if records == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	for _, missed := range messages {
		message, ok, err := records.OutreachMessageOf(ctx, person, missed.ID)
		if err == nil && ok && message.Important {
			err = s.settled(ctx, records, message, true, "他开口时告诉过他了")
		}
		if err != nil {
			s.logger.Warn("记错过的提醒告诉过了失败：App 里还标着没确认", "id", missed.ID, "err", err)
		}
	}
}

// OnSeen 登记他在 App 里看过了几条以后要做的事（例如看过查完的那一条，家里就不再问要不要听）；组装时调用一次。
func (s *Service) OnSeen(seen func(person string, messages []brain.Outreach)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = seen
}

// Seen 是他在 App 里看过了这几条；早就看过的、不认识的编号不管。
func (s *Service) Seen(ctx context.Context, person string, ids []string) error {
	_, records, _ := s.connected()
	if records == nil {
		return nil
	}
	messages, err := records.MarkOutreachSeen(ctx, person, ids, s.opts.Now())
	if err != nil {
		return err
	}
	s.mu.Lock()
	seen := s.seen
	s.mu.Unlock()
	if seen != nil && len(messages) > 0 {
		seen(person, messages)
	}
	return nil
}
