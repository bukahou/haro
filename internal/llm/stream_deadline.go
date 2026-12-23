package llm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// errNoFirstToken 表示在期限内没等到模型开始回答。它不包着 context.Canceled：
// 退路（FallbackChatModel）把 context.Canceled 当成「主人打断了」而不切换。
var errNoFirstToken = errors.New("没等到模型开始回答")

// errNoResponse 是没等到的那一种：没有流式事件，或者连上了却没动静（另一种是一直在想，brain.ErrThinkingTimeout）。
var errNoResponse = errors.New("没有回应")

// streamDeadline 是一次流式请求的三个期限（0 = 不限）：整次请求最多 total；等第一个流式事件最多 firstToken
// （没等到 = 连不上）；等它开始说话、调工具最多 firstOutput（开着思考时，第一个事件之后可以想很久）。
type streamDeadline struct {
	ctx     context.Context
	cancel  context.CancelCauseFunc
	release context.CancelFunc
	// 还在等的两个期限；nil = 不限，或已经等到了
	event, output *time.Timer
	// thinks：它开始想了：到了等它开口的时限时，是想得太久，不是没有回应
	thinks *atomic.Bool
}

// newStreamDeadline 给 ctx 加上三个期限；请求结束时调用 close。
func newStreamDeadline(ctx context.Context, total, firstToken, firstOutput time.Duration) *streamDeadline {
	release := func() {}
	if total > 0 {
		ctx, release = context.WithTimeout(ctx, total)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	thinks := new(atomic.Bool)
	watch := func(limit time.Duration, kind func() error) *time.Timer {
		if limit <= 0 {
			return nil
		}
		return time.AfterFunc(limit, func() { cancel(fmt.Errorf("%w：%w（等了 %v）", errNoFirstToken, kind(), limit)) })
	}
	silent := func() error { return errNoResponse }
	return &streamDeadline{ctx: ctx, cancel: cancel, release: release, thinks: thinks, event: watch(firstToken, silent),
		output: watch(firstOutput, func() error {
			if thinks.Load() {
				return brain.ErrThinkingTimeout
			}
			return errNoResponse
		})}
}

// started 在收到第一个流式事件时调用：连上了，后面不再限「等第一个事件」。
func (d *streamDeadline) started() { stop(&d.event) }

// thinking 在它开始想时调用。
func (d *streamDeadline) thinking() { d.thinks.Store(true) }

// speaking 在它开始说话、开始调工具时调用：后面不再限「等它开口」。
func (d *streamDeadline) speaking() { stop(&d.output) }

func stop(timer **time.Timer) {
	if *timer != nil {
		(*timer).Stop()
		*timer = nil
	}
}

// explain 把流的错误换成真正的原因：到了某个期限而取消的，换成那个期限的说明；对方在流途中断开（不是接口回的错误）的，
// 标成流没收尾（各种断法的错误类型不一样：HTTP/1.1 是 EOF，HTTP/2 是流被重置）。
func (d *streamDeadline) explain(err error) error {
	if cause := context.Cause(d.ctx); errors.Is(cause, errNoFirstToken) {
		return cause
	}
	if d.ctx.Err() == nil && !fromAPI(err) {
		return fmt.Errorf("%w: %w", errStreamUnfinished, err)
	}
	return err
}

func (d *streamDeadline) close() {
	d.started()
	d.speaking()
	d.cancel(nil)
	d.release()
}
