// Package quiethours 是安静时段：每天夜里的一段，和主人说「今晚别吵我」临时定的一段。这时 haro 不主动出声打扰（调查查完的提示音不响，要办的到期
// 那天的催推到它结束，简报只放 App）。主人自己定的提醒、日程照响，不归它管。现在是不是安静时段、几点结束只在这里判断。
package quiethours

import "time"

// Hours 是一家的安静时段：每天的一段（可以跨过半夜），按 Location 的钟点，Start、End 是从 0 点起多久，两个一样（零值）= 没有；加上临时的一段。
type Hours struct {
	Start, End time.Duration
	Location   *time.Location // nil = UTC
	Silence    Silence
}

// Silence 是临时安静：From（含）到 Until（不含），到点自己恢复。过了的留着也对：看当天早些时候的那一次催推到了几点时还要用。零值 = 没有。
type Silence struct{ From, Until time.Time }

func (s Silence) covers(at time.Time) bool { return !at.Before(s.From) && at.Before(s.Until) }

// Daily 是只有每天那一段的一份（说「平常几点催」时用）。
func (h Hours) Daily() Hours {
	h.Silence = Silence{}
	return h
}

// Silenced 判断 at 是不是在临时安静里（主人刚说了别出声），不看每天的那一段。
func (h Hours) Silenced(at time.Time) bool { return h.Silence.covers(at) }

// At 判断 at 是不是在安静时段里（开始那一刻算，结束那一刻不算）；在的话 ends 是什么时候结束：两段重叠、接着的，算到都结束了为止。
func (h Hours) At(at time.Time) (quiet bool, ends time.Time) {
	location := h.Location
	if location == nil {
		location = time.UTC
	}
	now := at.In(location)
	for {
		next, daily := h.dailyAt(now)
		if h.Silence.covers(now) && (!daily || h.Silence.Until.After(next)) {
			next = h.Silence.Until.In(location)
		} else if !daily {
			return quiet, ends
		}
		quiet, ends = true, next
		if !next.After(now) { // 换回冬令时那天，同一个钟点有两次：算出来的结束不在后面，到此为止
			return quiet, ends
		}
		now = next
	}
}

// dailyAt 判断 at（已经换成当地的）是不是在每天的那一段里，什么时候结束。
func (h Hours) dailyAt(at time.Time) (ends time.Time, quiet bool) {
	if h.Start == h.End {
		return time.Time{}, false
	}
	clock := time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute + time.Duration(at.Second())*time.Second
	end := func(day int) time.Time { // 按钟点算：换夏令时的那天也是说的那个钟点
		return time.Date(at.Year(), at.Month(), at.Day()+day, int(h.End/time.Hour), int(h.End%time.Hour/time.Minute), 0, 0, at.Location())
	}
	switch overnight := h.Start > h.End; {
	case overnight && clock >= h.Start: // 半夜之前：明天结束
		return end(1), true
	case overnight && clock < h.End, !overnight && clock >= h.Start && clock < h.End:
		return end(0), true
	}
	return time.Time{}, false
}

// Book 是每个人的安静时段：每个账号可以自己定，所以按人问（internal/outreach 的 Settings 实现；一份 Hours 就是人人一样）。
type Book interface {
	Of(person string) Hours
	// Every 是现在用着的全部，不重样：不分人地问「最早什么时候」时用
	Every() []Hours
}

// Of 实现 Book：人人都是这一段。
func (h Hours) Of(string) Hours { return h }

// Every 实现 Book。
func (h Hours) Every() []Hours { return []Hours{h} }
