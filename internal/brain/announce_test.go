package brain

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// textSynth 把句子原样放进 PCM；fail 为 true 时报错（语音合成用不了）。
type textSynth struct{ fail bool }

func (s textSynth) Synthesize(_ context.Context, utterance Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		if s.fail {
			yield(realtimeproto.PCMAudio{}, errors.New("合成服务连不上"))
			return
		}
		yield(realtimeproto.PCMAudio{Format: realtimeproto.AudioFormat{SampleRate: 16000, Channels: 1}, Data: []byte(utterance.Text)}, nil)
	}
}

func newAnnounceSession(t *testing.T, hub *NoticeHub, synth SpeechSynthesizer) *Session {
	t.Helper()
	s := NewSession(Components{Notices: hub, Synthesizer: synth}, Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = s.Close() })
	reportDevices(t, s, "音箱")
	return s
}

// reportDevices 是终端报了设备（speaker 为空 = 没有音箱）。
func reportDevices(t *testing.T, s *Session, speaker string) {
	t.Helper()
	if err := s.Send(t.Context(), realtimeproto.HaroTerminalDevices{Microphone: "麦克风", Speaker: speaker}); err != nil {
		t.Fatal(err)
	}
}

// reportPlayed 是终端把刚收到的声音播了一遍。
func reportPlayed(t *testing.T, s *Session) {
	t.Helper()
	for _, event := range []realtimeproto.ClientEvent{realtimeproto.HaroPlaybackStarted{}, realtimeproto.HaroPlaybackStopped{}} {
		if err := s.Send(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
}

// outcomes 收集 Done 的结果。
type outcomes chan AnnouncementOutcome

func (o outcomes) done(outcome AnnouncementOutcome) { o <- outcome }

func (o outcomes) wait(t *testing.T) AnnouncementOutcome {
	t.Helper()
	select {
	case outcome := <-o:
		return outcome
	case <-time.After(2 * time.Second):
		t.Fatal("开口一直没有结果")
		return 0
	}
}

func nextEvent(t *testing.T, s *Session) realtimeproto.ServerEvent {
	t.Helper()
	select {
	case event := <-s.Events():
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("等不到事件")
		return nil
	}
}

func noEvent(t *testing.T, s *Session, what string) {
	t.Helper()
	select {
	case event := <-s.Events():
		t.Fatalf("%s：不应有事件，收到 %s", what, event.Type())
	case <-time.After(50 * time.Millisecond):
	}
}

// 空闲时马上开口：恰好一个 response.created（带上缘由）、文字和声音、一个 response.done；说出的话连同说明记进这个人的对话。
func TestAnnouncementSpeaksWhenIdle(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{})
	results := make(outcomes, 1)
	if !hub.Announce(Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "主人", Text: "[温柔]该喝水了。",
		Note: "到点提醒 #1", Done: results.done}) {
		t.Fatal("有在线的终端，应交得出去")
	}
	created, ok := nextEvent(t, s).(realtimeproto.ResponseCreated)
	if !ok || created.Unprompted != realtimeproto.UnpromptedReminder {
		t.Fatalf("应先发带缘由的 response.created：%+v", created)
	}
	if delta, ok := nextEvent(t, s).(realtimeproto.ResponseOutputAudioTranscriptDelta); !ok || delta.Delta != "该喝水了。" {
		t.Errorf("文字（去掉情绪标记）：%+v", delta)
	}
	if _, ok := nextEvent(t, s).(realtimeproto.ResponseOutputAudioDelta); !ok {
		t.Error("应有声音")
	}
	if done, ok := nextEvent(t, s).(realtimeproto.ResponseDone); !ok || done.Status != realtimeproto.StatusCompleted {
		t.Errorf("应以 completed 的 response.done 结束：%+v", done)
	}
	reportPlayed(t, s)
	if outcome := results.wait(t); outcome != AnnouncementSpoken {
		t.Errorf("结果：%s", outcomeLabel(outcome))
	}
	messages := s.parts.Conversations.Conversation("主人").messages()
	n := len(messages)
	if n < 2 || messages[n-2].Text != situationMessage("到点提醒 #1").Text || !messages[n-2].Synthetic ||
		messages[n-1].Role != RoleAssistant || messages[n-1].Text != "该喝水了。" {
		t.Errorf("应记进主人的对话（说明 + 说出的话）：%+v", messages)
	}
}

// 提醒的话是模型看得到别人写的内容时写下的：说出来记进历史的那一轮标着看过别人写的内容（之后删、改要先问主人）；平常的不标。
func TestAnnouncementFromOutsideIsMarked(t *testing.T) {
	for _, outside := range []bool{true, false} {
		hub := NewNoticeHub()
		s := newAnnounceSession(t, hub, textSynth{})
		results := make(outcomes, 1)
		hub.Announce(Announcement{Person: "主人", Text: "该取快递了。", FromOutside: outside, Note: "到点提醒 #1", Done: results.done})
		for {
			if _, done := nextEvent(t, s).(realtimeproto.ResponseDone); done {
				break
			}
		}
		reportPlayed(t, s)
		results.wait(t)
		if turns := s.parts.Conversations.Conversation("主人").history; len(turns) != 1 || turns[0].SawOutsideContent() != outside {
			t.Errorf("字是别人写的 %v：%+v", outside, turns)
		}
	}
}

// 终端还在播（上一轮的回答）时不开口：等它报播完再说，声音不会混在一起。
func TestAnnouncementWaitsForPlaybackToStop(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{})
	ctx := context.Background()
	_ = s.Send(ctx, realtimeproto.HaroPlaybackStarted{})
	results := make(outcomes, 1)
	hub.Announce(Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "主人", Text: "该喝水了。", Done: results.done})
	noEvent(t, s, "终端在播")
	_ = s.Send(ctx, realtimeproto.HaroPlaybackStopped{})
	if _, ok := nextEvent(t, s).(realtimeproto.ResponseCreated); !ok {
		t.Fatal("终端播完后应开口")
	}
	for {
		if _, done := nextEvent(t, s).(realtimeproto.ResponseDone); done {
			break
		}
	}
	reportPlayed(t, s)
	if outcome := results.wait(t); outcome != AnnouncementSpoken {
		t.Errorf("结果：%s", outcomeLabel(outcome))
	}
}

// 主人正在说话时不开口（开口会打断他）：这句说完、答完以后再说。
func TestAnnouncementWaitsWhileOwnerSpeaks(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{})
	s.mu.Lock()
	s.speech = &realtimeproto.InputAudioBufferSpeechStarted{ItemID: "item_1"}
	s.mu.Unlock()
	hub.Announce(Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "主人", Text: "该喝水了。"})
	noEvent(t, s, "主人在说话")
	s.mu.Lock()
	s.speech = nil
	s.startAnnouncementLocked() // 说完（这里直接模拟：没有回答要等）
	s.mu.Unlock()
	if _, ok := nextEvent(t, s).(realtimeproto.ResponseCreated); !ok {
		t.Fatal("主人说完后应开口")
	}
}

// 语音合成用不了：这次开口以失败结束，改让终端播提醒的提示音（D2 c）；没说出来就不记进历史。
func TestAnnouncementFallsBackToChime(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{fail: true})
	results := make(outcomes, 1)
	hub.Announce(Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "主人", Text: "该喝水了。", Done: results.done})
	var sawFailed, sawChime bool
	for !sawChime {
		switch e := nextEvent(t, s).(type) {
		case realtimeproto.ResponseDone:
			sawFailed = e.Status == realtimeproto.StatusFailed
		case realtimeproto.HaroNotice:
			sawChime = e.Kind == realtimeproto.NoticeReminder
		}
	}
	if !sawFailed {
		t.Error("合成失败的开口应以 failed 结束（在提示音之前）")
	}
	if outcome := results.wait(t); outcome != AnnouncementChimed {
		t.Errorf("结果：%s", outcomeLabel(outcome))
	}
	if messages := s.parts.Conversations.Conversation("主人").messages(); len(messages) != 0 {
		t.Errorf("没说出来的不记进历史：%+v", messages)
	}
}

// restingSynth 是刚才不回答、正歇着的合成：只有非说不可的才真的去合成。
type restingSynth struct{ textSynth }

func (restingSynth) Unavailable() error { return errors.New("正歇着") }
func (s restingSynth) Synthesize(ctx context.Context, utterance Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return textSynth{fail: s.fail || !utterance.Insistent}.Synthesize(ctx, utterance)
}

// 语音合成正歇着时到点的提醒：真的去合成一次，成了就照常说出来；真合成不了才改放提示音。
func TestReminderIsTriedWhileSynthesisRests(t *testing.T) {
	for name, c := range map[string]struct {
		broken bool
		want   AnnouncementOutcome
	}{"已经好了": {false, AnnouncementSpoken}, "还是坏的": {true, AnnouncementChimed}} {
		t.Run(name, func(t *testing.T) {
			hub := NewNoticeHub()
			s := newAnnounceSession(t, hub, restingSynth{textSynth{fail: c.broken}})
			results := make(outcomes, 1)
			hub.Announce(Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "主人", Text: "该吃药了。", Done: results.done})
			for done := false; !done; {
				_, done = nextEvent(t, s).(realtimeproto.ResponseDone)
			}
			if !c.broken {
				reportPlayed(t, s)
			}
			if outcome := results.wait(t); outcome != c.want {
				t.Errorf("结果是「%s」，应为「%s」", outcomeLabel(outcome), outcomeLabel(c.want))
			}
		})
	}
}

// 会话关了：排着没说的算没能说（调度之后再试）；没有在线的终端时交不出去。
func TestAnnouncementDroppedOnClose(t *testing.T) {
	hub := NewNoticeHub()
	if hub.Announce(Announcement{Person: "主人", Text: "该喝水了。"}) {
		t.Fatal("没有在线的终端时应交不出去")
	}
	s := newAnnounceSession(t, hub, textSynth{})
	_ = s.Send(context.Background(), realtimeproto.HaroPlaybackStarted{}) // 在播：排着
	results := make(outcomes, 1)
	hub.Announce(Announcement{Person: "主人", Text: "该喝水了。", Done: results.done})
	_ = s.Close()
	if outcome := results.wait(t); outcome != AnnouncementDropped {
		t.Errorf("结果：%s", outcomeLabel(outcome))
	}
}

// 送到这个人最近说话的那台；他在哪台都没说过话时交给最近连上的那一台，只说一遍。
func TestAnnouncementGoesToOneTerminal(t *testing.T) {
	hub := NewNoticeHub()
	kitchen := newAnnounceSession(t, hub, textSynth{})
	time.Sleep(time.Millisecond)
	bedroom := newAnnounceSession(t, hub, textSynth{}) // 后连上的
	hub.Announce(Announcement{Person: "主人", Text: "该喝水了。"})
	if _, ok := nextEvent(t, bedroom).(realtimeproto.ResponseCreated); !ok {
		t.Fatal("没在任何终端说过话：交给最近连上的卧室")
	}
	noEvent(t, kitchen, "厨房")
	kitchen.useConversationOf("主人")    // 主人在厨房说了话
	time.Sleep(100 * time.Millisecond) // 卧室那句说完
	for len(bedroom.Events()) > 0 {
		<-bedroom.Events()
	}
	hub.Announce(Announcement{Person: "主人", Text: "该吃药了。"})
	if _, ok := nextEvent(t, kitchen).(realtimeproto.ResponseCreated); !ok {
		t.Fatal("应送到主人最近说话的厨房")
	}
	noEvent(t, bedroom, "卧室")
}

// 有终端连上时通知登记的那一方（提醒的调度据此看看有没有等着终端的提醒）。
func TestNoticeHubReportsTerminalJoined(t *testing.T) {
	hub := NewNoticeHub()
	joined := make(chan struct{}, 2)
	hub.OnTerminalJoined(func() { joined <- struct{}{} })
	newAnnounceSession(t, hub, textSynth{})
	select {
	case <-joined:
	default:
		t.Fatal("终端连上时应通知")
	}
}

// 主人刚好在服务端开口的那一刻说完：这句先留着（不报「已有进行中的回答」、不丢），开口结束、终端报播完以后再回答——
// 新的回答不能混进还在播的那一段。平时（没在开口、终端没在播）说完就马上回答。
func TestUtteranceDuringAnnouncementWaitsForPlayback(t *testing.T) {
	s := newAnnounceSession(t, NewNoticeHub(), textSynth{})
	job := &transcriptionJob{item: "item_1", done: make(chan struct{}), err: errors.New("识别失败（测试用：这一轮马上结束）")}
	close(job.done)
	s.mu.Lock()
	s.autoRespond = true
	s.announcing = true
	s.transcription = job
	if err := s.startPendingResponseLocked(); err != nil || s.cancelResponse != nil {
		t.Fatalf("开口时不开始回答：%v", err)
	}
	s.announcing, s.playing = false, true // 开口结束了，终端还在播
	if err := s.startPendingResponseLocked(); err != nil || s.cancelResponse != nil {
		t.Fatalf("终端还在播时不开始回答：%v", err)
	}
	s.mu.Unlock()
	if err := s.Send(context.Background(), realtimeproto.HaroPlaybackStopped{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := nextEvent(t, s).(realtimeproto.ResponseCreated); !ok {
		t.Fatal("终端播完后应开始回答留着的那句")
	}
}

// 回答进行中主人又说完一句，前一句没有声音就结束了（识别失败）：第二句接着答，之后排着的提醒也说得出来。
func TestLeftoverUtteranceIsAnsweredAfterASilentResponse(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{})
	s.autoRespond, s.reportsPlayback = true, true
	s.pendingJobs = map[string]*transcriptionJob{}
	created := make(chan struct{}, 8)
	go func() {
		for event := range s.Events() {
			switch event.(type) {
			case realtimeproto.ResponseCreated:
				created <- struct{}{}
			case realtimeproto.ResponseOutputAudioDelta: // 终端播了
				_ = s.Send(context.Background(), realtimeproto.HaroPlaybackStopped{})
			case realtimeproto.Error:
			}
		}
	}()
	s.speechStopped(realtimeproto.InputAudioBufferSpeechStopped{ItemID: "one"})
	s.speechStopped(realtimeproto.InputAudioBufferSpeechStopped{ItemID: "two"}) // 第一句还在答
	first, second := s.takeJob("one"), s.takeJob("two")
	second.err = errors.New("识别失败")
	close(second.done)
	first.err = errors.New("识别失败")
	close(first.done)
	for i := range 2 {
		select {
		case <-created:
		case <-time.After(2 * time.Second):
			t.Fatalf("只开始回答了 %d 句，应两句都答", i)
		}
	}
	results := make(outcomes, 1)
	if !hub.Announce(Announcement{Person: "主人", Text: "该吃药了", Done: results.done}) {
		t.Fatal("应收下")
	}
	select {
	case <-results:
	case <-time.After(2 * time.Second):
		t.Error("提醒一直没说出来")
	}
}

// 没人听得到的不算说过：没有音箱的、没报过设备的（在等麦克风，不读事件）终端不参与挑选，有音箱了再交过来；
// 声音发出去了、终端还没播完就断开，结果是没能说；播完了才算说过。
func TestAnnouncementNeedsAnAudibleTerminal(t *testing.T) {
	hub := NewNoticeHub()
	poked := make(chan struct{}, 8)
	hub.OnTerminalJoined(func() { poked <- struct{}{} })
	silent := NewSession(Components{Notices: hub, Synthesizer: textSynth{}}, Options{}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { _ = silent.Close() })
	<-poked // 刚连上
	pills := Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "主人", Text: "该吃药了。"}
	if hub.Announce(pills) {
		t.Error("没报过设备的终端：应交不出去")
	}
	reportDevices(t, silent, "")
	if hub.Announce(pills) {
		t.Error("没有音箱的终端：应交不出去")
	}
	reportDevices(t, silent, "音箱")
	select {
	case <-poked:
	case <-time.After(time.Second):
		t.Error("有音箱了应通知等着的提醒")
	}

	say := func(finish func(*Session)) AnnouncementOutcome {
		t.Helper()
		hub := NewNoticeHub()
		s := newAnnounceSession(t, hub, textSynth{})
		results := make(outcomes, 1)
		announcement := pills
		announcement.Done = results.done
		if !hub.Announce(announcement) {
			t.Fatal("应交得出去")
		}
		for {
			if _, done := nextEvent(t, s).(realtimeproto.ResponseDone); done {
				break
			}
		}
		select {
		case outcome := <-results:
			t.Fatalf("终端还没播完就有结果了：%s", outcomeLabel(outcome))
		case <-time.After(3 * playedOutPoll):
		}
		finish(s)
		return results.wait(t)
	}
	if outcome := say(func(s *Session) { reportPlayed(t, s) }); outcome != AnnouncementSpoken {
		t.Errorf("播完了：%s", outcomeLabel(outcome))
	}
	if outcome := say(func(s *Session) { _ = s.Close() }); outcome != AnnouncementDropped {
		t.Errorf("没播完就断开：%s", outcomeLabel(outcome))
	}
}

// 话到真的开口那一刻才定（Latest）：排着的时候不问；问到的是空的就不开口，也不记进历史，后面排着的照样说；没问到的当没能说。
func TestAnnouncementIsDecidedWhenSpeaking(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{})
	_ = s.Send(t.Context(), realtimeproto.HaroPlaybackStarted{}) // 在播：都排着
	line, asked := AnnouncementLine{Text: "今天要办的有 2 件。"}, make(chan struct{}, 3)
	moot, failed, spoken := make(outcomes, 1), make(outcomes, 1), make(outcomes, 1)
	hub.Announce(Announcement{Person: "主人", Done: moot.done, Latest: func() (AnnouncementLine, error) { asked <- struct{}{}; return AnnouncementLine{}, nil }})
	hub.Announce(Announcement{Person: "主人", Done: failed.done, Latest: func() (AnnouncementLine, error) {
		asked <- struct{}{}
		return line, errors.New("database is locked")
	}})
	hub.Announce(Announcement{Person: "主人", Note: "到点的催办", Text: "排着的时候的话", Done: spoken.done,
		Latest: func() (AnnouncementLine, error) { asked <- struct{}{}; return line, nil }})
	noEvent(t, s, "终端在播")
	if len(asked) != 0 {
		t.Fatal("还没开口就问了")
	}
	line = AnnouncementLine{Text: "今天要办一件事：还书。", FromOutside: true} // 排着的这会儿办完了一件
	_ = s.Send(t.Context(), realtimeproto.HaroPlaybackStopped{})
	if outcome := moot.wait(t); outcome != AnnouncementMoot {
		t.Errorf("不用说了的：%s", outcomeLabel(outcome))
	}
	if outcome := failed.wait(t); outcome != AnnouncementDropped {
		t.Errorf("没问到的：%s", outcomeLabel(outcome))
	}
	if _, ok := nextEvent(t, s).(realtimeproto.ResponseCreated); !ok {
		t.Fatal("第三句应开口（前两句什么都不发）")
	}
	if delta, ok := nextEvent(t, s).(realtimeproto.ResponseOutputAudioTranscriptDelta); !ok || delta.Delta != "今天要办一件事：还书。" {
		t.Errorf("说的应是这时的话：%+v", delta)
	}
	for {
		if _, done := nextEvent(t, s).(realtimeproto.ResponseDone); done {
			break
		}
	}
	reportPlayed(t, s)
	if outcome := spoken.wait(t); outcome != AnnouncementSpoken {
		t.Errorf("结果：%s", outcomeLabel(outcome))
	}
	turns := s.parts.Conversations.Conversation("主人").history
	if len(turns) != 1 || !turns[0].SawOutsideContent() {
		t.Errorf("只记说出来的那句，标着看过别人写的内容：%+v", turns)
	}
}

// 说到一半被主人打断：算说过了（他听到了开头），不再说一遍。
func TestInterruptedAnnouncementCountsAsSpoken(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{})
	results := make(outcomes, 1)
	hub.Announce(Announcement{Person: "主人", Note: "到点的催办", Done: results.done,
		Latest: func() (AnnouncementLine, error) {
			return AnnouncementLine{Text: "今天要办的有 2 件：交电费、还书。"}, nil
		}})
	for {
		if _, done := nextEvent(t, s).(realtimeproto.ResponseDone); done {
			break
		}
	}
	for _, event := range []realtimeproto.ClientEvent{realtimeproto.HaroPlaybackStarted{}, realtimeproto.ConversationItemTruncate{AudioEndMs: 1}} {
		if err := s.Send(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	if outcome := results.wait(t); outcome != AnnouncementSpoken {
		t.Errorf("结果：%s", outcomeLabel(outcome))
	}
}
