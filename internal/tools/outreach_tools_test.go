package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/reminders"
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
		quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour}, nil)
	if err != nil {
		t.Fatal(err)
	}
	box, err := NewToolbox(t.Context(), quietLogger, OutreachTools(settings, nil, time.Now, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	sawOutside := false
	call := func(person string, verified bool, arguments map[string]any) (setOutreachOutput, error) {
		t.Helper()
		ctx := brain.WithTurnGuard(brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), person), verified), brain.NewTurnGuard(sawOutside))
		result, err := box.Call(ctx, brain.ToolCall{Name: SetOutreachTool, Arguments: arguments})
		var out setOutreachOutput
		if err == nil {
			if err := json.Unmarshal([]byte(result), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out, err
	}
	if out, err := call("主人", true, nil); err != nil || len(out.Now) != 8 || out.Before != nil || len(kept) != 0 || !strings.Contains(out.Now[5], "23:00 到 07:00") {
		t.Errorf("只是看：%+v %v", out, err)
	}
	if _, err := call("主人", false, map[string]any{"quiet_end": "08:00"}); !errors.Is(err, brain.ErrOwnerOnly) {
		t.Errorf("没认出是本人：%v", err)
	}
	if _, err := call("老大", true, map[string]any{"quiet_end": "08:00"}); !strings.Contains(errorText(err), "本人") || !errors.Is(err, brain.ErrNoRetry) || len(kept) != 0 {
		t.Errorf("家里别的人：%v %v", err, kept)
	}
	out, err := call("主人", true, map[string]any{"quiet_end": "08:00", "kind": "todo", "route": "app"})
	if err != nil || !strings.Contains(out.Now[1], "（app）") || !strings.Contains(out.Before[1], "（speak）") || !strings.Contains(out.Now[5], "08:00") || !strings.Contains(out.Before[5], "07:00") {
		t.Errorf("改了以后：%+v %v", out, err)
	}
	if settings.RouteOf("主人", outreach.KindTodo) != outreach.RouteApp || settings.RouteOf("主人", outreach.KindReminder) != outreach.RouteSpeak || settings.Of("主人").End != 8*time.Hour {
		t.Errorf("存下的：%+v", kept["a1"])
	}
	if out, err = call("主人", true, map[string]any{"quiet_hours": "default", "kind": "todo", "route": "default"}); err != nil || !strings.Contains(out.Now[1], "默认") || !strings.Contains(out.Now[5], "07:00") {
		t.Errorf("回到默认：%+v %v", out, err)
	}
	for _, wrong := range []map[string]any{{"kind": "todo"}, {"kind": "spam", "route": "app"}, {"kind": "todo", "route": "shout"}, {"quiet_end": "八点"},
		{"quiet_hours": "maybe"}, {"quiet_hours": "default", "quiet_end": "08:00"}, {"quiet_start": "07:00"},
		{"quiet_until": "23:00"}, {"quiet_until": "2020-01-01T00:00:00Z"}, {"quiet_for_minutes": 25 * 60}, {"quiet_for_minutes": -5}, {"quiet_for_minutes": 60, "end_quiet": true},
		{"briefing": "morning"}, {"briefing_time": "07:30"}, {"briefing": "noon", "briefing_time": "12:00"}, {"briefing": "morning", "briefing_time": "13:00"},
		{"briefing": "morning", "briefing_time": "07:30", "briefing_switch": "off"}} {
		if _, err := call("主人", true, wrong); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%v：%v", wrong, err)
		}
	}
}

// 对话里有别人写的内容时，真的要改的先问主人：写明哪一项从什么改成什么，什么都没改；只是看、本来就是这样的不问；家里别的人不问，直接说
// 不行。主人确认以后才改。
func TestSetHowToReachOwnerAsksAfterOutsideContent(t *testing.T) {
	kept := keptSettings{}
	settings, err := outreach.OpenSettings(t.Context(), kept, func(person string) (string, bool) { return "a1", person == "主人" },
		quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour}, nil)
	if err != nil {
		t.Fatal(err)
	}
	box, err := NewToolbox(t.Context(), quietLogger, OutreachTools(settings, nil, time.Now, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	call := func(ctx context.Context, person string, arguments map[string]any) error {
		ctx = brain.WithTurnGuard(brain.WithVoiceVerified(brain.WithSpeaker(ctx, person), true), brain.NewTurnGuard(true))
		_, err := box.Call(ctx, brain.ToolCall{Name: SetOutreachTool, Arguments: arguments})
		return err
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	change := map[string]any{"kind": "reminder", "route": "app", "quiet_start": "22:00", "quiet_end": "08:00"}
	var needed *brain.ConfirmationNeeded
	if err := call(t.Context(), "主人", change); !errors.As(err, &needed) || needed.Reason != brain.AskOutsideContent || len(kept) != 0 {
		t.Fatalf("应先问，什么都没改：%v %v", err, kept)
	}
	var lines []string
	for _, item := range phrases.ConfirmationItems("zh", needed.Items) {
		lines = append(lines, item.Text())
	}
	if want := []string{"自己定的提醒：家里说出来 → 家里不出声，只放在 App", "安静时段：23:00–07:00 → 22:00–08:00"}; !slices.Equal(lines, want) {
		t.Errorf("给主人看的：%q", lines)
	}
	for what, arguments := range map[string]map[string]any{"只是看": nil, "本来就是这样": {"kind": "reminder", "route": "speak"}} {
		if err := call(t.Context(), "主人", arguments); err != nil {
			t.Errorf("%s：不用问：%v", what, err)
		}
	}
	if err := call(t.Context(), "老大", change); !errors.Is(err, brain.ErrNoRetry) {
		t.Errorf("家里别的人：不问主人，直接说不行：%v", err)
	}
	confirmed := brain.WithConfirmation(t.Context(), brain.Confirmation{ActionID: "1", Tool: SetOutreachTool, Person: "主人", Items: needed.Items})
	if err := call(confirmed, "主人", change); err != nil || settings.RouteOf("主人", outreach.KindReminder) != outreach.RouteApp || settings.Of("主人").Start != 22*time.Hour {
		t.Errorf("主人确认以后：%v %+v", err, kept["a1"])
	}
}

// ringing 是定着的几条提醒。
type ringing []reminders.Reminder

func (r ringing) List(context.Context, string, bool) (reminders.Listing, error) {
	return reminders.Listing{Active: r}, nil
}

// 「两小时内安静点」：到点自己恢复，每天的安静时段不动；结果写明到几点、这段时间里还有哪几件会响、怎么提前结束。提前结束马上恢复。提醒改成只放
// App 的不列。简报的时间、开关也在这里改。
func TestQuietForAWhile(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.Local)
	clock := func() time.Time { return now }
	settings, err := outreach.OpenSettings(t.Context(), keptSettings{}, func(string) (string, bool) { return "a1", true },
		quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour, Location: time.Local}, clock)
	if err != nil {
		t.Fatal(err)
	}
	set := ringing{{Text: "该吃药了。", NextAt: now.Add(time.Hour)}, {Text: "别人写的", NextAt: now.Add(90 * time.Minute), FromOutside: true}, {Text: "晚上的", NextAt: now.Add(3 * time.Hour)}}
	box, err := NewToolbox(t.Context(), quietLogger, OutreachTools(settings, set, clock, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	call := func(arguments map[string]any) (out setOutreachOutput) {
		t.Helper()
		ctx := brain.WithTurnGuard(brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), "主人"), true), brain.NewTurnGuard(false))
		result, err := box.Call(ctx, brain.ToolCall{Name: SetOutreachTool, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(result), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := call(map[string]any{"quiet_for_minutes": 120})
	if len(out.StillRinging) != 2 || out.StillRinging[0] != "15:00 该吃药了。" || strings.Contains(out.StillRinging[1], "别人写的") || !strings.Contains(out.Note, "12月23日 16:00") ||
		!strings.Contains(out.Note, "end_quiet") {
		t.Errorf("安静两小时：%+v", out)
	}
	hours := settings.Of("主人")
	if quiet, ends := hours.At(now.Add(time.Hour)); !quiet || !ends.Equal(now.Add(2*time.Hour)) || hours.Start != 23*time.Hour || hours.End != 7*time.Hour {
		t.Errorf("每天的不动：%+v 到 %v", hours, ends)
	}
	if quiet, _ := hours.At(now.Add(2 * time.Hour)); quiet {
		t.Error("到点自己恢复")
	}
	if view, _ := settings.ViewFor("主人"); !view.QuietUntil.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("看得到到几点：%v", view.QuietUntil)
	}
	call(map[string]any{"kind": "reminder", "route": "app"})
	if out = call(map[string]any{"quiet_until": now.Add(4 * time.Hour).Format(time.RFC3339)}); len(out.StillRinging) != 0 {
		t.Errorf("提醒只放 App 的，没有会响的：%q", out.StillRinging)
	}
	if out = call(map[string]any{"end_quiet": true}); strings.Contains(out.Note, "安静到") {
		t.Errorf("提前结束：%+v", out)
	}
	if quiet, _ := settings.Of("主人").At(now); quiet {
		t.Error("提前结束以后马上恢复")
	}
	if out = call(map[string]any{"briefing": "morning", "briefing_time": "07:30"}); !strings.Contains(out.Now[6], "早上的简报（morning）：07:30") {
		t.Errorf("改简报：%q", out.Now)
	}
	if out = call(map[string]any{"briefing": "evening", "briefing_switch": "off"}); !strings.Contains(out.Now[7], "关着") || settings.BriefingOf("主人", outreach.EditionEvening).Enabled {
		t.Errorf("关掉一份：%q", out.Now)
	}
	if view := settings.BriefingOf("主人", outreach.EditionMorning); view.At != 7*time.Hour+30*time.Minute || view.IsDefault {
		t.Errorf("存下的：%+v", view)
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
