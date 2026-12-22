// Package quiethours 是安静时段：夜里 haro 不主动出声打扰（调查查完的提示音不响，要办的到期那天的催推到它结束）。主人自己定的提醒、日程照响，不归它管。
// 现在是不是安静时段、几点结束只在这里判断。
package quiethours

import "time"

// Hours 是每天的一段安静时段（可以跨过半夜），按 Location 的钟点。Start、End 是从 0 点起多久；两个一样（零值）= 没有安静时段。
type Hours struct {
	Start, End time.Duration
	Location   *time.Location // nil = UTC
}

// At 判断 at 是不是在安静时段里（开始那一刻算，结束那一刻不算）；在的话 ends 是这一段什么时候结束。
func (h Hours) At(at time.Time) (quiet bool, ends time.Time) {
	if h.Start == h.End {
		return false, time.Time{}
	}
	if h.Location != nil {
		at = at.In(h.Location)
	} else {
		at = at.UTC()
	}
	clock := time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute + time.Duration(at.Second())*time.Second
	end := func(day int) time.Time { // 按钟点算：换夏令时的那天也是说的那个钟点
		return time.Date(at.Year(), at.Month(), at.Day()+day, int(h.End/time.Hour), int(h.End%time.Hour/time.Minute), 0, 0, at.Location())
	}
	switch overnight := h.Start > h.End; {
	case overnight && clock >= h.Start: // 半夜之前：明天结束
		return true, end(1)
	case overnight && clock < h.End, !overnight && clock >= h.Start && clock < h.End:
		return true, end(0)
	}
	return false, time.Time{}
}
