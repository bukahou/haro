package briefing

import (
	"context"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/todos"
)

// 早上那份出了以后，他在家里第一次说话：附在情况说明里，模型先回答他这次说的，再接着用两三句说完。
//
// 同一件事只在一处附：要办的在「主人要办的」那一行里（todos.Service.Brief，每轮都有），查完的调查、错过的和没确认的提醒由各自的一处附着，
// 这里都不再写一遍，只说明这次要说到 —— 写两遍，模型就会说两遍。

// briefTimeout：情况说明里读库最多等这么久（库在本机，正常几毫秒）。定值
const briefTimeout = 2 * time.Second

var _ brain.Briefer = (*Service)(nil)

// Brief 实现 brain.Briefer，只接在家里的语音上（brain.Components.VoiceBriefers）：早上那份只放进了 App、他还没看过、还没到中午时附上；
// 听完那一轮算看过，不再附。附上的那一轮被打断，最多再附上一次（brain.BriefingCuts）。
//
// 临时安静里（他刚说了别出声）不附，结束以后再附；附上的那一轮说的正是别出声，也留到结束以后。每天的安静时段里照附：开口说话就是醒了。
func (s *Service) Brief(person string) brain.Briefing {
	const edition = outreach.EditionMorning
	now, day := s.opts.Now(), s.today()
	if setting := s.opts.Settings.BriefingOf(person, edition); !setting.Enabled || !now.Before(clockOn(day, edition.Expires())) {
		return brain.Briefing{}
	}
	if s.opts.Settings.Of(person).Silenced(now) {
		return brain.Briefing{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), briefTimeout)
	defer cancel()
	outcome, _, err := s.opts.Store.outcome(ctx, person, day, edition)
	if err != nil {
		s.logger.Warn("简报：没读到出过没有：这一轮不提", "person", person, "err", err)
		return brain.Briefing{}
	}
	if outcome != OutcomePosted && outcome != OutcomeChimed { // 还没出、没有要说的、到点已经说出来过了
		return brain.Briefing{}
	}
	message := outreach.BriefingMessage(day, edition)
	unseen, err := s.opts.Reach.Unseen(ctx, person, message.ID)
	if err != nil || !unseen {
		if err != nil {
			s.logger.Warn("简报：没读到他看过没有：这一轮不提", "person", person, "err", err)
		}
		return brain.Briefing{}
	}
	keys := []string{person + "\n" + message.ID}
	told := func() { s.opts.Reach.MarkSeen(person, message); s.cuts.Forget(keys) }
	if s.cuts.Exhausted(keys[0]) {
		told()
		return brain.Briefing{}
	}
	found, err := s.collect(ctx, person, edition, day, lookupNever)
	if err != nil {
		s.logger.Warn("简报：没都读出来：这一轮不提", "person", person, "err", err)
		return brain.Briefing{}
	}
	line, basis := s.writer(found, "").carried()
	if line == "" {
		return brain.Briefing{}
	}
	if s.cuts.Count(keys[0]) > 0 {
		line += brain.CutNote
	}
	delivered := func() {
		if silence := s.opts.Settings.Of(person).Silence; silence.Until.After(now) && !silence.From.Before(now.Truncate(time.Second)) {
			return // 附上以后才开始的临时安静：那一轮他说的就是别出声，没念
		}
		told()
	}
	return brain.Briefing{Lines: []string{line}, Basis: []string{basis}, Delivered: delivered, Interrupted: func() { s.cuts.Add(keys) }}
}

// carried 是附给模型的那一行，和里面说的是什么事（留在历史里的依据）；这会儿没有要说的都是空的。
func (w writer) carried() (line, basis string) {
	w.outside = "（一件照网页、邮件、手机日历记的，要说是什么先查日程）"
	var parts, elsewhere, facts []string
	overnight := false
	for _, section := range w.sections() {
		switch section.Kind {
		case SectionTodos: // 今天到期、过期没办的，那一行里都有，还带着编号
			facts = append(facts, section.Label+"："+w.joined(section, true))
			elsewhere = append(elsewhere, "上面「"+todos.BriefLabel+"」里今天到期、过期没办的这次也要说")
		case SectionOvernight:
			overnight = true
		default:
			if !section.Lines[0].notice {
				part := section.Label + "：" + w.joined(section, true)
				parts, facts = append(parts, part), append(facts, part)
			}
		}
	}
	if len(parts)+len(elsewhere) == 0 { // 只有昨晚留下的：要说的那几件别处各自附着，只放 App 的那几件别处没有，这里不提
		return "", ""
	}
	if overnight {
		elsewhere = append(elsewhere, "别的附注里还有要告诉他的（错过的、没确认的提醒，查完的调查）就接着一起说，没有就不提")
	}
	return "今天早上的简报还没跟主人说过（App 里也有一份）。先回答主人这次说的话，再接着用两三句话说完，念出来不超过半分钟，挑要紧的说，每件事只说一次，前几句里刚跟他说过的不再说；" +
		"他这次说的就是要你安静、别出声的话，答应一声就好，这份先不说。" +
		strings.Join(append(parts, elsewhere...), "；") + "。", "早上的简报：" + strings.Join(facts, "；")
}
