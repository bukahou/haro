package outreach_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/reminders"
)

var silent = slog.New(slog.NewTextHandler(io.Discard, nil))

// voice 把句子原样放进声音里；broken 时合成用不了。
type voice struct{ broken bool }

func (v voice) Synthesize(_ context.Context, utterance brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		if v.broken {
			yield(realtimeproto.PCMAudio{}, errors.New("合成服务连不上"))
			return
		}
		yield(realtimeproto.PCMAudio{Format: realtimeproto.AudioFormat{SampleRate: 16000, Channels: 1}, Data: []byte(utterance.Text)}, nil)
	}
}

// home 是一个家：对话库、对话簿、终端的中转、决定的那一处。
type home struct {
	t        *testing.T
	path     string
	store    *conversationstore.SQLiteStore
	book     *brain.ConversationBook
	hub      *brain.NoticeHub
	settings *outreach.Settings
	reach    *outreach.Service
	now      atomic.Int64 // Unix 秒
	terminal bool         // 账号名下有没有终端
	voice    atomic.Pointer[swappable]
}

// swappable 是现在用来出声的（一般是 hub，测试可以换）。
type swappable struct{ outreach.Voice }

func (h *home) Announce(a brain.Announcement) bool { return h.voice.Load().Announce(a) }

func (h *home) Notify(person string, notice realtimeproto.HaroNotice) int {
	return h.voice.Load().Notify(person, notice)
}

func (h *home) speakWith(voice outreach.Voice) { h.voice.Store(&swappable{voice}) }

var night = quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour, Location: time.UTC}

var noon = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func newHome(t *testing.T, path string) *home { return newHomeAt(t, path, noon) }

// newHomeAt 同 newHome，现在是 at。
func newHomeAt(t *testing.T, path string, at time.Time) *home {
	t.Helper()
	h := &home{t: t, path: path, hub: brain.NewNoticeHub(), terminal: true}
	h.now.Store(at.Unix())
	var err error
	if h.store, err = conversationstore.OpenSQLite(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	h.book = brain.NewConversationBook(h.store, brain.Options{}, silent)
	h.book.FindOutreachIn(h.store)
	if h.settings, err = outreach.OpenSettings(t.Context(), &memoryStore{}, func(string) (string, bool) { return "a1", true }, night,
		func() time.Time { return time.Unix(h.now.Load(), 0).UTC() }); err != nil {
		t.Fatal(err)
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	h.settings.OfferTo(outreach.KindService, func(string) bool { return true })
	h.voice.Store(&swappable{h.hub})
	h.reach = outreach.NewService(outreach.Options{Voice: h, Settings: h.settings, HasTerminal: func(string) bool { return h.terminal }, Phrases: phrases,
		Retry: 20 * time.Millisecond, Now: func() time.Time { return time.Unix(h.now.Load(), 0).UTC() }, Logger: silent})
	h.reach.Connect(h.book, h.store)
	h.hub.OnTerminalJoined(h.reach.Wake)
	t.Cleanup(h.close)
	return h
}

func (h *home) close() {
	_ = h.reach.Close()
	_ = h.book.Close()
	_ = h.store.Close()
}

// terminal 是一台连着、有音箱的终端：收到的声音马上播完报回去；记下说过什么、响过几声。
type terminal struct {
	session *brain.Session
	heard   atomic.Pointer[string]
	mu      sync.Mutex
	lines   []string // 说过的每一句，按先后
	chimes  atomic.Int32
	cut     atomic.Bool // 说到一半（刚收到声音）就断开
	barged  atomic.Bool // 刚开始播就被主人打断
	speaks  func()      // 打断着说完话、认出是谁以后调用；early = 在终端报打断之前
	early   bool
	stopped chan struct{}
}

func (h *home) connect(synth brain.SpeechSynthesizer, cut bool) *terminal {
	h.t.Helper()
	parts := brain.Components{Notices: h.hub, Synthesizer: synth, Conversations: h.book, TerminalID: "t1"}
	device := &terminal{session: brain.NewSession(parts, brain.Options{}, silent), stopped: make(chan struct{})}
	device.cut.Store(cut)
	h.t.Cleanup(func() { _ = device.session.Close() })
	go func() {
		defer close(device.stopped)
		for {
			select {
			case event := <-device.session.Events():
				switch event := event.(type) {
				case realtimeproto.ResponseOutputAudioTranscriptDelta:
					device.heard.Store(&event.Delta)
					device.mu.Lock()
					device.lines = append(device.lines, event.Delta)
					device.mu.Unlock()
				case realtimeproto.HaroNotice:
					device.chimes.Add(1)
				case realtimeproto.ResponseDone:
					if device.cut.Load() {
						_ = device.session.Close()
						return
					}
					_ = device.session.Send(context.Background(), realtimeproto.HaroPlaybackStarted{})
					if device.barged.Load() {
						if device.speaks != nil && device.early { // 播完、记下在等之前就认出来了
							device.speaks()
						}
						_ = device.session.Send(context.Background(), realtimeproto.ConversationItemTruncate{AudioEndMs: 1})
						time.Sleep(100 * time.Millisecond) // 主人在说话
						if device.speaks != nil && !device.early {
							device.speaks()
						}
					}
					_ = device.session.Send(context.Background(), realtimeproto.HaroPlaybackStopped{})
				}
			case <-time.After(3 * time.Second):
				return
			}
		}
	}()
	if err := device.session.Send(context.Background(), realtimeproto.HaroTerminalDevices{Microphone: "麦克风", Speaker: "音箱"}); err != nil {
		h.t.Fatal(err)
	}
	return device
}

// drained 等发给这台终端的都处理完：结果出来时，提示音可能还排在队里。
func (d *terminal) drained() {
	for deadline := time.Now().Add(3 * time.Second); len(d.session.Events()) > 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // 刚取出来的那一个
}

func (d *terminal) rung() int32 {
	d.drained()
	return d.chimes.Load()
}

func (d *terminal) said() string {
	d.drained()
	if text := d.heard.Load(); text != nil {
		return *text
	}
	return ""
}

// occasion 是一件这一类的事；结果送进 results。
func occasion(kind outreach.Kind, results chan<- brain.AnnouncementOutcome) brain.Announcement {
	message := map[outreach.Kind]*brain.Outreach{outreach.KindReminder: outreach.ReminderMessage("ev1", 0, noon), outreach.KindTodo: outreach.TodoMessage(noon),
		outreach.KindResearch: outreach.ResearchMessage(7), outreach.KindBriefing: outreach.BriefingMessage(noon, outreach.EditionMorning),
		outreach.KindWatch: outreach.WatchMessage(3, 9), outreach.KindLedger: {Kind: string(outreach.KindLedger), Target: brain.OutreachTarget{Screen: outreach.ScreenFixedCosts}},
		outreach.KindService: {ID: "service-1", Kind: string(outreach.KindService), Target: brain.OutreachTarget{Screen: outreach.ScreenServiceAlerts}}}[kind]
	return brain.Announcement{Person: "主人", Text: "该吃药了。", About: "到点提醒 #1", Note: "到点提醒 #1：说出来的", Outreach: message,
		Done: func(outcome brain.AnnouncementOutcome) { results <- outcome }}
}

func wait(t *testing.T, results <-chan brain.AnnouncementOutcome) brain.AnnouncementOutcome {
	t.Helper()
	select {
	case outcome := <-results:
		return outcome
	case <-time.After(3 * time.Second):
		t.Fatal("一直没有结果")
		return 0
	}
}

// messages 是主人主对话里「找你」的几条，和主对话一共几轮（从库里读）。
func (h *home) messages() (list []conversationstore.OutreachMessage, turns int) {
	h.t.Helper()
	list, err := h.store.OutreachMessages(h.t.Context(), "主人", conversationstore.OutreachQuery{Limit: 50})
	if err != nil {
		h.t.Fatal(err)
	}
	recorded, err := h.store.ThreadTurns(h.t.Context(), "主人", brain.VoiceThread, 0, 50)
	if err != nil {
		h.t.Fatal(err)
	}
	return list, len(recorded)
}

// 三类 × 三条路 × 安静时段内外 × 有终端在线 / 名下没有终端 / 终端不在线：终端收到什么、主对话里恰好一条、看没看过。
func TestEveryWayOfReachingTheOwner(t *testing.T) {
	for _, kind := range outreach.Kinds() {
		for _, route := range outreach.Routes {
			for _, quiet := range []bool{false, true} {
				for _, terminals := range []string{"在线", "名下没有", "不在线"} {
					t.Run(fmt.Sprintf("%s/%s/安静=%v/终端%s", kind, route, quiet, terminals), func(t *testing.T) {
						h := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
						if quiet {
							h.now.Store(noon.Add(12 * time.Hour).Unix())
						}
						h.terminal = terminals != "名下没有"
						var device *terminal
						if terminals == "在线" {
							device = h.connect(voice{}, false)
						}
						// 走哪条路：安静时段里只有自己定的提醒出声；名下没有终端的不出声
						want := route
						if quiet && kind != outreach.KindReminder || !h.terminal {
							want = outreach.RouteApp
						}
						results := make(chan brain.AnnouncementOutcome, 1)
						asked := occasion(kind, results)
						if kind == outreach.KindResearch || kind == outreach.KindWatch || kind == outreach.KindLedger || kind == outreach.KindService { // 没有调度管着的：一直试到告诉成了；这里只等 0 秒
							h.reach.Tell(asked, route, time.Unix(h.now.Load(), 0))
						} else {
							h.choose(kind, route)
							taken := h.reach.Announce(asked)
							if wantTaken := want == outreach.RouteApp || device != nil; taken != wantTaken {
								t.Fatalf("交出去 = %v，应是 %v", taken, wantTaken)
							}
							if !taken { // 调度过了补说的时间
								if _, turns := h.messages(); turns != 0 {
									t.Errorf("还没说成、还会再试的，主对话里不该有：%d 轮", turns)
								}
								if !h.reach.PostMissed(asked, noon) {
									t.Fatal("错过了的应放得进主对话")
								}
							}
						}
						outcome := wait(t, results)
						spoken, chimed := want == outreach.RouteSpeak && device != nil, want == outreach.RouteChime && device != nil
						if (outcome == brain.AnnouncementSpoken) != spoken || (outcome == brain.AnnouncementChimed) != chimed || !spoken && !chimed && outcome != brain.AnnouncementPosted {
							t.Errorf("结果 %d", outcome)
						}
						if device != nil && ((device.said() != "") != spoken || (device.rung() == 1) != chimed) {
							t.Errorf("终端：说了 %q、响了 %d 声", device.said(), device.rung())
						}
						list, turns := h.messages()
						if len(list) != 1 || turns != 1 || list[0].Kind != string(kind) || list[0].Text == "" {
							t.Fatalf("主对话里应恰好一条：%+v，%d 轮", list, turns)
						}
						if list[0].Seen() != spoken {
							t.Errorf("说出来、播完了的才算看过：%+v", list[0])
						}
					})
				}
			}
		}
	}
}

// choose 让这一类走这条路。
func (h *home) choose(kind outreach.Kind, route outreach.Route) {
	h.t.Helper()
	if _, err := h.settings.ChangeOf(h.t.Context(), "a1", outreach.Change{Routes: map[outreach.Kind]outreach.Route{kind: route}}); err != nil {
		h.t.Fatal(err)
	}
}

// 说到一半终端断了：不算说过；再说一遍以后主对话里还是一条，改成完整的那句，算看过了。合成用不了改响一声的也留一条、算没看过。
func TestRetriesNeverLeaveTwoMessages(t *testing.T) {
	h := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
	results := make(chan brain.AnnouncementOutcome, 1)
	broken := h.connect(voice{}, true)
	if !h.reach.Announce(occasion(outreach.KindReminder, results)) {
		t.Fatal("有在线的终端")
	}
	if outcome := wait(t, results); outcome != brain.AnnouncementDropped {
		t.Fatalf("没播完就断了：%d", outcome)
	}
	<-broken.stopped
	if list, turns := h.messages(); len(list) != 1 || turns != 1 || list[0].Seen() {
		t.Fatalf("断的那次：%+v %d", list, turns)
	}
	h.connect(voice{}, false)
	if !h.reach.Announce(occasion(outreach.KindReminder, results)) || wait(t, results) != brain.AnnouncementSpoken {
		t.Fatal("连上以后再说一遍")
	}
	if list, turns := h.messages(); len(list) != 1 || turns != 1 || !list[0].Seen() || list[0].Text != "该吃药了。" {
		t.Errorf("再说一遍以后：%+v %d", list, turns)
	}

	mute := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
	device := mute.connect(voice{broken: true}, false)
	if !mute.reach.Announce(occasion(outreach.KindReminder, results)) || wait(t, results) != brain.AnnouncementChimed || device.rung() != 1 {
		t.Fatal("合成用不了：应响一声")
	}
	if list, turns := mute.messages(); len(list) != 1 || turns != 1 || list[0].Seen() || list[0].Text != "该吃药了。" {
		t.Errorf("响了一声的：%+v %d", list, turns)
	}
}

// 播的时候被主人打断：算说过了（不再说一遍），没播完所以不算看过，App 里还标着；主对话里一条。
func TestInterruptedIsToldButNotSeen(t *testing.T) {
	h := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
	h.connect(voice{}, false).barged.Store(true)
	results := make(chan brain.AnnouncementOutcome, 1)
	if !h.reach.Announce(occasion(outreach.KindReminder, results)) || wait(t, results) != brain.AnnouncementSpoken {
		t.Fatal("打断的也算说过")
	}
	if list, turns := h.messages(); len(list) != 1 || turns != 1 || list[0].Seen() {
		t.Errorf("%+v %d 轮", list, turns)
	}
}

// 写进主对话以后、记下「说过了」之前服务端重启：重启以后再来一次，还是那一条，编号、轮次不变；已经看过的还是看过。
func TestRestartBetweenTheTwoWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	h := newHome(t, path)
	results := make(chan brain.AnnouncementOutcome, 1)
	h.terminal = false
	h.reach.Announce(occasion(outreach.KindTodo, results))
	wait(t, results)
	first, _ := h.messages()
	h.reach.MarkSeen("主人", outreach.TodoMessage(noon))
	h.close()

	again := newHome(t, path)
	again.terminal = false
	again.reach.Announce(occasion(outreach.KindTodo, results))
	if outcome := wait(t, results); outcome != brain.AnnouncementPosted {
		t.Fatalf("重启以后：%d", outcome)
	}
	if list, turns := again.messages(); len(list) != 1 || turns != 1 || list[0].Seq != first[0].Seq || !list[0].Seen() {
		t.Errorf("重启以后：%+v %d 轮", list, turns)
	}
}

// 主对话存不进库：响过的不反复响，存得进了补上；只放 App 的当没告诉成，由交来的一方再来。
func TestConversationDatabaseFailure(t *testing.T) {
	h := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
	device := h.connect(voice{}, false)
	flaky := &flakyConversations{ConversationBook: h.book}
	flaky.failures.Store(2)
	h.reach.Connect(flaky, h.store)
	results := make(chan brain.AnnouncementOutcome, 1)
	h.reach.Tell(occasion(outreach.KindResearch, results), outreach.RouteChime, noon)
	if outcome := wait(t, results); outcome != brain.AnnouncementChimed || device.rung() != 1 {
		t.Errorf("存了三次才成：结果 %d，响了 %d 声", outcome, device.rung())
	}
	if list, _ := h.messages(); len(list) != 1 {
		t.Errorf("补上的：%+v", list)
	}
	flaky.failures.Store(1)
	h.terminal = false
	h.reach.Announce(occasion(outreach.KindReminder, results))
	if outcome := wait(t, results); outcome != brain.AnnouncementDropped {
		t.Errorf("没存成的只放 App 的：%d", outcome)
	}
}

// 要说出来的调查查完时终端不在线：连上就说；到时候还没连上就只放进主对话。没接上主对话之前交来的，接上以后再告诉。
func TestTellWaitsForATerminal(t *testing.T) {
	h := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
	results := make(chan brain.AnnouncementOutcome, 1)
	h.reach.Tell(occasion(outreach.KindResearch, results), outreach.RouteSpeak, noon.Add(30*time.Minute))
	select {
	case outcome := <-results:
		t.Fatalf("终端没连上之前不该有结果：%d", outcome)
	case <-time.After(100 * time.Millisecond):
	}
	device := h.connect(voice{}, false)
	if outcome := wait(t, results); outcome != brain.AnnouncementSpoken || device.said() == "" {
		t.Errorf("连上以后：%d %q", outcome, device.said())
	}

	late := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
	late.reach.Tell(occasion(outreach.KindResearch, results), outreach.RouteSpeak, noon.Add(30*time.Minute))
	late.now.Store(noon.Add(31 * time.Minute).Unix())
	if outcome := wait(t, results); outcome != brain.AnnouncementPosted {
		t.Errorf("过了半小时：%d", outcome)
	}

	early := outreach.NewService(outreach.Options{Voice: h.hub, Settings: h.settings, HasTerminal: func(string) bool { return false }, Retry: time.Hour, Logger: silent})
	defer early.Close()
	other := occasion(outreach.KindResearch, results)
	other.Outreach = outreach.ResearchMessage(8)
	if early.Announce(other) {
		t.Error("还没接上主对话：交不出去")
	}
	early.Tell(other, "", noon)
	early.Connect(h.book, h.store)
	if outcome := wait(t, results); outcome != brain.AnnouncementPosted {
		t.Errorf("接上以后：%d", outcome)
	}
}

// flakyConversations 前 failures 次存不进去。
type flakyConversations struct {
	*brain.ConversationBook
	failures atomic.Int32
}

func (f *flakyConversations) PutOutreach(ctx context.Context, person string, message brain.OutreachMessage) error {
	if f.failures.Add(-1) >= 0 {
		return errors.New("database or disk is full (13)")
	}
	return f.ConversationBook.PutOutreach(ctx, person, message)
}

// 提醒的调度、决定的那一处、对话库连在一起：终端一直不在线，过了半小时主对话里一条；写好以后、调度还没记下就重启，也还是一条；
// 之后照旧在他下次开口时告诉他。
func TestSchedulerAndConversationSurviveRestarts(t *testing.T) {
	path, notes := filepath.Join(t.TempDir(), "conversations.db"), filepath.Join(t.TempDir(), "notes.db")
	run := func(at time.Time, use func(h *home, s *reminders.Scheduler)) {
		h := newHome(t, path)
		h.now.Store(at.Unix())
		store, err := reminders.OpenSQLite(t.Context(), notes)
		if err != nil {
			t.Fatal(err)
		}
		s := reminders.NewScheduler(store, h.reach, reminders.SchedulerOptions{Location: time.UTC, Retry: 10 * time.Millisecond,
			Now: func() time.Time { return time.Unix(h.now.Load(), 0) }}, silent)
		s.UseMissedPoster(h.reach)
		ctx, stop := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { defer close(stopped); s.Run(ctx) }()
		use(h, s)
		h.close()
		stop()
		<-stopped
		_ = store.Close()
	}
	one := func(h *home) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if list, turns := h.messages(); len(list) == 1 && turns == 1 {
				break
			}
			if time.Now().After(deadline) {
				list, turns := h.messages()
				t.Fatalf("应恰好一条：%+v %d 轮", list, turns)
			}
		}
		time.Sleep(100 * time.Millisecond) // 再给它几次机会
		if list, turns := h.messages(); len(list) != 1 || turns != 1 || list[0].Seen() {
			t.Fatalf("多出来了：%+v %d 轮", list, turns)
		}
	}
	run(noon, func(h *home, s *reminders.Scheduler) {
		if _, err := s.Set(t.Context(), "主人", reminders.Request{Text: "该吃药了。", After: time.Minute}); err != nil {
			t.Fatal(err)
		}
		h.now.Store(noon.Add(2 * time.Minute).Unix())
		s.Poke()
		time.Sleep(50 * time.Millisecond)
		if list, _ := h.messages(); len(list) != 0 {
			t.Errorf("还会补说的：%+v", list)
		}
		h.now.Store(noon.Add(32 * time.Minute).Unix())
		s.Poke()
		one(h)
	})
	run(noon.Add(time.Hour), func(h *home, s *reminders.Scheduler) {
		one(h)
		if brief := s.Brief("主人"); len(brief.Lines) != 1 {
			t.Errorf("他下次开口时还要告诉他：%v", brief.Lines)
		}
	})
}

// flakyRecords 前 failures 次写不进去。
type flakyRecords struct {
	*conversationstore.SQLiteStore
	failures atomic.Int32
}

func (f *flakyRecords) fails() error {
	if f.failures.Add(-1) >= 0 {
		return errors.New("盘满了")
	}
	return nil
}

func (f *flakyRecords) AwaitOutreachAnswer(ctx context.Context, person, id, how string, again, giveUp time.Time) error {
	if err := f.fails(); err != nil {
		return err
	}
	return f.SQLiteStore.AwaitOutreachAnswer(ctx, person, id, how, again, giveUp)
}

func (f *flakyRecords) OutreachSaidAgain(ctx context.Context, person, id string, at, giveUp time.Time) error {
	if err := f.fails(); err != nil {
		return err
	}
	return f.SQLiteStore.OutreachSaidAgain(ctx, person, id, at, giveUp)
}

func (f *flakyRecords) AcknowledgeHeard(ctx context.Context, person string, at time.Time, hows ...string) ([]string, error) {
	if err := f.fails(); err != nil {
		return nil, err
	}
	return f.SQLiteStore.AcknowledgeHeard(ctx, person, at, hows...)
}

// unwrite 直接改库里的一条：装成那一步还没写就停了。
func unwrite(t *testing.T, path, statement string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

// 集群里的服务说的：只能跟本人说，但是念得出来（念的是短的那句），之后留在历史里的还是只给本人看；说到一半被打断的也一样。
func TestServiceAlertsAreSpokenYetStayOwnerOnly(t *testing.T) {
	h := newHome(t, filepath.Join(t.TempDir(), "conversations.db"))
	device := h.connect(voice{}, false)
	results := make(chan brain.AnnouncementOutcome, 1)
	tell := func(id string) {
		a := occasion(outreach.KindService, results)
		a.Outreach.ID, a.OwnerOnly, a.FromOutside, a.Text, a.Aloud = id, true, true, "监控 说出事了：接口报错变多（很长的标题）。", "监控 说出事了。"
		a.NoContent = id == "service-2"
		h.reach.Tell(a, "", noon)
		if outcome := wait(t, results); outcome != brain.AnnouncementSpoken {
			t.Fatal(outcome)
		}
	}
	tell("service-1")
	if device.said() != "监控 说出事了。" || device.rung() != 0 {
		t.Errorf("念了 %q，响了 %d 声", device.said(), device.rung())
	}
	device.barged.Store(true)
	tell("service-2")
	turns, err := h.store.ThreadTurns(h.t.Context(), "主人", brain.VoiceThread, 0, 50)
	if err != nil || len(turns) != 2 {
		t.Fatal(turns, err)
	}
	for _, turn := range turns {
		for _, message := range turn.Messages {
			if !message.OwnerOnly || message.OwnerOnlyEnds != (turn.Seq == 2) || message.Synthetic && strings.Contains(message.Text, "接口") {
				t.Errorf("第 %d 轮：%+v", turn.Seq, message)
			}
		}
		if turn.OutsideSeen != "" && !turn.ToldFromOutside() {
			t.Errorf("第 %d 轮要算看过别人写的字", turn.Seq)
		}
	}
	if found, err := h.store.UnindexedTurns(t.Context(), "m", 10); err != nil || len(found) != 2 || found[0].Text() != "" {
		t.Errorf("按意思找不到它：%+v %v", found, err)
	}
	if list, _ := h.messages(); !list[0].FromOutside || list[0].Text == "" {
		t.Errorf("App 里看得到：%+v", list[0])
	}
}

// 有的账号才有的一类：别的账号的设置里没有它，也改不了。
func TestKindOfferedToSomeAccounts(t *testing.T) {
	h := newHome(t, "")
	h.settings.OfferTo(outreach.KindService, func(account string) bool { return account == "a1" })
	has := func(account string) bool {
		return slices.ContainsFunc(h.settings.ViewOf(account).Kinds, func(kind outreach.KindView) bool { return kind.Kind == outreach.KindService })
	}
	if !has("a1") || has("a2") {
		t.Error(has("a1"), has("a2"))
	}
	change := outreach.Change{Routes: map[outreach.Kind]outreach.Route{outreach.KindService: outreach.RouteApp}}
	if _, err := h.settings.ChangeOf(t.Context(), "a2", change); !errors.Is(err, outreach.ErrUnknownKind) {
		t.Error(err)
	}
	if view, err := h.settings.ChangeOf(t.Context(), "a1", change); err != nil || h.settings.RouteOf("主人", outreach.KindService) != outreach.RouteApp {
		t.Error(view, err)
	}
}

// 只能跟本人说的（盯邮箱）：主人把这一类设成说出来、这一件还说过马上说，家里也只响一声、不念；设成只放 App 的照旧不出声。
func TestOwnerOnlyIsNeverSpoken(t *testing.T) {
	h := newHome(t, "")
	device := h.connect(voice{}, false)
	results := make(chan brain.AnnouncementOutcome, 1)
	tell := func(asked outreach.Route, id int64) brain.AnnouncementOutcome {
		a := occasion(outreach.KindWatch, results)
		a.Outreach, a.OwnerOnly, a.NoContent = outreach.WatchMessage(3, id), true, true
		h.reach.Tell(a, asked, noon)
		return wait(t, results)
	}
	h.choose(outreach.KindWatch, outreach.RouteSpeak)
	for i, asked := range []outreach.Route{"", outreach.RouteSpeak} {
		if outcome := tell(asked, int64(i+1)); outcome != brain.AnnouncementChimed || device.said() != "" || device.rung() != int32(i+1) {
			t.Errorf("要求 %q：%v，念了 %q，响了 %d 声", asked, outcome, device.said(), device.rung())
		}
	}
	h.choose(outreach.KindWatch, outreach.RouteApp)
	if outcome := tell("", 9); outcome != brain.AnnouncementPosted || device.rung() != 2 {
		t.Errorf("只放 App：%v，响了 %d 声", outcome, device.rung())
	}
	turns, err := h.store.ThreadTurns(t.Context(), "主人", brain.VoiceThread, 0, 50)
	if err != nil || len(turns) != 3 {
		t.Fatal(turns, err)
	}
	for _, turn := range turns {
		for _, message := range turn.Messages {
			if !message.OwnerOnly || !message.OwnerOnlyEnds {
				t.Errorf("没写内容的照样只给本人看，不往后传：%+v", message)
			}
		}
	}
	if watch, check, ok := outreach.WatchCheckIn(outreach.WatchMessage(12, 345).ID); !ok || watch != 12 || check != 345 {
		t.Errorf("从编号取回：%d %d %v", watch, check, ok)
	}
	for _, id := range []string{outreach.WatchStoppedMessage(12, noon).ID, "reminder-1-2", "watch-", "watch-a-1"} {
		if _, _, ok := outreach.WatchCheckIn(id); ok {
			t.Errorf("%s 不是告诉有变化的那种", id)
		}
	}
}
