package assistant

import (
	"cmp"
	"time"
)

// Timing 是终端对话循环里固定的几个时长，集中在这里，每个字段写明是怎么来的。
// 能配置的时长（播完后的回声保护、对话窗口）在 Options 里，来自终端的配置。
type Timing struct {
	// CancelConfirm：被打断后等服务端确认取消（response.done）最多这么久，等不到就不等了（期间收到的事件留给主循环）。
	// 定值：服务端收到取消后马上结束这一轮，这个上限只防它一直不回
	CancelConfirm time.Duration
	// ToneSlack：播一段提示音最多等「提示音的时长 + 这么久」（打开设备、等播完），超过就停掉，不让主循环一直卡着。定值
	ToneSlack time.Duration
	// WakeConfirm：请求休眠 / 手动唤醒后等语音前端的回复（haro.wake_word.state）最多这么久，等不到就当没切成
	// （醒着的话重新计时，过一个对话窗口再试）。定值：语音前端和服务端在同一个 Pod 里，收到就回，这个上限只防它一直不回
	WakeConfirm time.Duration
	// LongestUtterance：听到「开始说话」以后最多等这么久的「说完」，等不到就当这句没了、请语音前端休眠：对话窗口不能一直不到期
	// （那样之后谁开口都算叫醒时认出的那个人）。语音前端把一句话最多并到 60 秒，这个值比它长
	LongestUtterance time.Duration
}

// DefaultTiming 是现在在用的值（来历见 Timing 的各字段）。
var DefaultTiming = Timing{CancelConfirm: 3 * time.Second, ToneSlack: 5 * time.Second, WakeConfirm: 3 * time.Second,
	LongestUtterance: 90 * time.Second}

// orDefault 把没设（零值）的字段换成 DefaultTiming 的。
func (t Timing) orDefault() Timing {
	t.CancelConfirm = cmp.Or(t.CancelConfirm, DefaultTiming.CancelConfirm)
	t.ToneSlack = cmp.Or(t.ToneSlack, DefaultTiming.ToneSlack)
	t.WakeConfirm = cmp.Or(t.WakeConfirm, DefaultTiming.WakeConfirm)
	t.LongestUtterance = cmp.Or(t.LongestUtterance, DefaultTiming.LongestUtterance)
	return t
}
