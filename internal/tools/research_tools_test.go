package tools

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/quiethours"
)

// 派出后告诉主人最长等多久：按调查给的最长时间说分钟数，往上取整。
func TestLongestWaitNoteRoundsUp(t *testing.T) {
	for _, c := range []struct {
		longest time.Duration
		minutes int
	}{{3*time.Minute + 45*time.Second, 4}, {2*time.Minute + 15*time.Second, 3}, {5 * time.Minute, 5}} {
		if note := longestWaitNote(c.longest); !strings.Contains(note, "约 "+strconv.Itoa(c.minutes)+" 分钟") {
			t.Errorf("最长 %v：应说约 %d 分钟：%q", c.longest, c.minutes, note)
		}
	}
}

// 派出去、可能在安静时段里查好的，不答应终端会响，说清几点以后才响；白天的照旧。
func TestHowToTellResearchAtNight(t *testing.T) {
	night := quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour}
	for clock, silent := range map[string]bool{"22:30": false, "22:58": true, "23:00": true, "06:59": true, "07:00": false, "12:00": false} {
		now, err := time.Parse("15:04", clock)
		if err != nil {
			t.Fatal(err)
		}
		told := howToTellResearch(night, now, 5*time.Minute)
		if strings.Contains(told, "终端不会响") != silent || strings.Contains(told, "07:00 以后") != silent {
			t.Errorf("%s：%s", clock, told)
		}
	}
	if told := howToTellResearch(quiethours.Hours{}, time.Now(), time.Hour); strings.Contains(told, "不会响") {
		t.Errorf("没设安静时段：%s", told)
	}
}
