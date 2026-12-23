package reminders

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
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
	if f.broken {
		return nil, errors.New("database is locked")
	}
	var nags []Nag
	for _, at := range f.times {
		for _, person := range f.people {
			if nag := (Nag{Person: person, At: at}); !at.After(now) && now.Sub(at) <= CatchUpWindow && !f.recorded[nag] {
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
	s.UseNags(nags, nil)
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

// 账号名下一台终端都没有的（只用 App）：不试、不隔一会儿再看、不记警告；别的账号照常说。半小时以内配上了一台，连上时照样补说。
func TestNagsForAccountsWithoutTerminals(t *testing.T) {
	var logged bytes.Buffer
	paired := map[string]bool{"主人": true}
	s, announcer, now, nags := newNagging(t, "主人", "客人")
	s.logger = slog.New(slog.NewTextHandler(&logged, nil))
	s.UseNags(nags, func(person string) bool { return paired[person] })
	now.advance(2 * time.Hour)
	if got := nagged(t, s, announcer, brain.AnnouncementSpoken); !slices.Equal(got, []string{"主人"}) {
		t.Errorf("只有名下有终端的说：%v", got)
	}
	announcer.online = false // 现在哪家的终端都没连着
	if sleep := s.handleNags(t.Context()); sleep == s.retry {
		t.Errorf("没有终端的不隔 %v 再试", s.retry)
	}
	if strings.Contains(logged.String(), "WARN") {
		t.Errorf("记了警告：%s", logged.String())
	}
	now.advance(20 * time.Minute)
	paired["客人"] = true
	announcer.online = true
	if got := nagged(t, s, announcer, brain.AnnouncementSpoken); !slices.Equal(got, []string{"客人"}) {
		t.Errorf("配上终端以后补说：%v", got)
	}
}
