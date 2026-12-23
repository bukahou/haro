package reminders

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// fakeNags 是要办的：times 是要催的时刻，说过的不再给；full 时「催过了」写不进去，broken 时问不到该催谁。
type fakeNags struct {
	people       []string
	times        []time.Time
	line         string
	full, broken bool
	tries        int
	recorded     map[Nag]bool
}

func (f *fakeNags) DueNags(_ context.Context, now time.Time) ([]Nag, error) {
	return f.unspoken(now, func(late time.Duration) bool { return late <= CatchUpWindow })
}

func (f *fakeNags) MissedNags(_ context.Context, now time.Time) ([]Nag, error) {
	return f.unspoken(now, func(late time.Duration) bool { return late > CatchUpWindow })
}

func (f *fakeNags) unspoken(now time.Time, wanted func(late time.Duration) bool) ([]Nag, error) {
	if f.broken {
		return nil, errors.New("database is locked")
	}
	var nags []Nag
	for _, at := range f.times {
		for _, person := range f.people {
			if nag := (Nag{Person: person, At: at}); !at.After(now) && wanted(now.Sub(at)) && !f.recorded[nag] {
				nags = append(nags, nag)
			}
		}
	}
	return nags, nil
}

func (f *fakeNags) NextNag(after time.Time) (time.Time, bool) {
	for _, at := range f.times {
		if at.After(after) {
			return at, true
		}
	}
	return time.Time{}, false
}

func (f *fakeNags) NagLine(context.Context, Nag) (brain.AnnouncementLine, error) {
	return brain.AnnouncementLine{Text: f.line}, nil
}

func (f *fakeNags) NagSpoken(_ context.Context, nag Nag, _ time.Time) error {
	f.tries++
	if f.full {
		return errors.New("database or disk is full (13)")
	}
	f.recorded[nag] = true
	return nil
}

func newNagging(t *testing.T, people ...string) (*Scheduler, *fakeAnnouncer, *clock, *fakeNags) {
	s, announcer, now := newScheduler(t)
	at := now.Now().UTC()
	nags := &fakeNags{people: people, line: "今天要办一件事：交电费。", recorded: map[Nag]bool{},
		times: []time.Time{at.Add(2 * time.Hour), at.Add(13 * time.Hour)}}
	s.UseNags(nags)
	return s, announcer, now, nags
}

// nagged 看一遍该催的，交出去的都以 outcome 结束；返回催了谁。
func nagged(t *testing.T, s *Scheduler, announcer *fakeAnnouncer, outcome brain.AnnouncementOutcome) []string {
	t.Helper()
	s.handleNags(t.Context())
	var people []string
	for _, announcement := range announcer.taken() {
		people = append(people, announcement.Person)
		announcement.Done(outcome)
	}
	return people
}

// 睡到下一次；到点各催一次，结果出来之前不重复交；说过了（或改播了提示音）的不再催，下一次照样催。
func TestNagsAreSpokenOnce(t *testing.T) {
	s, announcer, now, _ := newNagging(t, "主人", "老大")
	if sleep := s.handleNags(t.Context()); sleep != maxSleep || len(announcer.taken()) != 0 {
		t.Fatalf("还没到点：睡 %v", sleep)
	}
	now.advance(90 * time.Minute)
	if sleep := s.handleNags(t.Context()); sleep != 30*time.Minute {
		t.Errorf("应睡到 9 点：%v", sleep)
	}
	now.advance(30 * time.Minute)
	s.handleNags(t.Context())
	got := announcer.taken()
	if len(got) != 2 || got[0].Person != "主人" || got[0].Latest == nil || got[0].Text != "" {
		t.Fatalf("两个人各一句：%+v", got)
	}
	s.handleNags(t.Context())
	if again := announcer.taken(); len(again) != 0 {
		t.Fatalf("结果出来之前又交了：%+v", again)
	}
	got[0].Done(brain.AnnouncementSpoken)
	got[1].Done(brain.AnnouncementChimed)
	if again := nagged(t, s, announcer, brain.AnnouncementSpoken); len(again) != 0 {
		t.Errorf("说过了又催：%v", again)
	}
	now.advance(11 * time.Hour)
	if evening := nagged(t, s, announcer, brain.AnnouncementSpoken); !slices.Equal(evening, []string{"主人", "老大"}) {
		t.Errorf("晚上那次：%v", evening)
	}
}

// 没有能说的终端：之后再试，30 分钟以内补说；过了就算了，不记成错过，主人下次开口时也不提。
func TestUndeliveredNagCatchesUpOrIsDropped(t *testing.T) {
	s, announcer, now, _ := newNagging(t, "主人")
	announcer.online = false
	now.advance(2 * time.Hour)
	if sleep := s.handleNags(t.Context()); sleep != s.retry {
		t.Errorf("交不出去的隔 %v 再试：%v", s.retry, sleep)
	}
	now.advance(29 * time.Minute)
	announcer.online = true
	if got := nagged(t, s, announcer, brain.AnnouncementSpoken); len(got) != 1 {
		t.Errorf("29 分钟以后连上：%v", got)
	}
	now.advance(10*time.Hour + 31*time.Minute)
	announcer.online = false
	s.handleNags(t.Context())
	now.advance(31 * time.Minute)
	announcer.online = true
	if got := nagged(t, s, announcer, brain.AnnouncementSpoken); len(got) != 0 {
		t.Errorf("过了半小时还说：%v", got)
	}
	if missed := s.Brief("主人"); len(missed.Lines) != 0 {
		t.Errorf("不另记错过：%v", missed.Lines)
	}
	if len(s.nags.waiting) != 0 {
		t.Errorf("过了的还记着：%v", s.nags.waiting)
	}
}

// 说过了、写不进库：只说一遍，之后只补写；写得进以后补上。
func TestUnrecordedNagIsNotRepeated(t *testing.T) {
	s, announcer, now, nags := newNagging(t, "主人")
	nags.full = true
	now.advance(2 * time.Hour)
	spoken := nagged(t, s, announcer, brain.AnnouncementSpoken)
	for range 5 {
		spoken = append(spoken, nagged(t, s, announcer, brain.AnnouncementSpoken)...)
	}
	if len(spoken) != 1 {
		t.Fatalf("应只说一遍，说了 %d 遍", len(spoken))
	}
	if sleep := s.handleNags(t.Context()); sleep > s.retry || nags.tries < 2 {
		t.Errorf("应隔 %v 补写一次：打算睡 %v，试了 %d 次", s.retry, sleep, nags.tries)
	}
	nags.full = false
	if again := nagged(t, s, announcer, brain.AnnouncementSpoken); len(again) != 0 || len(nags.recorded) != 1 {
		t.Errorf("补写之后：又说了 %v，记下 %v", again, nags.recorded)
	}
}

// 说到一半终端断开的（没能说）还会再说；轮到时已经办完了的不算说过，也不重复；问不到该催谁时过一会儿再问。
func TestDroppedAndMootNags(t *testing.T) {
	s, announcer, now, nags := newNagging(t, "主人")
	s.retry = 10 * time.Millisecond
	now.advance(2 * time.Hour)
	if got := nagged(t, s, announcer, brain.AnnouncementDropped); len(got) != 1 {
		t.Fatalf("交出去：%v", got)
	}
	select {
	case <-s.wake: // 过 retry 叫醒调度
	case <-time.After(2 * time.Second):
		t.Fatal("没能说的，没有人叫醒调度")
	}
	if got := nagged(t, s, announcer, brain.AnnouncementMoot); len(got) != 1 {
		t.Errorf("再说一次：%v", got)
	}
	if len(nags.recorded) != 0 {
		t.Errorf("没说的记成说过了：%v", nags.recorded)
	}
	nags.broken = true
	if sleep := s.handleNags(t.Context()); sleep != s.retry {
		t.Errorf("问不到时隔 %v 再问：%v", s.retry, sleep)
	}
}

// 和几条提醒撞在同一分钟、终端一次排不下时：一件件说完，催排在提醒后面，一句都不丢。
func TestNagsAndRemindersAtTheSameMinute(t *testing.T) {
	s, announcer, now, _ := newNagging(t, "主人")
	for range 5 {
		if _, err := s.Set(t.Context(), "主人", Request{Text: "到点了", After: 2 * time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	now.advance(2 * time.Hour)
	small := &smallQueue{fakeAnnouncer: announcer, room: 4}
	s.announcer = small
	reminders, nags := 0, 0
	for range 3 {
		small.used = 0
		s.handleDue(t.Context())
		s.handleNags(t.Context())
		for _, announcement := range announcer.taken() {
			if announcement.Latest != nil {
				nags++
				if reminders < 5 {
					t.Error("催排在提醒前面了")
				}
			} else {
				reminders++
			}
			announcement.Done(brain.AnnouncementSpoken)
		}
	}
	if reminders != 5 || nags != 1 {
		t.Errorf("说了 %d 条提醒、催了 %d 次", reminders, nags)
	}
}

// smallQueue 是一次只排得下 room 句的终端。
type smallQueue struct {
	*fakeAnnouncer
	room, used int
}

func (q *smallQueue) Announce(a brain.Announcement) bool {
	if q.used >= q.room {
		return false
	}
	q.used++
	return q.fakeAnnouncer.Announce(a)
}

// fakePoster 记下交来放进主对话的；closed 时放不了。结果由测试调 Done 给。
type fakePoster struct {
	closed bool
	got    []brain.Announcement
	told   []*brain.Outreach // 错过的、之后在对话里告诉过了的
}

func (p *fakePoster) EarlierMisses(string, *brain.Outreach) string { return "" }

func (p *fakePoster) MissedTold(_ string, messages []*brain.Outreach) {
	p.told = append(p.told, messages...)
}

func (p *fakePoster) PostMissed(a brain.Announcement, _ time.Time) bool {
	if p.closed {
		return false
	}
	p.got = append(p.got, a)
	return true
}

func (p *fakePoster) taken() []brain.Announcement {
	got := p.got
	p.got = nil
	return got
}

// 过了半小时还没说成的提醒、催，各放进主对话一次：放不了、没放成的之后再放，放好了的不反复放；重启以后还没告诉主人的提醒再交一次（同一个编号）。
func TestMissedOnesArePostedOnce(t *testing.T) {
	s, announcer, now, nags := newNagging(t, "主人")
	s.retry = 10 * time.Millisecond
	poster := &fakePoster{closed: true}
	s.UseMissedPoster(poster)
	announcer.online = false
	if _, err := s.Set(t.Context(), "主人", Request{Text: "该吃药了", After: 2 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	pass := func() []brain.Announcement {
		s.handle(t.Context())
		return poster.taken()
	}
	now.advance(2 * time.Hour)
	if got := pass(); len(got) != 0 {
		t.Fatalf("还能补说的不放：%+v", got)
	}
	now.advance(31 * time.Minute)
	if got := pass(); len(got) != 0 || s.handle(t.Context()) != s.retry {
		t.Error("还放不了的，过一会儿再放")
	}
	poster.closed = false
	first := pass()
	if len(first) != 2 || first[0].Outreach.Kind != "reminder" || first[1].Outreach.Kind != "todo" {
		t.Fatalf("应各放一次：%+v", first)
	}
	if again := pass(); len(again) != 0 {
		t.Errorf("结果出来之前又放了：%+v", again)
	}
	first[0].Done(brain.AnnouncementDropped)
	first[1].Done(brain.AnnouncementDropped)
	second := pass()
	if len(second) != 2 || second[0].Outreach.ID != first[0].Outreach.ID {
		t.Fatalf("没放成的再放，编号不变：%+v", second)
	}
	second[0].Done(brain.AnnouncementPosted)
	second[1].Done(brain.AnnouncementPosted)
	if again := pass(); len(again) != 0 || len(nags.recorded) != 1 {
		t.Errorf("放好了的又放了：%+v，记下 %v", again, nags.recorded)
	}
	restarted := NewScheduler(s.store, announcer, SchedulerOptions{Location: jst, Now: now.Now}, s.logger)
	restarted.UseMissedPoster(poster)
	restarted.handle(t.Context())
	if got := poster.taken(); len(got) != 1 || got[0].Outreach.ID != first[0].Outreach.ID {
		t.Errorf("重启以后：%+v", got)
	}
	if missed := s.Brief("主人"); len(missed.Lines) != 1 {
		t.Errorf("照旧在他下次开口时告诉他：%v", missed.Lines)
	} else {
		missed.Delivered()
	}
	if got := pass(); len(got) != 0 || len(s.posted) != 0 {
		t.Errorf("告诉过了的：%+v %v", got, s.posted)
	}
}

// 停了一上午，提醒、催一起错过：按各自到点的先后放进主对话。错过超过一天的提醒不放（升级时库里可能有几个月前的），照旧在他下次开口时告诉他。
func TestMissedOnesArePostedInOrderAndNotTooLate(t *testing.T) {
	s, announcer, now, _ := newNagging(t, "主人") // 两小时以后催
	poster := &fakePoster{}
	s.UseMissedPoster(poster)
	announcer.online = false
	for _, after := range []time.Duration{150 * time.Minute, 30 * time.Minute, 90 * time.Minute} {
		if _, err := s.Set(t.Context(), "主人", Request{Text: after.String(), After: after}); err != nil {
			t.Fatal(err)
		}
	}
	now.advance(5 * time.Hour)
	s.handle(t.Context())
	var order []string
	for _, a := range poster.taken() {
		order = append(order, cmp.Or(a.Text, a.Outreach.Kind))
	}
	if want := []string{"30m0s", "1h30m0s", "todo", "2h30m0s"}; !slices.Equal(order, want) {
		t.Errorf("先后 %v，应是 %v", order, want)
	}

	old, announcer, now, _ := newNagging(t)
	old.UseMissedPoster(poster)
	announcer.online = false
	for _, after := range []time.Duration{time.Hour, 3 * time.Hour} {
		if _, err := old.Set(t.Context(), "主人", Request{Text: after.String(), After: after}); err != nil {
			t.Fatal(err)
		}
	}
	now.advance(26 * time.Hour) // 前一条错过了 25 小时，后一条 23 小时
	old.handle(t.Context())
	if got := poster.taken(); len(got) != 1 || got[0].Text != "3h0m0s" {
		t.Errorf("只放不到一天的：%+v", got)
	}
	if missed := old.Brief("主人"); len(missed.Lines) != 2 {
		t.Errorf("两条都还要告诉他：%q", missed.Lines)
	}
}
