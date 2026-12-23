package briefing

import (
	"context"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
)

// Shown 是 App 里打开看的一份。
type Shown struct {
	Edition    outreach.Edition
	Day        time.Time
	Title      string
	Sections   []Section
	EmptyNote  string // 哪一节都没有时的一句
	OutreachID string // 放进主对话的那一条；空 = 还没出、那时没有要说的
	Issuing    bool   // 到点了，正在出（查天气最多等 producingWait）：过一会儿再取就有 OutreachID
	Current    bool   // 现在该看的是不是这一份（currentEdition）
	StateNote  string // 关着、还没到点时的一句；空 = 出了、那时没有要说的
}

// ErrUnknownEdition 表示没有这一份。
var ErrUnknownEdition = outreach.ErrUnknownEdition

// currentEdition 是现在该看哪一份：开着的里面，最近到了点的那一份；都还没到点的是最早的那一份（只开着晚上那份的，白天就是它，写着几点出）。
// 都关着时哪一份都不是。
func (s *Service) currentEdition(person string, day, now time.Time) outreach.Edition {
	var current outreach.Edition
	for _, edition := range outreach.Editions() { // 早的在前
		setting := s.opts.Settings.BriefingOf(person, edition)
		if setting.Enabled && (current == "" || !now.Before(clockOn(day, setting.At))) {
			current = edition
		}
	}
	return current
}

// Current 是今天这一份现在的样子（照 language 写）。关着的不为它去查天气，手上有刚查到的才写。
func (s *Service) Current(ctx context.Context, person string, edition outreach.Edition, language string) (Shown, error) {
	if edition.Expires() == 0 {
		return Shown{}, fmt.Errorf("%w：%s", ErrUnknownEdition, edition)
	}
	ctx, cancel := context.WithTimeout(ctx, collectTimeout+openingWait)
	defer cancel()
	day, setting, lookUp := s.today(), s.opts.Settings.BriefingOf(person, edition), lookupOpening
	if !setting.Enabled {
		lookUp = lookupNever
	}
	found, err := s.collect(ctx, person, edition, day, lookUp)
	if err != nil {
		return Shown{}, err
	}
	written := s.writer(found, language)
	now := s.opts.Now()
	shown := Shown{Edition: edition, Day: day, Current: s.currentEdition(person, day, now) == edition, Title: written.say(brain.PhraseBriefingTitle+string(edition), nil), Sections: written.sections()}
	if len(shown.Sections) == 0 {
		shown.EmptyNote = written.say(brain.PhraseBriefingEmpty+string(edition), nil)
	}
	outcome, recorded, err := s.opts.Store.outcome(ctx, person, day, edition)
	if err != nil {
		return Shown{}, err
	}
	if outcome != OutcomeNone && outcome != OutcomeEmpty {
		shown.OutreachID = outreach.BriefingMessage(day, edition).ID
	}
	due := clockOn(day, setting.At)
	shown.Issuing = setting.Enabled && !now.Before(due) && now.Before(clockOn(day, edition.Expires())) && unissued(outcome, recorded, due)
	switch {
	case !setting.Enabled:
		shown.StateNote = written.say(brain.PhraseBriefingClosed, nil)
	case shown.OutreachID == "" && now.Before(due):
		shown.StateNote = written.say(brain.PhraseBriefingComing, map[string]string{"time": due.Format("15:04")})
	}
	return shown, nil
}

// MoreNote 是一节没都列出来时的一句；都列了的为空。
func (s *Service) MoreNote(language string, section Section) string {
	if section.More == 0 {
		return ""
	}
	return s.writer(facts{}, language).more(section)
}
