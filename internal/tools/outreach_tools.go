package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/reminders"
)

// SetOutreachTool 是主人在对话里改「怎么找他」的工具。
const SetOutreachTool = "set_how_to_reach_owner"

// OutreachPreferences 是主人定的怎么找他（outreach.Settings 实现）；不是账号本人的改不了（outreach.ErrNotOwner）。
type OutreachPreferences interface {
	ViewFor(person string) (view outreach.View, owner bool)
	PreviewFor(person string, change outreach.Change) (before, after outreach.View, err error)
	ChangeFor(ctx context.Context, person string, change outreach.Change) (outreach.View, error)
}

// 工具里几个取值的写法：回到默认、开关（安静时段、简报）。
const (
	outreachDefault = "default"
	quietOn         = "on"
	quietOff        = "off"
)

// OutreachTools 是改怎么找主人的工具：每一类走哪条路、安静时段、临时安静、早晚简报几点出。App 的设置页改的是同一份。看得到别人写的内容时，要改的先问主人：不然一个网页
// 就能让家里的提醒从此不响。
// ringing 是他定着的提醒（nil = 没开提醒）：临时安静时说得出这段时间里还有哪几件会响。
func OutreachTools(preferences OutreachPreferences, ringing RingingReminders, now func() time.Time, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "outreach")
	desk := outreachDesk{preferences: preferences, ringing: ringing, now: now, logger: logger}
	return func(server *mcp.Server) {
		AddAskedChangeTool(server, &mcp.Tool{Name: SetOutreachTool,
			Description: "改你以后怎么主动找主人，或者看现在是怎样的（什么都不填）。主人说「这种以后别出声了」「以后查完直接告诉我」「早上八点以前别吵我」" +
				"「简报七点半再出」时用；「今晚别吵我」「我要开会先别出声」「两小时内安静点」是临时安静，填 quiet_until 或 quiet_for_minutes，到点自己恢复，" +
				"⛔ 不要改每天的安静时段。只说这一件的不用它（这一个调查要马上告诉他，派的时候填 tell_aloud；取消某个提醒用提醒的工具）。只照主人自己说的改，没说到的不填。" +
				"临时安静时他自己定的提醒照响：告诉他安静到几点，结果里 still_ringing 有的也说一声。" +
				"「这种」指刚才来找他的那一类。改完按结果里的 now 简短告诉他改成了什么；他要改回来，照 before 再调用一次。"},
			func(ctx context.Context, in setOutreachInput) ([]brain.ActionItem, error) {
				change, err := in.change(now())
				if err != nil || change.Empty() { // 只是看现在的：不用问
					return nil, err
				}
				before, after, err := preferences.PreviewFor(brain.SpeakerFrom(ctx), change)
				return changeview.OutreachFields(before, after), outreachFailure(err)
			},
			func(ctx context.Context, in setOutreachInput) (setOutreachOutput, error) {
				person := brain.SpeakerFrom(ctx)
				change, err := in.change(now())
				if err != nil {
					return setOutreachOutput{}, err
				}
				before, _ := preferences.ViewFor(person)
				if change.Empty() {
					return desk.describe(ctx, person, setOutreachOutput{Now: outreachLines(before)}, before), nil
				}
				after, err := preferences.ChangeFor(ctx, person, change)
				logger.Info("改怎么找主人", "kind", in.Kind, "route", in.Route, "quiet", in.QuietHours, "quiet_start", in.QuietStart, "quiet_end", in.QuietEnd,
					"quiet_until", after.QuietUntil, "briefing", in.Briefing, "briefing_time", in.BriefingTime, "err", err)
				if err != nil {
					return setOutreachOutput{}, outreachFailure(err)
				}
				return desk.describe(ctx, person, setOutreachOutput{Now: outreachLines(after), Before: outreachLines(before),
					Note: "已经改好，下一次找他就照新的。App 的设置页里也能改。"}, after), nil
			})
	}
}

// RingingReminders 是他定着的提醒（reminders.Scheduler 实现）。
type RingingReminders interface {
	List(ctx context.Context, person string, withCancelled bool) (reminders.Listing, error)
}

type outreachDesk struct {
	preferences OutreachPreferences
	ringing     RingingReminders
	now         func() time.Time
	logger      *slog.Logger
}

// ringingListed：临时安静里还会响的提醒最多列几件。定值
const ringingListed = 5

// describe 在临时安静时补上：这段时间里还有哪几件会响、怎么提前结束。
func (d outreachDesk) describe(ctx context.Context, person string, out setOutreachOutput, view outreach.View) setOutreachOutput {
	if view.QuietUntil.IsZero() {
		return out
	}
	out.Note = strings.TrimSpace(out.Note + " 安静到 " + view.QuietUntil.Local().Format("1月2日 15:04") +
		"，到点自己恢复。他说「现在可以说话了」「不用安静了」就再调用一次，end_quiet 填 true；App 的设置页里也能提前结束。")
	silent := slices.ContainsFunc(view.Kinds, func(kind outreach.KindView) bool {
		return kind.Kind == outreach.KindReminder && kind.Route == outreach.RouteApp
	})
	if d.ringing == nil || silent {
		return out
	}
	listing, err := d.ringing.List(ctx, person, false)
	if err != nil {
		d.logger.Warn("没读到安静时还有哪些提醒会响", "err", err)
		out.Note += "这段时间里还有哪些提醒会响，这会儿没查到：照实说他自己定的提醒照响。"
		return out
	}
	more := 0
	for _, reminder := range listing.Active { // 下一次到点早的在前
		switch {
		case reminder.NextAt.IsZero() || !reminder.NextAt.Before(view.QuietUntil):
		case len(out.StillRinging) == ringingListed:
			more++
		default:
			words := reminder.Text
			if reminder.FromOutside {
				words = "（照网页、邮件之类定的，要说是什么先查提醒）"
			}
			out.StillRinging = append(out.StillRinging, reminder.NextAt.Local().Format("15:04")+" "+words)
		}
	}
	if more > 0 {
		out.StillRinging = append(out.StillRinging, fmt.Sprintf("还有 %d 件", more))
	}
	return out
}

// outreachFailure 把填错了的（没有这一类、几点到几点一样、时间过了）标成参数不对。
func outreachFailure(err error) error {
	var briefingTime *outreach.BriefingTimeError
	if errors.As(err, &briefingTime) || slices.ContainsFunc([]error{outreach.ErrSameTime, outreach.ErrUnknownKind, outreach.ErrUnknownRoute, outreach.ErrUnknownEdition,
		outreach.ErrSilencePast, outreach.ErrSilenceTooLong}, func(wrong error) bool { return errors.Is(err, wrong) }) {
		return brain.InvalidArguments(err)
	}
	return err
}

type setOutreachInput struct {
	Kind       string `json:"kind,omitempty" jsonschema:"改哪一类：reminder 他自己定的提醒，todo 要办的到期还没办，research 后台调查查完了，briefing 早晚的简报，watch 盯着的有变化，ledger 记账的提醒，service 集群里的服务说出了严重的事（现在的设置里有这一类才能改）"`
	Route      string `json:"route,omitempty" jsonschema:"这一类以后怎么告诉他，和 kind 一起填：speak 终端说出来，chime 终端只响一声，app 家里不出声、只放在 App 里，default 回到默认"`
	QuietHours string `json:"quiet_hours,omitempty" jsonschema:"安静时段：off 不要了，on 重新打开，default 回到默认；只改几点的不用填"`
	QuietStart string `json:"quiet_start,omitempty" jsonschema:"安静时段从几点开始（24 小时制 HH:MM）"`
	QuietEnd   string `json:"quiet_end,omitempty" jsonschema:"安静时段到几点为止（24 小时制 HH:MM；「早上八点以前别吵我」只填它：08:00）"`
	// 临时安静：两种写法给一个
	QuietUntil      string `json:"quiet_until,omitempty" jsonschema:"临时安静到什么时候（RFC 3339，带时区偏移），最长 24 小时；说「今晚」的到下一次早上安静时段结束的时候（没有安静时段的到 7 点；过了零点才说的就是今天早上）"`
	QuietForMinutes int    `json:"quiet_for_minutes,omitempty" jsonschema:"临时安静多少分钟（「两小时内」填 120）；和 quiet_until 只填一个"`
	EndQuiet        bool   `json:"end_quiet,omitempty" jsonschema:"true = 临时安静现在就结束（他说可以出声了）"`
	Briefing        string `json:"briefing,omitempty" jsonschema:"改哪一份简报几点出、出不出：morning 早上那份，evening 晚上那份。怎么告诉他用 kind、route"`
	BriefingTime    string `json:"briefing_time,omitempty" jsonschema:"这一份几点出（24 小时制 HH:MM）；早上的在中午以前，晚上的在下午三点以后"`
	BriefingSwitch  string `json:"briefing_switch,omitempty" jsonschema:"off 不要这一份了，on 重新打开，default 回到默认；只改几点的不用填"`
}

type setOutreachOutput struct {
	Now          []string `json:"now"`
	Before       []string `json:"before,omitempty"`
	StillRinging []string `json:"still_ringing,omitempty"` // 临时安静里还会响的提醒：几点、说什么
	Note         string   `json:"note,omitempty"`
}

// change 核对参数，换成要改的几项。
func (in setOutreachInput) change(now time.Time) (outreach.Change, error) {
	change, err := in.silence(now)
	if err == nil {
		err = in.briefing(&change)
	}
	if err != nil {
		return change, err
	}
	if (in.Kind == "") != (in.Route == "") {
		return change, brain.InvalidArguments(errors.New("kind 和 route 要一起填"))
	}
	if in.Kind != "" {
		route := outreach.Route(in.Route)
		if in.Route == outreachDefault {
			route = ""
		}
		change.Routes = map[outreach.Kind]outreach.Route{outreach.Kind(in.Kind): route}
	}
	if in.QuietHours == "" && in.QuietStart == "" && in.QuietEnd == "" {
		return change, nil
	}
	change.Quiet = &outreach.QuietChange{}
	switch in.QuietHours {
	case "":
	case quietOn, quietOff:
		change.Quiet.Enabled = new(in.QuietHours == quietOn)
	case outreachDefault:
		change.Quiet.UseDefault = true
	default:
		return change, brain.InvalidArguments(fmt.Errorf("quiet_hours 只能是 %s、%s、%s", quietOn, quietOff, outreachDefault))
	}
	for _, clock := range []struct {
		text string
		into **time.Duration
	}{{in.QuietStart, &change.Quiet.Start}, {in.QuietEnd, &change.Quiet.End}} {
		if clock.text == "" {
			continue
		}
		at, err := clockSince(clock.text)
		if err != nil {
			return change, err
		}
		*clock.into = &at
	}
	if change.Quiet.UseDefault && (change.Quiet.Start != nil || change.Quiet.End != nil) {
		return change, brain.InvalidArguments(errors.New("回到默认时不要再填几点"))
	}
	return change, nil
}

// silence 是临时安静的那几项。
func (in setOutreachInput) silence(now time.Time) (change outreach.Change, err error) {
	given := 0
	for _, written := range []bool{in.QuietUntil != "", in.QuietForMinutes != 0, in.EndQuiet} {
		if written {
			given++
		}
	}
	switch {
	case given > 1:
		return change, brain.InvalidArguments(errors.New("quiet_until、quiet_for_minutes、end_quiet 只能填一个"))
	case in.QuietForMinutes < 0:
		return change, brain.InvalidArguments(errors.New("quiet_for_minutes 要大于 0"))
	case in.QuietForMinutes > 0:
		change.QuietUntil = new(now.Add(time.Duration(in.QuietForMinutes) * time.Minute))
	case in.QuietUntil != "":
		until, err := time.Parse(time.RFC3339, in.QuietUntil)
		if err != nil {
			return change, brain.InvalidArguments(fmt.Errorf("quiet_until %q 不是带时区偏移的 RFC 3339 时间", in.QuietUntil))
		}
		change.QuietUntil = &until
	}
	change.EndQuiet = in.EndQuiet
	return change, nil
}

// briefing 是简报的那几项。
func (in setOutreachInput) briefing(change *outreach.Change) error {
	if in.Briefing == "" && in.BriefingTime == "" && in.BriefingSwitch == "" {
		return nil
	}
	switch {
	case in.Briefing == "", in.BriefingTime == "" && in.BriefingSwitch == "":
		return brain.InvalidArguments(errors.New("改简报要填 briefing，加上 briefing_time 或 briefing_switch"))
	case in.BriefingTime != "" && (in.BriefingSwitch == quietOff || in.BriefingSwitch == outreachDefault):
		return brain.InvalidArguments(errors.New("关掉简报、回到默认时不要再填 briefing_time"))
	}
	var briefing outreach.BriefingChange
	switch in.BriefingSwitch {
	case "":
	case quietOn, quietOff:
		briefing.Enabled = new(in.BriefingSwitch == quietOn)
	case outreachDefault:
		briefing.UseDefault = true
	default:
		return brain.InvalidArguments(fmt.Errorf("briefing_switch 只能是 %s、%s、%s", quietOn, quietOff, outreachDefault))
	}
	if in.BriefingTime != "" {
		at, err := clockSince(in.BriefingTime)
		if err != nil {
			return err
		}
		briefing.At = &at
	}
	change.Briefings = map[outreach.Edition]outreach.BriefingChange{outreach.Edition(in.Briefing): briefing}
	return nil
}

// clockSince 把 HH:MM 换成从 0 点起多久。
func clockSince(clock string) (time.Duration, error) {
	at, err := time.Parse("15:04", clock)
	if err != nil {
		return 0, brain.InvalidArguments(fmt.Errorf("%q 不是 24 小时制的 HH:MM", clock))
	}
	return time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute, nil
}

// 给模型看的几类、几条路的说法（给人看的名字在 App 的接口那边按语言写）。
var (
	outreachKindNames = map[outreach.Kind]string{outreach.KindReminder: "自己定的提醒", outreach.KindTodo: "要办的到期没办", outreach.KindResearch: "调查查完了",
		outreach.KindBriefing: "早晚的简报", outreach.KindWatch: "盯着的有变化", outreach.KindLedger: "记账的提醒（花多了、上月小结、小票快到期）",
		outreach.KindService: "集群里的服务说的事（严重的那种；不严重的总是只放 App）"}
	outreachRoutes = map[outreach.Route]string{outreach.RouteSpeak: "终端说出来", outreach.RouteChime: "终端只响一声", outreach.RouteApp: "家里不出声，只放在 App"}
	editionNames   = map[outreach.Edition]string{outreach.EditionMorning: "早上的简报", outreach.EditionEvening: "晚上的简报"}
)

// outreachLines 把一份设置写成给模型看的几行，参数的写法也带上：改回来时照着填。
func outreachLines(view outreach.View) []string {
	var lines, silenced []string
	for _, kind := range view.Kinds {
		name := outreachKindNames[kind.Kind]
		line := fmt.Sprintf("%s（%s）：%s（%s）", name, kind.Kind, outreachRoutes[kind.Route], kind.Route)
		if kind.IsDefault {
			line += "，默认就是这样"
		}
		lines = append(lines, line)
		if !kind.RingsAtNight {
			silenced = append(silenced, name)
		}
	}
	quiet := "安静时段：没有（off）"
	if view.Quiet.Enabled {
		quiet = fmt.Sprintf("安静时段：%s 到 %s，这时「%s」不出声，自己定的提醒照响", clockOf(view.Quiet.Start), clockOf(view.Quiet.End), strings.Join(silenced, "」「"))
	}
	if view.Quiet.IsDefault {
		quiet += "，默认就是这样"
	}
	lines = append(lines, quiet)
	if !view.QuietUntil.IsZero() {
		lines = append(lines, "临时安静：到 "+view.QuietUntil.Local().Format("1月2日 15:04")+" 为止，和安静时段里一样")
	}
	for _, briefing := range view.Briefings {
		line := fmt.Sprintf("%s（%s）：%s 出", editionNames[briefing.Edition], briefing.Edition, clockOf(briefing.At))
		if !briefing.Enabled {
			line = fmt.Sprintf("%s（%s）：关着", editionNames[briefing.Edition], briefing.Edition)
		}
		if briefing.IsDefault {
			line += "，默认就是这样"
		}
		lines = append(lines, line)
	}
	return lines
}

// clockOf 是一天里的几点（HH:MM），since 是从 0 点起多久。
func clockOf(since time.Duration) string {
	return fmt.Sprintf("%02d:%02d", int(since.Hours()), int(since.Minutes())%60)
}
