package tools

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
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

// chimesOutside 是响一声、quiet 里不响的那种告诉法。
func chimesOutside(quiet quiethours.Hours) func(at time.Time) outreach.Plan {
	return func(at time.Time) outreach.Plan { return planOf(quiet).PlanAt("", outreach.KindResearch, "", at) }
}

// planOf 照安静时段定的告诉法（ResearchTeller）：没单独说过就响一声。
type planOf quiethours.Hours

func (q planOf) PlanAt(_ string, _ outreach.Kind, asked outreach.Route, at time.Time) outreach.Plan {
	if quiet, ends := quiethours.Hours(q).At(at); quiet {
		return outreach.Plan{Route: outreach.RouteApp, QuietUntil: ends}
	}
	return outreach.Plan{Route: cmp.Or(asked, outreach.RouteChime)}
}

// 派出去、可能在安静时段里查好的，不答应终端会响，说清几点以后才响；白天的照旧。
func TestHowToTellResearchAtNight(t *testing.T) {
	night := quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour}
	for clock, silent := range map[string]bool{"22:30": false, "22:58": true, "23:00": true, "06:59": true, "07:00": false, "12:00": false} {
		now, err := time.Parse("15:04", clock)
		if err != nil {
			t.Fatal(err)
		}
		told := howToTellResearch(chimesOutside(night), now, 5*time.Minute)
		if strings.Contains(told, "终端不会响") != silent || strings.Contains(told, "07:00 以后") != silent {
			t.Errorf("%s：%s", clock, told)
		}
	}
	if told := howToTellResearch(chimesOutside(quiethours.Hours{}), time.Now(), time.Hour); strings.Contains(told, "不会响") {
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
	box, err := NewToolbox(t.Context(), slog.New(slog.DiscardHandler), ResearchTools(desk, planOf{}))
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

// carefulDesk 有仔细的那种；refuse 不为 nil 时仔细的派不了。记下派的、换的是哪一种。
type carefulDesk struct {
	echoingDesk
	refuse error
	got    []string
}

func (d *carefulDesk) CarefulOffered() bool { return true }
func (d *carefulDesk) Estimate(_ string, depth research.Depth) string {
	return "大约（" + string(depth) + "）"
}
func (d *carefulDesk) Start(_ context.Context, asked research.NewTask) (research.Task, int, error) {
	if d.refuse != nil && asked.Depth == research.DepthCareful {
		return research.Task{}, 0, d.refuse
	}
	d.got = append(d.got, "派 "+string(asked.Depth))
	return research.Task{ID: 1, Question: asked.Question, Depth: asked.Depth}, 0, nil
}
func (d *carefulDesk) ChangeDepth(_ context.Context, person string, id int64, depth research.Depth) (research.Task, error) {
	d.got = append(d.got, "换 "+person+" "+strconv.FormatInt(id, 10)+" "+string(depth))
	return research.Task{ID: 1, Question: "买哪个", Depth: depth}, nil
}

// 有仔细的那种时：派的时候要选哪一种，回来写明是哪一种、大约多久多少钱让模型说一声；能换。没有时工具和参数都不提。
func TestResearchDepthTools(t *testing.T) {
	desk := &carefulDesk{}
	box, err := NewToolbox(t.Context(), quietLogger, ResearchTools(desk, planOf{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	ctx := brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), "主人"), true)
	if _, err := box.Call(ctx, brain.ToolCall{Name: research.StartTool, Arguments: map[string]any{"question": "买哪个"}}); err == nil {
		t.Error("没选哪一种要报错，不能悄悄当成普通的")
	}
	started, err := box.Call(ctx, brain.ToolCall{Name: research.StartTool, Arguments: map[string]any{"question": "买哪个", "depth": "careful"}})
	if err != nil || !strings.Contains(started, `"estimate":"大约（careful）"`) || !strings.Contains(started, "想换另一种随时说") {
		t.Errorf("%s %v", started, err)
	}
	changed, err := box.Call(ctx, brain.ToolCall{Name: research.DepthTool, Arguments: map[string]any{"depth": "normal"}})
	if err != nil || !strings.Contains(changed, `"depth":"normal"`) || strings.Join(desk.got, "，") != "派 careful，换 主人 0 normal" {
		t.Errorf("%s %v %v", changed, err, desk.got)
	}
	desk.refuse = errors.New("仔细查只有管理员能用")
	if _, err := box.Call(ctx, brain.ToolCall{Name: research.StartTool, Arguments: map[string]any{"question": "买哪个", "depth": "careful"}}); err == nil || len(desk.got) != 2 {
		t.Errorf("派不了时照实报错、不换成普通的：%v %v", err, desk.got)
	}
	plain, err := NewToolbox(t.Context(), quietLogger, ResearchTools(&echoingDesk{}, planOf{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plain.Close)
	for _, spec := range plain.Specs() {
		if spec.Name == research.DepthTool || strings.Contains(string(spec.Parameters)+spec.Description, "careful") {
			t.Errorf("没有仔细的那种时不该提：%s", spec.Name)
		}
	}
}
