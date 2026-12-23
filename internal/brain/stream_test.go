package brain_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/speech"
)

func newStreamSession(t *testing.T, voice *braintest.Voice, model brain.ChatModel, arbiter *brain.WakeArbiter) *brain.Session {
	t.Helper()
	parts := brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, WakeArbiter: arbiter,
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }}
	if voice != nil {
		parts.Streaming = voice
	}
	session := brain.NewSession(parts, brain.Options{MaxHistoryTurn: 6}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestSessionHandsFreeTurn(t *testing.T) {
	voice := braintest.NewVoice()
	model := &fakeModel{tokens: []string{"你旁边有一个杯子。"}}
	session := newStreamSession(t, voice, model, nil)
	ctx := context.Background()

	turn := realtimeproto.TurnDetection{Type: "server_vad", SilenceDurationMs: 700}
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})
	if voice.Config().TurnDetection.SilenceDurationMs != 700 {
		t.Errorf("转写会话收到的配置 %+v", voice.Config())
	}
	// 音频直接转发；格式不对拒绝；手动提交拒绝
	chunk := realtimeproto.PCMAudio{Format: testFormat, Data: make([]byte, 640)}
	if err := session.Send(ctx, realtimeproto.InputAudioBufferAppend{Audio: chunk}); err != nil {
		t.Fatal(err)
	}
	if len(stream.Audio()) != 1 {
		t.Errorf("音频没有转发给转写会话")
	}
	wrong := realtimeproto.PCMAudio{Format: realtimeproto.AudioFormat{SampleRate: 22050, Channels: 1}, Data: []byte{0, 0}}
	if err := session.Send(ctx, realtimeproto.InputAudioBufferAppend{Audio: wrong}); err == nil {
		t.Error("格式不对的音频应被拒绝")
	}

	// VAD：开始 → 结束；服务端判定说完时自己开始回答（不等终端请求）；识别结果随后才到
	braintest.Speak(t, session, stream, braintest.Utterance{})
	braintest.Expect[realtimeproto.ResponseCreated](t, session)
	time.Sleep(20 * time.Millisecond) // 回答应在等识别结果
	braintest.Recognized(t, stream, braintest.Utterance{Text: " 我旁边有什么？ "})

	events := braintest.CollectUntilDone(t, session)
	if done := braintest.Done(t, events); done.Status != realtimeproto.StatusCompleted {
		t.Fatalf("response.done = %+v（事件 %v）", done, braintest.Types(events))
	}
	if model.lastInput.Text != "我旁边有什么？" || model.lastInput.Images != nil { // 画面按需（look_at_camera）
		t.Errorf("模型收到 %+v", model.lastInput)
	}

	// 连接断开：等识别结果的回答应失败，而不是卡住（识别流随后自己重开，见 TestStreamReopensAfterDisconnect）
	braintest.Speak(t, session, stream, braintest.Utterance{})
	braintest.Expect[realtimeproto.ResponseCreated](t, session)
	_ = stream.Close()
	events = braintest.CollectUntilDone(t, session)
	if done := braintest.Done(t, events); done.Status != realtimeproto.StatusFailed || done.Reason != realtimeproto.ReasonTranscriptionFailed {
		t.Errorf("断开后 response.done = %+v", done)
	}
}

func newReopenSession(t *testing.T, voice *braintest.Voice, timing brain.ReopenTiming) *brain.Session {
	t.Helper()
	parts := brain.Components{Front: brain.Agent{Model: &fakeModel{tokens: []string{"好的。"}}}, Synthesizer: fakeSynthesizer{}, Streaming: voice,
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }}
	session := brain.NewSession(parts, brain.Options{MaxHistoryTurn: 6, StreamReopen: timing}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// waitOpened 等识别流被打开到第 n 条。
func waitOpened(t *testing.T, voice *braintest.Voice, n int) *braintest.Stream {
	t.Helper()
	deadline := time.Now().Add(braintest.EventTimeout)
	for voice.Opened() < n {
		if time.Now().After(deadline) {
			t.Fatalf("应重开识别流：打开了 %d 条，等 %d 条", voice.Opened(), n)
		}
		time.Sleep(time.Millisecond)
	}
	return voice.Stream()
}

// 识别流断开：按原来的设置自己重开，把会话记着的「醒着还是睡着 / 正在播放」告诉新的流，之后照常对话。
// 断开期间送来的音频丢掉、不逐块回错误；断开很快恢复时不提示终端。
func TestStreamReopensAfterDisconnect(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 5 * time.Millisecond,
		LostNoticeAfter: time.Hour})
	ctx := context.Background()
	turn := realtimeproto.TurnDetection{Type: "server_vad", SilenceDurationMs: 600}
	first := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn, WakeWord: true})
	_ = session.Send(ctx, realtimeproto.HaroWakeWordWake{})
	if err := first.Emit(realtimeproto.HaroWakeWordState{Awake: true}); err != nil { // 识别服务处理完、回复醒着
		t.Fatal(err)
	}
	braintest.Expect[realtimeproto.HaroWakeWordState](t, session)
	_ = session.Send(ctx, realtimeproto.HaroPlaybackStarted{})

	voice.FailNextOpen(errors.New("连不上 haro-asr"))
	_ = first.Close()
	chunk := realtimeproto.PCMAudio{Format: testFormat, Data: make([]byte, 640)}
	time.Sleep(20 * time.Millisecond) // 让它重试几次
	for range 3 {
		if err := session.Send(ctx, realtimeproto.InputAudioBufferAppend{Audio: chunk}); err != nil {
			t.Fatalf("断开期间的音频应悄悄丢掉：%v", err)
		}
	}
	_ = session.Send(ctx, realtimeproto.HaroPlaybackStopped{}) // 断开期间的状态变化也要记下
	voice.FailNextOpen(nil)

	second := waitOpened(t, voice, 2)
	if voice.Config().TurnDetection.SilenceDurationMs != 600 || !voice.Config().WakeWord {
		t.Errorf("应按原来的设置重开：%+v", voice.Config())
	}
	deadline := time.Now().Add(braintest.EventTimeout)
	for len(second.AwakeCalls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := second.AwakeCalls(); !slices.Equal(got, []bool{true}) {
		t.Errorf("重开后应恢复醒着：%v", got)
	}
	if err := second.Emit(realtimeproto.HaroWakeWordState{Awake: true}); err != nil {
		t.Fatal(err)
	}
	if state := braintest.Expect[realtimeproto.HaroWakeWordState](t, session); !state.Awake {
		t.Errorf("新的流的回复应转给终端：%+v", state)
	}
	if got := second.PlaybackCalls(); len(got) != 0 {
		t.Errorf("断开期间播放已经停了，重开后不应再说在播放：%v", got)
	}
	if len(second.Audio()) != 0 {
		t.Errorf("断开期间的音频不应补发：%d 块", len(second.Audio()))
	}

	if done := braintest.Done(t, braintest.Ask(t, session, second, braintest.Utterance{Text: "你好"})); done.Status != realtimeproto.StatusCompleted {
		t.Errorf("重开后应照常对话：%+v", done)
	}
	select {
	case event := <-session.Events():
		t.Errorf("断开很快恢复时不应再有别的事件（提示、错误）：%+v", event)
	default:
	}
}

// 说到一半识别流断开、很快又重开（不提示终端）：这句不会再有「说完」——替它补一个，这一轮按识别失败结束，
// 终端照常收尾，不会一直算在说话、对话窗口不倒计时。重开后照常对话。
func TestSpeechCutByStreamDisconnectEndsTheTurn(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 5 * time.Millisecond,
		LostNoticeAfter: time.Hour})
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	first := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})
	item := first.NextItemID()
	if err := first.Emit(realtimeproto.InputAudioBufferSpeechStarted{ItemID: item, AudioStartMs: 1200}); err != nil {
		t.Fatal(err)
	}
	braintest.Expect[realtimeproto.InputAudioBufferSpeechStarted](t, session)
	_ = first.Close()
	stopped := braintest.Expect[realtimeproto.InputAudioBufferSpeechStopped](t, session)
	if stopped.ItemID != item || stopped.AudioEndMs != 1200 {
		t.Fatalf("应替丢掉的那句补「说完」：%+v", stopped)
	}
	if done := braintest.Done(t, braintest.CollectUntilDone(t, session)); done.Status != realtimeproto.StatusFailed ||
		done.Reason != realtimeproto.ReasonTranscriptionFailed {
		t.Fatalf("这一轮应按识别失败结束：%+v", done)
	}
	second := waitOpened(t, voice, 2)
	if done := braintest.Done(t, braintest.Ask(t, session, second, braintest.Utterance{Text: "你好"})); done.Status != realtimeproto.StatusCompleted {
		t.Errorf("重开后应照常对话：%+v", done)
	}
}

// 说完之后才断开（这句已经在等识别结果）：不重复补「说完」。
func TestStreamDisconnectAfterSpeechStoppedDoesNotRepeatIt(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 5 * time.Millisecond,
		LostNoticeAfter: time.Hour})
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	first := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})
	item := first.NextItemID()
	_ = first.Emit(realtimeproto.InputAudioBufferSpeechStarted{ItemID: item},
		realtimeproto.InputAudioBufferSpeechStopped{ItemID: item, AudioEndMs: 2000})
	braintest.Expect[realtimeproto.InputAudioBufferSpeechStarted](t, session)
	braintest.Expect[realtimeproto.InputAudioBufferSpeechStopped](t, session)
	_ = first.Close()
	events := braintest.CollectUntilDone(t, session)
	if done := braintest.Done(t, events); done.Status != realtimeproto.StatusFailed {
		t.Fatalf("等识别结果时断开：这一轮按识别失败结束：%+v", done)
	}
	for _, event := range events {
		if _, ok := event.(realtimeproto.InputAudioBufferSpeechStopped); ok {
			t.Errorf("已经说完的不应再补「说完」：%v", braintest.Types(events))
		}
	}
}

// 断开超过 LostNoticeAfter 还没重开：提示终端一次「听不见了」（不重复），重开后再提示一次「恢复了」。
func TestStreamLostAndRestoredNotices(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
		LostNoticeAfter: 20 * time.Millisecond})
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	first := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})

	voice.FailNextOpen(errors.New("连不上 haro-asr"))
	_ = first.Close()
	if notice := braintest.Expect[realtimeproto.HaroNotice](t, session); notice.Kind != realtimeproto.NoticeTranscriptionLost {
		t.Fatalf("断开太久应提示听不见：%+v", notice)
	}
	time.Sleep(50 * time.Millisecond) // 继续重试失败：不应再提示
	voice.FailNextOpen(nil)
	if notice := braintest.Expect[realtimeproto.HaroNotice](t, session); notice.Kind != realtimeproto.NoticeTranscriptionRestored {
		t.Fatalf("重开后应提示恢复（中间不应有重复的断开提示）：%+v", notice)
	}
	waitOpened(t, voice, 2)
}

// 服务端先起来、haro-asr 还没好：打开识别流失败时会话照常建立（不回错误），在后台接着连，连上之后照常对话。
func TestStreamOpensLaterWhenRecognizerIsNotReady(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
		LostNoticeAfter: time.Hour})
	ctx := context.Background()
	voice.FailNextOpen(errors.New("连不上 haro-asr（还在加载模型）"))
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	if err := session.Send(ctx, realtimeproto.SessionUpdate{TurnDetection: &turn}); err != nil {
		t.Fatalf("识别服务暂时连不上时，session.update 不应失败：%v", err)
	}
	chunk := realtimeproto.PCMAudio{Format: testFormat, Data: make([]byte, 640)}
	if err := session.Send(ctx, realtimeproto.InputAudioBufferAppend{Audio: chunk}); err != nil {
		t.Fatalf("连上之前的音频应悄悄丢掉：%v", err)
	}
	time.Sleep(10 * time.Millisecond)
	voice.FailNextOpen(nil)
	stream := waitOpened(t, voice, 1)
	if done := braintest.Done(t, braintest.Ask(t, session, stream, braintest.Utterance{Text: "你好"})); done.Status != realtimeproto.StatusCompleted {
		t.Errorf("连上之后应照常对话：%+v", done)
	}
}

// rejection 是识别服务不接受识别流设置时 OpenStream 返回的错误（码照识别服务回的）。
func rejection(code realtimeproto.ErrorCode) error {
	return fmt.Errorf("%w: %w", brain.ErrStreamRejected, &realtimeproto.ProtocolError{Code: code, Message: "转写服务: 做不到"})
}

// 第一次打开识别流就被拒（例如要 semantic_vad 而 haro-asr 没配说完判断模型）：session.update 回同一个错误码
// （连接层原样转给终端），不在后台反复重连，提示终端一次「听不见了」；之后送来的音频悄悄丢掉、不逐块回错误。
func TestStreamRejectedOnFirstOpen(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
		LostNoticeAfter: time.Hour})
	ctx := context.Background()
	voice.FailNextOpen(rejection(realtimeproto.CodeUnsupportedFeature))
	turn := realtimeproto.TurnDetection{Type: realtimeproto.TurnSemanticVAD}
	err := session.Send(ctx, realtimeproto.SessionUpdate{TurnDetection: &turn})
	if refusal, ok := errors.AsType[*realtimeproto.ProtocolError](err); !ok || refusal.Code != realtimeproto.CodeUnsupportedFeature {
		t.Fatalf("应把识别服务的错误码回给终端：%v", err)
	}
	if notice := braintest.Expect[realtimeproto.HaroNotice](t, session); notice.Kind != realtimeproto.NoticeTranscriptionLost {
		t.Errorf("应提示终端听不见了：%+v", notice)
	}
	time.Sleep(30 * time.Millisecond) // 后台在重连的话，这期间会试好多次
	if attempts := voice.OpenAttempts(); attempts != 1 {
		t.Errorf("设置被拒后不应再去连：试了 %d 次", attempts)
	}
	chunk := realtimeproto.PCMAudio{Format: testFormat, Data: make([]byte, 640)}
	if err := session.Send(ctx, realtimeproto.InputAudioBufferAppend{Audio: chunk}); err != nil {
		t.Errorf("被拒之后送来的音频应悄悄丢掉：%v", err)
	}
}

// 识别流断开后重开时被拒（例如 haro-asr 换了配置重启）：把同一个错误码告诉终端（只一次）、提示「听不见了」，
// 不再重开（不会每圈刷一次错误）。
func TestStreamRejectedOnReopen(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 2 * time.Millisecond,
		LostNoticeAfter: time.Hour})
	turn := realtimeproto.TurnDetection{Type: realtimeproto.TurnServerVAD}
	first := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})
	voice.FailNextOpen(rejection(realtimeproto.CodeUnsupportedFeature))
	_ = first.Close()
	if refusal := braintest.Expect[realtimeproto.Error](t, session); refusal.Code != realtimeproto.CodeUnsupportedFeature {
		t.Errorf("应把识别服务的错误码告诉终端：%+v", refusal)
	}
	if notice := braintest.Expect[realtimeproto.HaroNotice](t, session); notice.Kind != realtimeproto.NoticeTranscriptionLost {
		t.Errorf("应提示终端听不见了：%+v", notice)
	}
	time.Sleep(30 * time.Millisecond)
	if attempts := voice.OpenAttempts(); attempts != 2 {
		t.Errorf("被拒后不应再重开：一共试了 %d 次（第一次打开 + 被拒的那次）", attempts)
	}
	select {
	case event := <-session.Events():
		t.Errorf("被拒只告诉终端一次，不应再有别的事件：%+v", event)
	default:
	}
}

// 终端送来写错的说完判断：服务端自己就拒绝（invalid_event），不去打开识别流、不等识别服务拒。
func TestInvalidTurnDetectionRejectedBeforeOpening(t *testing.T) {
	voice := braintest.NewVoice()
	session := newStreamSession(t, voice, &fakeModel{}, nil)
	turn := realtimeproto.TurnDetection{Type: realtimeproto.TurnSemanticVAD, Eagerness: "fast"}
	err := session.Send(context.Background(), realtimeproto.SessionUpdate{TurnDetection: &turn})
	if refusal, ok := errors.AsType[*realtimeproto.ProtocolError](err); !ok || refusal.Code != realtimeproto.CodeInvalidEvent {
		t.Errorf("写错的取值应回 invalid_event：%v", err)
	}
	if attempts := voice.OpenAttempts(); attempts != 0 {
		t.Errorf("写错的设置不应拿去打开识别流：试了 %d 次", attempts)
	}
}

// stuckOnce 是第一次打开就卡住的识别服务（接了连接却一直不确认）：第一次等到期限才失败，之后交给 Voice。
type stuckOnce struct {
	*braintest.Voice
	stuck atomic.Bool
}

func (s *stuckOnce) OpenStream(ctx context.Context, config brain.StreamConfig) (brain.RecognizerStream, error) {
	if s.stuck.CompareAndSwap(false, true) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Voice.OpenStream(ctx, config)
}

// 识别服务卡住时，第一次打开也有期限：session.update 不会一直卡在终端连接的读循环里（那样连终端的心跳回应都读不到）；
// 到了期限转到后台接着连，连上之后照常对话。
func TestFirstStreamOpenHasDeadline(t *testing.T) {
	voice := braintest.NewVoice()
	parts := brain.Components{Front: brain.Agent{Model: &fakeModel{tokens: []string{"好的。"}}}, Synthesizer: fakeSynthesizer{},
		Streaming: &stuckOnce{Voice: voice}, NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }}
	session := brain.NewSession(parts, brain.Options{MaxHistoryTurn: 6, StreamReopen: brain.ReopenTiming{Delay: time.Millisecond,
		MaxDelay: 2 * time.Millisecond, LostNoticeAfter: time.Hour, OpenTimeout: 50 * time.Millisecond}}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	turn := realtimeproto.TurnDetection{Type: realtimeproto.TurnServerVAD}
	sent := make(chan error, 1)
	go func() { sent <- session.Send(context.Background(), realtimeproto.SessionUpdate{TurnDetection: &turn}) }()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatalf("识别服务卡住时 session.update 不应失败（在后台接着连）：%v", err)
		}
	case <-time.After(braintest.EventTimeout):
		t.Fatal("第一次打开卡住时 session.update 应在期限上返回")
	}
	stream := waitOpened(t, voice, 1)
	if done := braintest.Done(t, braintest.Ask(t, session, stream, braintest.Utterance{Text: "你好"})); done.Status != realtimeproto.StatusCompleted {
		t.Errorf("后台连上之后应照常对话：%+v", done)
	}
}

// 会话结束时不再重开。
func TestStreamNotReopenedAfterClose(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: time.Millisecond, LostNoticeAfter: time.Hour})
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})
	_ = session.Close()
	time.Sleep(20 * time.Millisecond)
	if voice.Opened() != 1 {
		t.Errorf("会话结束后不应重开识别流：打开了 %d 条", voice.Opened())
	}
}

func TestServerVADRejectedWithoutStreaming(t *testing.T) {
	session := newStreamSession(t, nil, &fakeModel{}, nil)
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	if err := session.Send(context.Background(), realtimeproto.SessionUpdate{TurnDetection: &turn}); err == nil {
		t.Error("没有配置流式识别时应拒绝 server_vad")
	}
}

// 唤醒门控制转发给转写会话；只有标点的识别结果不回答（叫没叫唤醒词都一样）。
func TestSessionWakeGateAndEmptyTranscript(t *testing.T) {
	voice := braintest.NewVoice()
	model := &fakeModel{tokens: []string{"不应该调用模型。"}}
	session := newStreamSession(t, voice, model, nil)
	ctx := context.Background()
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn, WakeWord: true})
	if !voice.Config().WakeWord {
		t.Error("转写会话应启用唤醒门")
	}
	_ = session.Send(ctx, realtimeproto.HaroWakeWordSleep{})
	_ = session.Send(ctx, realtimeproto.HaroWakeWordWake{})
	if got := stream.AwakeCalls(); !slices.Equal(got, []bool{false, true}) {
		t.Errorf("SetAwake 调用 %v，应为 [false true]", got)
	}
	for _, u := range []braintest.Utterance{{Wake: true, Text: "。"}, {}} {
		if done := braintest.Done(t, braintest.Ask(t, session, stream, u)); done.Status != realtimeproto.StatusIncomplete {
			t.Errorf("只有标点的识别结果不回答：%+v", done)
		}
	}
	if model.lastInput.Text != "" {
		t.Error("没有字的识别结果不应调用大模型")
	}
}

// 声纹：识别结果标着「比对过、没认出来」⇒ 不回答；认出来了照常回答。
func TestUnknownSpeakerIsIgnored(t *testing.T) {
	voice := braintest.NewVoice()
	session := newStreamSession(t, voice, &fakeModel{tokens: []string{"好的。"}}, nil)
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{})

	ask := func(speaker string) realtimeproto.ResponseDone {
		return braintest.Done(t, braintest.Ask(t, session, stream,
			braintest.Utterance{Text: "你好", Speaker: speaker, SpeakerChecked: true}))
	}
	if done := ask(""); done.Status != realtimeproto.StatusIncomplete || done.Reason != "unknown_speaker" {
		t.Errorf("陌生人的话不应回答：%+v", done)
	}
	if done := ask("主人"); done.Status != realtimeproto.StatusCompleted {
		t.Errorf("主人的话应照常回答：%+v", done)
	}
}

// warnKeys 记下每条告警级别日志带的属性名（只看级别和属性名，不比对文字）。
type warnKeys struct {
	mu   sync.Mutex
	keys []map[string]bool
}

func (w *warnKeys) Enabled(context.Context, slog.Level) bool { return true }
func (w *warnKeys) WithAttrs([]slog.Attr) slog.Handler       { return w }
func (w *warnKeys) WithGroup(string) slog.Handler            { return w }
func (w *warnKeys) Handle(_ context.Context, record slog.Record) error {
	if record.Level < slog.LevelWarn {
		return nil
	}
	keys := map[string]bool{}
	record.Attrs(func(attr slog.Attr) bool {
		keys[attr.Key] = true
		return true
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	w.keys = append(w.keys, keys)
	return nil
}

// with 是带 key 属性的告警条数。
func (w *warnKeys) with(key string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	count := 0
	for _, keys := range w.keys {
		if keys[key] {
			count++
		}
	}
	return count
}

// 开着声纹、这句却算不出声纹（第三种结果），这次醒着期间也还没认出过谁：进全家共用的对话、照样回答，记一条明确的警告。
func TestUncheckableSpeakerIsAnsweredAndLogged(t *testing.T) {
	voice := braintest.NewVoice()
	logs := &warnKeys{}
	session := brain.NewSession(brain.Components{Front: brain.Agent{Model: &fakeModel{tokens: []string{"好的。"}}},
		Synthesizer: fakeSynthesizer{}, Streaming: voice,
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }},
		brain.Options{MaxHistoryTurn: 6}, slog.New(logs))
	t.Cleanup(func() { _ = session.Close() })
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{})
	done := braintest.Done(t, braintest.Ask(t, session, stream, braintest.Utterance{Text: "你好", CheckFailed: true}))
	if done.Status != realtimeproto.StatusCompleted {
		t.Errorf("现在照没比对处理、照样回答：%+v", done)
	}
	if logs.with("speaker_check_failed") != 1 {
		t.Error("算不出声纹的这句应记一条明确的警告")
	}
}

// 两台终端同时听到唤醒词——只有质量高的那台把唤醒告诉终端，另一台的识别流被送回休眠：
// 它处理到休眠之前报的说话不转给终端、不回答；它回复睡着了，转给那台终端（本来就睡着）。
func TestTwoTerminalsHearingWakeWordOnlyOneAnswers(t *testing.T) {
	arbiter := brain.NewWakeArbiter(50 * time.Millisecond)
	open := func() (*brain.Session, *braintest.Stream) {
		voice := braintest.NewVoice()
		session := newStreamSession(t, voice, &fakeModel{}, arbiter)
		return session, braintest.Open(t, session, voice, realtimeproto.SessionUpdate{WakeWord: true})
	}
	near, nearStream := open()
	far, farStream := open()

	_ = farStream.Emit(realtimeproto.HaroWakeWordDetected{Keyword: "哈罗哈罗", Score: 0.30, Level: 0.01},
		realtimeproto.InputAudioBufferSpeechStarted{ItemID: "item_1"}, realtimeproto.InputAudioBufferSpeechStopped{ItemID: "item_1"})
	_ = nearStream.Emit(realtimeproto.HaroWakeWordDetected{Keyword: "哈罗哈罗", Score: 0.55, Level: 0.04})

	braintest.Expect[realtimeproto.HaroWakeWordDetected](t, near)
	select {
	case event := <-far.Events():
		t.Fatalf("远的那台不该收到任何事件：%v", event)
	case <-time.After(200 * time.Millisecond):
	}
	if got := farStream.AwakeCalls(); !slices.Equal(got, []bool{false}) {
		t.Errorf("远的那台的识别流应被送回休眠：%v", got)
	}
	_ = farStream.Emit(realtimeproto.HaroWakeWordState{Awake: false})
	expectState(t, far, false, "识别流回复睡着了，应转给远的那台")
}

// 识别流还没打开（session.update 没带 turn_detection）时收到的音频无处可送：明确拒绝，不在服务端堆积。
func TestAudioBeforeStreamIsRejected(t *testing.T) {
	session := newStreamSession(t, braintest.NewVoice(), &fakeModel{}, nil)
	audio := realtimeproto.InputAudioBufferAppend{Audio: realtimeproto.PCMAudio{Format: testFormat, Data: make([]byte, 640)}}
	if err := session.Send(context.Background(), audio); err == nil {
		t.Error("识别流没打开时应拒绝音频")
	}
}

// 识别服务报这句识别失败（带编号）：等这句结果的回答马上以 transcription_failed 结束，不一直等着。
func TestTranscriptionFailureEndsTheTurn(t *testing.T) {
	voice := braintest.NewVoice()
	session := newStreamSession(t, voice, &fakeModel{tokens: []string{"不该调用模型。"}}, nil)
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})

	braintest.Speak(t, session, stream, braintest.Utterance{})
	braintest.Expect[realtimeproto.ResponseCreated](t, session)
	if err := stream.Emit(realtimeproto.InputAudioTranscriptionFailed{ItemID: stream.LastItemID(),
		Code: realtimeproto.CodeTranscriptionFailed, Message: "识别失败"}); err != nil {
		t.Fatal(err)
	}
	done := braintest.Done(t, braintest.CollectUntilDone(t, session))
	if done.Status != realtimeproto.StatusFailed || done.Reason != realtimeproto.ReasonTranscriptionFailed {
		t.Errorf("应以识别失败结束：%+v", done)
	}
}

// 识别服务既不给结果也不报失败：等到期限就结束这一轮，不一直挂着。
func TestTranscriptionWaitTimesOut(t *testing.T) {
	defer brain.SetTranscriptionWaitTimeoutForTest(50 * time.Millisecond)()
	voice := braintest.NewVoice()
	session := newStreamSession(t, voice, &fakeModel{tokens: []string{"不该调用模型。"}}, nil)
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})

	braintest.Speak(t, session, stream, braintest.Utterance{})
	braintest.Expect[realtimeproto.ResponseCreated](t, session)
	done := braintest.Done(t, braintest.CollectUntilDone(t, session))
	if done.Status != realtimeproto.StatusFailed || done.Reason != realtimeproto.ReasonTranscriptionFailed {
		t.Errorf("等不到识别结果应结束这一轮：%+v", done)
	}
}

// warnSignal 每收到一条告警级别的日志就发一次信号（只看级别，不比对文字）。
type warnSignal chan struct{}

func (w warnSignal) Enabled(context.Context, slog.Level) bool { return true }
func (w warnSignal) WithAttrs([]slog.Attr) slog.Handler       { return w }
func (w warnSignal) WithGroup(string) slog.Handler            { return w }
func (w warnSignal) Handle(_ context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		select {
		case w <- struct{}{}:
		default:
		}
	}
	return nil
}

// 识别流真断开时告警；会话正常结束时关掉的流不是断开，不告警（之前每次终端断开都会多一条「识别流断开了」）。
func TestClosingSessionIsNotAStreamDisconnect(t *testing.T) {
	voice := braintest.NewVoice()
	warned := make(warnSignal, 8)
	session := brain.NewSession(brain.Components{Front: brain.Agent{Model: &fakeModel{tokens: []string{"好。"}}}, Synthesizer: fakeSynthesizer{},
		Streaming: voice}, brain.Options{MaxHistoryTurn: 6, StreamReopen: brain.ReopenTiming{Delay: time.Millisecond,
		MaxDelay: 5 * time.Millisecond, LostNoticeAfter: time.Hour}}, slog.New(warned))
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	first := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn})

	_ = first.Close() // 真断开（对端走了）
	select {
	case <-warned:
	case <-time.After(braintest.EventTimeout):
		t.Fatal("识别流真断开时应告警")
	}
	waitOpened(t, voice, 2)

	_ = session.Close()
	select {
	case <-warned:
		t.Error("会话正常结束时关掉的流不应当成断开来告警")
	case <-time.After(100 * time.Millisecond): // 有问题时告警在关流后立刻就打
	}
}

// historyMentions 判断模型最近一次收到的历史里有没有出现 text。
func historyMentions(model *fakeModel, text string) bool {
	for _, message := range model.history {
		if strings.Contains(message.Text, text) {
			return true
		}
	}
	return false
}

// 醒着期间认出过主人：算不出声纹的那句接主人的对话；对话窗口结束（识别流回复睡着了）以后不再沿用，进全家共用的对话。
func TestUncheckableSpeakerFollowsLastSpeakerUntilSleep(t *testing.T) {
	voice := braintest.NewVoice()
	model := &fakeModel{tokens: []string{"好的。"}}
	session := newStreamSession(t, voice, model, nil)
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn, WakeWord: true})
	braintest.Done(t, braintest.Ask(t, session, stream, braintest.Utterance{Wake: true, Text: "我叫小明", Speaker: "主人", SpeakerChecked: true}))
	braintest.Done(t, braintest.Ask(t, session, stream, braintest.Utterance{Text: "嗯", CheckFailed: true}))
	if !historyMentions(model, "我叫小明") {
		t.Error("醒着期间：算不出声纹的这句应沿用主人的对话")
	}
	if err := stream.Emit(realtimeproto.HaroWakeWordState{Awake: false}); err != nil {
		t.Fatal(err)
	}
	braintest.Expect[realtimeproto.HaroWakeWordState](t, session)
	braintest.Done(t, braintest.Ask(t, session, stream, braintest.Utterance{Wake: true, Text: "在吗", CheckFailed: true}))
	if historyMentions(model, "我叫小明") {
		t.Error("睡着以后再醒：算不出声纹的这句不应再沿用之前认出的人")
	}
}

// 识别流报了它认的唤醒词（haro-asr 的关键词文件）：用 session.updated 告诉终端；重开后没变就不再说，变了再说一次。
// 没开唤醒门的会话不报。
func TestWakePhrasesFromRecognizerAreToldToTerminal(t *testing.T) {
	voice := braintest.NewVoice()
	session := newReopenSession(t, voice, brain.ReopenTiming{Delay: time.Millisecond, MaxDelay: 5 * time.Millisecond,
		LostNoticeAfter: time.Hour})
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	first := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{TurnDetection: &turn, WakeWord: true})
	accepted := func(phrases ...string) realtimeproto.SessionUpdated {
		return realtimeproto.SessionUpdated{Session: realtimeproto.SessionUpdate{Kind: realtimeproto.SessionTranscription,
			TurnDetection: &turn, WakeWord: true, WakePhrases: phrases}}
	}
	if err := first.Emit(accepted("哈罗哈罗")); err != nil {
		t.Fatal(err)
	}
	told := braintest.Expect[realtimeproto.SessionUpdated](t, session)
	if !slices.Equal(told.Session.WakePhrases, []string{"哈罗哈罗"}) || !told.Session.WakeWord || told.Session.Kind != "" {
		t.Errorf("应把唤醒词告诉终端（对话会话的 session.updated）：%+v", told.Session)
	}

	_ = first.Close() // 重开：唤醒词没变，不再说
	second := waitOpened(t, voice, 2)
	deadline := time.Now().Add(braintest.EventTimeout)
	for len(second.AwakeCalls()) == 0 && time.Now().Before(deadline) { // 等重开收尾（恢复醒 / 睡）
		time.Sleep(time.Millisecond)
	}
	if err := second.Emit(accepted("哈罗哈罗"), realtimeproto.HaroWakeWordState{}); err != nil {
		t.Fatal(err)
	}
	if event := braintest.Next(t, session); event.Type() != "haro.wake_word.state" {
		t.Errorf("唤醒词没变时不应再发 session.updated，先收到的是 %s", event.Type())
	}

	_ = second.Close() // 再重开：换了唤醒词，再说一次
	third := waitOpened(t, voice, 3)
	if err := third.Emit(accepted("小助手")); err != nil {
		t.Fatal(err)
	}
	if told := braintest.Expect[realtimeproto.SessionUpdated](t, session); !slices.Equal(told.Session.WakePhrases, []string{"小助手"}) {
		t.Errorf("唤醒词变了应再告诉终端：%q", told.Session.WakePhrases)
	}
}
