package speech

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// slowly 是过了 wait 才出声的合成。
func slowly(wait time.Duration) func(context.Context, func(realtimeproto.PCMAudio, error) bool) {
	return func(ctx context.Context, yield func(realtimeproto.PCMAudio, error) bool) {
		select {
		case <-ctx.Done():
			yield(realtimeproto.PCMAudio{}, ctx.Err())
		case <-time.After(wait):
			speaks(ctx, yield)
		}
	}
}

// waitFor 量一句等了多久。
func waitFor(synthesizer brain.SpeechSynthesizer) (time.Duration, error) {
	started := time.Now()
	_, err := synthesize(synthesizer, "你好。")
	return time.Since(started), err
}

// 连得上却一直不回答：只有头两句要等到期限，之后歇着、马上报错；歇够了只有去试的那一句要等，歇的时间越来越长、到顶为止。
// 好了以后去试的那句就念出来，下一次再坏从头数。
func TestSilentSynthesisIsNotWaitedForEveryTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &scriptedSynth{play: hangs}
		guarded := guard(inner, DefaultGuardTiming)
		for sentence := range 2 {
			if err := guarded.Unavailable(); err != nil {
				t.Fatalf("第 %d 句之前还不该歇：%v", sentence+1, err)
			}
			if waited, err := waitFor(guarded); !errors.Is(err, errNoFirstAudio) || waited != 10*time.Second {
				t.Errorf("第 %d 句等到期限为止：%v %v", sentence+1, waited, err)
			}
		}
		for _, pause := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second, 30 * time.Second} {
			calls := inner.calls.Load()
			for range 5 { // 歇着的时候一句都不等
				if guarded.Unavailable() == nil {
					t.Error("歇着的时候应能提前知道合成不了（不用再去问模型）")
				}
				if waited, err := waitFor(guarded); err == nil || waited != 0 {
					t.Errorf("歇着的时候应马上报错：等了 %v，%v", waited, err)
				}
				time.Sleep(pause/5 - time.Millisecond)
			}
			if got := inner.calls.Load(); got != calls {
				t.Errorf("歇着的时候去合成了 %d 次", got-calls)
			}
			time.Sleep(5 * time.Millisecond)
			if err := guarded.Unavailable(); err != nil {
				t.Errorf("歇了 %v，该再试了：%v", pause, err)
			}
			if _, err := waitFor(guarded); !errors.Is(err, errNoFirstAudio) {
				t.Errorf("应真的去试一次：%v", err)
			}
		}
		time.Sleep(30 * time.Second)
		inner.play = speaks
		if _, err := waitFor(guarded); err != nil || guarded.Unavailable() != nil {
			t.Errorf("好了应马上恢复：%v %v", err, guarded.Unavailable())
		}
		inner.play = hangs
		if _, err := waitFor(guarded); err == nil || guarded.Unavailable() != nil {
			t.Errorf("恢复以后从头数，一次没等到不歇：%v %v", err, guarded.Unavailable())
		}
	})
}

// 慢了一句（等到期限也没出声）、别的都好：不歇，下一句照常。
func TestOneSlowSentenceDoesNotPauseTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &scriptedSynth{play: hangs}
		guarded := guard(inner, DefaultGuardTiming)
		for range 3 {
			inner.play = hangs
			if _, err := waitFor(guarded); !errors.Is(err, errNoFirstAudio) {
				t.Fatalf("慢的那句应报没等到：%v", err)
			}
			inner.play = slowly(1500 * time.Millisecond)
			if _, err := waitFor(guarded); err != nil {
				t.Errorf("下一句应照常念：%v", err)
			}
		}
	})
}

// 一次只算一句的合成服务（首段 1 秒、整句 2.4 秒），几台终端同时要、后面的排队：都等得到，谁的回答都不断。
func TestQueuedSentencesAreAllSpoken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		one := make(chan struct{}, 1)
		inner := &scriptedSynth{play: func(ctx context.Context, yield func(realtimeproto.PCMAudio, error) bool) {
			select {
			case one <- struct{}{}:
				defer func() { <-one }()
			case <-ctx.Done():
				yield(realtimeproto.PCMAudio{}, ctx.Err())
				return
			}
			slowly(time.Second)(ctx, yield)
			time.Sleep(1400 * time.Millisecond)
		}}
		guarded := guard(inner, DefaultGuardTiming)
		var sessions sync.WaitGroup
		for session := range 4 {
			sessions.Go(func() {
				for sentence := range 3 {
					if _, err := waitFor(guarded); err != nil {
						t.Errorf("会话 %d 的回答断在第 %d 句：%v", session+1, sentence+1, err)
						return
					}
				}
			})
		}
		sessions.Wait()
	})
}

// paused 是正歇着的合成（连着两次没等到）。
func paused(t *testing.T, inner *scriptedSynth) *GuardedSynthesizer {
	t.Helper()
	inner.play = hangs
	guarded := guard(inner, DefaultGuardTiming)
	for range missesBeforePause {
		_, _ = waitFor(guarded)
	}
	if guarded.Unavailable() == nil {
		t.Fatal("应歇着")
	}
	return guarded
}

// 歇着时到点的提醒照样真的去合成：成了就念出来、大家都恢复；没成，等到期限为止，不影响还要歇多久。
func TestInsistentSentenceIsAlwaysTried(t *testing.T) {
	remind := func(ctx context.Context, guarded *GuardedSynthesizer) (err error) {
		for _, failure := range guarded.Synthesize(ctx, brain.Utterance{Text: "该吃药了。", Insistent: true}) {
			err = failure
		}
		return err
	}
	synctest.Test(t, func(t *testing.T) {
		inner := &scriptedSynth{}
		guarded := paused(t, inner)
		calls := inner.calls.Load()
		inner.play = speaks
		if err := remind(t.Context(), guarded); err != nil || inner.calls.Load() != calls+1 {
			t.Errorf("歇着也应去合成：%v，合成了 %d 次", err, inner.calls.Load()-calls)
		}
		if _, err := waitFor(guarded); err != nil {
			t.Errorf("有一句成了，应马上恢复：%v", err)
		}

		guarded = paused(t, inner)
		for range 2 {
			if err := remind(t.Context(), guarded); !errors.Is(err, errNoFirstAudio) {
				t.Errorf("真的合成不了才报错：%v", err)
			}
		}
	})
}

// 歇着时，之前就开始的那句出了声：马上恢复，不等它念完。
func TestAnySentenceHeardEndsThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &scriptedSynth{play: hangs}
		guarded := guard(inner, DefaultGuardTiming)
		go func() { _, _ = waitFor(guarded) }()
		time.Sleep(3 * time.Second)
		go func() { _, _ = waitFor(guarded) }()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		inner.play = func(ctx context.Context, yield func(realtimeproto.PCMAudio, error) bool) {
			slowly(8*time.Second)(ctx, yield) // 第 14 秒出声
			time.Sleep(10 * time.Second)
		}
		go func() { _, _ = waitFor(guarded) }()
		time.Sleep(7500 * time.Millisecond) // 第 13.5 秒：前两句在第 10、13 秒没等到
		if guarded.Unavailable() == nil {
			t.Error("连着两句没等到，应歇着")
		}
		time.Sleep(time.Second)
		if err := guarded.Unavailable(); err != nil {
			t.Errorf("有一句出了声，应马上恢复：%v", err)
		}
		time.Sleep(time.Minute)
	})
}

// 歇够了、有一句正在试、还不知道通没通：别的会话先不去问模型（多半念不出来，还照样花钱）；试的那句成了就都能用。
func TestOthersHoldWhileOneIsTrying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &scriptedSynth{}
		guarded := paused(t, inner)
		time.Sleep(5 * time.Second)
		if err := guarded.Unavailable(); err != nil {
			t.Fatalf("该再试了：%v", err)
		}
		inner.play = slowly(2 * time.Second)
		go func() { _, _ = waitFor(guarded) }()
		time.Sleep(time.Second)
		if err := guarded.Unavailable(); !errors.Is(err, errSynthesisTrying) {
			t.Errorf("正在试、还没有结果：%v", err)
		}
		time.Sleep(2 * time.Second)
		if err := guarded.Unavailable(); err != nil {
			t.Errorf("试成了：%v", err)
		}
	})
}

// 只有白等了一场才歇：连不上、服务报错都是马上就知道的，下一句照样去试（服务一好就好）；主人打断也不算。
func TestWhatPausesSynthesis(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "模型没加载", http.StatusServiceUnavailable)
	}))
	defer failing.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer silent.Close()
	for name, c := range map[string]struct {
		url    string
		pauses bool
	}{"连不上": {refused.URL, false}, "服务报错": {failing.URL, false}, "不回答": {silent.URL, true}} {
		for _, backend := range synthesisBackends {
			guarded := guard(backend.build(c.url, time.Minute, http.DefaultClient), GuardTiming{FirstAudio: 100 * time.Millisecond, FirstPause: time.Minute, LongestPause: time.Minute})
			for range missesBeforePause {
				if _, err := synthesize(guarded, "你好。"); err == nil {
					t.Errorf("%s（%s）：应报错", name, backend.name)
				}
			}
			if paused := guarded.Unavailable() != nil; paused != c.pauses {
				t.Errorf("%s（%s）：歇不歇应为 %v", name, backend.name, c.pauses)
			}
		}
	}
	// 主人打断（还没等到声音）
	guarded := guard(&scriptedSynth{play: hangs}, DefaultGuardTiming)
	for range missesBeforePause {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		for _, err := range guarded.Synthesize(ctx, brain.Utterance{Text: "你好。"}) {
			if errors.Is(err, errNoFirstAudio) {
				t.Errorf("打断不是没等到声音：%v", err)
			}
		}
		cancel()
	}
	if err := guarded.Unavailable(); err != nil {
		t.Errorf("打断不该让合成歇着：%v", err)
	}
}

// 去试的那一句被主人打断：不知道通没通，下一句接着试，不多歇一轮。
func TestInterruptedProbeLeavesTheNextOneToTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &scriptedSynth{}
		guarded := paused(t, inner)
		time.Sleep(5 * time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		for range guarded.Synthesize(ctx, brain.Utterance{Text: "你好。"}) {
			continue
		}
		if err := guarded.Unavailable(); err != nil {
			t.Errorf("应接着试：%v", err)
		}
		inner.play = speaks
		if _, err := waitFor(guarded); err != nil {
			t.Errorf("应接着试：%v", err)
		}
	})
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
	guarded := guard(inner, GuardTiming{FirstAudio: 40 * time.Millisecond, FirstPause: time.Minute, LongestPause: time.Minute})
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
