package briefing_test

import (
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/outreach"
)

// 出上月小结的那天，早上的简报带一句、点开是那个月的花费；数字不在里面。晚上的、别的日子的没有。
func TestLastMonthInTheMorning(t *testing.T) {
	h := newDisk(t).start(t, at(23, 6, 0), nil)
	h.ledger.day.Store(23)
	about := func(edition outreach.Edition) string {
		shown, _ := h.shown("主人", edition)
		for _, section := range shown.Sections {
			if section.Kind != "ledger" {
				continue
			}
			line := section.Lines[0]
			if len(section.Lines) != 1 || section.Label == "" || line.Target.Screen != outreach.ScreenExpenseSummary || line.Target.ID != "2026-11" {
				t.Errorf("一句、点开是那个月的花费：%+v", section)
			}
			return line.Text
		}
		return ""
	}
	h.goTo(at(23, 7, 30))
	if said := about(outreach.EditionMorning); !strings.Contains(said, "11月") || strings.ContainsAny(said, "¥￥") {
		t.Errorf("早上的：%q", said)
	}
	h.goTo(at(23, 21, 30))
	if said := about(outreach.EditionEvening); said != "" {
		t.Errorf("晚上的不带：%q", said)
	}
	h.goTo(at(24, 7, 30))
	if said := about(outreach.EditionMorning); said != "" {
		t.Errorf("别的日子没有：%q", said)
	}
}
