package llm

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// thinkingModel 按顺序给出每一次请求的样子：answers 是想完了答的，stuck 是说开始想、之后再没动静直到时限。
type thinkingModel struct {
	steps []string
	asked int
}

const (
	answers = "答"
	stuck   = "卡住"
	refuses = "不收"
)

func (m *thinkingModel) StreamReply(context.Context, brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	step := m.steps[m.asked]
	m.asked++
	return func(yield func(brain.ReplyDelta, error) bool) {
		if step == refuses {
			yield(brain.ReplyDelta{}, brain.ErrRequestRejected)
			return
		}
		if !yield(brain.ReplyDelta{Thinking: true}, nil) {
			return
		}
		if step == stuck {
			yield(brain.ReplyDelta{}, fmt.Errorf("%w：%w", brain.ErrModelUnavailable, brain.ErrThinkingTimeout))
			return
		}
		if yield(brain.ReplyDelta{Text: "好。"}, nil) {
			yield(brain.ReplyDelta{Stop: brain.StopCompleted, Usage: &brain.ReplyUsage{}}, nil)
		}
	}
}

// 说了「开始想」以后真的卡死的服务：连着两次想到时限就当成连不上，之后不再去等；中间答成过一次、服务回过别的话就从头数。
// 去试的那一次要真的写出东西才算恢复：只说「开始想」不算。
func TestBreakerOpensWhenThinkingGetsStuckTwice(t *testing.T) {
	const retry = 30 * time.Millisecond
	ask := func(model brain.ChatModel) error {
		var failure error
		for _, err := range model.StreamReply(t.Context(), brain.ChatRequest{}) {
			failure = err
		}
		return failure
	}
	for name, tc := range map[string]struct {
		steps []string
		open  bool // 问完这几次，断开了没有
	}{
		"一次":        {[]string{stuck}, false},
		"连着两次":      {[]string{stuck, stuck}, true},
		"中间答成过":     {[]string{stuck, answers, stuck}, false},
		"中间服务回过别的话": {[]string{stuck, refuses, stuck}, false},
	} {
		inner := &thinkingModel{steps: append(tc.steps, answers)}
		model := NewUnavailabilityBreaker(time.Hour, quietBreakerLogger).Guard(inner)
		for range tc.steps {
			_ = ask(model)
		}
		err := ask(model)
		if open := inner.asked == len(tc.steps); open != tc.open || open != errors.Is(err, brain.ErrModelUnavailable) {
			t.Errorf("%s：断开 = %v，应为 %v（%v）", name, open, tc.open, err)
		}
	}

	inner := &thinkingModel{steps: []string{stuck, stuck, stuck, answers, answers, stuck, answers}}
	breaker := NewUnavailabilityBreaker(retry, quietBreakerLogger)
	model := breaker.Guard(inner)
	_, _ = ask(model), ask(model)
	time.Sleep(2 * retry)
	if err := ask(model); !errors.Is(err, brain.ErrThinkingTimeout) || len(breaker.Brief("").Lines) != 0 {
		t.Errorf("去试的那次又卡住：没恢复，也不告诉主人恢复了：%v %v", err, breaker.Brief("").Lines)
	}
	if err := ask(model); !errors.Is(err, brain.ErrModelUnavailable) || inner.asked != 3 {
		t.Errorf("还断着，不去连：%v，问了 %d 次", err, inner.asked)
	}
	time.Sleep(2 * retry)
	interrupted, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	for range model.StreamReply(interrupted, brain.ChatRequest{}) { // 去试的这次刚开始想就被主人打断：不知道通没通，不算恢复
		interrupt()
		break
	}
	if err := ask(model); !errors.Is(err, brain.ErrModelUnavailable) || len(breaker.Brief("").Lines) != 0 {
		t.Errorf("去试的那次被打断：还算断着：%v", err)
	}
	time.Sleep(2 * retry)
	if err := ask(model); err != nil || len(breaker.Brief("").Lines) != 1 {
		t.Errorf("答成了就恢复：%v", err)
	}
	if err := ask(model); !errors.Is(err, brain.ErrThinkingTimeout) { // 恢复以后从头数：一次不断开
		t.Error(err)
	}
	if err := ask(model); err != nil {
		t.Errorf("恢复以后只卡一次不该断开：%v", err)
	}
}
