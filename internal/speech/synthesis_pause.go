package speech

import (
	"sync"
	"time"
)

// missesBeforePause：连着这么多次白等一场才歇。慢了一句（机器在忙、几台终端同时要）很快就会好，不该让全家跟着不出声。
const missesBeforePause = 2

// synthesisPause 记着语音合成现在该不该去等：连着几次白等就歇一会儿（先短后长），歇着时只要有一句成了就马上恢复。
// 不用 failsafe-go 的熔断器：它歇的时间是固定的，歇着时别的句子成了也不恢复。
type synthesisPause struct {
	first, longest time.Duration

	mu     sync.Mutex
	misses int           // 连着白等了几次
	length time.Duration // 这次歇多久（没歇着时为 0）
	until  time.Time     // 歇到什么时候；零值 = 没歇着。过了这个时间还没有一句成功，就还算在试
	trying int           // 歇够了以后正在试、还没有结果的有几句
}

// begin 判断这一句能不能去合成；insistent 的歇着也去。trial = 是歇够了以后去试的，用完要 end。
func (p *synthesisPause) begin(insistent bool) (allowed, trial bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.until.IsZero():
		return true, false
	case time.Now().Before(p.until):
		return insistent, false
	}
	p.trying++
	return true, true
}

// end 是去试的那一句有结果了（或者被打断，不知道通没通：下一句接着试）。
func (p *synthesisPause) end(trial bool) {
	if !trial {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.trying--
}

// answered 是服务回应了（出声了，或者马上报了错）：不再歇着；返回刚才是不是歇着。
func (p *synthesisPause) answered() (recovered bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	recovered = !p.until.IsZero()
	p.until, p.length = time.Time{}, 0
	return recovered
}

// finished 是一句好好地结束了：连着白等的次数从头数。
func (p *synthesisPause) finished() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.misses = 0
}

// missed 是又白等了一场；从现在起要歇的话返回歇多久（已经歇着的不再加长）。
func (p *synthesisPause) missed() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.misses++
	if now := time.Now(); p.misses >= missesBeforePause && !now.Before(p.until) {
		p.length = min(max(p.first, 2*p.length), p.longest)
		p.until = now.Add(p.length)
		return p.length
	}
	return 0
}

// remaining 是还要歇多久；trying = 歇够了、有一句正在试（还不知道通没通）。
func (p *synthesisPause) remaining() (wait time.Duration, trying bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.until.IsZero() {
		return 0, false
	}
	return max(0, time.Until(p.until)), p.trying > 0
}
