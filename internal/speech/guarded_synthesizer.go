package speech

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// GuardTiming 是语音合成「不干等」的几个时长，集中在这里，写明来源。
type GuardTiming struct {
	// FirstAudio：一句话的第一段声音最多等这么久。平常实测 0.5–1.6 秒（GPT-SoVITS 在 Mac M4 上，换参考录音的那句最慢），
	// 服务刚启动、还没预热的第一句 8 秒左右，几台终端同时说话时后面的要排队：都要等得到
	FirstAudio time.Duration
	// FirstPause、LongestPause：连着两次没等到声音以后歇多久，这期间马上报错、不再去等。先短后长（每次翻倍）：慢了一阵的很快就能
	// 恢复，真的坏了的不用每句都等一遍。最长的和连不上模型服务时用同一个值
	FirstPause, LongestPause time.Duration
}

// DefaultGuardTiming 是现在在用的值（来历见 GuardTiming 的各字段）。
var DefaultGuardTiming = GuardTiming{FirstAudio: 10 * time.Second, FirstPause: 5 * time.Second, LongestPause: 30 * time.Second}

// GuardedSynthesizer 给语音合成套上两道防干等的措施：
//   - 第一段声音单独一个期限（整句的期限要连边收边播都算上，很长）；
//   - 连着两次没等到就歇一会儿：歇着的时候马上报错，不让主人每句都等一遍；歇够了接着试，只要有一句出了声就恢复。
//
// 到点的提醒这类不说就错过的（Utterance.Insistent）不看歇没歇，每次都去合成。
// 马上就报错的（连不上、服务报错）不歇：本来就没有干等，歇着反而让它好了以后还要再哑一阵。
// 全进程的会话共用一个：哪个会话没等到，别的也不用再等。
type GuardedSynthesizer struct {
	inner  brain.SpeechSynthesizer
	timing GuardTiming
	pause  synthesisPause
	logger *slog.Logger
}

var (
	_ brain.SpeechSynthesizer  = (*GuardedSynthesizer)(nil)
	_ brain.SynthesisAvailable = (*GuardedSynthesizer)(nil)
)

// NewGuardedSynthesizer 给 inner 套上。
func NewGuardedSynthesizer(inner brain.SpeechSynthesizer, timing GuardTiming, logger *slog.Logger) *GuardedSynthesizer {
	return &GuardedSynthesizer{inner: inner, timing: timing, logger: logger,
		pause: synthesisPause{first: timing.FirstPause, longest: timing.LongestPause}}
}

var (
	errNoFirstAudio    = errors.New("没等到语音合成出声")
	errSynthesisPaused = errors.New("语音合成刚才不回答，还没到再试的时候")
	errSynthesisTrying = errors.New("语音合成刚才不回答，正在再试")
)

// Unavailable 实现 brain.SynthesisAvailable：歇着、歇够了有一句正在试的时候返回原因；没出过错、该再试了都是 nil。
func (g *GuardedSynthesizer) Unavailable() error {
	switch wait, trying := g.pause.remaining(); {
	case wait > 0:
		return fmt.Errorf("%w（%v 后再试）", errSynthesisPaused, wait.Round(time.Second))
	case trying:
		return errSynthesisTrying
	}
	return nil
}

// Synthesize 见类型说明。
func (g *GuardedSynthesizer) Synthesize(ctx context.Context, utterance brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		allowed, trial := g.pause.begin(utterance.Insistent)
		if !allowed {
			yield(realtimeproto.PCMAudio{}, errSynthesisPaused)
			return
		}
		defer g.pause.end(trial)
		var failure error
		spoke := false
		defer func() { g.settle(ctx, spoke, failure) }()

		inner, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		deadline := time.AfterFunc(g.timing.FirstAudio, func() { cancel(fmt.Errorf("%w（等了 %v）", errNoFirstAudio, g.timing.FirstAudio)) })
		defer deadline.Stop()
		for audio, err := range g.inner.Synthesize(inner, utterance) {
			if len(audio.Data) > 0 && !spoke {
				deadline.Stop()
				spoke = true
				g.answered() // 不等整句念完：别的会话马上就能接着说
			}
			if err != nil {
				if cause := context.Cause(inner); errors.Is(cause, errNoFirstAudio) { // 是等到期限取消的：换成真正的原因
					err = cause
				}
				failure = err
			}
			if !yield(audio, err) || err != nil {
				return
			}
		}
	}
}

// settle 按这一句的结果决定歇不歇。主人打断、还没出声的那次不知道通没通：什么都不变，下一句接着试。
func (g *GuardedSynthesizer) settle(callerCtx context.Context, spoke bool, failure error) {
	switch {
	case callerCtx.Err() == nil && waitedInVain(failure):
		if paused := g.pause.missed(); paused > 0 {
			g.logger.Warn("语音合成不回答：先歇一会儿，这期间马上报错、不再去等", "retry_in", paused)
		}
	case spoke || callerCtx.Err() == nil:
		g.answered()
		g.pause.finished()
	}
}

func (g *GuardedSynthesizer) answered() {
	if g.pause.answered() {
		g.logger.Info("语音合成有回应了：不再歇着")
	}
}

// waitedInVain 判断这次是不是白等了一场：没等到第一段声音、整句的期限到了、连接超时。
func waitedInVain(err error) bool {
	var netErr net.Error
	return errors.Is(err, errNoFirstAudio) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}
