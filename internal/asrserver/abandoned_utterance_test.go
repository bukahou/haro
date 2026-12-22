package asrserver

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// sileroLike 和 Silero 一样：连续说话满 250 ms 才报「在说话」，语音段的开头仍是真正开口的地方。
type sileroLike struct{ energyDetector }

func (d *sileroLike) IsSpeech() bool { return d.inSpeech && d.position-d.start-d.silent >= 250*16 }

// sessionWithSlowDetector 开一个用 sileroLike 的唤醒会话。
func sessionWithSlowDetector(t *testing.T, transcriber Transcriber, logger *slog.Logger, logText bool) (*websocket.Conn, context.Context) {
	server := httptest.NewServer(NewHandler(Dependencies{Transcriber: transcriber,
		NewVoiceDetector: func(VoiceDetectorConfig) (VoiceDetector, error) {
			return &sileroLike{energyDetector{silenceSamples: 300 * 16}}, nil
		},
		NewKeywordSpotter: func() (KeywordSpotter, error) { return &fakeSpotter{}, nil },
		Logger:            logger, LogText: logText}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, transcriptionURL(t, server.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	startSession(t, ctx, conn, realtimeproto.TurnDetection{Type: "server_vad", SilenceDurationMs: 300, PrefixPaddingMs: 300}, true)
	return conn, ctx
}

// collectUntilState 收到现在为止的事件（用一次手动唤醒的回复当结尾，说明前面的音频都处理完了）。
func collectUntilState(t *testing.T, ctx context.Context, conn *websocket.Conn) []realtimeproto.ServerEvent {
	t.Helper()
	_ = wsjson.Write(ctx, conn, map[string]string{"type": "haro.wake_word.wake"})
	var events []realtimeproto.ServerEvent
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		event, _ := realtimeproto.DecodeServerEvent(data)
		if _, ok := event.(realtimeproto.HaroWakeWordState); ok {
			return events
		}
		events = append(events, event)
	}
}

// utterancesOf 数开始说话、说完、有结果各几次。
func utterancesOf(events []realtimeproto.ServerEvent) (started, stopped, completed int) {
	for _, event := range events {
		switch event.(type) {
		case realtimeproto.InputAudioBufferSpeechStarted:
			started++
		case realtimeproto.InputAudioBufferSpeechStopped:
			stopped++
		case realtimeproto.InputAudioTranscriptionCompleted:
			completed++
		}
	}
	return started, stopped, completed
}

// 报过「开始说话」的一定有「说完」和结果，不然对话窗口再也不到期：haro 刚说完主人接了短短一声（剪掉回声后太短、被丢掉）；
// 主人正说着时终端开始播提示音；说到一半请求休眠。之后再说一句照常识别。
func TestEveryStartedUtteranceEnds(t *testing.T) {
	send := func(t *testing.T, ctx context.Context, conn *websocket.Conn, event string) {
		t.Helper()
		if err := wsjson.Write(ctx, conn, map[string]string{"type": event}); err != nil {
			t.Fatal(err)
		}
	}
	for name, speak := range map[string]func(t *testing.T, ctx context.Context, conn *websocket.Conn){
		"刚播完接一声": func(t *testing.T, ctx context.Context, conn *websocket.Conn) {
			send(t, ctx, conn, "haro.playback.started")
			sendPattern(t, ctx, conn, [2]int{600, 0}, [2]int{160, 1}) // 开口比「播完了」早一点
			send(t, ctx, conn, "haro.playback.stopped")
			sendPattern(t, ctx, conn, [2]int{200, 1}, [2]int{3000, 0})
		},
		"说着话时播提示音": func(t *testing.T, ctx context.Context, conn *websocket.Conn) {
			sendPattern(t, ctx, conn, [2]int{400, 1})
			send(t, ctx, conn, "haro.playback.started")
			sendPattern(t, ctx, conn, [2]int{300, 1}, [2]int{600, 0})
			send(t, ctx, conn, "haro.playback.stopped")
			sendPattern(t, ctx, conn, [2]int{1000, 0})
		},
		"说到一半休眠": func(t *testing.T, ctx context.Context, conn *websocket.Conn) {
			sendPattern(t, ctx, conn, [2]int{400, 1})
			send(t, ctx, conn, "haro.wake_word.sleep")
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn, ctx := sessionWithSlowDetector(t, &fixedTranscriber{text: "嗯"}, slog.New(slog.DiscardHandler), false)
			collectUntilState(t, ctx, conn)
			speak(t, ctx, conn)
			if name == "说到一半休眠" {
				events := readEvents(t, ctx, conn, 4)
				if started, stopped, completed := utterancesOf(events); started != 1 || stopped != 1 || completed != 1 {
					t.Errorf("开始说话 %d、说完 %d、结果 %d：%v", started, stopped, completed, events)
				}
				return
			}
			if started, stopped, completed := utterancesOf(collectUntilState(t, ctx, conn)); started != 1 || stopped != 1 || completed != 1 {
				t.Errorf("开始说话 %d、说完 %d、结果 %d", started, stopped, completed)
			}
			sendPattern(t, ctx, conn, [2]int{1000, 0}, [2]int{800, 1}, [2]int{600, 0})
			if started, stopped, completed := utterancesOf(collectUntilState(t, ctx, conn)); started != 1 || stopped != 1 || completed != 1 {
				t.Errorf("之后再说一句：开始说话 %d、说完 %d、结果 %d", started, stopped, completed)
			}
		})
	}
}

// lockedLog 收日志（会话在别的 goroutine 里写）。
type lockedLog struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// 识别出来的话平时不写进日志（别的账号、访客的也从这里过），只写有多少字；打开了才写。
func TestTranscriptsStayOutOfLogs(t *testing.T) {
	const said = "妈妈的体检结果"
	for _, logText := range []bool{false, true} {
		var log lockedLog
		conn, ctx := sessionWithSlowDetector(t, &fixedTranscriber{text: said}, slog.New(slog.NewTextHandler(&log, nil)), logText)
		collectUntilState(t, ctx, conn)
		sendPattern(t, ctx, conn, [2]int{800, 1}, [2]int{600, 0})
		collectUntilState(t, ctx, conn)
		conn.CloseNow()
		if !strings.Contains(log.String(), "识别完成") || strings.Contains(log.String(), said) != logText {
			t.Errorf("LogText=%v：%s", logText, log.String())
		}
	}
}
