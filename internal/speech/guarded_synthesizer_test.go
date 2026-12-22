package speech

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/realtimeproto"
)

var guardFormat = realtimeproto.AudioFormat{SampleRate: 22050, Channels: 1}

// scriptedSynth 是由测试控制的合成：每次照 play 做；calls 是被调用了几次。
type scriptedSynth struct {
	calls atomic.Int32
	play  func(ctx context.Context, yield func(realtimeproto.PCMAudio, error) bool)
}

func (s *scriptedSynth) Synthesize(ctx context.Context, _ brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		s.calls.Add(1)
		s.play(ctx, yield)
	}
}

func speaks(_ context.Context, yield func(realtimeproto.PCMAudio, error) bool) {
	yield(realtimeproto.PCMAudio{Format: guardFormat, Data: []byte{1, 2}}, nil)
}

func hangs(ctx context.Context, yield func(realtimeproto.PCMAudio, error) bool) {
	<-ctx.Done()
	yield(realtimeproto.PCMAudio{}, ctx.Err())
}

func fails(err error) func(context.Context, func(realtimeproto.PCMAudio, error) bool) {
	return func(_ context.Context, yield func(realtimeproto.PCMAudio, error) bool) {
		yield(realtimeproto.PCMAudio{}, err)
	}
}

func guard(inner brain.SpeechSynthesizer, timing GuardTiming) *GuardedSynthesizer {
	return NewGuardedSynthesizer(inner, timing, slog.New(slog.DiscardHandler))
}

// 连得上却不回答：第一段声音等到短期限为止；之后不再去等、马上报错；过一会儿放一句去试，通了就恢复。
func TestSilentSynthesisIsNotWaitedFor(t *testing.T) {
	inner := &scriptedSynth{play: hangs}
	guarded := guard(inner, GuardTiming{FirstAudio: 50 * time.Millisecond, RetryAfter: 200 * time.Millisecond})
	if err := guarded.Unavailable(); err != nil {
		t.Fatalf("还没出过错：%v", err)
	}
	started := time.Now()
	if _, err := synthesize(guarded, "你好。"); !errors.Is(err, errNoFirstAudio) {
		t.Errorf("应说清是没等到声音：%v", err)
	}
	if waited := time.Since(started); waited > time.Second {
		t.Errorf("等了 %v", waited)
	}
	if err := guarded.Unavailable(); err == nil {
		t.Error("没等到之后应能提前知道合成不了（不用再去问模型）")
	}
	if _, err := synthesize(guarded, "你好。"); err == nil || inner.calls.Load() != 1 {
		t.Errorf("歇着的时候应马上报错、不再去等：%v，请求了 %d 次", err, inner.calls.Load())
	}
	time.Sleep(220 * time.Millisecond)
	inner.play = speaks
	if err := guarded.Unavailable(); err != nil {
		t.Errorf("该再试了：%v", err)
	}
	for range 2 {
		if audio, err := synthesize(guarded, "你好。"); err != nil || len(audio.Data) == 0 {
			t.Errorf("服务好了应自己恢复：%v", err)
		}
	}
}

// 哪些算合成服务用不了（歇一会儿再试）：连不上、服务自己报错；这一句的问题（4xx、空句）、主人打断不算。
func TestWhatPausesSynthesis(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close()
	answering := func(status int) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, strings.Repeat("这不是声音。", 20), status)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	for name, c := range map[string]struct {
		url, text string
		pauses    bool
	}{
		"连不上":  {refused.URL, "你好。", true},
		"服务报错": {answering(503), "你好。", true},
		"这句不收": {answering(400), "你好。", false},
		"空句":   {answering(200), " ", false},
		"不是声音": {answering(200), "你好。", false},
	} {
		for _, backend := range synthesisBackends {
			guarded := guard(backend.build(c.url, time.Second, http.DefaultClient), GuardTiming{FirstAudio: time.Second, RetryAfter: time.Minute})
			if _, err := synthesize(guarded, c.text); err == nil {
				t.Errorf("%s（%s）：应报错", name, backend.name)
			}
			if paused := guarded.Unavailable() != nil; paused != c.pauses {
				t.Errorf("%s（%s）：歇不歇应为 %v", name, backend.name, c.pauses)
			}
		}
	}
	// 主人打断（还没等到声音）
	guarded := guard(&scriptedSynth{play: hangs}, GuardTiming{FirstAudio: time.Minute, RetryAfter: time.Minute})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	for _, err := range guarded.Synthesize(ctx, brain.Utterance{Text: "你好。"}) {
		if errors.Is(err, errNoFirstAudio) {
			t.Errorf("打断不是没等到声音：%v", err)
		}
	}
	if err := guarded.Unavailable(); err != nil {
		t.Errorf("打断不该让合成歇着：%v", err)
	}
}

// 去试的那一句被主人打断：不知道通没通，下一句接着试，不多歇一轮。
func TestInterruptedProbeLeavesTheNextOneToTry(t *testing.T) {
	inner := &scriptedSynth{play: fails(errNoFirstAudio)}
	guarded := guard(inner, GuardTiming{FirstAudio: time.Minute, RetryAfter: 30 * time.Millisecond})
	_, _ = synthesize(guarded, "你好。")
	time.Sleep(40 * time.Millisecond)
	inner.play = hangs
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	for range guarded.Synthesize(ctx, brain.Utterance{Text: "你好。"}) {
		continue
	}
	inner.play = speaks
	if _, err := synthesize(guarded, "你好。"); err != nil {
		t.Errorf("应接着试：%v", err)
	}
}

// 期限只管第一段：开始出声以后，说多久都不受它限制；调用方说到一半不要了也算服务是好的。
func TestFirstAudioDeadlineEndsWithTheFirstAudio(t *testing.T) {
	inner := &scriptedSynth{play: func(ctx context.Context, yield func(realtimeproto.PCMAudio, error) bool) {
		for range 5 {
			if ctx.Err() != nil || !yield(realtimeproto.PCMAudio{Format: guardFormat, Data: []byte{1, 2}}, ctx.Err()) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}}
	guarded := guard(inner, GuardTiming{FirstAudio: 40 * time.Millisecond, RetryAfter: time.Minute})
	if audio, err := synthesize(guarded, "你好。"); err != nil || len(audio.Data) != 10 {
		t.Errorf("整句都应交出来：%v %v", audio.Data, err)
	}
	for range guarded.Synthesize(t.Context(), brain.Utterance{Text: "你好。"}) {
		break
	}
	if err := guarded.Unavailable(); err != nil {
		t.Errorf("服务是好的：%v", err)
	}
}
