package tools

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/research"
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

// refusingDesk 记下补条件时交来的是谁、哪一个、什么条件；late 时说来不及了。
type refusingDesk struct {
	echoingDesk
	late bool
	got  []string
}

func (d *refusingDesk) AddCondition(_ context.Context, person string, id int64, condition string) (research.Task, error) {
	if d.late {
		return research.Task{}, &research.ConditionError{Block: research.ConditionConcluding, ID: 7}
	}
	d.got = append(d.got, person, strconv.FormatInt(id, 10), condition)
	return research.Task{ID: 7, Question: "买哪个", Conditions: []string{condition}}, nil
}

// 补条件：不给编号就是最近一个；和派调查一样不先问主人，看过别人写的内容的那一轮也不问，但只听认出的本人的；来不及时照实报错。
func TestAddResearchConditionTool(t *testing.T) {
	desk := &refusingDesk{}
	box, err := NewToolbox(t.Context(), slog.New(slog.DiscardHandler), ResearchTools(desk, quiethours.Hours{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	call := brain.ToolCall{Name: research.ConditionTool, Arguments: map[string]any{"condition": "只看两万以下的"}}
	owner := brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), "主人"), true)
	outside := brain.WithTurnGuard(owner, brain.NewTurnGuard(true))
	if result, err := box.Call(outside, call); err != nil || !strings.Contains(result, "只看两万以下的") || !slices.Equal(desk.got, []string{"主人", "0", "只看两万以下的"}) {
		t.Errorf("%s %v %v", result, err, desk.got)
	}
	if _, err := box.Call(brain.WithSpeaker(t.Context(), "主人"), call); !errors.Is(err, brain.ErrOwnerOnly) {
		t.Errorf("没认出是本人：%v", err)
	}
	desk.late = true
	if _, err := box.Call(owner, call); err == nil || !strings.Contains(err.Error(), "没有加上") {
		t.Errorf("来不及的要照实说：%v", err)
	}
	for _, spec := range box.Specs() {
		if spec.Name == research.ConditionTool && (spec.ReadOnly || spec.RequiresConfirmation || spec.MayRequireConfirmation) {
			t.Errorf("补条件算办过事、不用确认：%+v", spec)
		}
	}
}
