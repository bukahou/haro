package assistant_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/assistant"
	"github.com/bukahou/haro/internal/realtimeproto"
)

type scriptedBrain struct {
	log    *timeline
	events chan realtimeproto.ServerEvent
}

func (b *scriptedBrain) Send(_ context.Context, event realtimeproto.ClientEvent) error {
	switch event.(type) {
	case realtimeproto.InputAudioBufferAppend:
		return nil
	case realtimeproto.ResponseCancel:
		b.log.add(event.Type())
		b.events <- realtimeproto.ResponseDone{Status: realtimeproto.StatusCancelled}
		return nil
	}
	b.log.add(event.Type())
	return nil
}
func (b *scriptedBrain) Events() <-chan realtimeproto.ServerEvent { return b.events }

func awakeAssistant(t *testing.T, idle, longest time.Duration) (*scriptedBrain, *assistant.Assistant) {
	log := &timeline{}
	brain := &scriptedBrain{log: log, events: make(chan realtimeproto.ServerEvent, 16)}
	interrupts := true
	haro := assistant.NewAssistant(assistant.Dependencies{Manual: waitingManual{}, Microphone: loudMicrophone{},
		Speaker: &recordingSpeaker{}, Brain: brain},
		assistant.Options{TurnDetection: realtimeproto.TurnDetection{Type: "server_vad", InterruptResponse: &interrupts}, BargeIn: true,
			EchoGuard: echoGuard, NoticeTone: pcm("[叮咚]"), WakeWord: assistant.WakeWordOptions{IdleTimeout: idle},
			Timing: assistant.Timing{LongestUtterance: longest}},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = haro.Run(ctx) }()
	return brain, haro
}

// 只有「开始说话」、一直没有「说完」：过了最长一句话的时间就请求休眠，不会一直醒着。
func TestSpeechWithoutEndStillGoesToSleep(t *testing.T) {
	brain, _ := awakeAssistant(t, time.Minute, 100*time.Millisecond)
	brain.events <- realtimeproto.HaroWakeWordDetected{Keyword: "哈罗哈罗"}
	brain.events <- realtimeproto.InputAudioBufferSpeechStarted{ItemID: "item_1"}
	time.Sleep(500 * time.Millisecond)
	if entries := brain.log.snapshot(); indexOf(entries, "haro.wake_word.sleep", 1) < 0 {
		t.Errorf("还没请求休眠：%v", entries)
	}
}

// 回答时来了一条提示（调查查完了），接着主人开口打断：他正说着，提示音等他说完、答完再响。
func TestNoticeDuringBargeInWaits(t *testing.T) {
	brain, _ := awakeAssistant(t, time.Minute, time.Minute)
	for _, event := range []realtimeproto.ServerEvent{
		realtimeproto.HaroWakeWordDetected{Keyword: "哈罗哈罗"},
		realtimeproto.InputAudioBufferSpeechStarted{ItemID: "item_1"},
		realtimeproto.InputAudioBufferSpeechStopped{ItemID: "item_1"},
		realtimeproto.ResponseOutputAudioDelta{Audio: pcm("回答。")},
		researchDone,
		realtimeproto.InputAudioBufferSpeechStarted{ItemID: "item_2"}, // 主人开口打断，还在说
	} {
		brain.events <- event
	}
	time.Sleep(300 * time.Millisecond)
	entries := brain.log.snapshot()
	cancel := indexOf(entries, "response.cancel", 1)
	if cancel < 0 {
		t.Fatalf("没有打断：%v", entries)
	}
	if indexOf(entries[cancel:], "haro.playback.started", 1) >= 0 {
		t.Errorf("主人正说着就播了提示音：%v", entries)
	}
	brain.events <- realtimeproto.InputAudioBufferSpeechStopped{ItemID: "item_2"}
	brain.events <- realtimeproto.ResponseDone{Status: realtimeproto.StatusCompleted}
	time.Sleep(300 * time.Millisecond)
	entries = brain.log.snapshot() // 答这一句时一次，响提示音时一次
	if indexOf(entries[cancel:], "haro.playback.started", 2) < 0 {
		t.Errorf("答完以后应响留着的提示音：%v", entries)
	}
}
