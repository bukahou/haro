package reminders

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// fakeAnnouncer 记下交来的话；online 为 false 时像没有在线的终端那样交不出去。结果由测试调 Done 给。
type fakeAnnouncer struct {
	mu     sync.Mutex
	online bool
	got    []brain.Announcement
}

func (f *fakeAnnouncer) Announce(a brain.Announcement) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.online {
		return false
	}
	f.got = append(f.got, a)
	return true
}

func (f *fakeAnnouncer) taken() []brain.Announcement {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

// clock 是测试里可以拨的时钟。
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

var jst = time.FixedZone("JST", 9*3600)

func newScheduler(t *testing.T) (*Scheduler, *fakeAnnouncer, *clock) {
	t.Helper()
	store, err := OpenSQLite(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	announcer := &fakeAnnouncer{online: true}
	now := &clock{now: time.Date(2026, 11, 27, 7, 0, 0, 0, jst)}
	scheduler := NewScheduler(store, announcer, SchedulerOptions{Location: jst, Now: now.Now},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return scheduler, announcer, now
}

// 定提醒时请求本身不对的都拒绝，并标成参数不对（brain.ErrInvalidArguments：改了参数再定就行）；在用的满了也拒绝，但不是参数的问题。
func TestSetValidates(t *testing.T) {
	s, _, now := newScheduler(t)
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		request Request
		want    string
	}{
		{"没有要说的话", Request{After: time.Minute}, "text"},
		{"太长", Request{Text: strings.Repeat("喝", MaxTextRunes+1), After: time.Minute}, "太长"},
		{"时间两个都给", Request{Text: "喝水", After: time.Minute, At: now.Now().Add(time.Hour)}, "恰好给一个"},
		{"时间都没给", Request{Text: "喝水"}, "恰好给一个"},
		{"已经过了", Request{Text: "喝水", At: now.Now().Add(-time.Minute)}, "已经过了"},
		{"太远", Request{Text: "喝水", After: MaxAhead + time.Hour}, "最远"},
		{"规则不对", Request{Text: "喝水", After: time.Hour, Rule: "每天"}, "rrule"},
		// 每周三，第一次却给了 12 月 3 日（周四）
		{"规则和第一次的时间对不上", Request{Text: "倒垃圾", At: time.Date(2026, 12, 3, 7, 0, 0, 0, jst), Rule: "FREQ=WEEKLY;BYDAY=WE"}, "不符合 rrule"},
	} {
		_, err := s.Set(ctx, "主人", c.request)
		if err == nil || !strings.Contains(err.Error(), c.want) || !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：应拒绝（含「%s」）并标成参数不对，得到 %v", c.name, c.want, err)
		}
	}
	for i := range MaxActivePerPerson {
		if _, err := s.Set(ctx, "主人", Request{Text: "喝水", After: time.Duration(i+1) * time.Minute}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Set(ctx, "主人", Request{Text: "喝水", After: time.Hour}); err == nil || !strings.Contains(err.Error(), "最多") ||
		errors.Is(err, brain.ErrInvalidArguments) {
		t.Errorf("在用的满了应拒绝（不是参数的问题）：%v", err)
	}
	if _, err := s.Set(ctx, "老大", Request{Text: "写作业", After: time.Hour}); err != nil {
		t.Errorf("上限按人算：%v", err)
	}
}

// 到点交给开口的一方；说出来以后一次性的不再到点；结果出来之前不重复交。
func TestDueReminderIsAnnouncedOnce(t *testing.T) {
	s, announcer, now := newScheduler(t)
	ctx := context.Background()
	reminder, err := s.Set(ctx, "主人", Request{Text: "该喝水了。", After: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if sleep := s.handleDue(ctx); sleep != 10*time.Minute || len(announcer.taken()) != 0 {
		t.Fatalf("还没到点：睡到到点（%v）", sleep)
	}
	now.advance(10 * time.Minute)
	s.handleDue(ctx)
	got := announcer.taken()
	if len(got) != 1 || got[0].Text != "该喝水了。" || got[0].Person != "主人" || got[0].Reason != realtimeproto.UnpromptedReminder ||
		!strings.Contains(got[0].Note, "#1") {
		t.Fatalf("到点应交出去：%+v", got)
	}
	s.handleDue(ctx)
	if again := announcer.taken(); len(again) != 0 {
		t.Fatalf("结果出来之前不重复交：%+v", again)
	}
	got[0].Done(brain.AnnouncementSpoken)
	s.handleDue(ctx)
	if again := announcer.taken(); len(again) != 0 {
		t.Fatalf("说过的一次性提醒不再到点：%+v", again)
	}
	listing, _ := s.List(ctx, "主人", false)
	if len(listing.Active) != 0 {
		t.Errorf("说过以后不在在用的里面：%+v", listing.Active)
	}
	stored, _ := s.store.Get(ctx, "主人", reminder.ID)
	if stored.SpokenAt.IsZero() {
		t.Error("应记下说出来的时间")
	}
}

// 重复的提醒说过以后按规则算下一次。
func TestRepeatingReminderMovesToNextOccurrence(t *testing.T) {
	s, announcer, now := newScheduler(t)
	ctx := context.Background()
	first := time.Date(2026, 11, 27, 8, 0, 0, 0, jst)
	if _, err := s.Set(ctx, "主人", Request{Text: "该吃药了。", At: first, Rule: "FREQ=DAILY"}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Hour) // 8:00
	s.handleDue(ctx)
	got := announcer.taken()
	if len(got) != 1 {
		t.Fatal("到点应交出去")
	}
	got[0].Done(brain.AnnouncementSpoken)
	listing, _ := s.List(ctx, "主人", false)
	if len(listing.Active) != 1 || !listing.Active[0].NextAt.Equal(first.Add(24*time.Hour)) {
		t.Errorf("下一次应是明天 8 点：%+v", listing.Active)
	}
}

// 到点时没有在线的终端：留着，CatchUpWindow 以内终端连上就补说；超过就记成错过，下次开口时告诉主人。
func TestUndeliveredReminderCatchesUpOrIsMissed(t *testing.T) {
	s, announcer, now := newScheduler(t)
	ctx := context.Background()
	announcer.online = false
	if _, err := s.Set(ctx, "主人", Request{Text: "该喝水了。", After: time.Minute}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	if sleep := s.handleDue(ctx); sleep != defaultRetry {
		t.Errorf("交不出去：隔 %v 再试，得到 %v", defaultRetry, sleep)
	}
	now.advance(10 * time.Minute)
	announcer.online = true // 终端连上了
	s.handleDue(ctx)
	got := announcer.taken()
	if len(got) != 1 {
		t.Fatal("还在补说的时间以内：应补说")
	}
	got[0].Done(brain.AnnouncementSpoken)

	announcer.online = false
	if _, err := s.Set(ctx, "主人", Request{Text: "该吃药了。", After: time.Minute}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	s.handleDue(ctx)
	now.advance(CatchUpWindow + time.Minute)
	announcer.online = true
	s.handleDue(ctx)
	if late := announcer.taken(); len(late) != 0 {
		t.Fatalf("超过补说的时间就不说了：%+v", late)
	}
	briefing := s.Brief("主人")
	if len(briefing.Lines) != 1 || !strings.Contains(briefing.Lines[0], "该吃药了") || briefing.Delivered == nil {
		t.Fatalf("错过的应附在情况说明里：%+v", briefing)
	}
	if len(briefing.Basis) != 1 || !strings.Contains(briefing.Basis[0], "该吃药了") || strings.Contains(briefing.Basis[0], "告诉他") {
		t.Errorf("留在历史里的依据只写是什么事：%q", briefing.Basis)
	}
	if other := s.Brief("老大"); len(other.Lines) != 0 {
		t.Errorf("只告诉定的那个人：%+v", other)
	}
	briefing.Interrupted() // 附上的那一轮被打断：再附上一次，说明上次被打断了
	again := s.Brief("主人")
	if len(again.Lines) != 1 || !strings.Contains(again.Lines[0], brain.CutNote) {
		t.Fatalf("被打断后再附上一次：%+v", again)
	}
	again.Delivered()
	if again := s.Brief("主人"); len(again.Lines) != 0 {
		t.Errorf("听完就算告诉了：%+v", again)
	}
}

// 错过的提醒，字是看得到别人写的内容时写下的（或者问不到是谁写的）：情况说明里只写编号和时间，不写那句话；主人自己定的照写。
func TestMissedBriefingLeavesOutWordsFromOutside(t *testing.T) {
	for name, c := range map[string]struct {
		events flakyEvents
		words  bool
	}{
		"主人自己定的":  {flakyEvents{text: "取快递"}, true},
		"字是别人写的":  {flakyEvents{text: "取快递", outside: true}, false},
		"问不到是谁写的": {flakyEvents{fail: true}, false},
		"日程不在了":   {flakyEvents{}, false},
	} {
		s, announcer, now := newScheduler(t)
		s.UseEvents(&c.events)
		announcer.online = false
		if err := s.ArmEvent(t.Context(), "主人", "e1", []EventAlert{{Next: now.Now().Add(time.Minute), Text: "取快递"}}); err != nil {
			t.Fatal(err)
		}
		now.advance(CatchUpWindow + 2*time.Minute)
		s.handleDue(t.Context())
		briefing := s.Brief("主人")
		if len(briefing.Lines) != 1 || !strings.Contains(briefing.Lines[0], "提醒 #1") || !strings.Contains(briefing.Lines[0], "11月27日 07:01") ||
			strings.Contains(briefing.Lines[0], "取快递") != c.words {
			t.Errorf("%s：%q", name, briefing.Lines)
		}
	}
}

// 附上「错过了」的那一轮一直被打断：再附上一次以后就当告诉过了。
func TestMissedBriefingGivesUpAfterRepeatedCuts(t *testing.T) {
	s, announcer, now := newScheduler(t)
	ctx := context.Background()
	announcer.online = false
	if _, err := s.Set(ctx, "主人", Request{Text: "该吃药了。", After: time.Minute}); err != nil {
		t.Fatal(err)
	}
	now.advance(CatchUpWindow + 2*time.Minute)
	s.handleDue(ctx)
	s.Brief("主人").Interrupted()
	s.Brief("主人").Interrupted()
	if left := s.Brief("主人"); len(left.Lines) != 0 {
		t.Fatalf("被打断两次就不再附上：%+v", left)
	}
	if missed, _ := s.store.Unannounced(ctx, "主人"); len(missed) != 0 {
		t.Errorf("当告诉过了：%+v", missed)
	}
}

// 开口没能说成（会话关了）：留着，之后再试。
func TestDroppedAnnouncementIsRetried(t *testing.T) {
	s, announcer, now := newScheduler(t)
	ctx := context.Background()
	if _, err := s.Set(ctx, "主人", Request{Text: "该喝水了。", After: time.Minute}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	s.handleDue(ctx)
	announcer.taken()[0].Done(brain.AnnouncementDropped)
	s.handleDue(ctx)
	if again := announcer.taken(); len(again) != 1 {
		t.Fatalf("没能说成的应再交一次：%+v", again)
	}
}

func TestCancelAndRestore(t *testing.T) {
	s, announcer, now := newScheduler(t)
	ctx := context.Background()
	once, _ := s.Set(ctx, "主人", Request{Text: "该喝水了。", After: 10 * time.Minute})
	daily, _ := s.Set(ctx, "主人", Request{Text: "该吃药了。", At: time.Date(2026, 11, 27, 8, 0, 0, 0, jst), Rule: "FREQ=DAILY"})
	if _, err := s.Cancel(ctx, "老大", once.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("不能取消别人的：%v", err)
	}
	for _, id := range []int64{once.ID, daily.ID} {
		if _, err := s.Cancel(ctx, "主人", id); err != nil {
			t.Fatal(err)
		}
	}
	now.advance(10 * time.Minute)
	s.handleDue(ctx)
	if got := announcer.taken(); len(got) != 0 {
		t.Fatalf("取消了的不说：%+v", got)
	}
	listing, _ := s.List(ctx, "主人", true)
	if len(listing.Active) != 0 || len(listing.Cancelled) != 2 {
		t.Errorf("列出最近取消的：%+v", listing)
	}
	if _, err := s.Restore(ctx, "主人", once.ID); err == nil || !strings.Contains(err.Error(), "已经过了") {
		t.Errorf("一次性的时间过了不能恢复：%v", err)
	}
	now.advance(2 * time.Hour) // 9:10：今天 8 点那次已经过了
	restored, err := s.Restore(ctx, "主人", daily.ID)
	if err != nil || !restored.NextAt.Equal(time.Date(2026, 11, 28, 8, 0, 0, 0, jst)) {
		t.Fatalf("重复的从现在起接着算（明天 8 点）：%v %+v", err, restored)
	}
	if _, err := s.Restore(ctx, "主人", daily.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("没取消的不能恢复：%v", err)
	}
}

// Run：有变化时（Poke）马上重新看一遍；ctx 结束就退出。
func TestRunAnnouncesWhenPoked(t *testing.T) {
	s, announcer, now := newScheduler(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	if _, err := s.Set(ctx, "主人", Request{Text: "该喝水了。", After: time.Minute}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	s.Poke()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got := announcer.taken(); len(got) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Poke 之后应马上交出去")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ctx 结束后应退出")
	}
}

// blockingSpoken 是「记下说过了」那一步卡住的账本：卡住期间调度又看一遍到点的，也不能再交一次。
type blockingSpoken struct {
	Store
	entered chan struct{}
	release chan struct{}
}

func (b *blockingSpoken) Spoken(ctx context.Context, id int64, occurrence, at, next time.Time) error {
	close(b.entered)
	<-b.release
	return b.Store.Spoken(ctx, id, occurrence, at, next)
}

// 说完以后、记下「说过了」之前（这期间调度可能被别的事叫醒），同一条不会再交一次；记下之后不再到点。
func TestNoRepeatWhileRecordingSpoken(t *testing.T) {
	inner, err := OpenSQLite(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	store := &blockingSpoken{Store: inner, entered: make(chan struct{}), release: make(chan struct{})}
	announcer := &fakeAnnouncer{online: true}
	now := &clock{now: time.Date(2026, 11, 27, 7, 0, 0, 0, jst)}
	s := NewScheduler(store, announcer, SchedulerOptions{Location: jst, Now: now.Now}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	if _, err := s.Set(ctx, "主人", Request{Text: "该喝水了。", After: time.Minute}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	s.handleDue(ctx)
	first := announcer.taken()
	if len(first) != 1 {
		t.Fatalf("到点应交一次：%d", len(first))
	}
	go first[0].Done(brain.AnnouncementSpoken)
	<-store.entered // 正在记「说过了」
	s.handleDue(ctx)
	if again := announcer.taken(); len(again) != 0 {
		t.Errorf("记下之前又交了一次：%d", len(again))
	}
	close(store.release)
	for range 100 {
		if listing, _ := s.List(ctx, "主人", false); len(listing.Active) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.handleDue(ctx)
	if again := announcer.taken(); len(again) != 0 {
		t.Errorf("记下之后又交了一次：%d", len(again))
	}
}

// flakyEvents 是一条每天的日程：fail 时问不到下一次。
type flakyEvents struct {
	fail    bool
	rearmed []string
	rearm   func()
	text    string // 现在该说的话；空 = 没有这条日程
	outside bool   // 那句话里有别人写的字

	important bool
	start     time.Time // 说的是哪一次
}

func (e *flakyEvents) AlertText(context.Context, string, time.Duration, time.Time) (brain.AnnouncementLine, bool, error) {
	if e.fail {
		return brain.AnnouncementLine{}, false, errors.New("database is locked")
	}
	return brain.AnnouncementLine{Text: e.text, FromOutside: e.outside, Important: e.important, OccurrenceStart: e.start}, e.text != "", nil
}

func (e *flakyEvents) NextAlert(_ context.Context, _ string, _ time.Duration, after time.Time) (time.Time, bool, error) {
	if e.fail {
		return time.Time{}, false, errors.New("database is locked")
	}
	return after.Add(24 * time.Hour), true, nil
}

func (e *flakyEvents) Rearm(_ context.Context, eventID string) error {
	if e.fail {
		return errors.New("database is locked")
	}
	e.rearmed = append(e.rearmed, eventID)
	if e.rearm != nil {
		e.rearm()
	}
	return nil
}

// 说完以后没问到日历下一次到点：过一会儿重新挂这条日程的提醒，不会从此不响。
func TestUnansweredCalendarIsAskedAgain(t *testing.T) {
	s, announcer, now := newScheduler(t)
	events := &flakyEvents{fail: true}
	s.UseEvents(events)
	if err := s.ArmEvent(t.Context(), "主人", "e1", []EventAlert{{Next: now.Now().Add(time.Minute), Text: "该吃药了"}}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	s.handleDue(t.Context())
	for _, announcement := range announcer.taken() {
		announcement.Done(brain.AnnouncementSpoken)
	}
	if sleep := s.handleDue(t.Context()); sleep > s.retry || len(events.rearmed) != 0 {
		t.Errorf("还问不到：应过 %v 再试，打算睡 %v", s.retry, sleep)
	}
	events.fail = false
	s.handleDue(t.Context())
	if !slices.Equal(events.rearmed, []string{"e1"}) {
		t.Errorf("问得到了应重新挂上：%v", events.rearmed)
	}
	s.handleDue(t.Context())
	if len(events.rearmed) != 1 {
		t.Errorf("挂上以后不再重复挂：%v", events.rearmed)
	}
}

// 终端断过线、晚了补说：说的是现在该说的话；问不到日历时照挂的时候存下的说。字是看得到别人写的内容时写下的跟着标上，不知道是谁写的也标。
func TestLateReminderSaysWhatIsTrueNow(t *testing.T) {
	for name, c := range map[string]struct {
		events  flakyEvents
		want    string
		outside bool
	}{
		"问得到":    {flakyEvents{text: "看牙医，还有 40 分钟。"}, "看牙医，还有 40 分钟。", false},
		"字是别人写的": {flakyEvents{text: "看牙医，还有 40 分钟。", outside: true}, "看牙医，还有 40 分钟。", true},
		"问不到":    {flakyEvents{fail: true}, "看牙医，还有 1 小时。", true},
	} {
		s, announcer, now := newScheduler(t)
		s.UseEvents(&c.events)
		alert := EventAlert{Lead: time.Hour, Next: now.Now().Add(time.Minute), Text: "看牙医，还有 1 小时。"}
		if err := s.ArmEvent(t.Context(), "主人", "e1", []EventAlert{alert}); err != nil {
			t.Fatal(err)
		}
		announcer.online = false
		now.advance(time.Minute)
		s.handleDue(t.Context())
		announcer.online = true
		now.advance(20 * time.Minute)
		s.handleDue(t.Context())
		if said := announcer.taken(); len(said) != 1 || said[0].Text != c.want || said[0].FromOutside != c.outside {
			t.Errorf("%s：说了 %+v，应为 %q", name, said, c.want)
		}
	}
}

// 正在说的时候日程改了标题、又重新挂了一遍：还是同一条，不再说第二遍；说完接着算下一次。
func TestRearmingWhileSpeakingDoesNotRepeat(t *testing.T) {
	s, announcer, now := newScheduler(t)
	s.UseEvents(&flakyEvents{text: "该出门了"})
	alert := EventAlert{Next: now.Now().Add(time.Minute), Text: "该出门了"}
	if err := s.ArmEvent(t.Context(), "主人", "e1", []EventAlert{alert}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	s.handleDue(t.Context())
	alert.Text = "该出门了，带伞"
	if err := s.ArmEvent(t.Context(), "主人", "e1", []EventAlert{alert}); err != nil {
		t.Fatal(err)
	}
	s.handleDue(t.Context())
	said := announcer.taken()
	if len(said) != 1 {
		t.Fatalf("说了 %d 遍", len(said))
	}
	said[0].Done(brain.AnnouncementSpoken)
	s.handleDue(t.Context())
	armed, err := s.EventReminders(t.Context(), "e1")
	if err != nil || len(armed) != 1 || !armed[0].NextAt.Equal(now.Now().Add(24*time.Hour)) || len(announcer.taken()) != 0 {
		t.Errorf("说完接着算下一次：%+v %v", armed, err)
	}
}

// 一条交出去还没有结果时，下一条照样准点：睡到它到点，不会一直睡过去。
func TestPendingAnnouncementDoesNotDelayOthers(t *testing.T) {
	s, _, now := newScheduler(t)
	for person, after := range map[string]time.Duration{"甲": time.Minute, "乙": 6 * time.Minute} {
		if _, err := s.Set(t.Context(), person, Request{Text: "到点了", After: after}); err != nil {
			t.Fatal(err)
		}
	}
	now.advance(time.Minute)
	s.handleDue(t.Context()) // 甲的交出去了，一直没有结果
	if sleep := s.handleDue(t.Context()); sleep > 5*time.Minute {
		t.Errorf("乙的 5 分钟后到点，却打算睡 %v", sleep)
	}
}

// fullDisk 是写不进「说过了」的账本（盘满、只读）：full 时每次都失败，数着试了几次。
type fullDisk struct {
	Store
	full  bool
	tries int
}

func (d *fullDisk) Spoken(ctx context.Context, id int64, occurrence, at, next time.Time) error {
	if d.full {
		d.tries++
		return errors.New("database or disk is full (13)")
	}
	return d.Store.Spoken(ctx, id, occurrence, at, next)
}

// speakDue 看一遍到点的，交出去的都当说完了；返回说了哪几句。
func speakDue(t *testing.T, s *Scheduler, announcer *fakeAnnouncer) []string {
	t.Helper()
	s.handleDue(t.Context())
	var texts []string
	for _, announcement := range announcer.taken() {
		texts = append(texts, announcement.Text)
		announcement.Done(brain.AnnouncementSpoken)
	}
	return texts
}

// 说过了、但「说过了」写不进库：只说一遍，之后只补写；过了补说的时间也不当成错过。写得进以后补上。
func TestUnrecordedSpokenIsNotRepeated(t *testing.T) {
	s, announcer, now := newScheduler(t)
	disk := &fullDisk{Store: s.store, full: true}
	s.store = disk
	reminder, err := s.Set(t.Context(), "主人", Request{Text: "该吃药了。", After: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	spoken := speakDue(t, s, announcer)
	for range 5 {
		spoken = append(spoken, speakDue(t, s, announcer)...)
	}
	now.advance(CatchUpWindow + time.Minute)
	spoken = append(spoken, speakDue(t, s, announcer)...)
	if len(spoken) != 1 {
		t.Fatalf("应只说一遍，说了 %d 遍", len(spoken))
	}
	if sleep := s.handleDue(t.Context()); sleep > s.retry || disk.tries < 2 {
		t.Errorf("应隔 %v 补写一次：打算睡 %v，试了 %d 次", s.retry, sleep, disk.tries)
	}
	if missed := s.Brief("主人"); len(missed.Lines) != 0 {
		t.Errorf("说过了的不算错过：%v", missed.Lines)
	}
	disk.full = false
	if again := speakDue(t, s, announcer); len(again) != 0 {
		t.Errorf("补写之后又说了：%v", again)
	}
	stored, err := s.store.Get(t.Context(), "主人", reminder.ID)
	if err != nil || stored.SpokenAt.IsZero() || !stored.NextAt.IsZero() {
		t.Errorf("应补记上说过了、不再到点：%+v %v", stored, err)
	}
}

// 库一直写不进时，重复的提醒到了下一次照样说（下一次记在内存里），每一次还是只说一遍。
func TestUnrecordedSpokenKeepsRepeating(t *testing.T) {
	s, announcer, now := newScheduler(t)
	s.store = &fullDisk{Store: s.store, full: true}
	if _, err := s.Set(t.Context(), "主人", Request{Text: "该喝水了。", At: now.Now().Add(time.Minute), Rule: "FREQ=HOURLY"}); err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	for hour := range 3 {
		if spoken := append(speakDue(t, s, announcer), speakDue(t, s, announcer)...); len(spoken) != 1 {
			t.Fatalf("第 %d 次应说一遍，说了 %d 遍", hour+1, len(spoken))
		}
		now.advance(time.Hour)
	}
}

// 说过了还没记下时，主人取消又恢复（重新排了时间）：补写不能盖掉新排的那一次。
func TestLateRecordDoesNotOverwriteRestored(t *testing.T) {
	s, announcer, now := newScheduler(t)
	disk := &fullDisk{Store: s.store, full: true}
	s.store = disk
	reminder, err := s.Set(t.Context(), "主人", Request{Text: "该喝水了。", At: now.Now().Add(time.Minute), Rule: "FREQ=DAILY;COUNT=1"})
	if err != nil {
		t.Fatal(err)
	}
	now.advance(time.Minute)
	speakDue(t, s, announcer)
	later := now.Now().Add(time.Hour).UTC()
	if _, err := s.Cancel(t.Context(), "主人", reminder.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Restore(t.Context(), "主人", reminder.ID, later); err != nil {
		t.Fatal(err)
	}
	disk.full = false
	speakDue(t, s, announcer)
	if stored, err := s.store.Get(t.Context(), "主人", reminder.ID); err != nil || !stored.NextAt.Equal(later) {
		t.Errorf("新排的 %v 被盖成了 %v（%v）", later, stored.NextAt, err)
	}
}

// 到点交出去的写明点开去哪、说的是哪一次、要不要紧：都问日历；很早以前没有日程的提醒，日程、哪一次都是空的；日历这时问不到的当要紧
// （宁可多说一遍）。
func TestAnnouncementTellsWhichEvent(t *testing.T) {
	s, announcer, clock := newScheduler(t)
	start := clock.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	events := &flakyEvents{text: "看牙医，还有 1 小时。", important: true, start: start}
	s.UseEvents(events)
	if _, err := s.Set(t.Context(), "主人", Request{Text: "该喝水了。", After: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if err := s.ArmEvent(t.Context(), "主人", "ev1", []EventAlert{{Lead: time.Hour, Next: start.Add(-time.Hour), Text: "看牙医"}}); err != nil {
		t.Fatal(err)
	}
	clock.advance(time.Hour)
	s.handleDue(t.Context())
	taken := announcer.taken()
	if len(taken) != 2 {
		t.Fatalf("交出去 %d 条", len(taken))
	}
	for _, announcement := range taken {
		message := announcement.Outreach
		if announcement.Text == "该喝水了。" {
			if message.Target.ID != "" || !message.Target.OccurrenceStart.IsZero() || message.Important {
				t.Errorf("没有日程的：%+v", message)
			}
		} else if message.Target.ID != "ev1" || !message.Target.OccurrenceStart.Equal(start) || !message.Important || message.Lead != time.Hour || !message.Due.Equal(start.Add(-time.Hour)) {
			t.Errorf("日程带的：%+v", message)
		}
		announcement.Done(brain.AnnouncementDropped)
	}
	events.fail = true
	s.handleDue(t.Context())
	for _, announcement := range announcer.taken() {
		if message := announcement.Outreach; message.Important != (message.Target.ID != "") {
			t.Errorf("日历问不到：%+v", message)
		}
	}
}
