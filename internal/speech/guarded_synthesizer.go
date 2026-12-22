package speech

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/failsafe-go/failsafe-go/circuitbreaker"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// GuardTiming 是语音合成「不干等」的两个时长，集中在这里，写明来源。
type GuardTiming struct {
	// FirstAudio：一句话的第一段声音最多等这么久。平常实测 0.5–1.6 秒（GPT-SoVITS 在 Mac M4 上，换参考录音的那句最慢），
	// 留三倍的余量；服务刚启动、还没预热的第一句要 8 秒左右，会超过，歇一会儿再试就好（启动脚本会先预热）
	FirstAudio time.Duration
	// RetryAfter：合成服务用不了以后歇这么久，这期间马上报错、不再去等；之后放一句去试。和连不上模型服务时用同一个值
	RetryAfter time.Duration
}

// DefaultGuardTiming 是现在在用的值（来历见 GuardTiming 的各字段）。
var DefaultGuardTiming = GuardTiming{FirstAudio: 5 * time.Second, RetryAfter: 30 * time.Second}

// GuardedSynthesizer 给语音合成套上两道防干等的措施（和模型那边的熔断同一个做法，failsafe-go 的熔断器）：
//   - 第一段声音单独一个短期限（整句的期限要连边收边播都算上，很长）；
//   - 合成服务用不了一次就歇一会儿：歇着的时候马上报错，不让主人每句都等一遍；过后放一句去试，通了就恢复。
//
// 全进程的会话共用一个：哪个会话发现用不了，别的也不用再等。
type GuardedSynthesizer struct {
	inner   brain.SpeechSynthesizer
	timing  GuardTiming
	breaker circuitbreaker.CircuitBreaker[any]
	logger  *slog.Logger
}

var (
	_ brain.SpeechSynthesizer  = (*GuardedSynthesizer)(nil)
	_ brain.SynthesisAvailable = (*GuardedSynthesizer)(nil)
)

// NewGuardedSynthesizer 给 inner 套上。
func NewGuardedSynthesizer(inner brain.SpeechSynthesizer, timing GuardTiming, logger *slog.Logger) *GuardedSynthesizer {
	g := &GuardedSynthesizer{inner: inner, timing: timing, logger: logger}
	g.breaker = circuitbreaker.NewBuilder[any]().
		WithFailureThreshold(1).
		WithSuccessThreshold(1).
		WithDelay(timing.RetryAfter).
		OnStateChanged(func(event circuitbreaker.StateChangedEvent) {
			switch {
			case event.NewState == circuitbreaker.OpenState && event.OldState == circuitbreaker.ClosedState:
				logger.Warn("语音合成用不了：先歇一会儿，这期间不出声的回答马上报错", "retry_in", timing.RetryAfter)
			case event.NewState == circuitbreaker.ClosedState:
				logger.Info("语音合成恢复了")
			}
		}).
		Build()
	return g
}

var (
	errNoFirstAudio    = errors.New("没等到语音合成出声")
	errSynthesisPaused = errors.New("语音合成刚才用不了，还没到再试的时候")
)

// Unavailable 实现 brain.SynthesisAvailable：歇着的时候返回原因；没出过错、该再试了都是 nil。
func (g *GuardedSynthesizer) Unavailable() error {
	if wait := g.breaker.RemainingDelay(); g.breaker.IsOpen() && wait > 0 {
		return fmt.Errorf("%w（%v 后再试）", errSynthesisPaused, wait.Round(time.Second))
	}
	return nil
}

// Synthesize 见类型说明。
func (g *GuardedSynthesizer) Synthesize(ctx context.Context, utterance brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		if !g.breaker.TryAcquirePermit() {
			yield(realtimeproto.PCMAudio{}, errSynthesisPaused)
			return
		}
		var failure error
		spoke := false
		defer func() { g.settle(ctx, spoke, failure) }()

		inner, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		deadline := time.AfterFunc(g.timing.FirstAudio, func() { cancel(fmt.Errorf("%w（等了 %v）", errNoFirstAudio, g.timing.FirstAudio)) })
		defer deadline.Stop()
		for audio, err := range g.inner.Synthesize(inner, utterance) {
			if len(audio.Data) > 0 {
				deadline.Stop()
				spoke = true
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

// settle 按结果归还这一次的名额。主人打断、还没出声的那次不知道通没通：平常不影响；半开着去试的，留给下一句接着试。
func (g *GuardedSynthesizer) settle(callerCtx context.Context, spoke bool, failure error) {
	switch {
	case callerCtx.Err() == nil && serviceDown(failure):
		g.breaker.RecordFailure()
	case !spoke && callerCtx.Err() != nil && g.breaker.IsHalfOpen():
		g.breaker.Open() // 熔断器没有「还回名额」：打开再半开，换一个新的名额
		g.breaker.HalfOpen()
	default:
		g.breaker.RecordSuccess()
	}
}

// serviceDown 判断是不是合成服务用不了：没等到声音、连不上、说到一半断了、服务自己报错（5xx）。只和这一句有关的（空句、4xx、
// 回的不是声音）不算：马上就报错了，不用歇。
func serviceDown(err error) bool {
	var status *statusError
	var netErr net.Error
	switch {
	case err == nil:
		return false
	case errors.As(err, &status):
		return status.code >= http.StatusInternalServerError
	}
	return errors.Is(err, errNoFirstAudio) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &netErr)
}

// statusError 是合成服务回了不是 200 的状态码。
type statusError struct {
	service string
	code    int
	detail  string // 服务回的内容的开头
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s 返回 %d: %s", e.service, e.code, e.detail)
}
