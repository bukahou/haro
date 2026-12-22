package e2e

import (
	"context"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/assistant"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/speech"
)

// 答不成的整条路径：真的终端主循环接真的服务端会话，只把合成或模型换成坏的。叫醒、说一句，主人一定听得到点什么。

const (
	failureTone = "[出错了]"
	sleepTone   = "[我去睡觉了]"
)

// modelFunc 是用一个函数当模型。
type modelFunc func(ctx context.Context, yield func(brain.ReplyDelta, error) bool)

func (f modelFunc) StreamReply(ctx context.Context, _ brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) { f(ctx, yield) }
}

// startTerminal 起一台终端接一个会话：叫醒后说一句「我旁边有什么」（wakeStream 自己报），返回音箱和识别流。
func startTerminal(t *testing.T, model brain.ChatModel, synthesizer brain.SpeechSynthesizer, bargeIn bool) (*recordingSpeaker, *wakeStream) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stream := &wakeStream{events: make(chan realtimeproto.ServerEvent, 8)}
	session := brain.NewSession(brain.Components{Streaming: &wakeStreaming{stream: stream}, Front: brain.Agent{Model: model}, Synthesizer: synthesizer,
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }}, brain.Options{MaxHistoryTurn: 6}, logger)
	speaker := &recordingSpeaker{}
	haro := assistant.NewAssistant(assistant.Dependencies{Manual: noKeyboard{}, Microphone: loudMicrophone{}, Speaker: speaker, Brain: session},
		assistant.Options{TurnDetection: realtimeproto.TurnDetection{Type: "server_vad"}, EchoGuard: 10 * time.Millisecond, BargeIn: bargeIn,
			FailureTone: pcm(failureTone),
			WakeWord:    assistant.WakeWordOptions{IdleTimeout: 150 * time.Millisecond, SleepTone: pcm(sleepTone)}}, logger)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = haro.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-stopped; _ = session.Close() })
	return speaker, stream
}

// 合成坏了（连不上、报错、连得上却不回答）：念不出话，终端用本机的提示音告诉主人；模型是好是坏都一样。
func TestTerminalSoundsWhenSynthesisIsBroken(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "模型没加载", http.StatusInternalServerError)
	}))
	defer failing.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	refusing := modelFunc(func(_ context.Context, yield func(brain.ReplyDelta, error) bool) {
		yield(brain.ReplyDelta{}, brain.ErrRequestRejected)
	})
	for name, c := range map[string]struct {
		url   string
		model brain.ChatModel
	}{"连不上": {gone.URL, stubModel{}}, "报错": {failing.URL, stubModel{}}, "不回答": {silent.URL, stubModel{}}, "模型也坏了": {gone.URL, refusing}} {
		t.Run(name, func(t *testing.T) {
			synthesizer := speech.NewGuardedSynthesizer(speech.NewPiperHTTPSynthesizer(c.url, 30*time.Second, &http.Client{}),
				speech.GuardTiming{FirstAudio: 200 * time.Millisecond, FirstPause: time.Minute, LongestPause: time.Minute}, slog.New(slog.DiscardHandler))
			speaker, _ := startTerminal(t, c.model, synthesizer, false)
			waitForPlayed(t, speaker, failureTone+sleepTone, time.Now().Add(3*time.Second), "合成坏了应响一声，之后照常休眠")
		})
	}
}

// 模型不收请求、合成是好的：念一句固定的话，不再响提示音。
func TestTerminalSpeaksWhenTheModelFails(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	model := modelFunc(func(_ context.Context, yield func(brain.ReplyDelta, error) bool) {
		yield(brain.ReplyDelta{}, fmt.Errorf("%w: 400", brain.ErrRequestRejected))
	})
	speaker, _ := startTerminal(t, model, echoSynthesizer{}, false)
	waitForPlayed(t, speaker, phrases.Say("zh", brain.PhraseModelRefused, nil)+sleepTone, time.Now().Add(3*time.Second), "应念出不收请求的那句")
}

// 主人自己打断的不算出错：不响。
func TestTerminalStaysQuietWhenInterrupted(t *testing.T) {
	model := modelFunc(func(ctx context.Context, yield func(brain.ReplyDelta, error) bool) {
		yield(brain.ReplyDelta{Text: "从前有座山。山里有座庙。"}, nil)
		<-ctx.Done()
		yield(brain.ReplyDelta{}, ctx.Err())
	})
	speaker, stream := startTerminal(t, model, echoSynthesizer{}, true)
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(speaker.played(), "从前有座山。") {
		if time.Now().After(deadline) {
			t.Fatal("没开始回答")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stream.events <- realtimeproto.HaroWakeWordDetected{Keyword: "哈罗哈罗", AudioMs: 900} // 喊唤醒词打断
	time.Sleep(300 * time.Millisecond)
	if played := speaker.played(); strings.Contains(played, failureTone) {
		t.Errorf("打断不该响出错的提示音：%q", played)
	}
}
