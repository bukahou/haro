package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/outreach"
)

// SetOutreachTool 是主人在对话里改「怎么找他」的工具。
const SetOutreachTool = "set_how_to_reach_owner"

// OutreachPreferences 是主人定的怎么找他（outreach.Settings 实现）；不是账号本人的改不了（outreach.ErrNotOwner）。
type OutreachPreferences interface {
	ViewFor(person string) (view outreach.View, owner bool)
	PreviewFor(person string, change outreach.Change) (before, after outreach.View, err error)
	ChangeFor(ctx context.Context, person string, change outreach.Change) (outreach.View, error)
}

// 工具里几个取值的写法：回到默认、开关安静时段。
const (
	outreachDefault = "default"
	quietOn         = "on"
	quietOff        = "off"
)

// OutreachTools 是改怎么找主人的工具：每一类走哪条路、安静时段。App 的设置页改的是同一份。看得到别人写的内容时，要改的先问主人：不然一个网页
// 就能让家里的提醒从此不响。
func OutreachTools(preferences OutreachPreferences, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "outreach")
	return func(server *mcp.Server) {
		AddAskedChangeTool(server, &mcp.Tool{Name: SetOutreachTool,
			Description: "改你以后怎么主动找主人，或者看现在是怎样的（什么都不填）。主人说「这种以后别出声了」「以后查完直接告诉我」「早上八点以前别吵我」时用；" +
				"只说这一次的不用它（这一个调查要马上告诉他，派的时候填 tell_aloud；取消某个提醒用提醒的工具）。只照主人自己说的改，没说到的不填。" +
				"没有「只今晚」「先安静一会儿」这种临时的：他这么说时别答应不出声，先不填参数看现在是怎样的，照实告诉他接下来哪些还会响，问他要不要改安静时段（改了以后每天都这样）。" +
				"「这种」指刚才来找他的那一类。改完按结果里的 now 简短告诉他改成了什么；他要改回来，照 before 再调用一次。"},
			func(ctx context.Context, in setOutreachInput) ([]brain.ActionItem, error) {
				change, err := in.change()
				if err != nil || change.Empty() { // 只是看现在的：不用问
					return nil, err
				}
				before, after, err := preferences.PreviewFor(brain.SpeakerFrom(ctx), change)
				return changeview.OutreachFields(before, after), outreachFailure(err)
			},
			func(ctx context.Context, in setOutreachInput) (setOutreachOutput, error) {
				person := brain.SpeakerFrom(ctx)
				change, err := in.change()
				if err != nil {
					return setOutreachOutput{}, err
				}
				before, _ := preferences.ViewFor(person)
				if change.Empty() {
					return setOutreachOutput{Now: outreachLines(before)}, nil
				}
				after, err := preferences.ChangeFor(ctx, person, change)
				logger.Info("改怎么找主人", "kind", in.Kind, "route", in.Route, "quiet", in.QuietHours, "quiet_start", in.QuietStart, "quiet_end", in.QuietEnd, "err", err)
				if err != nil {
					return setOutreachOutput{}, outreachFailure(err)
				}
				return setOutreachOutput{Now: outreachLines(after), Before: outreachLines(before),
					Note: "已经改好，下一次找他就照新的。App 的设置页里也能改。"}, nil
			})
	}
}

// outreachFailure 把填错了的（没有这一类、几点到几点一样）标成参数不对。
func outreachFailure(err error) error {
	if errors.Is(err, outreach.ErrSameTime) || errors.Is(err, outreach.ErrUnknownKind) || errors.Is(err, outreach.ErrUnknownRoute) {
		return brain.InvalidArguments(err)
	}
	return err
}

type setOutreachInput struct {
	Kind       string `json:"kind,omitempty" jsonschema:"改哪一类：reminder 他自己定的提醒，todo 要办的到期还没办，research 后台调查查完了"`
	Route      string `json:"route,omitempty" jsonschema:"这一类以后怎么告诉他，和 kind 一起填：speak 终端说出来，chime 终端只响一声，app 家里不出声、只放在 App 里，default 回到默认"`
	QuietHours string `json:"quiet_hours,omitempty" jsonschema:"安静时段：off 不要了，on 重新打开，default 回到默认；只改几点的不用填"`
	QuietStart string `json:"quiet_start,omitempty" jsonschema:"安静时段从几点开始（24 小时制 HH:MM）"`
	QuietEnd   string `json:"quiet_end,omitempty" jsonschema:"安静时段到几点为止（24 小时制 HH:MM；「早上八点以前别吵我」只填它：08:00）"`
}

type setOutreachOutput struct {
	Now    []string `json:"now"`
	Before []string `json:"before,omitempty"`
	Note   string   `json:"note,omitempty"`
}

// change 核对参数，换成要改的几项。
func (in setOutreachInput) change() (outreach.Change, error) {
	var change outreach.Change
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
		at, err := time.Parse("15:04", clock.text)
		if err != nil {
			return change, brain.InvalidArguments(fmt.Errorf("%q 不是 24 小时制的 HH:MM", clock.text))
		}
		*clock.into = new(time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute)
	}
	if change.Quiet.UseDefault && (change.Quiet.Start != nil || change.Quiet.End != nil) {
		return change, brain.InvalidArguments(errors.New("回到默认时不要再填几点"))
	}
	return change, nil
}

// 给模型看的几类、几条路的说法（给人看的名字在 App 的接口那边按语言写）。
var (
	outreachKindNames = map[outreach.Kind]string{outreach.KindReminder: "自己定的提醒", outreach.KindTodo: "要办的到期没办", outreach.KindResearch: "调查查完了"}
	outreachRoutes    = map[outreach.Route]string{outreach.RouteSpeak: "终端说出来", outreach.RouteChime: "终端只响一声", outreach.RouteApp: "家里不出声，只放在 App"}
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
	return append(lines, quiet)
}

// clockOf 是一天里的几点（HH:MM），since 是从 0 点起多久。
func clockOf(since time.Duration) string {
	return fmt.Sprintf("%02d:%02d", int(since.Hours()), int(since.Minutes())%60)
}
