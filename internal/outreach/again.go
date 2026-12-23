package outreach

import (
	"context"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// 看着正等着他应的要紧提醒：到时候再说一遍、标没确认（规矩见 answers.go）。

// idleCheck：没有在等的时候隔多久也看一眼（系统时间被调过时不至于一直睡过头）。定值
const idleCheck = time.Hour

// followAnswers 看着正等着应的：到时候再说一遍、标没确认，直到 lifetime 结束。
func (s *Service) followAnswers() {
	for {
		_, records, changed := s.connected()
		timer := time.NewTimer(s.checkAnswers(records))
		select {
		case <-s.lifetime.Done():
			timer.Stop()
			return
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// checkAnswers 处理到了时候的，返回睡多久再看。
func (s *Service) checkAnswers(records Records) time.Duration {
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	waiting, err := records.AwaitingOutreach(ctx)
	if err != nil {
		s.logger.Warn("读等他应的提醒失败：过一会儿再看", "err", err)
		return s.opts.Retry
	}
	sleep, now := idleCheck, s.opts.Now()
	for _, message := range waiting {
		if s.sayingAgain(message) {
			continue
		}
		again, giveUp := s.deadlines(message)
		next := giveUp
		switch {
		case !now.Before(giveUp):
			if err := s.giveUp(ctx, records, message); err != nil {
				s.logger.Warn("要紧的提醒没人应，没能标上：过一会儿再试", "id", message.ID, "err", err)
				sleep = min(sleep, s.opts.Retry)
			}
			continue
		case !again.IsZero() && now.Before(again):
			next = again
		case !again.IsZero() && !s.sayAgain(ctx, records, message): // 没有在线的终端：连上时会叫醒，这里兜底
			sleep = min(sleep, s.opts.Retry)
		}
		sleep = min(sleep, next.Sub(now))
	}
	return sleep
}

// deadlines 是什么时候再说一遍、等到什么时候标没确认。该再说的时候服务端停着的，从起来的时候算，再给 AnswerWait 等终端连上。
func (s *Service) deadlines(message conversationstore.OutreachMessage) (again, giveUp time.Time) {
	again, giveUp = message.Answer.AgainAt, message.Answer.GiveUpAt
	if again.IsZero() || !again.Before(s.started) || s.started.Sub(again) > CatchUpWindow {
		return again, giveUp
	}
	if resumed := s.started.Add(AnswerWait); giveUp.Before(resumed) {
		giveUp = resumed
	}
	return again, giveUp
}

// giveUp 标成没确认；那次提醒已经不在了的算应过。
func (s *Service) giveUp(ctx context.Context, records Records, message conversationstore.OutreachMessage) error {
	_, stands, err := s.stands(ctx, message)
	if err != nil {
		return err
	}
	if !stands {
		return s.settled(ctx, records, message, false, "日程变了，不用应了")
	}
	if err := records.GiveUpOutreachAnswer(ctx, message.Person, message.ID, "", s.opts.Now()); err != nil {
		return err
	}
	s.logger.Warn("要紧的提醒一直没人应：标成没确认，他下次开口时告诉他", "id", message.ID, "person", message.Person, "said_again", !message.Answer.SaidAgainAt.IsZero())
	return nil
}

// current 是真要再说的那一刻看一眼：他应过了（刚点了「知道了」）、那次提醒不在了的不用说；要说的话是现在的（「还有多久」重新算）。
func (s *Service) current(ctx context.Context, records Records, message conversationstore.OutreachMessage) (line brain.AnnouncementLine, wanted bool, err error) {
	if _, answered, err := records.OutreachStanding(ctx, message.Person, message.ID); err != nil || answered {
		return line, false, err
	}
	line, stands, err := s.stands(ctx, message)
	if err != nil || stands {
		return line, stands, err
	}
	return line, false, s.settled(ctx, records, message, false, "日程变了，不用应了")
}

// sayAgain 说第二遍（或者再响一声）；现在没有在线的终端返回 false，之后再试。
func (s *Service) sayAgain(ctx context.Context, records Records, message conversationstore.OutreachMessage) bool {
	person, id := message.Person, message.ID
	route := s.PlanAt(person, Kind(message.Kind), "", s.opts.Now()).Route
	if route == RouteApp { // 等的时候改成了只放 App、名下没有终端了：没有第二遍，照旧等到时候
		err := records.OutreachSaidAgain(ctx, person, id, time.Time{}, time.Time{})
		return err == nil
	}
	outreach, before, whole := message.Outreach, 0, false
	done := func(outcome brain.AnnouncementOutcome) {
		if !s.begin(func() { s.saidAgain(records, message, outcome, whole, before) }) {
			s.stopSayingAgain(message) // 正在关：没记下的，重启以后再说
		}
	}
	if route == RouteChime {
		_, wanted, err := s.current(ctx, records, message)
		if err != nil || !wanted {
			return err == nil
		}
		before = s.timesSpoken(person)
		s.startSayingAgain(message)
		if s.opts.Voice.Notify(person, realtimeproto.HaroNotice{Kind: realtimeproto.NoticeReminder}) == 0 {
			s.stopSayingAgain(message)
			return false
		}
		done(brain.AnnouncementChimed)
		return true
	}
	about := fmt.Sprintf("到点提醒（定的时间是 %s）", message.Due.Local().Format("1月2日 15:04"))
	s.startSayingAgain(message)
	if s.opts.Voice.Announce(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: person, Outreach: &outreach,
		Again: message.Ending == brain.EndingCompleted, About: about, Note: about + "：下面这句是 haro 自己说出来的提醒，第一遍没说完，又说了一遍，不是在回答主人。",
		Latest: func() (brain.AnnouncementLine, error) {
			before = s.timesSpoken(person)
			ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
			defer cancel()
			line, wanted, err := s.current(ctx, records, message)
			if err != nil || !wanted {
				return brain.AnnouncementLine{}, err
			}
			line.Aloud = s.opts.Phrases.Say(line.Language, brain.PhraseOutreachAgain, map[string]string{"text": line.Text})
			return line, nil
		},
		Heard: func() { whole = true }, Done: done}) {
		return true
	}
	s.stopSayingAgain(message)
	return false
}

// saidAgain 是第二遍的结果。说过了写不进库的一直补写，不再开口。
func (s *Service) saidAgain(records Records, message conversationstore.OutreachMessage, outcome brain.AnnouncementOutcome, whole bool, before int) {
	defer s.Wake()
	defer s.stopSayingAgain(message)
	switch outcome {
	case brain.AnnouncementMoot:
		return
	case brain.AnnouncementDropped: // 说到一半断了、没问到该说什么：等一会儿再试，不马上反复试
		select {
		case <-time.After(s.opts.Retry):
		case <-s.lifetime.Done():
		}
		return
	}
	now := s.opts.Now()
	s.logger.Info("要紧的提醒没人应：又说了一遍", "id", message.ID, "person", message.Person, "chimed", outcome == brain.AnnouncementChimed)
	for !s.record("记下说过第二遍", message.ID, func(ctx context.Context) error {
		return records.OutreachSaidAgain(ctx, message.Person, message.ID, now, now.Add(AnswerWait))
	}) {
		if s.lifetime.Err() != nil {
			return
		}
	}
	if whole {
		s.markSeen(records, message.Person, message.ID)
	}
	if s.timesSpoken(message.Person) > before {
		s.heardFrom(message.Person)
	}
}

// 正在说第二遍的几条：说完、记下之前不再交出去。
func answerKey(message conversationstore.OutreachMessage) string {
	return message.Person + "\n" + message.ID
}

func (s *Service) sayingAgain(message conversationstore.OutreachMessage) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.again[answerKey(message)]
}

func (s *Service) startSayingAgain(message conversationstore.OutreachMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.again[answerKey(message)] = true
}

func (s *Service) stopSayingAgain(message conversationstore.OutreachMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.again, answerKey(message))
}
