package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
)

// keptSettings 是存在内存里的账号设置（outreach.Store）。
type keptSettings map[string]accounts.OutreachSettings

func (k keptSettings) OutreachSettings(context.Context) (map[string]accounts.OutreachSettings, error) {
	return map[string]accounts.OutreachSettings{}, nil
}

func (k keptSettings) ReplaceOutreachSettings(_ context.Context, id string, settings accounts.OutreachSettings) (accounts.OutreachSettings, error) {
	k[id] = settings
	return settings, nil
}

// 主人说改怎么找他：只改说到的，结果写明现在是什么、原来是什么（照着填就能改回来）；什么都不填是看现在的，不改。没认出是本人的、家里别的人
// 改不了；参数不对的标成参数不对。
func TestSetHowToReachOwner(t *testing.T) {
	kept := keptSettings{}
	settings, err := outreach.OpenSettings(t.Context(), kept, func(person string) (string, bool) { return "a1", person == "主人" },
		quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	box, err := NewToolbox(t.Context(), quietLogger, OutreachTools(settings, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	call := func(person string, verified bool, arguments map[string]any) (setOutreachOutput, error) {
		t.Helper()
		result, err := box.Call(brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), person), verified), brain.ToolCall{Name: SetOutreachTool, Arguments: arguments})
		var out setOutreachOutput
		if err == nil {
			if err := json.Unmarshal([]byte(result), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out, err
	}
	if out, err := call("主人", true, nil); err != nil || len(out.Now) != 4 || out.Before != nil || len(kept) != 0 || !strings.Contains(out.Now[3], "23:00 到 07:00") {
		t.Errorf("只是看：%+v %v", out, err)
	}
	if _, err := call("主人", false, map[string]any{"quiet_end": "08:00"}); !errors.Is(err, brain.ErrOwnerOnly) {
		t.Errorf("没认出是本人：%v", err)
	}
	if _, err := call("老大", true, map[string]any{"quiet_end": "08:00"}); !strings.Contains(errorText(err), "本人") || len(kept) != 0 {
		t.Errorf("家里别的人：%v %v", err, kept)
	}
	out, err := call("主人", true, map[string]any{"quiet_end": "08:00", "kind": "todo", "route": "app"})
	if err != nil || !strings.Contains(out.Now[1], "（app）") || !strings.Contains(out.Before[1], "（speak）") || !strings.Contains(out.Now[3], "08:00") || !strings.Contains(out.Before[3], "07:00") {
		t.Errorf("改了以后：%+v %v", out, err)
	}
	if settings.RouteOf("主人", outreach.KindTodo) != outreach.RouteApp || settings.RouteOf("主人", outreach.KindReminder) != outreach.RouteSpeak || settings.Of("主人").End != 8*time.Hour {
		t.Errorf("存下的：%+v", kept["a1"])
	}
	if out, err = call("主人", true, map[string]any{"quiet_hours": "default", "kind": "todo", "route": "default"}); err != nil || !strings.Contains(out.Now[1], "默认") || !strings.Contains(out.Now[3], "07:00") {
		t.Errorf("回到默认：%+v %v", out, err)
	}
	for _, wrong := range []map[string]any{{"kind": "todo"}, {"kind": "spam", "route": "app"}, {"kind": "todo", "route": "shout"}, {"quiet_end": "八点"},
		{"quiet_hours": "maybe"}, {"quiet_hours": "default", "quiet_end": "08:00"}, {"quiet_start": "07:00"}} {
		if _, err := call("主人", true, wrong); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%v：%v", wrong, err)
		}
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// 自己改过安静时段的那家，加要办的的说明后面补上实际几点提醒；和平常一样的不补。
func TestTodoNagNoteOnlyWhenDifferent(t *testing.T) {
	usual := []time.Duration{9 * time.Hour, 20 * time.Hour}
	note := TodoNagNote(usual, func(person string) []time.Duration {
		return map[string][]time.Duration{"平常的": usual, "晚起的": {11 * time.Hour, 20 * time.Hour}}[person]
	})
	for person, want := range map[string]string{"平常的": "", "晚起的": "11:00、20:00", "都盖住的": "不会自己提醒"} {
		if got, err := note(t.Context(), person); err != nil || !strings.Contains(got, want) || (got == "") != (want == "") {
			t.Errorf("%s：%q %v", person, got, err)
		}
	}
}

// 告诉主人查完会怎样，跟着他定的路走：说出来、只放 App、安静时段以后才说。
func TestHowToTellResearchFollowsTheRoute(t *testing.T) {
	at := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	tell := func(plan outreach.Plan) string {
		return howToTellResearch(func(when time.Time) outreach.Plan {
			if when.Before(plan.QuietUntil) {
				return plan
			}
			return outreach.Plan{Route: map[bool]outreach.Route{true: plan.Route, false: outreach.RouteSpeak}[plan.QuietUntil.IsZero()]}
		}, at, time.Minute)
	}
	for want, plan := range map[string]outreach.Plan{"查好了终端会说一句查完了": {Route: outreach.RouteSpeak}, "查好了家里不出声": {Route: outreach.RouteApp},
		"13:00 以后才查好的，终端会说一句": {Route: outreach.RouteApp, QuietUntil: at.Add(time.Hour)}} {
		if got := tell(plan); !strings.Contains(got, want) {
			t.Errorf("%+v：%s", plan, got)
		}
	}
}
