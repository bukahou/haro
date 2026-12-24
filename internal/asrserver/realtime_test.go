package asrserver

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/voiceprint"
)

// energyDetector 是按幅度判断的替身 VAD：幅度 > 0.1 算语音，连续 silenceSamples 个静音采样点后结束一段。
type energyDetector struct {
	silenceSamples int
	position       int
	inSpeech       bool
	start, silent  int
	segments       []SpeechSegment
}

func (d *energyDetector) AcceptWaveform(samples []float32) {
	for _, sample := range samples {
		loud := sample > 0.1 || sample < -0.1
		switch {
		case loud && !d.inSpeech:
			d.inSpeech, d.start, d.silent = true, d.position, 0
		case loud:
			d.silent = 0
		case d.inSpeech:
			d.silent++
			if d.silent >= d.silenceSamples {
				end := d.position - d.silent + 1
				d.segments = append(d.segments, SpeechSegment{StartSample: d.start, SampleCount: end - d.start})
				d.inSpeech = false
			}
		}
		d.position++
	}
}
func (d *energyDetector) IsSpeech() bool { return d.inSpeech }
func (d *energyDetector) PopSegments() []SpeechSegment {
	segments := d.segments
	d.segments = nil
	return segments
}
func (d *energyDetector) Close() {}

// pcmChunk 生成 ms 毫秒的 16kHz pcm16；loud 为 true 时是方波，否则是静音。
func pcmChunk(ms int, loud bool) []byte {
	pcm := make([]byte, ms*16*2)
	if loud {
		for i := 0; i < len(pcm)/2; i++ {
			value := int16(8000)
			if i%20 < 10 {
				value = -8000
			}
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(value))
		}
	}
	return pcm
}

// lengthTranscriber 记录最后一次送来识别的音频时长（服务端 goroutine 写、测试读，用原子变量）。
type lengthTranscriber struct{ lastAudio atomic.Int64 }

func (l *lengthTranscriber) Transcribe(_ context.Context, audio realtimeproto.PCMAudio) (Transcript, error) {
	l.lastAudio.Store(int64(audio.Duration()))
	return Transcript{Text: "你好。"}, nil
}

func dialRealtime(t *testing.T, factory VoiceDetectorFactory, transcriber Transcriber, turnDetector TurnDetector) (*websocket.Conn, context.Context) {
	t.Helper()
	return dialRealtimeWith(t, Dependencies{Transcriber: transcriber, NewVoiceDetector: factory, TurnDetector: turnDetector})
}

// dialRealtimeWith 用给定的依赖起一个转写服务并连上（没给 Logger 时丢掉日志）。
func dialRealtimeWith(t *testing.T, deps Dependencies) (*websocket.Conn, context.Context) {
	t.Helper()
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	server := httptest.NewServer(NewHandler(deps))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, transcriptionURL(t, server.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn, ctx
}

func TestRealtimeTranscriptionSession(t *testing.T) {
	factory := func(VoiceDetectorConfig) (VoiceDetector, error) {
		return &energyDetector{silenceSamples: 300 * 16}, nil // 300ms 静音算说完
	}
	transcriber := &lengthTranscriber{}
	conn, ctx := dialRealtime(t, factory, transcriber, nil)

	turn := realtimeproto.TurnDetection{Type: "server_vad", PrefixPaddingMs: 100, SilenceDurationMs: 300}
	startSession(t, ctx, conn, turn, false)
	// 200ms 静音 → 500ms 说话 → 400ms 静音，每 20ms 一块
	for _, part := range []struct {
		ms   int
		loud bool
	}{{200, false}, {500, true}, {400, false}} {
		for sent := 0; sent < part.ms; sent += 20 {
			if err := writeClientEvent(ctx, conn, audioChunk(pcmChunk(20, part.loud))); err != nil {
				t.Fatal(err)
			}
		}
	}

	var events []realtimeproto.ServerEvent
	for len(events) < 3 {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("已收到 %v，读取出错 %v", events, err)
		}
		event, err := realtimeproto.DecodeServerEvent(data)
		if err != nil || event == nil {
			t.Fatalf("解析 %s: %v", data, err)
		}
		events = append(events, event)
	}
	started, ok1 := events[0].(realtimeproto.InputAudioBufferSpeechStarted)
	stopped, ok2 := events[1].(realtimeproto.InputAudioBufferSpeechStopped)
	completed, ok3 := events[2].(realtimeproto.InputAudioTranscriptionCompleted)
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("事件顺序 %v", events)
	}
	if started.ItemID != stopped.ItemID || stopped.ItemID != completed.ItemID || completed.Transcript != "你好。" {
		t.Errorf("事件 %+v %+v %+v", started, stopped, completed)
	}
	if stopped.AudioEndMs < 690 || stopped.AudioEndMs > 710 { // 语音在 700ms 处结束，不含等静音的 300ms
		t.Errorf("audio_end_ms = %d，应约为 700", stopped.AudioEndMs)
	}
	// 识别用的音频 = 500ms 语音 + 100ms 前置缓冲
	if got := time.Duration(transcriber.lastAudio.Load()); got < 590*time.Millisecond || got > 610*time.Millisecond {
		t.Errorf("送去识别的音频 %s，应约为 600ms", got)
	}
}

func TestRealtimeRejectsBadSessionUpdate(t *testing.T) {
	factory := func(VoiceDetectorConfig) (VoiceDetector, error) { return &energyDetector{}, nil }
	conn, ctx := dialRealtime(t, factory, &lengthTranscriber{}, nil)
	update := transcriptionUpdate(realtimeproto.TurnDetection{Type: "server_vad"}, false)
	update.InputFormat = realtimeproto.AudioFormat{SampleRate: 24000, Channels: 1}
	_ = writeClientEvent(ctx, conn, update)
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	event, _ := realtimeproto.DecodeServerEvent(data)
	if e, ok := event.(realtimeproto.Error); !ok || e.Code != realtimeproto.CodeUnsupportedAudioFormat {
		t.Errorf("应返回采样率错误，得到 %s", data)
	}
}

// 说完方式、积极度写错：明确拒绝（不悄悄当成默认值）。
func TestRealtimeRejectsUnknownTurnSettings(t *testing.T) {
	factory := func(VoiceDetectorConfig) (VoiceDetector, error) { return &energyDetector{}, nil }
	for _, turn := range []realtimeproto.TurnDetection{{Type: "vad"}, {Type: realtimeproto.TurnSemanticVAD, Eagerness: "fast"}} {
		conn, ctx := dialRealtime(t, factory, &lengthTranscriber{}, nil)
		_ = writeClientEvent(ctx, conn, transcriptionUpdate(turn, false))
		events := readEvents(t, ctx, conn, 1)
		if e, ok := events[0].(realtimeproto.Error); !ok || e.Code != realtimeproto.CodeInvalidEvent {
			t.Errorf("%+v 应被拒绝：%v", turn, events)
		}
	}
}

func TestRealtimeWithoutVADModel(t *testing.T) {
	server := httptest.NewServer(NewHandler(Dependencies{Transcriber: &lengthTranscriber{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}))
	defer server.Close()
	address, err := url.Parse(server.URL) // 普通 HTTP 请求（不升级成 WebSocket）：地址按结构拼
	if err != nil {
		t.Fatal(err)
	}
	address = address.JoinPath(realtimeproto.TranscriptionPath)
	address.RawQuery = url.Values{"intent": {realtimeproto.TranscriptionIntent}}.Encode()
	resp, err := http.Get(address.String())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("状态码 %d，应为 503", resp.StatusCode)
	}
}

// scriptedTurnDetector 依次返回预设的概率，并记录被调用的次数。
type scriptedTurnDetector struct {
	mu            sync.Mutex
	probabilities []float64
	calls         int
}

func (s *scriptedTurnDetector) EndOfTurnProbability([]float32) (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	probability := s.probabilities[min(s.calls, len(s.probabilities)-1)]
	s.calls++
	return probability, nil
}

// semanticFactory 让替身 VAD 按会话的静音时长切段（semantic_vad 时应为 Timing.SemanticSilence），
// 并核对最短 / 最长语音段来自 Timing。
func semanticFactory(t *testing.T) VoiceDetectorFactory {
	return func(config VoiceDetectorConfig) (VoiceDetector, error) {
		if want := DefaultTiming.SemanticSilence; config.MinSilence != want {
			t.Errorf("semantic_vad 时 VAD 静音应为 %v，实际 %v", want, config.MinSilence)
		}
		if config.MinSpeech != DefaultTiming.VADMinSpeech || config.MaxSpeech != DefaultTiming.VADMaxSpeech {
			t.Errorf("最短 / 最长语音段应来自 Timing：%+v", config)
		}
		return &energyDetector{silenceSamples: samplesIn(config.MinSilence)}, nil
	}
}

func sendPattern(t *testing.T, ctx context.Context, conn *websocket.Conn, parts ...[2]int) {
	t.Helper()
	for _, part := range parts { // [毫秒, 是否说话(1/0)]
		for sent := 0; sent < part[0]; sent += 20 {
			if err := writeClientEvent(ctx, conn, audioChunk(pcmChunk(20, part[1] == 1))); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func readEvents(t *testing.T, ctx context.Context, conn *websocket.Conn, n int) []realtimeproto.ServerEvent {
	t.Helper()
	var events []realtimeproto.ServerEvent
	for len(events) < n {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("已收到 %v，读取出错 %v", events, err)
		}
		if event, _ := realtimeproto.DecodeServerEvent(data); event != nil {
			events = append(events, event)
		}
	}
	return events
}

func TestSemanticVADMergesPauseIntoOneUtterance(t *testing.T) {
	turnDetector := &scriptedTurnDetector{probabilities: []float64{0.2, 0.9}} // 第一次停顿：没说完；第二次：说完
	transcriber := &lengthTranscriber{}
	conn, ctx := dialRealtime(t, semanticFactory(t), transcriber, turnDetector)
	startSession(t, ctx, conn, realtimeproto.TurnDetection{Type: "semantic_vad", Eagerness: "auto"}, false)

	// 0.2s 静音 → 0.5s 说话 → 0.4s 停顿 → 0.4s 说话 → 0.4s 静音
	sendPattern(t, ctx, conn, [2]int{200, 0}, [2]int{500, 1}, [2]int{400, 0}, [2]int{400, 1}, [2]int{400, 0})
	events := readEvents(t, ctx, conn, 3)
	started, ok1 := events[0].(realtimeproto.InputAudioBufferSpeechStarted)
	stopped, ok2 := events[1].(realtimeproto.InputAudioBufferSpeechStopped)
	_, ok3 := events[2].(realtimeproto.InputAudioTranscriptionCompleted)
	if !ok1 || !ok2 || !ok3 || started.ItemID != stopped.ItemID {
		t.Fatalf("应只有一句话：%v", events)
	}
	if stopped.AudioEndMs < 1490 || stopped.AudioEndMs > 1510 {
		t.Errorf("audio_end_ms = %d，应约为 1500（第二段说话结束处）", stopped.AudioEndMs)
	}
	// 识别的是整句：从第一段开始到第二段结束（0.2s → 1.5s = 1.3s）
	if got := time.Duration(transcriber.lastAudio.Load()); got < 1290*time.Millisecond || got > 1310*time.Millisecond {
		t.Errorf("送去识别的音频 %s，应约为 1.3s（停顿前后合成一句）", got)
	}
	turnDetector.mu.Lock()
	calls := turnDetector.calls
	turnDetector.mu.Unlock()
	if calls != 2 {
		t.Errorf("说完判断应调用 2 次，实际 %d", calls)
	}
}

func TestSemanticVADTimesOutWhenUserStopsTalking(t *testing.T) {
	turnDetector := &scriptedTurnDetector{probabilities: []float64{0.1}} // 一直判断「没说完」
	conn, ctx := dialRealtime(t, semanticFactory(t), &lengthTranscriber{}, turnDetector)
	startSession(t, ctx, conn, realtimeproto.TurnDetection{Type: "semantic_vad", Eagerness: "high"}, false) // 最多再等 1s

	sendPattern(t, ctx, conn, [2]int{200, 0}, [2]int{500, 1}, [2]int{600, 0}) // 停顿 0.6s：还没到 1s
	sendPattern(t, ctx, conn, [2]int{600, 0})                                 // 再静 0.6s：超时
	events := readEvents(t, ctx, conn, 3)
	if _, ok := events[1].(realtimeproto.InputAudioBufferSpeechStopped); !ok {
		t.Fatalf("超时后应按说完处理：%v", events)
	}
}

// 没有说完判断模型时拒绝 semantic_vad：回带码的 error（不发 session.updated），说明里写上要设哪个配置项，
// 自己也记一条带码的警告。
func TestSemanticVADRequiresTurnModel(t *testing.T) {
	logs := &recordingHandler{}
	conn, ctx := dialRealtimeWith(t, Dependencies{Transcriber: &lengthTranscriber{}, NewVoiceDetector: semanticFactory(t),
		Settings: CapabilitySettings{TurnDetector: "TURN_MODEL_SETTING"}, Logger: slog.New(logs)})
	_ = writeClientEvent(ctx, conn, transcriptionUpdate(realtimeproto.TurnDetection{Type: "semantic_vad"}, false))
	events := readEvents(t, ctx, conn, 1)
	if e, ok := events[0].(realtimeproto.Error); !ok || e.Code != realtimeproto.CodeUnsupportedFeature {
		t.Errorf("没有 Smart Turn 模型时应拒绝 semantic_vad：%v", events)
	} else if !strings.Contains(e.Message, "TURN_MODEL_SETTING") {
		t.Errorf("说明里应写上要设哪个配置项：%q", e.Message)
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("拒绝之后应断开：%v", err)
	}
	if code, ok := logs.attr(slog.LevelWarn, "code"); !ok || code.String() != string(realtimeproto.CodeUnsupportedFeature) {
		t.Errorf("拒绝时 haro-asr 自己应记一条带码的警告：%v %v", code, ok)
	}
}

// fakeSpotter：连续收到 10 块（200ms）「唤醒词音频」（幅度约 ±16000）后报告唤醒词。
type fakeSpotter struct {
	run    int
	resets atomic.Int32
}

func (f *fakeSpotter) AcceptWaveform(samples []float32) string {
	if len(samples) > 0 && (samples[0] > 0.4 || samples[0] < -0.4) {
		f.run++
		if f.run == 10 {
			f.run = 0
			return "哈罗哈罗"
		}
		return ""
	}
	f.run = 0
	return ""
}
func (f *fakeSpotter) Reset() { f.run = 0; f.resets.Add(1) }
func (f *fakeSpotter) Close() {}

// keywordChunk 是 20ms 的「唤醒词音频」：幅度 ±16000，替身 VAD 也会把它当成说话。
func keywordChunk() []byte {
	pcm := make([]byte, 640)
	for i := 0; i < 320; i++ {
		value := int16(16000)
		if i%20 >= 10 {
			value = -16000
		}
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(value))
	}
	return pcm
}

func dialWakeSession(t *testing.T, transcriber Transcriber, spotter *fakeSpotter) (*websocket.Conn, context.Context) {
	t.Helper()
	return dialWakeSessionWith(t, transcriber, spotter, nil)
}

func dialWakeSessionWith(t *testing.T, transcriber Transcriber, spotter *fakeSpotter, speakers *SpeakerCheck) (*websocket.Conn, context.Context) {
	t.Helper()
	server := httptest.NewServer(NewHandler(Dependencies{Transcriber: transcriber, Speakers: speakers,
		NewVoiceDetector: func(VoiceDetectorConfig) (VoiceDetector, error) {
			return &energyDetector{silenceSamples: 300 * 16}, nil
		},
		NewKeywordSpotter: func() (KeywordSpotter, error) { return spotter, nil },
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil))}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, transcriptionURL(t, server.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	startSession(t, ctx, conn, realtimeproto.TurnDetection{Type: "server_vad", SilenceDurationMs: 300}, true)
	return conn, ctx
}

func sendKeyword(t *testing.T, ctx context.Context, conn *websocket.Conn) {
	t.Helper()
	for i := 0; i < 10; i++ {
		if err := writeClientEvent(ctx, conn, audioChunk(keywordChunk())); err != nil {
			t.Fatal(err)
		}
	}
}

// fixedTranscriber 返回固定文字，并记录送来的音频时长。
type fixedTranscriber struct {
	text      string
	language  string
	lastAudio atomic.Int64
}

func (f *fixedTranscriber) Transcribe(_ context.Context, audio realtimeproto.PCMAudio) (Transcript, error) {
	f.lastAudio.Store(int64(audio.Duration()))
	return Transcript{Text: f.text, Language: f.language}, nil
}

func TestWakeGateIgnoresSpeechUntilKeyword(t *testing.T) {
	transcriber := &fixedTranscriber{text: "哈罗哈罗，我旁边有什么？", language: "zh"}
	spotter := &fakeSpotter{}
	conn, ctx := dialWakeSession(t, transcriber, spotter)

	// 休眠时说一句话：不应有任何事件
	sendPattern(t, ctx, conn, [2]int{200, 0}, [2]int{500, 1}, [2]int{400, 0})
	// 一口气说完：唤醒词（0.2s）紧接着说话（0.5s），然后静音
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})

	events := readEvents(t, ctx, conn, 4)
	wake, ok := events[0].(realtimeproto.HaroWakeWordDetected)
	if !ok || wake.Keyword != "哈罗哈罗" {
		t.Fatalf("第一个事件应是唤醒（休眠时那句话不应上报）：%v", events)
	}
	if _, ok := events[1].(realtimeproto.InputAudioBufferSpeechStarted); !ok {
		t.Fatalf("事件顺序 %v", events)
	}
	if _, ok := events[2].(realtimeproto.InputAudioBufferSpeechStopped); !ok {
		t.Fatalf("事件顺序 %v", events)
	}
	completed, ok := events[3].(realtimeproto.InputAudioTranscriptionCompleted)
	if !ok || completed.Transcript != "哈罗哈罗，我旁边有什么？" || !completed.Wake || completed.BargeIn || completed.Language != "zh" ||
		completed.AudioMs < 690 {
		t.Fatalf("整句原样交出（唤醒词由模型自己分），标上叫醒后的第一句、语种和长度：%+v", completed)
	}
	// 识别的音频包含唤醒词（0.2s）和后面的话（0.5s），不包含休眠时那句话
	if got := time.Duration(transcriber.lastAudio.Load()); got < 690*time.Millisecond || got > 1600*time.Millisecond {
		t.Errorf("送去识别的音频 %s，应包含唤醒词与后面的话", got)
	}

	// 休眠、手动唤醒、再休眠：每次处理完回复现在醒着还是睡着
	for _, control := range []struct {
		event string
		awake bool
	}{{"haro.wake_word.sleep", false}, {"haro.wake_word.wake", true}, {"haro.wake_word.sleep", false}} {
		_ = wsjson.Write(ctx, conn, map[string]string{"type": control.event})
		if state, ok := readEvents(t, ctx, conn, 1)[0].(realtimeproto.HaroWakeWordState); !ok || state.Awake != control.awake {
			t.Fatalf("%s 之后应回复 awake=%v：%v", control.event, control.awake, state)
		}
	}
	// 睡着后再说话：不应上报；再叫唤醒词：重新唤醒
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{400, 0})
	events = readEvents(t, ctx, conn, 1)
	if _, ok := events[0].(realtimeproto.HaroWakeWordDetected); !ok {
		t.Fatalf("休眠后说的话不应上报，接下来应是再次唤醒：%v", events)
	}
	if spotter.resets.Load() == 0 {
		t.Error("进入休眠时应重置唤醒词识别")
	}
}

// 只叫了唤醒词：照样原样交出、标上叫醒后的第一句（是不是只叫了它，由模型判断）。
func TestWakeWordOnlyIsPassedThrough(t *testing.T) {
	transcriber := &fixedTranscriber{text: "哈罗哈罗。"}
	conn, ctx := dialWakeSession(t, transcriber, &fakeSpotter{})
	sendPattern(t, ctx, conn, [2]int{200, 0})
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 0}) // 叫完唤醒词就不说了
	events := readEvents(t, ctx, conn, 4)
	if completed, ok := events[3].(realtimeproto.InputAudioTranscriptionCompleted); !ok || completed.Transcript != "哈罗哈罗。" || !completed.Wake {
		t.Fatalf("只叫了唤醒词也原样交出：%v", events)
	}
}

func TestWakeWordRequiresSpotter(t *testing.T) {
	conn, ctx := dialRealtime(t, func(VoiceDetectorConfig) (VoiceDetector, error) { return &energyDetector{}, nil },
		&lengthTranscriber{}, nil)
	_ = writeClientEvent(ctx, conn, transcriptionUpdate(realtimeproto.TurnDetection{Type: "server_vad"}, true))
	events := readEvents(t, ctx, conn, 1)
	if e, ok := events[0].(realtimeproto.Error); !ok || e.Code != realtimeproto.CodeUnsupportedFeature {
		t.Errorf("没有唤醒词模型时应拒绝：%v", events)
	}
}

// 打断：播放回答期间只听唤醒词——回声（说话声）不上报；听到唤醒词 ⇒ 唤醒，这句话原样交出、标为打断
// （前面混着的回声由模型自己分）；播完（没被打断）⇒ 恢复播放前的状态。
func TestBargeInDuringPlayback(t *testing.T) {
	transcriber := &fixedTranscriber{text: "我觉得你应该早点睡哈罗哈罗，换个话题吧。"}
	spotter := &fakeSpotter{}
	conn, ctx := dialWakeSession(t, transcriber, spotter)

	// 先唤醒、说一句，进入对话窗口
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	readEvents(t, ctx, conn, 4)

	// 播放回答：haro 自己的回声（说话声）不应上报
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.started"})
	sendPattern(t, ctx, conn, [2]int{800, 1}, [2]int{400, 0})
	// 播放中被叫：唤醒 + 打断句
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	events := readEvents(t, ctx, conn, 4)
	if _, ok := events[0].(realtimeproto.HaroWakeWordDetected); !ok {
		t.Fatalf("播放时的回声不应上报，第一个事件应是唤醒：%v", events)
	}
	completed, ok := events[3].(realtimeproto.InputAudioTranscriptionCompleted)
	if !ok || completed.Transcript != "我觉得你应该早点睡哈罗哈罗，换个话题吧。" || !completed.BargeIn || !completed.Wake {
		t.Fatalf("打断句原样交出、标上打断：%+v", completed)
	}

	// 再播一次、正常播完：恢复收听（播放前是醒着的 ⇒ 播完说话照常上报）
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.started"})
	sendPattern(t, ctx, conn, [2]int{800, 1}, [2]int{400, 0})
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.stopped"})
	transcriber.text = "好的"
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	events = readEvents(t, ctx, conn, 3)
	if _, ok := events[0].(realtimeproto.InputAudioBufferSpeechStarted); !ok {
		t.Fatalf("播完后应恢复收听：%v", events)
	}
}

// 一开口就打断（interrupt_response）：醒着播放时连续说话够 BargeInSpeech 才算打断——发 speech_started、这句标上打断；
// 短的一下（残留的回声、咳嗽）不打断。对照：没要一开口就打断时，播放中说话不上报。
func TestVoiceBargeInDuringPlayback(t *testing.T) {
	for _, interrupt := range []bool{true, false} {
		transcriber := &fixedTranscriber{text: "等一下，换个话题"}
		server := httptest.NewServer(NewHandler(Dependencies{Transcriber: transcriber,
			NewVoiceDetector: func(VoiceDetectorConfig) (VoiceDetector, error) {
				return &energyDetector{silenceSamples: 300 * 16}, nil
			},
			NewKeywordSpotter: func() (KeywordSpotter, error) { return &fakeSpotter{}, nil },
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil))}))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, _, err := websocket.Dial(ctx, transcriptionURL(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		startSession(t, ctx, conn, realtimeproto.TurnDetection{Type: "server_vad", SilenceDurationMs: 300,
			InterruptResponse: &interrupt}, true)
		sendKeyword(t, ctx, conn) // 先唤醒、说一句，进入对话窗口
		sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
		readEvents(t, ctx, conn, 4)

		_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.started"})
		sendPattern(t, ctx, conn, [2]int{160, 1}, [2]int{400, 0}) // 短的一下：不打断
		sendPattern(t, ctx, conn, [2]int{800, 1}, [2]int{400, 0}) // 连续说话：打断
		if interrupt {
			events := readEvents(t, ctx, conn, 3)
			started, ok := events[0].(realtimeproto.InputAudioBufferSpeechStarted)
			completed, done := events[2].(realtimeproto.InputAudioTranscriptionCompleted)
			if !ok || !done || completed.ItemID != started.ItemID || !completed.BargeIn || completed.Wake {
				t.Fatalf("开口打断：先 speech_started，这句标上打断（不是唤醒）：%v", events)
			}
			if started.AudioStartMs < 900 { // 短的一下在 0.9 s 之前：不能从它开始
				t.Errorf("打断句应从连续说话的那段开始：%+v", started)
			}
		} else {
			_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.stopped"}) // 播完在 2.86 s
			sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
			events := readEvents(t, ctx, conn, 1)
			if started, ok := events[0].(realtimeproto.InputAudioBufferSpeechStarted); !ok || started.AudioStartMs < 2860 {
				t.Fatalf("没要一开口就打断：播放中说话不应上报，第一个开始说话应在播完之后：%v", events)
			}
		}
		conn.CloseNow()
		cancel()
		server.Close()
	}
}

// 播放中收到休眠：播完不能按播放前的状态又醒过来——说话不上报，要再叫唤醒词才醒。
func TestSleepDuringPlaybackStaysAsleep(t *testing.T) {
	conn, ctx := dialWakeSession(t, &fixedTranscriber{text: "好的"}, &fakeSpotter{})
	sendKeyword(t, ctx, conn) // 先唤醒、说一句，进入对话窗口
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	readEvents(t, ctx, conn, 4)

	for _, control := range []string{"haro.playback.started", "haro.wake_word.sleep", "haro.playback.stopped"} {
		if err := wsjson.Write(ctx, conn, map[string]string{"type": control}); err != nil {
			t.Fatal(err)
		}
	}
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0}) // 睡着了：这句不应上报
	sendKeyword(t, ctx, conn)
	events := readEvents(t, ctx, conn, 2)
	if state, ok := events[0].(realtimeproto.HaroWakeWordState); !ok || state.Awake {
		t.Fatalf("播放中收到休眠也应回复睡着了：%v", events)
	}
	if _, ok := events[1].(realtimeproto.HaroWakeWordDetected); !ok {
		t.Fatalf("播放中收到休眠后应一直睡着，接下来应是再次唤醒：%v", events)
	}
}

// 回声：播放时开始、播完才结束的语音段是 haro 自己的声音——剩一点尾巴就整段丢掉；
// 用户紧接着开口（和回声连成一段）时，只取播完之后的部分。
func TestEchoTailAfterPlaybackIsClipped(t *testing.T) {
	transcriber := &fixedTranscriber{text: "好的"}
	conn, ctx := dialWakeSession(t, transcriber, &fakeSpotter{})
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	readEvents(t, ctx, conn, 4)

	// ① 播完时回声还没断（尾巴 100 ms）：整段丢掉；之后用户说的话单独成句
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.started"})
	sendPattern(t, ctx, conn, [2]int{800, 1})
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.stopped"})
	sendPattern(t, ctx, conn, [2]int{100, 1}, [2]int{400, 0}, [2]int{500, 1}, [2]int{400, 0})
	events := readEvents(t, ctx, conn, 3)
	if _, ok := events[0].(realtimeproto.InputAudioBufferSpeechStarted); !ok {
		t.Fatalf("回声尾巴不应成句：%v", events)
	}
	if got := time.Duration(transcriber.lastAudio.Load()); got > 600*time.Millisecond {
		t.Errorf("识别的应只是用户那 500 ms，实际 %v", got)
	}

	// ② 用户在回声结束前后紧接着开口（连成一段）：只取播完之后的 600 ms
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.started"})
	sendPattern(t, ctx, conn, [2]int{800, 1})
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.playback.stopped"})
	sendPattern(t, ctx, conn, [2]int{600, 1}, [2]int{400, 0})
	events = readEvents(t, ctx, conn, 3)
	if _, ok := events[2].(realtimeproto.InputAudioTranscriptionCompleted); !ok {
		t.Fatalf("紧接着说的话应成句：%v", events)
	}
	if got := time.Duration(transcriber.lastAudio.Load()); got < 500*time.Millisecond || got > 700*time.Millisecond {
		t.Errorf("应只识别播完之后的约 600 ms，实际 %v", got)
	}
}

// switchableEmbedder 返回测试指定的「当前说话人」的向量。
type switchableEmbedder struct {
	current atomic.Value
	calls   atomic.Int32 // 算了几次声纹
}

func (e *switchableEmbedder) Embed([]float32) ([]float32, error) {
	e.calls.Add(1)
	return e.current.Load().([]float32), nil
}

// 声纹：陌生人喊唤醒词叫不醒；登记过的人叫得醒，识别结果标上是谁；这次醒着的话都算叫醒的人（不再每句比对）。
func TestVoiceprintGatesWakeAndLabelsSpeaker(t *testing.T) {
	owner, stranger := []float32{1, 0, 0}, []float32{0, 1, 0}
	embedder := &switchableEmbedder{}
	speakers := &SpeakerCheck{Embedder: embedder, Threshold: 0.5,
		Voiceprints: []voiceprint.Voiceprint{{Name: "主人", Embeddings: [][]float32{owner}}}}
	transcriber := &fixedTranscriber{text: "哈罗哈罗，几点了？"}
	conn, ctx := dialWakeSessionWith(t, transcriber, &fakeSpotter{}, speakers)

	embedder.current.Store(stranger) // 陌生人喊唤醒词：不醒，也不上报他接着说的话
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	time.Sleep(300 * time.Millisecond) // 等服务端处理完陌生人这段（没有事件可等），再换成主人

	embedder.current.Store(owner) // 主人喊：醒，识别结果标「主人」
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	events := readEvents(t, ctx, conn, 4)
	if _, ok := events[0].(realtimeproto.HaroWakeWordDetected); !ok {
		t.Fatalf("陌生人叫不醒，第一个事件应是主人的唤醒：%v", events)
	}
	completed := events[3].(realtimeproto.InputAudioTranscriptionCompleted)
	if completed.Speaker != "主人" || !completed.SpeakerChecked {
		t.Errorf("应标上主人：%+v", completed)
	}

	embedder.current.Store(stranger) // 主人叫醒之后：别的声音（外放、旁人）说的也算主人，靠缩短对话窗口兜底
	transcriber.text = "你好啊"
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	events = readEvents(t, ctx, conn, 3)
	completed = events[2].(realtimeproto.InputAudioTranscriptionCompleted)
	if completed.Speaker != "主人" || !completed.SpeakerChecked {
		t.Errorf("这次醒着的话算叫醒的人：%+v", completed)
	}
}

// 同时进行的转写会话到了上限：新的会话回 too_many_sessions（带码、断开；服务端照断开重开那样退避再试），
// haro-asr 记一条带码的警告；有会话结束、交还名额之后，新的会话照常开始。
func TestTranscriptionSessionLimit(t *testing.T) {
	logs := &recordingHandler{}
	server := httptest.NewServer(NewHandler(Dependencies{Transcriber: &lengthTranscriber{}, Limits: Limits{MaxSessions: 1},
		Logger: slog.New(logs), NewVoiceDetector: func(VoiceDetectorConfig) (VoiceDetector, error) { return &energyDetector{}, nil }}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	dial := func() *websocket.Conn {
		conn, _, err := websocket.Dial(ctx, transcriptionURL(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
	turn := realtimeproto.TurnDetection{Type: "server_vad"}
	first := dial()
	startSession(t, ctx, first, turn, false)

	second := dial()
	_ = writeClientEvent(ctx, second, transcriptionUpdate(turn, false))
	if refusal, ok := readEvents(t, ctx, second, 1)[0].(realtimeproto.Error); !ok || refusal.Code != realtimeproto.CodeTooManySessions {
		t.Fatalf("满了应回 too_many_sessions：%+v", refusal)
	}
	if code, ok := logs.attr(slog.LevelWarn, "code"); !ok || code.String() != string(realtimeproto.CodeTooManySessions) {
		t.Errorf("满了拒绝时应记一条带码的警告：%v %v", code, ok)
	}

	_ = first.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(3 * time.Second) // 服务端那头的会话结束、交还名额要一点时间
	for {
		next := dial()
		_ = writeClientEvent(ctx, next, transcriptionUpdate(turn, false))
		event := readEvents(t, ctx, next, 1)[0]
		if _, ok := event.(realtimeproto.SessionUpdated); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("有会话结束之后应能开新的会话：%+v", event)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 连上之后一直不发 session.update：等到 Limits.SessionUpdateWait 就断开，不一直占着。
func TestSessionUpdateWait(t *testing.T) {
	conn, ctx := dialRealtimeWith(t, Dependencies{Transcriber: &lengthTranscriber{}, Limits: Limits{SessionUpdateWait: 50 * time.Millisecond},
		NewVoiceDetector: func(VoiceDetectorConfig) (VoiceDetector, error) { return &energyDetector{}, nil }})
	started := time.Now()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if event, _ := realtimeproto.DecodeServerEvent(data); event != nil {
			if _, accepted := event.(realtimeproto.SessionUpdated); accepted {
				t.Fatal("没发 session.update 不应开始会话")
			}
		}
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("一直不发 session.update 时应在期限上断开：等了 %v", elapsed)
	}
}

// failingEmbedder 什么都算不出声纹（像句子太短时那样）。
type failingEmbedder struct{}

func (failingEmbedder) Embed([]float32) ([]float32, error) {
	return nil, errors.New("语音太短，算不出声纹")
}

// 开着声纹、这句却算不出声纹：报成第三种结果（speaker_check_failed），不和「没开声纹」混成一个值。
func TestUncheckableSpeakerIsReported(t *testing.T) {
	speakers := &SpeakerCheck{Embedder: failingEmbedder{}, Threshold: 0.5,
		Voiceprints: []voiceprint.Voiceprint{{Name: "主人", Embeddings: [][]float32{{1, 0, 0}}}}}
	conn, ctx := dialRealtimeWith(t, Dependencies{Transcriber: &fixedTranscriber{text: "几点了"}, Speakers: speakers,
		NewVoiceDetector: func(VoiceDetectorConfig) (VoiceDetector, error) {
			return &energyDetector{silenceSamples: 300 * 16}, nil
		}})
	startSession(t, ctx, conn, realtimeproto.TurnDetection{Type: "server_vad", SilenceDurationMs: 300}, false)
	sendPattern(t, ctx, conn, [2]int{200, 0}, [2]int{500, 1}, [2]int{400, 0})
	completed, ok := readEvents(t, ctx, conn, 3)[2].(realtimeproto.InputAudioTranscriptionCompleted)
	if !ok || !completed.SpeakerCheckFailed || completed.SpeakerChecked || completed.Speaker != "" {
		t.Errorf("算不出声纹应报 speaker_check_failed（不算比对过）：%+v", completed)
	}
}

// 唤醒时认出来的人，这一句沿用——不让很短的唤醒句重新比对推翻它（真机：唤醒 0.52 认出、唤醒句重比 0.49 判成不认识）。
func TestWakeUtteranceKeepsWakeSpeaker(t *testing.T) {
	owner, stranger := []float32{1, 0, 0}, []float32{0, 1, 0}
	embedder := &switchableEmbedder{}
	speakers := &SpeakerCheck{Embedder: embedder, Threshold: 0.5,
		Voiceprints: []voiceprint.Voiceprint{{Name: "主人", Embeddings: [][]float32{owner}}}}
	conn, ctx := dialWakeSessionWith(t, &fixedTranscriber{text: "哈罗哈罗"}, &fakeSpotter{}, speakers)

	embedder.current.Store(owner)
	sendKeyword(t, ctx, conn)
	if wake, ok := readEvents(t, ctx, conn, 1)[0].(realtimeproto.HaroWakeWordDetected); !ok {
		t.Fatalf("主人应能唤醒：%v", wake)
	}
	embedder.current.Store(stranger) // 唤醒句结束时再比对会得到「不认识」
	sendPattern(t, ctx, conn, [2]int{1500, 0})
	events := readEvents(t, ctx, conn, 3)
	completed, ok := events[2].(realtimeproto.InputAudioTranscriptionCompleted)
	if !ok || completed.Speaker != "主人" || !completed.SpeakerChecked {
		t.Errorf("唤醒句应沿用唤醒时的声纹：%v", events)
	}
	if calls := embedder.calls.Load(); calls != 1 {
		t.Errorf("唤醒时认出来了就不再对整句另算一次声纹：算了 %d 次", calls)
	}
}

// 唤醒词很短、声纹算不稳，唤醒用低一些的门槛；过了就认出是谁：这次醒着的话（不管多短、是不是打断）都算他，不再每句比对。
// 休眠后清掉；手动唤醒时第一句认出的人同样算到休眠。
func TestAwakeSpeakerCoversTheAwakePeriod(t *testing.T) {
	owner, weak, stranger := []float32{1, 0, 0}, []float32{0.35, 0.94, 0}, []float32{0, 1, 0} // weak 和主人约 0.35：过唤醒门槛 0.2、不到 0.5
	embedder := &switchableEmbedder{}
	speakers := &SpeakerCheck{Embedder: embedder, Threshold: 0.5, WakeThreshold: 0.2,
		Voiceprints: []voiceprint.Voiceprint{{Name: "主人", Embeddings: [][]float32{owner}}}}
	conn, ctx := dialWakeSessionWith(t, &fixedTranscriber{text: "好的"}, &fakeSpotter{}, speakers)
	completedOf := func(events []realtimeproto.ServerEvent) realtimeproto.InputAudioTranscriptionCompleted {
		t.Helper()
		completed, ok := events[len(events)-1].(realtimeproto.InputAudioTranscriptionCompleted)
		if !ok {
			t.Fatalf("应以识别结果结束：%v", events)
		}
		return completed
	}

	embedder.current.Store(weak)
	sendKeyword(t, ctx, conn)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	events := readEvents(t, ctx, conn, 4)
	wake, ok := events[0].(realtimeproto.HaroWakeWordDetected)
	if !ok || wake.Score < 0.3 || wake.Score > 0.4 || wake.Level <= 0 { // 唤醒质量带给服务端做仲裁
		t.Fatalf("过了唤醒门槛应能唤醒，并带上声纹分数和音量：%v", events)
	}
	if completed := completedOf(events); completed.Speaker != "主人" || !completed.SpeakerChecked {
		t.Errorf("过了唤醒门槛就算认出：唤醒句算主人：%+v", completed)
	}
	embedder.current.Store(stranger) // 之后的话再比对会是「不认识」（短句、打断句的分数偏低）
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	if completed := completedOf(readEvents(t, ctx, conn, 3)); completed.Speaker != "主人" || !completed.SpeakerChecked {
		t.Errorf("这次醒着的话都算叫醒的人：%+v", completed)
	}
	if calls := embedder.calls.Load(); calls != 3 {
		t.Errorf("叫醒时算一次；还没有一句确实像他的，每句再看一次（只给确认危险的操作用，不改算谁说的）：算了 %d 次", calls)
	}

	for _, control := range []string{"haro.wake_word.sleep", "haro.wake_word.wake"} { // 休眠，再手动唤醒（没有唤醒词的声纹）
		if err := wsjson.Write(ctx, conn, map[string]string{"type": control}); err != nil {
			t.Fatal(err)
		}
		readEvents(t, ctx, conn, 1)
	}
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	if completed := completedOf(readEvents(t, ctx, conn, 3)); completed.Speaker != "" || !completed.SpeakerChecked {
		t.Errorf("休眠后清掉：手动唤醒后的这句照常比对（不认识）：%+v", completed)
	}
	embedder.current.Store(owner)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	if completed := completedOf(readEvents(t, ctx, conn, 3)); completed.Speaker != "主人" {
		t.Errorf("醒着时第一次认出主人：%+v", completed)
	}
	embedder.current.Store(stranger)
	sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
	if completed := completedOf(readEvents(t, ctx, conn, 3)); completed.Speaker != "主人" {
		t.Errorf("认出之后这次醒着都算他：%+v", completed)
	}
	if calls := embedder.calls.Load(); calls != 5 {
		t.Errorf("手动唤醒后比对到认出、确实像他为止（两次），之后不再比对：一共算了 %d 次，应为 5", calls)
	}
}

func TestWakeThresholdFallsBackToThreshold(t *testing.T) {
	for _, c := range []struct{ wake, want float64 }{{0, 0.5}, {0.2, 0.2}, {0.7, 0.5}} {
		if got := (&SpeakerCheck{Threshold: 0.5, WakeThreshold: c.wake}).wakeThreshold(); got != c.want {
			t.Errorf("WakeThreshold %.1f → %.1f，应为 %.1f", c.wake, got, c.want)
		}
	}
}

// transcriptionUpdate 是转写会话的第一条消息。
func transcriptionUpdate(turn realtimeproto.TurnDetection, wakeWord bool) realtimeproto.SessionUpdate {
	return realtimeproto.SessionUpdate{Kind: realtimeproto.SessionTranscription, TurnDetection: &turn, WakeWord: wakeWord,
		InputFormat: realtimeproto.TranscriptionFormat}
}

// startSession 发出转写会话的第一条 session.update，并要求它被接受：先收到确认（session.updated，带着接受的设置），
// 之后才有别的事件。
func startSession(t *testing.T, ctx context.Context, conn *websocket.Conn, turn realtimeproto.TurnDetection, wakeWord bool) {
	t.Helper()
	if err := writeClientEvent(ctx, conn, transcriptionUpdate(turn, wakeWord)); err != nil {
		t.Fatal(err)
	}
	events := readEvents(t, ctx, conn, 1)
	updated, ok := events[0].(realtimeproto.SessionUpdated)
	if !ok {
		t.Fatalf("接受设置后第一个事件应是 session.updated：%v", events)
	}
	if accepted := updated.Session; accepted.Kind != realtimeproto.SessionTranscription || accepted.TurnDetection == nil ||
		!reflect.DeepEqual(*accepted.TurnDetection, turn) || accepted.WakeWord != wakeWord || accepted.InputFormat != realtimeproto.TranscriptionFormat {
		t.Errorf("session.updated 应带着接受的设置：%+v", accepted)
	}
}

// audioChunk 是一块 16 kHz 的音频。
func audioChunk(pcm []byte) realtimeproto.InputAudioBufferAppend {
	return realtimeproto.InputAudioBufferAppend{Audio: realtimeproto.PCMAudio{Format: realtimeproto.TranscriptionFormat, Data: pcm}}
}

// writeClientEvent 把一个客户端事件编码后发出去。
func writeClientEvent(ctx context.Context, conn *websocket.Conn, event realtimeproto.ClientEvent) error {
	data, err := realtimeproto.EncodeClientEvent(event)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, data)
}

// transcriptionURL 是测试用的转写服务（httptest）上转写会话的地址。
func transcriptionURL(t *testing.T, base string) string {
	t.Helper()
	address, err := realtimeproto.TranscriptionURL(base)
	if err != nil {
		t.Fatal(err)
	}
	return address
}

type failingTranscriber struct{}

func (failingTranscriber) Transcribe(context.Context, realtimeproto.PCMAudio) (Transcript, error) {
	return Transcript{}, errors.New("模型出错")
}

// 识别失败：发带编号的 transcription.failed（和 speech_stopped 的编号一致），服务端据此结束等这句的回答。
func TestRealtimeTranscriptionFailureNamesTheItem(t *testing.T) {
	factory := func(VoiceDetectorConfig) (VoiceDetector, error) {
		return &energyDetector{silenceSamples: 300 * 16}, nil
	}
	conn, ctx := dialRealtime(t, factory, failingTranscriber{}, nil)
	startSession(t, ctx, conn, realtimeproto.TurnDetection{Type: "server_vad", SilenceDurationMs: 300}, false)
	for _, part := range []struct {
		ms   int
		loud bool
	}{{200, false}, {500, true}, {400, false}} {
		for sent := 0; sent < part.ms; sent += 20 {
			if err := writeClientEvent(ctx, conn, audioChunk(pcmChunk(20, part.loud))); err != nil {
				t.Fatal(err)
			}
		}
	}
	var events []realtimeproto.ServerEvent
	for len(events) < 3 {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("已收到 %v，读取出错 %v", events, err)
		}
		event, err := realtimeproto.DecodeServerEvent(data)
		if err != nil || event == nil {
			t.Fatalf("解析 %s: %v", data, err)
		}
		events = append(events, event)
	}
	stopped, ok1 := events[1].(realtimeproto.InputAudioBufferSpeechStopped)
	failed, ok2 := events[2].(realtimeproto.InputAudioTranscriptionFailed)
	if !ok1 || !ok2 || failed.ItemID != stopped.ItemID || failed.Code != realtimeproto.CodeTranscriptionFailed {
		t.Errorf("识别失败应发带编号的 transcription.failed：%#v", events)
	}
}

// 开着唤醒门的转写会话在 session.updated 里报出关键词文件里的唤醒词（服务端转给终端）；没开唤醒门时不报。
func TestSessionUpdatedCarriesWakePhrases(t *testing.T) {
	for _, wakeWord := range []bool{true, false} {
		server := httptest.NewServer(NewHandler(Dependencies{Transcriber: &fixedTranscriber{text: "你好"},
			NewVoiceDetector: func(VoiceDetectorConfig) (VoiceDetector, error) {
				return &energyDetector{silenceSamples: 300 * 16}, nil
			},
			NewKeywordSpotter: func() (KeywordSpotter, error) { return &fakeSpotter{}, nil },
			WakePhrases:       []string{"哈罗哈罗"},
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil))}))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, _, err := websocket.Dial(ctx, transcriptionURL(t, server.URL), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeClientEvent(ctx, conn, transcriptionUpdate(realtimeproto.TurnDetection{Type: "server_vad"}, wakeWord)); err != nil {
			t.Fatal(err)
		}
		updated, ok := readEvents(t, ctx, conn, 1)[0].(realtimeproto.SessionUpdated)
		if !ok {
			t.Fatal("第一个事件应是 session.updated")
		}
		want := []string(nil)
		if wakeWord {
			want = []string{"哈罗哈罗"}
		}
		if !reflect.DeepEqual(updated.Session.WakePhrases, want) {
			t.Errorf("唤醒门 %v：session.updated 的唤醒词 = %q，应为 %q", wakeWord, updated.Session.WakePhrases, want)
		}
		conn.CloseNow()
		cancel()
		server.Close()
	}
}

// 这次醒着期间有没有一句确实像他：只报给服务端（确认危险的操作时才看），不改算谁说的。唤醒词也算一句；睡着清掉；像另一个人的不算。
func TestSureOfTheSpeaker(t *testing.T) {
	owner, wife := []float32{1, 0, 0}, []float32{0, 1, 0}
	near := func(x, y float32) []float32 { return []float32{x, y, float32(math.Sqrt(float64(1 - x*x - y*y)))} }
	both := []voiceprint.Voiceprint{{Name: "主人", Embeddings: [][]float32{owner}}, {Name: "太太", Embeddings: [][]float32{wife}}}
	only := both[:1]
	for name, test := range map[string]struct {
		registered []voiceprint.Voiceprint
		wake       []float32
		said       [][]float32
		want       []bool
	}{
		"唤醒词就很像":         {both, near(0.6, 0.1), [][]float32{near(0.1, 0.1)}, []bool{true}},
		"说到第二句才像":        {both, near(0.25, 0.2), [][]float32{near(0.3, 0.25), near(0.55, 0.5), near(0.1, 0)}, []bool{false, true, true}},
		"没到门槛，比第二像的人高得多": {both, near(0.25, 0.2), [][]float32{near(0.4, 0.2)}, []bool{true}},
		"分数太低的，差距再大也不算":  {both, near(0.25, 0.2), [][]float32{near(0.22, 0.05), near(0.34, 0), near(0.36, 0.05)}, []bool{false, false, true}},
		"叫醒那一声不看差距":      {both, near(0.4, 0.05), [][]float32{near(0.1, 0.1)}, []bool{false}},
		"像的是另一个人":        {both, near(0.25, 0.2), [][]float32{near(0.2, 0.7)}, []bool{false}},
		"只登记了一个人，没有第二可比": {only, near(0.3, 0), [][]float32{near(0.45, 0), near(0.5, 0)}, []bool{false, true}},
	} {
		t.Run(name, func(t *testing.T) {
			embedder := &switchableEmbedder{}
			speakers := &SpeakerCheck{Embedder: embedder, Threshold: 0.5, WakeThreshold: 0.2, SureThreshold: 0.5, SureMargin: 0.15, SureMarginFloor: 0.35, Voiceprints: test.registered}
			conn, ctx := dialWakeSessionWith(t, &fixedTranscriber{text: "好的"}, &fakeSpotter{}, speakers)
			embedder.current.Store(test.wake)
			sendKeyword(t, ctx, conn)
			readEvents(t, ctx, conn, 1)
			for i, said := range test.said {
				embedder.current.Store(said)
				sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
				events := readEvents(t, ctx, conn, 3)
				completed, ok := events[2].(realtimeproto.InputAudioTranscriptionCompleted)
				if !ok || completed.Speaker != "主人" || completed.SpeakerSure != test.want[i] {
					t.Errorf("第 %d 句：%+v，应是 %v", i+1, completed, test.want[i])
				}
			}
			if err := wsjson.Write(ctx, conn, map[string]string{"type": "haro.wake_word.sleep"}); err != nil {
				t.Fatal(err)
			}
			readEvents(t, ctx, conn, 1)
			embedder.current.Store(near(0.25, 0.2))
			sendKeyword(t, ctx, conn)
			sendPattern(t, ctx, conn, [2]int{500, 1}, [2]int{400, 0})
			events := readEvents(t, ctx, conn, 4)
			if completed, ok := events[3].(realtimeproto.InputAudioTranscriptionCompleted); !ok || len(test.registered) > 1 && completed.SpeakerSure {
				t.Errorf("睡过以后重新看：%+v", events)
			}
		})
	}
}
