package outreach_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/reminders"
)

// 要紧的提醒从头到尾：日历、提醒的调度、决定的那一处、对话库、终端都是真的，钟由测试拨。

type family struct {
	*home
	calendar  *calendar.Service
	scheduler *reminders.Scheduler
	desk      calendar.ReminderDesk
	reminders *reminders.SQLiteStore
	stop      func() // 服务端停下（库都关掉），之后可以在同一个目录再起一个
}

// newFamily 起一个服务端；dir 里有以前的库就接着用，现在是 at。
func newFamily(t *testing.T, dir string, at time.Time) *family {
	t.Helper()
	h := newHomeAt(t, filepath.Join(dir, "conversations.db"), at)
	store, err := reminders.OpenSQLite(t.Context(), filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	events, err := calendar.OpenStore(t.Context(), filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return time.Unix(h.now.Load(), 0).UTC() }
	f := &family{home: h, reminders: store}
	f.scheduler = reminders.NewScheduler(store, h.reach, reminders.SchedulerOptions{Location: time.UTC, Now: clock, Retry: 20 * time.Millisecond}, silent)
	f.scheduler.UseMissedPoster(h.reach)
	f.calendar = calendar.NewService(events, calendar.Options{Scheduler: f.scheduler, Phrases: phrases.Say, Location: time.UTC, Now: clock, Logger: silent,
		Changed: h.reach.EventChanged})
	f.scheduler.UseEvents(f.calendar)
	h.reach.UseReminders(f.calendar, f.scheduler)
	h.hub.OnTerminalJoined(f.scheduler.Poke)
	h.hub.OnSpoke(h.reach.Spoke)
	f.desk = calendar.ReminderDesk{Calendar: f.calendar, Scheduler: f.scheduler}
	running, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); f.scheduler.Run(running) }()
	done := false
	f.stop = func() {
		if done {
			return
		}
		done = true
		cancel()
		<-stopped
		h.close()
		_, _ = store.Close(), events.Close()
	}
	t.Cleanup(f.stop)
	return f
}

// pass 过了 d。
func (f *family) pass(d time.Duration) {
	f.now.Add(int64(d / time.Second))
	f.scheduler.Poke()
	f.reach.Wake()
}

// pills 定一条要紧的「该吃药了」，一分钟以后响，过到那时候。
func (f *family) pills() reminders.Reminder {
	f.t.Helper()
	set := f.remind("该吃药了。", true)
	f.pass(time.Minute)
	return set
}

func (f *family) remind(text string, important bool) reminders.Reminder {
	f.t.Helper()
	set, err := f.desk.Set(f.t.Context(), "主人", reminders.Request{Text: text, After: time.Minute, Important: important})
	if err != nil {
		f.t.Fatal(err)
	}
	return set
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("一直没等到：" + what)
		}
	}
}

// only 是主对话里唯一的一条。
func (f *family) only() conversationstore.OutreachMessage {
	f.t.Helper()
	list, turns := f.messages()
	if len(list) != 1 || turns != 1 {
		f.t.Fatalf("主对话里应恰好一条：%+v，%d 轮", list, turns)
	}
	return list[0]
}

// told 等第一遍告诉过、开始等他应（或者不用等了）。
func (f *family) told() conversationstore.OutreachMessage {
	f.t.Helper()
	eventually(f.t, "第一遍告诉过", func() bool { list, _ := f.messages(); return len(list) > 0 && list[0].Answer.ToldHow != "" })
	return f.only()
}

// saidLines 等这台终端一共说过 count 句，再确认没有多说。
func (d *terminal) saidLines(t *testing.T, count int) []string {
	t.Helper()
	lines := func() []string { d.mu.Lock(); defer d.mu.Unlock(); return slices.Clone(d.lines) }
	eventually(t, "说完", func() bool { return len(lines()) >= count })
	time.Sleep(60 * time.Millisecond)
	if got := lines(); len(got) != count {
		t.Fatalf("应说 %d 句，说了 %q", count, got)
	}
	return lines()
}

func (f *family) answered(why string) {
	f.t.Helper()
	eventually(f.t, why, func() bool { return f.only().Answer.Acknowledged() })
	if message := f.only(); !message.Answer.AgainAt.IsZero() || !message.Answer.GiveUpAt.IsZero() || message.Answer.Unconfirmed() {
		f.t.Errorf("%s：应过了就不再等：%+v", why, message.Answer)
	}
}

func (f *family) unconfirmed() conversationstore.OutreachMessage {
	f.t.Helper()
	eventually(f.t, "标成没确认", func() bool { return f.only().Answer.Unconfirmed() })
	return f.only()
}

// 说完没人应：不到 5 分钟不再说，5 分钟再说一次（前面加「再说一次」），再过 5 分钟标没确认，不会有第三遍；主对话里还是那一条、文字没变，
// 记着第二遍是什么时候。他下次开口时附在情况说明里，听完就算应过；被打断两次以后也不再附。
func TestImportantReminderIsRepeatedOnce(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	device := f.connect(voice{}, false)
	set := f.pills()
	first := f.told()
	if first.Text != "该吃药了。" || !first.Seen() || !first.Important || first.Answer.ToldHow != "speak" || first.Ending != brain.EndingCompleted ||
		first.Target.ID != set.EventID || !first.Target.OccurrenceStart.Equal(set.NextAt) || !first.Due.Equal(set.NextAt) {
		t.Fatalf("第一遍：%+v", first)
	}
	f.pass(outreach.AnswerWait - time.Second)
	device.saidLines(t, 1)
	f.pass(time.Second)
	if lines := device.saidLines(t, 2); lines[1] != "再说一次：该吃药了。" {
		t.Errorf("第二遍：%q", lines)
	}
	eventually(t, "记下第二遍", func() bool { return !f.only().Answer.SaidAgainAt.IsZero() })
	if again := f.only(); again.Text != first.Text || again.Seq != first.Seq || !again.At.Equal(first.At) || !again.Answer.AgainAt.IsZero() ||
		again.Answer.GiveUpAt.Sub(again.Answer.SaidAgainAt) != outreach.AnswerWait {
		t.Errorf("第二遍以后：%+v", again)
	}
	if brief := f.reach.Brief("主人"); len(brief.Lines) != 0 {
		t.Errorf("还在等的不说：%q", brief.Lines)
	}
	f.pass(outreach.AnswerWait)
	f.unconfirmed()
	f.pass(time.Hour)
	device.saidLines(t, 2)
	if _, unconfirmed, _ := f.store.CountOutreach(t.Context(), "主人"); unconfirmed != 1 {
		t.Errorf("没确认的有几条：%d", unconfirmed)
	}
	brief := f.reach.Brief("主人")
	if len(brief.Lines) != 1 || !strings.Contains(brief.Lines[0], "该吃药了") || !strings.Contains(brief.Lines[0], "说了两遍") || len(f.reach.Brief("老大").Lines) != 0 {
		t.Fatalf("他开口时告诉他：%q", brief.Lines)
	}
	if len(brief.Basis) != 1 || !strings.Contains(brief.Basis[0], "该吃药了") || strings.Contains(brief.Basis[0], "告诉他") {
		t.Errorf("留在历史里的依据只写是什么事：%q", brief.Basis)
	}
	brief.Interrupted()
	if again := f.reach.Brief("主人"); len(again.Lines) != 1 || !strings.Contains(again.Lines[0], brain.CutNote) {
		t.Errorf("被打断的再附上一次：%q", again.Lines)
	} else {
		again.Delivered()
	}
	f.answered("告诉过他了")
	if len(f.reach.Brief("主人").Lines) != 0 {
		t.Error("告诉过的不再说")
	}
}

// 一个 5 分钟里各种算应、不算应的：算应的没有第二遍，也不标没确认。
func TestWhatCountsAsAnAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		do       func(f *family, set reminders.Reminder) error
		answered bool
		seconds  string // 没算应的，第二遍说什么
	}{
		"本人说了话": {func(f *family, _ reminders.Reminder) error { f.reach.Spoke("主人"); return nil }, true, ""},
		"别人说了话": {func(f *family, _ reminders.Reminder) error { f.reach.Spoke("老大"); return nil }, false, "再说一次：该吃药了。"},
		"点了知道了": {func(f *family, _ reminders.Reminder) error {
			return f.reach.Acknowledge(f.t.Context(), "主人", f.only().ID)
		}, true, ""},
		"别人点知道了": {func(f *family, _ reminders.Reminder) error {
			if err := f.reach.Acknowledge(f.t.Context(), "老大", f.only().ID); !errors.Is(err, outreach.ErrNotFound) {
				return errors.New("别人的应找不到")
			}
			return nil
		}, false, "再说一次：该吃药了。"},
		"App 里看过": {func(f *family, _ reminders.Reminder) error {
			return f.reach.Seen(f.t.Context(), "主人", []string{f.only().ID})
		}, false, "再说一次：该吃药了。"},
		"取消了提醒": {func(f *family, set reminders.Reminder) error {
			return f.calendar.Delete(f.t.Context(), "主人", set.EventID, calendar.Scope{Kind: calendar.ScopeAll})
		}, true, ""},
		"改了时间": {func(f *family, set reminders.Reminder) error {
			return f.change(set, calendar.Patch{When: &calendar.When{Start: set.NextAt.Add(3 * time.Hour)}})
		}, true, ""},
		"改成不要紧": {func(f *family, set reminders.Reminder) error {
			return f.change(set, calendar.Patch{Important: new(false)})
		}, true, ""},
		"改了要说的话": {func(f *family, set reminders.Reminder) error {
			return f.change(set, calendar.Patch{Title: new("该吃两种药了。")})
		}, false, "再说一次：该吃两种药了。"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFamily(t, t.TempDir(), noon)
			device := f.connect(voice{}, false)
			set := f.pills()
			f.told()
			f.pass(3 * time.Minute)
			if err := c.do(f, set); err != nil {
				t.Fatal(err)
			}
			if c.answered {
				f.answered(name) // 当场就算，不用等到该再说的时候
			}
			f.pass(2 * time.Minute)
			if c.answered {
				device.saidLines(t, 1)
				f.pass(time.Hour)
				f.answered(name)
				return
			}
			if lines := device.saidLines(t, 2); lines[1] != c.seconds {
				t.Errorf("第二遍：%q", lines)
			}
			if name == "改了要说的话" && f.only().Text != "该吃药了。" {
				t.Errorf("原来那一轮不改：%q", f.only().Text)
			}
			f.pass(outreach.AnswerWait)
			f.unconfirmed()
		})
	}
}

func (f *family) change(set reminders.Reminder, patch calendar.Patch) error {
	_, err := f.calendar.Edit(f.t.Context(), "主人", set.EventID, patch, calendar.Scope{Kind: calendar.ScopeAll})
	return err
}

// 没确认以后才应的：点了知道了、日程删了，都算应过，不再告诉他。
func TestLateAnswers(t *testing.T) {
	for name, do := range map[string]func(f *family, set reminders.Reminder) error{
		"点了知道了": func(f *family, _ reminders.Reminder) error {
			return f.reach.Acknowledge(f.t.Context(), "主人", f.only().ID)
		},
		"日程删了": func(f *family, set reminders.Reminder) error {
			return f.calendar.Delete(f.t.Context(), "主人", set.EventID, calendar.Scope{Kind: calendar.ScopeAll})
		},
	} {
		f := newFamily(t, t.TempDir(), noon)
		f.terminal = false
		set := f.pills()
		f.told()
		f.pass(2 * outreach.AnswerWait)
		f.unconfirmed()
		f.reach.Spoke("主人") // 早就说过两遍了：这时说话不算应，要告诉他
		time.Sleep(30 * time.Millisecond)
		if len(f.reach.Brief("主人").Lines) != 1 {
			t.Fatal(name, "没确认的要告诉他")
		}
		if err := do(f, set); err != nil {
			t.Fatal(name, err)
		}
		f.answered(name)
		if len(f.reach.Brief("主人").Lines) != 0 {
			t.Error(name, "应过了就不用再告诉")
		}
	}
}

// 走哪条路、终端在不在，两遍各是什么：安静时段里两遍都说；只响一声的响两声，说话算应；改成只放 App 的、名下没有终端的家里不出声，等同样久标
// 没确认，这时说话不算（家里没人听见过）；合成用不了的改响一声。
func TestImportantReminderOnEveryRoute(t *testing.T) {
	for name, c := range map[string]struct {
		route        outreach.Route
		at           time.Time
		noTerminal   bool // 名下没有终端
		mute         bool // 合成用不了
		lines, rings int  // 两遍一共说几句、响几声
		speaking     bool // 说话算不算应
	}{
		"说出来":    {route: outreach.RouteSpeak, at: noon, lines: 2, speaking: true},
		"安静时段":   {route: outreach.RouteSpeak, at: noon.Add(12 * time.Hour), lines: 2, speaking: true},
		"只响一声":   {route: outreach.RouteChime, at: noon, rings: 2, speaking: true},
		"合成用不了":  {route: outreach.RouteSpeak, at: noon, mute: true, rings: 2, speaking: true},
		"只放 App": {route: outreach.RouteApp, at: noon},
		"名下没有终端": {route: outreach.RouteSpeak, at: noon, noTerminal: true},
	} {
		for _, speaks := range []bool{false, true} {
			f := newFamily(t, t.TempDir(), c.at)
			device := f.connect(voice{broken: c.mute}, false)
			f.terminal = !c.noTerminal
			f.choose(outreach.KindReminder, c.route)
			f.pills()
			first := f.told()
			if speaks {
				f.reach.Spoke("主人")
				if c.speaking {
					f.answered(name + "，说了话")
					continue
				}
			}
			f.pass(outreach.AnswerWait)
			if c.lines+c.rings > 0 {
				eventually(t, name+"：第二遍", func() bool { return !f.only().Answer.SaidAgainAt.IsZero() })
			}
			f.pass(outreach.AnswerWait)
			last := f.unconfirmed()
			if got := len(device.saidLines(t, c.lines)); got != c.lines || int(device.rung()) != c.rings || last.Text != first.Text ||
				last.Answer.SaidAgainAt.IsZero() != (c.lines+c.rings == 0) {
				t.Errorf("%s：说了 %d 句、响了 %d 声：%+v", name, got, device.rung(), last)
			}
		}
	}
}

// 说过一遍以后改成只放 App：没有第二遍，照旧等到 10 分钟标没确认。
func TestRouteChangedWhileWaiting(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	device := f.connect(voice{}, false)
	f.pills()
	f.told()
	f.choose(outreach.KindReminder, outreach.RouteApp)
	f.pass(outreach.AnswerWait)
	eventually(t, "不再说", func() bool { return f.only().Answer.AgainAt.IsZero() })
	device.saidLines(t, 1)
	f.pass(outreach.AnswerWait)
	if last := f.unconfirmed(); !last.Answer.SaidAgainAt.IsZero() {
		t.Errorf("没说过第二遍：%+v", last.Answer)
	}
}

// 第一遍说到一半被打断：App 里还是整句，附注里写明听到哪些；没人应的 5 分钟后再说，说完整了那一轮改成说完整的样子，还是一轮。
// 打断着说话的是本人，算应了。
func TestInterruptedImportantReminder(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	device := f.connect(voice{}, false)
	device.barged.Store(true)
	f.pills()
	first := f.told()
	if first.Text != "该吃药了。" || first.Ending != brain.EndingStopped || first.Seen() || !strings.Contains(f.note(), "没有放完") {
		t.Fatalf("被打断的：%+v %q", first, f.note())
	}
	device.barged.Store(false)
	f.pass(outreach.AnswerWait)
	device.saidLines(t, 2)
	eventually(t, "记下第二遍、看过", func() bool { return !f.only().Answer.SaidAgainAt.IsZero() && f.only().Seen() })
	if again := f.only(); again.Text != "该吃药了。" || again.Ending != brain.EndingCompleted || again.Seq != first.Seq || strings.Contains(f.note(), "没有放完") {
		t.Errorf("说完整以后：%+v %q", again, f.note())
	}

	for _, early := range []bool{false, true} { // 认出是谁，在记下「在等他应」之后、之前
		f = newFamily(t, t.TempDir(), noon)
		device = f.connect(voice{}, false)
		device.barged.Store(true)
		device.speaks, device.early = func() { f.reach.Spoke("主人") }, early
		f.pills()
		f.told()
		f.answered("打断着说话的")
	}
}

// note 是主对话里唯一那一轮的系统附注。
func (f *family) note() string {
	f.t.Helper()
	turns, err := f.store.ThreadTurns(f.t.Context(), "主人", brain.VoiceThread, 0, 5)
	if err != nil || len(turns) != 1 {
		f.t.Fatal(turns, err)
	}
	return turns[0].Messages[0].Text
}

// 终端：到点时不在线、连上了再说，5 分钟从说完算起；说过一遍以后断了，第二遍等它连上；一直没连上的，到时候标没确认。
func TestTerminalComesAndGoes(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	f.pills()
	f.pass(20 * time.Minute)
	device := f.connect(voice{}, false)
	first := f.told()
	device.saidLines(t, 1)
	if want := time.Unix(f.now.Load(), 0).Add(outreach.AnswerWait); !first.Answer.AgainAt.Equal(want) {
		t.Errorf("从说完算起：%v，应是 %v", first.Answer.AgainAt, want)
	}
	_ = device.session.Close()
	f.pass(outreach.AnswerWait + 2*time.Minute)
	time.Sleep(60 * time.Millisecond)
	if !f.only().Answer.SaidAgainAt.IsZero() {
		t.Fatal("没有终端，说不了第二遍")
	}
	f.connect(voice{}, false).saidLines(t, 1)
	eventually(t, "记下第二遍", func() bool { return !f.only().Answer.SaidAgainAt.IsZero() })

	f = newFamily(t, t.TempDir(), noon)
	device = f.connect(voice{}, false)
	f.pills()
	f.told()
	_ = device.session.Close()
	f.pass(outreach.AnswerWait)
	f.pass(outreach.AnswerWait)
	if last := f.unconfirmed(); !last.Answer.SaidAgainAt.IsZero() {
		t.Errorf("没说过第二遍：%+v", last.Answer)
	}
	f.connect(voice{}, false).saidLines(t, 0) // 之后才连上的不再说
}

// 一直没有终端、错过了的：主对话里一条，直接标没确认；由提醒的调度在他开口时说「错过了」，这边不再说一遍；听完就算应过。
func TestMissedImportantReminder(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	f.pills()
	f.pass(outreach.CatchUpWindow + time.Minute)
	eventually(t, "放进主对话", func() bool { list, _ := f.messages(); return len(list) == 1 })
	missed := f.unconfirmed()
	if missed.Answer.ToldHow != "missed" || !strings.Contains(missed.Text, "没能说出来") {
		t.Errorf("错过的：%+v", missed)
	}
	f.connect(voice{}, false).saidLines(t, 0)
	if lines := f.reach.Brief("主人").Lines; len(lines) != 0 {
		t.Errorf("错过的由调度说：%q", lines)
	}
	brief := f.scheduler.Brief("主人")
	if len(brief.Lines) != 1 {
		t.Fatalf("错过了：%q", brief.Lines)
	}
	brief.Delivered()
	f.answered("告诉过他了")
}

// 每天的要紧提醒连着几天错过：回来开口时说最后那一次，带上前面还有几次；听完以后，前几天的也算应过、看过，App 上不留没确认。别的提醒没确认的
// 不跟着算。
func TestEarlierMissesOfTheSameReminderAreSettledTogether(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	other := f.remind("该出门了。", true)
	f.pass(time.Minute + outreach.CatchUpWindow + time.Minute)
	eventually(t, "另一条也错过了", func() bool { list, _ := f.messages(); return len(list) == 1 && list[0].Answer.Unconfirmed() })
	if err := f.reminders.MissTold(t.Context(), other.ID); err != nil { // 只留着「没确认」，这次开口不说它
		t.Fatal(err)
	}
	if _, err := f.desk.Set(t.Context(), "主人", reminders.Request{Text: "该吃药了。", After: time.Minute, Rule: "FREQ=DAILY", Important: true}); err != nil {
		t.Fatal(err)
	}
	f.pass(time.Minute)
	for day := range 3 {
		f.pass(outreach.CatchUpWindow + time.Minute)
		eventually(t, "标成没确认", func() bool {
			_, unconfirmed, _ := f.store.CountOutreach(t.Context(), "主人")
			return unconfirmed == day+2
		})
		f.pass(24*time.Hour - outreach.CatchUpWindow - time.Minute)
	}
	brief := f.scheduler.Brief("主人")
	if len(brief.Lines) != 1 || !strings.Contains(brief.Lines[0], "在这之前还有 2 次也没说成（最早 12月23日") {
		t.Fatalf("附上的：%q", brief.Lines)
	}
	if lines := f.reach.Brief("主人").Lines; len(lines) != 0 {
		t.Errorf("没说成的只在一处说：%q", lines)
	}
	brief.Delivered()
	unseen, unconfirmed, err := f.store.CountOutreach(t.Context(), "主人")
	if err != nil || unseen != 1 || unconfirmed != 1 {
		t.Errorf("听完以后只剩另一条：没看过 %d，没确认 %d（%v）", unseen, unconfirmed, err)
	}
}

// 名下没有终端、又一直不点「知道了」的：每天一条没确认。下次开口时同一个提醒只说一句（一共几次、从什么时候起），不同的最多说三件，
// 其余只说还有几件，留到下一次再说；说过的那几件整个算应过。
func TestUnconfirmedBriefingIsCapped(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	f.terminal = false
	texts := []string{"该吃药了。", "该量血压了。", "该出门了。", "该接人了。", "该打针了。"}
	for i, text := range texts {
		if _, err := f.desk.Set(t.Context(), "主人", reminders.Request{Text: text, After: time.Duration(i+1) * time.Minute, Rule: "FREQ=DAILY", Important: true}); err != nil {
			t.Fatal(err)
		}
	}
	const days = 3
	for day := range days {
		f.pass(10 * time.Minute)
		eventually(t, "都放进来、在等", func() bool {
			waiting, _ := f.store.AwaitingOutreach(t.Context())
			return len(waiting) == len(texts)
		})
		f.pass(3 * outreach.AnswerWait)
		eventually(t, "标成没确认", func() bool {
			_, unconfirmed, _ := f.store.CountOutreach(t.Context(), "主人")
			return unconfirmed == (day+1)*len(texts)
		})
		f.pass(24*time.Hour - 10*time.Minute - 3*outreach.AnswerWait)
	}
	brief := f.reach.Brief("主人")
	joined := strings.Join(brief.Lines, "\n")
	if len(brief.Lines) != 4 || strings.Count(joined, "在这之前还有 2 次也没应") != 3 || !strings.Contains(brief.Lines[3], "还有 2 件") || strings.Contains(joined, "吃药") ||
		!strings.Contains(joined, "打针") {
		t.Fatalf("附上的：%q", brief.Lines)
	}
	brief.Delivered()
	if _, unconfirmed, _ := f.store.CountOutreach(t.Context(), "主人"); unconfirmed != 2*days {
		t.Errorf("说过的三件都算应过，还剩 %d 条", unconfirmed)
	}
	if again := f.reach.Brief("主人"); len(again.Lines) != 2 || !strings.Contains(strings.Join(again.Lines, ""), "吃药") {
		t.Errorf("下一次说剩下的两件：%q", again.Lines)
	} else {
		again.Delivered()
	}
	if left := f.reach.Brief("主人"); len(left.Lines) != 0 {
		t.Errorf("都说过了：%q", left.Lines)
	}
}

// 说到一半终端断了、还没再说，那条日程删了、改了时间、改成不要紧：不用再等他应。只改了字的照旧。
func TestHalfSpokenThenTheEventChanges(t *testing.T) {
	for name, c := range map[string]struct {
		do       func(f *family, set reminders.Reminder) error
		answered bool
	}{
		"删了": {func(f *family, set reminders.Reminder) error {
			return f.calendar.Delete(f.t.Context(), "主人", set.EventID, calendar.Scope{Kind: calendar.ScopeAll})
		}, true},
		"改了时间": {func(f *family, set reminders.Reminder) error {
			return f.change(set, calendar.Patch{When: &calendar.When{Start: set.NextAt.Add(3 * time.Hour)}})
		}, true},
		"改成不要紧": {func(f *family, set reminders.Reminder) error {
			return f.change(set, calendar.Patch{Important: new(false)})
		}, true},
		"只改了字": {func(f *family, set reminders.Reminder) error {
			return f.change(set, calendar.Patch{Title: new("该吃两种药了。")})
		}, false},
	} {
		f := newFamily(t, t.TempDir(), noon)
		device := f.connect(voice{}, true) // 说到一半断开
		set := f.pills()
		<-device.stopped
		eventually(t, "写了一轮", func() bool { list, _ := f.messages(); return len(list) == 1 })
		if message := f.only(); message.Answer.ToldHow != "" || message.Answer.Acknowledged() {
			t.Fatalf("%s：还没告诉成：%+v", name, message.Answer)
		}
		if err := c.do(f, set); err != nil {
			t.Fatal(err)
		}
		if c.answered {
			f.answered(name)
			continue
		}
		time.Sleep(50 * time.Millisecond)
		if f.only().Answer.Acknowledged() {
			t.Errorf("%s：提醒还在，还要告诉他", name)
		}
	}
}

// 不要紧的提醒也一样：手机上先点了「知道了」，家里不再说，主对话里照样一条、算看过。
func TestPlainReminderAcknowledgedOnThePhoneFirst(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	set := f.remind("该喝水了。", false)
	f.pass(time.Minute)
	if err := f.reach.Acknowledge(t.Context(), "主人", outreach.ReminderMessage(set.EventID, 0, set.NextAt).ID); err != nil {
		t.Fatal(err)
	}
	device := f.connect(voice{}, false)
	eventually(t, "放进主对话", func() bool { list, _ := f.messages(); return len(list) == 1 })
	device.saidLines(t, 0)
	if message := f.only(); !message.Seen() || message.Text != "该喝水了。" {
		t.Errorf("主对话里：%+v", message)
	}
}

// 改成只响一声、连着的终端没有音箱：照没有终端办 —— 接上有音箱的就响；半小时还没有，主对话里写的是没能说出来，不写响过了。
func TestChimeNeedsASpeaker(t *testing.T) {
	for _, comes := range []bool{true, false} {
		f := newFamily(t, t.TempDir(), noon)
		f.choose(outreach.KindReminder, outreach.RouteChime)
		mute := brain.NewSession(brain.Components{Notices: f.hub, Synthesizer: voice{}, Conversations: f.book, TerminalID: "t0"}, brain.Options{}, silent)
		defer mute.Close()
		if err := mute.Send(t.Context(), realtimeproto.HaroTerminalDevices{Microphone: "麦克风"}); err != nil {
			t.Fatal(err)
		}
		f.remind("该喝水了。", false)
		f.pass(time.Minute)
		time.Sleep(50 * time.Millisecond)
		if list, _ := f.messages(); len(list) != 0 {
			t.Fatalf("还没人听见：%+v", list)
		}
		if comes {
			device := f.connect(voice{}, false)
			eventually(t, "响一声", func() bool { return device.chimes.Load() == 1 })
			eventually(t, "放进主对话", func() bool { list, _ := f.messages(); return len(list) == 1 })
			continue
		}
		f.pass(outreach.CatchUpWindow + time.Minute)
		eventually(t, "放进主对话", func() bool { list, _ := f.messages(); return len(list) == 1 })
		if text := f.only().Text; !strings.Contains(text, "没能说出来") {
			t.Errorf("一直没有能响的：%q", text)
		}
	}
}

// 停机一小时，几个提醒都错过：主对话里按错过的先后；只放 App 的几条同时到点，也是照交来的先后。
func TestMessagesKeepTheirOrder(t *testing.T) {
	for _, appOnly := range []bool{false, true} {
		f := newFamily(t, t.TempDir(), noon)
		if appOnly {
			if _, err := f.settings.ChangeOf(t.Context(), "a1", outreach.Change{Routes: map[outreach.Kind]outreach.Route{outreach.KindReminder: outreach.RouteApp}}); err != nil {
				t.Fatal(err)
			}
		}
		const count = 8
		for i := range count {
			if _, err := f.desk.Set(t.Context(), "主人", reminders.Request{Text: fmt.Sprintf("第%d个", i+1), After: time.Duration(i+1) * time.Minute}); err != nil {
				t.Fatal(err)
			}
		}
		f.pass(map[bool]time.Duration{true: count * time.Minute, false: time.Hour}[appOnly])
		eventually(t, "都放进来", func() bool { list, _ := f.messages(); return len(list) == count })
		list, _ := f.messages()
		for i, message := range list { // 新的在前
			if want := fmt.Sprintf("第%d个", count-i); !strings.Contains(message.Text, want) {
				t.Errorf("只放 App %v：倒数第 %d 条是 %q，应是%s", appOnly, i+1, message.Text, want)
			}
		}
	}
}

// 手机上的通知先响、先点了「知道了」：家里不出声，主对话里照样一条、算应过也算看过；还早的、没有的、别人的编号不收；同一次再点不出错。
func TestAcknowledgedOnThePhoneFirst(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	later, err := f.desk.Set(t.Context(), "主人", reminders.Request{Text: "该出门了。", After: 3 * time.Hour, Important: true})
	if err != nil {
		t.Fatal(err)
	}
	set := f.pills()
	id := outreach.ReminderMessage(set.EventID, 0, set.NextAt).ID
	for name, call := range map[string]error{
		"还早的": f.reach.Acknowledge(t.Context(), "主人", outreach.ReminderMessage(later.EventID, 0, later.NextAt).ID),
		"没有的": f.reach.Acknowledge(t.Context(), "主人", "reminder-没有"),
		"别人的": f.reach.Acknowledge(t.Context(), "老大", id),
	} {
		if !errors.Is(call, outreach.ErrNotFound) {
			t.Errorf("%s：%v", name, call)
		}
	}
	for range 2 {
		if err := f.reach.Acknowledge(t.Context(), "主人", id); err != nil {
			t.Fatal(err)
		}
	}
	device := f.connect(voice{}, false)
	eventually(t, "放进主对话", func() bool { list, _ := f.messages(); return len(list) == 1 })
	f.answered("先点了知道了")
	if message := f.only(); message.Text != "该吃药了。" || !message.Seen() || !strings.Contains(f.note(), "知道了") {
		t.Errorf("主对话里：%+v %q", message, f.note())
	}
	f.pass(time.Hour)
	device.saidLines(t, 0)
}

// heldVoice 收下要说的话先不说：和排着等主人说完一样；由测试决定什么时候轮到。
type heldVoice struct {
	brain.NoticeHub
	held chan brain.Announcement
}

func (v *heldVoice) Announce(a brain.Announcement) bool { v.held <- a; return true }

// 排着等开口的那会儿他点了「知道了」：轮到时不说了。第一遍的只放进主对话，第二遍的什么都不留。
func TestAcknowledgedWhileQueued(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	queue := &heldVoice{held: make(chan brain.Announcement, 4)}
	f.speakWith(queue)
	set := f.pills()
	turn := <-queue.held
	if err := f.reach.Acknowledge(t.Context(), "主人", outreach.ReminderMessage(set.EventID, 0, set.NextAt).ID); err != nil {
		t.Fatal(err)
	}
	if line, err := turn.Latest(); err != nil || line.Text != "" {
		t.Fatalf("第一遍轮到时：%+v %v", line, err)
	}
	turn.Done(brain.AnnouncementMoot)
	eventually(t, "放进主对话", func() bool { list, _ := f.messages(); return len(list) == 1 })
	f.answered("排着的时候点了")

	f = newFamily(t, t.TempDir(), noon)
	device := f.connect(voice{}, false)
	f.pills()
	first := f.told()
	device.saidLines(t, 1)
	queue = &heldVoice{held: make(chan brain.Announcement, 4)}
	f.speakWith(queue)
	f.pass(outreach.AnswerWait)
	turn = <-queue.held
	if !turn.Again || turn.Outreach.ID != first.ID {
		t.Errorf("第二遍：%+v", turn)
	}
	if err := f.reach.Acknowledge(t.Context(), "主人", first.ID); err != nil {
		t.Fatal(err)
	}
	if line, err := turn.Latest(); err != nil || line.Text != "" {
		t.Fatalf("第二遍轮到时：%+v %v", line, err)
	}
	turn.Done(brain.AnnouncementMoot)
	f.pass(time.Hour)
	f.answered("第二遍正要说时点了")
	if last := f.only(); !last.Answer.SaidAgainAt.IsZero() || len(queue.held) != 0 {
		t.Errorf("没说第二遍：%+v", last.Answer)
	}
}

// 每天的提醒每一次各算各的；同一条日程提前量不同的两个提醒也各算各的，说的是同一次；同一刻两条要紧的，说一次话都算应了。
func TestEveryOccurrenceIsItsOwn(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	f.terminal = false // 家里不出声：只看记录
	start := noon.Add(time.Hour)
	event, err := f.calendar.Create(t.Context(), "主人", calendar.Input{Title: "赶车", Start: start, End: start, Rule: "FREQ=DAILY",
		Alerts: []time.Duration{0, 30 * time.Minute}, AlertTerminal: true, Important: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	count := func(want int) []conversationstore.OutreachMessage {
		t.Helper()
		eventually(t, "记下", func() bool {
			list, _ := f.messages()
			return len(list) == want && list[0].Answer.ToldHow != ""
		})
		list, _ := f.messages()
		return list
	}
	f.pass(30 * time.Minute)
	count(1)
	f.pass(30 * time.Minute)
	if list := count(2); !list[1].Answer.Unconfirmed() || list[1].Lead != 30*time.Minute || list[0].Lead != 0 || list[0].Answer.Unconfirmed() ||
		!list[0].Target.OccurrenceStart.Equal(start) || !list[1].Target.OccurrenceStart.Equal(start) {
		t.Fatalf("两个提前量：%+v", list)
	}
	if err := f.reach.Acknowledge(t.Context(), "主人", outreach.ReminderMessage(event.ID, 0, start).ID); err != nil {
		t.Fatal(err)
	}
	f.pass(23*time.Hour + 30*time.Minute)
	if list := count(3); !list[0].Target.OccurrenceStart.Equal(start.AddDate(0, 0, 1)) || list[0].Answer.Acknowledged() || !list[1].Answer.Acknowledged() || !list[2].Answer.Unconfirmed() {
		t.Fatalf("第二天的：%+v", list)
	}

	f = newFamily(t, t.TempDir(), noon)
	device := f.connect(voice{}, false)
	f.remind("该吃药了。", true)
	f.remind("该接人了。", true)
	f.pass(time.Minute)
	device.saidLines(t, 2)
	eventually(t, "两条都在等", func() bool { waiting, _ := f.store.AwaitingOutreach(t.Context()); return len(waiting) == 2 })
	f.pass(outreach.AnswerWait)
	lines := device.saidLines(t, 4)
	slices.Sort(lines)
	if !slices.Equal(lines, []string{"再说一次：该吃药了。", "再说一次：该接人了。", "该吃药了。", "该接人了。"}) {
		t.Errorf("各说两遍：%q", lines)
	}
	f.reach.Spoke("主人")
	eventually(t, "都算应了", func() bool { waiting, _ := f.store.AwaitingOutreach(t.Context()); return len(waiting) == 0 })
	if list, turns := f.messages(); turns != 2 || !list[0].Answer.Acknowledged() || !list[1].Answer.Acknowledged() {
		t.Errorf("%+v %d", list, turns)
	}
}

// 不要紧的没有这一套。
func TestPlainRemindersAreSaidOnce(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	device := f.connect(voice{}, false)
	f.remind("该喝水了。", false)
	f.pass(time.Minute)
	device.saidLines(t, 1)
	f.pass(time.Hour)
	device.saidLines(t, 1)
	if message := f.only(); message.Important || message.Answer != (conversationstore.OutreachAnswer{}) {
		t.Errorf("%+v", message)
	}
}

// 在每一步之间重启。down 是停了多久、起来以后终端马上连上：该说第二遍的说，停得太久的不说；不会多出一条，也不会从头再说。
func TestRestartWhileWaiting(t *testing.T) {
	for name, c := range map[string]struct {
		before, down time.Duration // 第一遍说完以后多久停下、停了多久
		again        bool          // 停之前说过第二遍没有
		lines        int           // 起来以后还说几句
		unconfirmed  time.Duration // 起来以后多久标没确认
	}{
		"等的时候重启，还没到 5 分钟": {before: time.Minute, down: time.Minute, lines: 1, unconfirmed: 8 * time.Minute},
		"该再说的时候停着":        {before: 4 * time.Minute, down: 2 * time.Minute, lines: 1, unconfirmed: 5 * time.Minute},
		"停过了 10 分钟":       {before: 4 * time.Minute, down: 20 * time.Minute, lines: 1, unconfirmed: 5 * time.Minute},
		"停得太久":            {before: 4 * time.Minute, down: 40 * time.Minute, lines: 0, unconfirmed: 0},
		"说过第二遍以后重启":       {before: 5 * time.Minute, down: time.Minute, again: true, lines: 0, unconfirmed: 4 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			f := newFamily(t, dir, noon)
			device := f.connect(voice{}, false)
			f.pills()
			first := f.told()
			f.pass(c.before)
			if c.again {
				eventually(t, "记下第二遍", func() bool { return !f.only().Answer.SaidAgainAt.IsZero() })
			} else {
				device.saidLines(t, 1)
			}
			at := time.Unix(f.now.Load(), 0).Add(c.down).UTC()
			f.stop()

			f = newFamily(t, dir, at)
			device = f.connect(voice{}, false)
			if c.unconfirmed > 0 {
				if name == "等的时候重启，还没到 5 分钟" {
					device.saidLines(t, 0)
					f.pass(3 * time.Minute)
					c.unconfirmed -= 3 * time.Minute
				}
				if lines := device.saidLines(t, c.lines); c.lines > 0 {
					if lines[0] != "再说一次：该吃药了。" {
						t.Errorf("起来以后说的：%q", lines)
					}
					eventually(t, "记下第二遍", func() bool { return !f.only().Answer.SaidAgainAt.IsZero() })
				}
				f.pass(c.unconfirmed - time.Second)
				time.Sleep(40 * time.Millisecond)
				if f.only().Answer.Unconfirmed() {
					t.Error("还没到时候")
				}
				f.pass(time.Second)
			}
			if last := f.unconfirmed(); last.Seq != first.Seq || last.Text != first.Text {
				t.Errorf("还是那一条：%+v", last)
			}
			device.saidLines(t, c.lines)
		})
	}
}

// 说完一遍、两边的库只写成一边就重启：对话库里记下了的，调度再交来也不再说、接着等；对话库里也没记下的，从头说一遍，主对话里还是一条。
func TestRestartBetweenTheTwoDatabases(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		dir := t.TempDir()
		f := newFamily(t, dir, noon)
		f.connect(voice{}, false)
		set := f.pills()
		first := f.told()
		f.pass(time.Minute)
		eventually(t, "调度记下", func() bool { got, _ := f.scheduler.Get(t.Context(), "主人", set.ID); return !got.SpokenAt.IsZero() })
		at := time.Unix(f.now.Load(), 0).UTC()
		f.stop()
		unwrite(t, filepath.Join(dir, "notes.db"), `UPDATE reminders SET spoken_at = NULL, next_at = ?`, set.NextAt.Unix())
		if !recorded {
			unwrite(t, filepath.Join(dir, "conversations.db"), `UPDATE outreach SET told_how = '', again_at = NULL, give_up_at = NULL, seen_at = NULL`)
		}

		f = newFamily(t, dir, at)
		device := f.connect(voice{}, false)
		lines := 1
		if recorded {
			lines = 0
		}
		device.saidLines(t, lines)
		eventually(t, "调度记下", func() bool { got, _ := f.scheduler.Get(t.Context(), "主人", set.ID); return !got.SpokenAt.IsZero() })
		if message := f.told(); message.Seq != first.Seq || message.Answer.AgainAt.Equal(first.Answer.AgainAt) != recorded {
			t.Errorf("recorded=%v：%+v", recorded, message.Answer)
		}
		f.pass(outreach.AnswerWait)
		device.saidLines(t, lines+1)
	}
}

// 对话库有时写不进：等他应的时刻隔一会儿再写；第二遍说过了写不进的一直补写，不会反复说；他说了话写不进的也补上。
func TestAnswersSurviveWriteFailures(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	records := &flakyRecords{SQLiteStore: f.store}
	f.reach.Connect(f.book, records)
	device := f.connect(voice{}, false)
	records.failures.Store(2)
	f.pills()
	f.told()
	records.failures.Store(8) // 比一轮重试（5 次）多
	f.pass(outreach.AnswerWait)
	eventually(t, "记下第二遍", func() bool { return !f.only().Answer.SaidAgainAt.IsZero() })
	device.saidLines(t, 2)
	records.failures.Store(2)
	f.reach.Spoke("主人")
	f.answered("说了话")
}
