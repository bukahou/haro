package servicealerts

import "time"

// 什么时候说。定值：
//
//   - gather：第一件来了先等这么久，跟着来的并成一条；
//   - aloudGap：两次出声之间至少隔这么久，这期间来的攒着，合成一条说；
//   - silentGap：只放 App 的两条之间（App 里那一页随时是最新的，这里只管主对话里多久多一条）；
//   - settleFirst、settleLongest：恢复了要稳住多久才算、才说：第一次等 settleFirst，一天里每反复一次翻一倍，最长 settleLongest；
//   - freshAfter：恢复以后隔了这么久又出事的，重新从第一次算起；
//   - waitForTerminal：要说出来而家里没有在线的终端时最多等多久（断线重连），之后只放 App：人不在家的时候，手机上要看得到。
const (
	gather          = 10 * time.Second
	aloudGap        = 5 * time.Minute
	silentGap       = 30 * time.Minute
	settleFirst     = 3 * time.Minute
	settleLongest   = 30 * time.Minute
	freshAfter      = 24 * time.Hour
	waitForTerminal = time.Minute
)

// 说的是哪种（service_message_items.telling）。
const (
	tellProblem   = "problem"   // 出事了（又出事了的也是它，看是第几次）
	tellWorse     = "worse"     // 从不严重变严重
	tellRecovered = "recovered" // 恢复了
)

// settle 是这一次恢复要稳住多久。
func (a Alert) settle() time.Duration {
	wait := settleFirst
	for range a.Occurrence - 1 {
		if wait *= 2; wait >= settleLongest {
			return settleLongest
		}
	}
	return wait
}

// toldOver 判断恢复了的这一件在他那里算不算已经过去：说过恢复了；不用说恢复的（没告诉过、不严重的），稳住了就算。
func (a Alert) toldOver(now time.Time) bool {
	if a.recoveryTold {
		return true
	}
	return a.told != toldSevere && !now.Before(a.recoveryHeardAt.Add(a.settle()))
}

// owes 是这一件还有什么没告诉他：哪一种、出不出声、最早什么时候说。telling 为空 = 没有。
func (a Alert) owes() (telling string, aloud bool, due time.Time) {
	switch severe := a.Severity.severe(); {
	case a.State == StateOpen && severe && a.told == toldMinor:
		return tellWorse, true, a.owedSince.Add(gather)
	case a.State == StateOpen && a.told == "":
		return tellProblem, severe, a.owedSince.Add(gather)
	case a.State == StateRecovered && a.told == "" && !a.StartedAt.IsZero() && !a.recoveryTold: // 还没来得及告诉他就好了：只留在 App
		return tellProblem, false, a.owedSince.Add(gather)
	case a.State == StateRecovered && a.told == toldSevere && !a.recoveryTold:
		return tellRecovered, a.sounded, a.recoveryHeardAt.Add(a.settle())
	}
	return "", false, time.Time{}
}
