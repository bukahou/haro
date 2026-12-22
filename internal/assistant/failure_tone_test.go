package assistant

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// captureSink 记下放出来的全部声音。
type captureSink struct{ audio bytes.Buffer }

func (s *captureSink) OpenStream(context.Context, realtimeproto.AudioFormat) (AudioStream, error) {
	return s, nil
}
func (s *captureSink) Write(pcm []byte) error { s.audio.Write(pcm); return nil }
func (s *captureSink) Drain() error           { return nil }
func (s *captureSink) Abort() error           { return nil }
func (s *captureSink) Played() time.Duration  { return 0 }

// 服务端说这一轮没答成（failed）：响一声「出错了」，已经说出来的先播完；没听到字、不认识的人、取消了、说完了的都不响。
// 新旧服务端报的都是 failed，原因写什么都一样（以后加的原因也认）；断线由看守提示。服务端自己开口没说成时它另发提醒的提示音，这里不响。
func TestFailedAnswerSoundsAnError(t *testing.T) {
	said := realtimeproto.PCMAudio{Format: chunk.Audio.Format, Data: []byte("从前")}
	for name, c := range map[string]struct {
		done       realtimeproto.ResponseDone
		spoke      bool
		unprompted bool
		want       string
	}{
		"合成坏了":     {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: realtimeproto.ReasonSynthesisFailed}, want: "[出错了]"},
		"旧服务端报的":   {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: realtimeproto.ReasonGenerationFailed}, want: "[出错了]"},
		"没听成":      {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: realtimeproto.ReasonTranscriptionFailed}, want: "[出错了]"},
		"以后加的原因":   {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: "something_new"}, want: "[出错了]"},
		"说了一半":     {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: realtimeproto.ReasonSynthesisFailed}, spoke: true, want: "从前[出错了]"},
		"说完了":      {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusCompleted}, spoke: true, want: "从前"},
		"取消了":      {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusCancelled}},
		"没听到字":     {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusIncomplete, Reason: realtimeproto.ReasonEmptyTranscript}},
		"不认识的人":    {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusIncomplete, Reason: realtimeproto.ReasonUnknownSpeaker}},
		"断线":       {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: realtimeproto.ReasonServerDisconnected}},
		"服务端开口没说成": {done: realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: realtimeproto.ReasonSynthesisFailed}, unprompted: true},
	} {
		t.Run(name, func(t *testing.T) {
			brain, sink := &scriptedBrain{events: make(chan realtimeproto.ServerEvent, 16)}, &captureSink{}
			a := newBargeInAssistant(brain, nil)
			a.deps.Speaker = sink
			a.opts.FailureTone = realtimeproto.PCMAudio{Format: chunk.Audio.Format, Data: []byte("[出错了]")}
			window := &conversationWindow{idle: time.Minute}
			defer window.close()
			window.wake()
			if c.spoke {
				brain.events <- realtimeproto.ResponseOutputAudioDelta{Audio: said}
			}
			brain.events <- c.done
			var event realtimeproto.ServerEvent = realtimeproto.InputAudioBufferSpeechStopped{ItemID: "item_1"}
			if c.unprompted {
				event = realtimeproto.ResponseCreated{Unprompted: realtimeproto.UnpromptedReminder}
			}
			a.handleWakeEvent(context.Background(), window, event)
			if got := sink.audio.String(); got != c.want {
				t.Errorf("放出来的是 %q，应为 %q", got, c.want)
			}
			// 响的时候防回声还开着：播完才告诉服务端放完了
			if types := brain.sentTypes(); types[len(types)-1] != "haro.playback.stopped" {
				t.Errorf("应在最后说放完了：%v", types)
			}
		})
	}
}
