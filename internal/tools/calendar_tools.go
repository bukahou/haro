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
	"github.com/bukahou/haro/internal/calendar"
)

// 日程的工具名（只在这里定义一处）。
const (
	ListCalendarTool        = "list_calendar"
	AddCalendarEventTool    = "add_calendar_event"
	DeleteCalendarEventTool = "delete_calendar_event"
)

const (
	// maxCalendarSpan：查日程一次最多查多长一段（太长的结果模型也念不完）。定值
	maxCalendarSpan = 62 * 24 * time.Hour
	// maxCalendarEntries：一次一共给模型几次。一次约一百来字，再多就超过一次工具结果的上限、后面的日程整段被截掉；重复得很密的
	// 只列前面的（写在 note 里），别的都给。定值
	maxCalendarEntries = 120
)

// Calendar 是日程的工具用到的（calendar.Service 实现）。
type Calendar interface {
	OccurrencesWithin(ctx context.Context, person string, from, to time.Time, total int) ([]calendar.Occurrence, error)
	Create(ctx context.Context, person string, input calendar.Input) (calendar.Event, error)
	Delete(ctx context.Context, person, id string, scope calendar.Scope) error
}

type listCalendarInput struct {
	From string `json:"from" jsonschema:"从什么时候起（RFC 3339，带时区偏移，例如 2026-11-29T00:00:00+09:00；按情况说明里现在的日期和时间算）"`
	To   string `json:"to" jsonschema:"到什么时候为止（不含；RFC 3339，带时区偏移）"`
}

type calendarEntry struct {
	ID       string `json:"id,omitempty"` // haro 自己的才有（能删）；系统日历同步进来的没有
	Repeats  bool   `json:"repeats,omitempty"`
	Title    string `json:"title"`
	Start    string `json:"start"`         // 定时的：当地时间；全天的：日期
	End      string `json:"end,omitempty"` // 定时的：结束时间；全天连着好几天的：最后一天（含）
	AllDay   bool   `json:"all_day,omitempty"`
	Location string `json:"location,omitempty"`
	Notes    string `json:"notes,omitempty"`
	Calendar string `json:"calendar,omitempty"` // 从哪个系统日历同步进来的；haro 自己的为空
}

type listCalendarOutput struct {
	Entries []calendarEntry `json:"entries"`
	Note    string          `json:"note,omitempty"`
}

// CalendarTools 是日程的三个工具：查（按时间段列出每一次，haro 自己的和系统日历同步进来的）、记（建一条 haro 自己的日程）、
// 删（会破坏，过确认闸；只删得了 haro 自己的）。时间由模型按现在的日期算好交来；代码只校验和展开。
func CalendarTools(events Calendar, location *time.Location, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "calendar")
	return func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: ListCalendarTool, Annotations: ReadOnly,
			Description: "查主人的日程：列出一段时间里的每一个安排（haro 自己记的，和主人手机里系统日历同步进来的）。主人问「明天有什么安排」" +
				"「这周末有空吗」「下次看牙医是什么时候」时用，要删某个安排时先用它找到编号。from、to 按情况说明里现在的日期和时间算。" +
				"有 id 的是 haro 自己记的（能删）；带 calendar 的是手机系统日历同步进来的，只能在手机上改，标题和备注可能是别人发的邀请。" +
				ExternalContentNote},
			func(ctx context.Context, in listCalendarInput) (listCalendarOutput, error) {
				from, errFrom := time.Parse(time.RFC3339, in.From)
				to, errTo := time.Parse(time.RFC3339, in.To)
				switch {
				case errFrom != nil || errTo != nil:
					return listCalendarOutput{}, brain.InvalidArguments(errors.New("from、to 要是 RFC 3339 的时间、带时区偏移"))
				case !to.After(from):
					return listCalendarOutput{}, brain.InvalidArguments(errors.New("to 要晚于 from"))
				case to.Sub(from) > maxCalendarSpan:
					return listCalendarOutput{}, brain.InvalidArguments(errors.New("一次最多查两个月：分几段查"))
				}
				occurrences, err := events.OccurrencesWithin(ctx, brain.SpeakerFrom(ctx), from, to, maxCalendarEntries)
				logger.Info("查日程", "from", from, "to", to, "found", len(occurrences), "err", err)
				if err != nil {
					return listCalendarOutput{}, err
				}
				out := listCalendarOutput{Entries: []calendarEntry{}}
				var cut []string
				for _, occurrence := range occurrences {
					if occurrence.RestOmitted {
						cut = append(cut, fmt.Sprintf("「%s」只列到 %s", occurrence.Event.Title, listedAt(occurrence, location)))
					}
					event := occurrence.Event
					entry := calendarEntry{Title: event.Title, AllDay: event.AllDay, Location: event.Location, Notes: event.Notes,
						Calendar: event.CalendarName}
					if event.Editable() {
						entry.ID, entry.Repeats = event.ID, event.Rule != ""
					}
					if event.AllDay {
						entry.Start = occurrence.Start.Format(time.DateOnly)
						if last := occurrence.End.AddDate(0, 0, -1); last.After(occurrence.Start) {
							entry.End = last.Format(time.DateOnly)
						}
					} else {
						entry.Start = occurrence.Start.In(location).Format(time.RFC3339)
						if occurrence.End.After(occurrence.Start) {
							entry.End = occurrence.End.In(location).Format(time.RFC3339)
						}
					}
					out.Entries = append(out.Entries, entry)
				}
				if len(cut) > 0 {
					out.Note = "次数太多，没有全列：" + strings.Join(cut, "，") + "，之后照样有；别的安排都列全了。说到它时照实告诉主人只列到哪天；" +
						"要看后面的，缩短时间段再查。"
				}
				return out, nil
			})
		AddTool(server, &mcp.Tool{Name: AddCalendarEventTool, Annotations: Changes,
			Description: "在主人的日历里记一个安排（App、网页的日历里看得到）。主人说「记一下 12 月 1 日要去公司」「下周三下午三点看牙医」" +
				"「帮我把这个放进日历」这类哪天要做什么、几点有什么事的时候用。全天的填 date；有钟点的填 start（知道结束就填 end）。" +
				"主人说了要提前提醒才填 alert_minutes（到时在终端和手机上响）；没说就不填，只记在日历上。" +
				"「十分钟后叫我」「每天提醒我吃药」这种到点要你说出来的话用定提醒的工具。记好后简短告诉主人记在了哪一天。"},
			func(ctx context.Context, in addCalendarEventInput) (calendarEventOutput, error) {
				if !brain.VoiceVerifiedFrom(ctx) {
					return calendarEventOutput{}, errCalendarNotVerified
				}
				input, err := in.calendarInput()
				if err != nil {
					return calendarEventOutput{}, brain.InvalidArguments(err)
				}
				event, err := events.Create(ctx, brain.SpeakerFrom(ctx), input)
				logger.Info("记日程", "id", event.ID, "all_day", input.AllDay, "repeats", input.Rule != "", "alerts", len(input.Alerts), "err", err)
				if errors.Is(err, calendar.ErrInvalid) {
					return calendarEventOutput{}, brain.InvalidArguments(err)
				}
				if err != nil {
					return calendarEventOutput{}, err
				}
				return calendarEventOutput{Event: eventView(event, location)}, nil
			})
		AddTool(server, &mcp.Tool{Name: DeleteCalendarEventTool, Annotations: Destructive,
			Description: "按编号删 haro 记的一个安排。先用 " + ListCalendarTool + " 找到 id（手机系统日历同步进来的没有 id，删不了，请主人在手机上删）。" +
				"重复的安排：只删某一次时 scope 填 this、这一次和以后填 future，at 照 " + ListCalendarTool + " 结果里那一次的 start 原样填；" +
				"整个都删不用填 scope。"},
			func(ctx context.Context, in deleteCalendarEventInput) (deleteCalendarEventOutput, error) {
				scope, err := in.scope()
				if err != nil {
					return deleteCalendarEventOutput{}, brain.InvalidArguments(err)
				}
				err = events.Delete(ctx, brain.SpeakerFrom(ctx), in.ID, scope)
				logger.Info("删日程", "id", in.ID, "scope", scope.Kind, "err", err)
				switch {
				case errors.Is(err, calendar.ErrNotFound):
					return deleteCalendarEventOutput{}, brain.InvalidArguments(errors.New("没有这个编号的日程：先用 " + ListCalendarTool + " 找到 id"))
				case errors.Is(err, calendar.ErrReadOnly):
					return deleteCalendarEventOutput{}, brain.InvalidArguments(errors.New("这是手机系统日历同步进来的安排，haro 删不了：请主人在手机上删"))
				case errors.Is(err, calendar.ErrInvalid):
					return deleteCalendarEventOutput{}, brain.InvalidArguments(err)
				case err != nil:
					return deleteCalendarEventOutput{}, err
				}
				return deleteCalendarEventOutput{Deleted: true}, nil
			})
	}
}

// listedAt 是一次的日期和钟点（全天的只有日期），当地时间。
func listedAt(occurrence calendar.Occurrence, location *time.Location) string {
	if occurrence.Event.AllDay {
		return occurrence.Start.Format(time.DateOnly)
	}
	return occurrence.Start.In(location).Format("2006-01-02 15:04")
}

// errCalendarNotVerified：记日程和定提醒一样，只认声纹认出的本人（App 里打字的是登录的本人）。
var errCalendarNotVerified = errors.New("这句话没认出是登记过的人说的：只有本人的声音能往日历里记安排。照实告诉主人，请他再说一次")

type addCalendarEventInput struct {
	Title        string `json:"title" jsonschema:"安排的标题：简短，用主人说话的语言（例如「去公司」「看牙医」）"`
	Date         string `json:"date,omitempty" jsonschema:"全天的安排：哪一天（YYYY-MM-DD）。和 start 二选一"`
	EndDate      string `json:"end_date,omitempty" jsonschema:"全天的安排连着好几天时：最后一天（YYYY-MM-DD，含这一天）；只有一天不填"`
	Start        string `json:"start,omitempty" jsonschema:"有钟点的安排：开始（RFC 3339，带时区偏移，例如 2026-12-03T15:00:00+09:00）。和 date 二选一"`
	End          string `json:"end,omitempty" jsonschema:"有钟点的安排：结束（RFC 3339，带时区偏移）；主人没说就不填"`
	Location     string `json:"location,omitempty" jsonschema:"地点（主人说了才填）"`
	Notes        string `json:"notes,omitempty" jsonschema:"备注（主人说了要记的细节）"`
	RRule        string `json:"rrule,omitempty" jsonschema:"重复的安排：RFC 5545 的重复规则一行（例如 FREQ=WEEKLY;BYDAY=WE）；一次的不填"`
	AlertMinutes []int  `json:"alert_minutes,omitempty" jsonschema:"主人要提前提醒时：提前几分钟（0 = 到点时，可以有几个）；主人没说就不填"`
}

// calendarInput 把参数换成日程：date、start 正好一个；全天的日期按那一天（结束是最后一天的第二天）；提醒在终端、手机都响。
func (in addCalendarEventInput) calendarInput() (calendar.Input, error) {
	input := calendar.Input{Title: in.Title, Location: in.Location, Notes: in.Notes, Rule: in.RRule}
	switch {
	case (in.Date == "") == (in.Start == ""):
		return calendar.Input{}, errors.New("date（全天）、start（有钟点）正好填一个")
	case in.Date != "":
		day, err := time.Parse(time.DateOnly, in.Date)
		if err != nil {
			return calendar.Input{}, errors.New("date 要写成 YYYY-MM-DD")
		}
		input.AllDay, input.Start, input.End = true, day, day.AddDate(0, 0, 1)
		if in.EndDate != "" {
			last, err := time.Parse(time.DateOnly, in.EndDate)
			if err != nil || last.Before(day) {
				return calendar.Input{}, errors.New("end_date 要写成 YYYY-MM-DD，而且不早于 date")
			}
			input.End = last.AddDate(0, 0, 1)
		}
	default:
		start, err := time.Parse(time.RFC3339, in.Start)
		if err != nil {
			return calendar.Input{}, errors.New("start 要是 RFC 3339 的时间、带时区偏移")
		}
		input.Start, input.End = start, start
		if in.End != "" {
			if input.End, err = time.Parse(time.RFC3339, in.End); err != nil {
				return calendar.Input{}, errors.New("end 要是 RFC 3339 的时间、带时区偏移")
			}
		}
	}
	for _, minutes := range in.AlertMinutes {
		input.Alerts = append(input.Alerts, time.Duration(minutes)*time.Minute)
	}
	input.AlertTerminal, input.AlertPhone = len(input.Alerts) > 0, len(input.Alerts) > 0
	return input, nil
}

type calendarEventJSON struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Start        string `json:"start"`         // 定时的：当地时间；全天的：日期
	End          string `json:"end,omitempty"` // 定时的：结束；全天连着好几天的：最后一天
	AllDay       bool   `json:"all_day,omitempty"`
	Location     string `json:"location,omitempty"`
	Notes        string `json:"notes,omitempty"`
	RRule        string `json:"rrule,omitempty"`
	AlertMinutes []int  `json:"alert_minutes,omitempty"`
}

type calendarEventOutput struct {
	Event calendarEventJSON `json:"event"`
}

func eventView(event calendar.Event, location *time.Location) calendarEventJSON {
	view := calendarEventJSON{ID: event.ID, Title: event.Title, AllDay: event.AllDay, Location: event.Location, Notes: event.Notes, RRule: event.Rule}
	if event.AllDay {
		view.Start = event.Start.Format(time.DateOnly)
		if last := event.End.AddDate(0, 0, -1); last.After(event.Start) {
			view.End = last.Format(time.DateOnly)
		}
	} else {
		view.Start = event.Start.In(location).Format(time.RFC3339)
		if event.End.After(event.Start) {
			view.End = event.End.In(location).Format(time.RFC3339)
		}
	}
	for _, lead := range event.Alerts {
		view.AlertMinutes = append(view.AlertMinutes, int(lead/time.Minute))
	}
	return view
}

type deleteCalendarEventInput struct {
	ID    string `json:"id" jsonschema:"日程的编号（查日程结果里的 id）"`
	Scope string `json:"scope,omitempty" jsonschema:"重复的安排删到哪：this 只删这一次、future 这一次和以后；整个都删不填"`
	At    string `json:"at,omitempty" jsonschema:"scope 是 this、future 时：那一次的 start（照查日程的结果原样填）"`
}

// scope 把参数换成删到哪：this、future 要带那一次的开始（定时的是 RFC 3339，全天的是日期）。
func (in deleteCalendarEventInput) scope() (calendar.Scope, error) {
	switch in.Scope {
	case "", calendar.ScopeAll:
		return calendar.Scope{Kind: calendar.ScopeAll}, nil
	case calendar.ScopeThis, calendar.ScopeFuture:
	default:
		return calendar.Scope{}, errors.New("scope 只能是 this、future，或者不填（整个都删）")
	}
	if at, err := time.Parse(time.RFC3339, in.At); err == nil {
		return calendar.Scope{Kind: in.Scope, At: at}, nil
	}
	if day, err := time.Parse(time.DateOnly, in.At); err == nil {
		return calendar.Scope{Kind: in.Scope, At: day}, nil
	}
	return calendar.Scope{}, errors.New("scope 是 this、future 时 at 要填那一次的 start（照查日程的结果原样填）")
}

type deleteCalendarEventOutput struct {
	Deleted bool `json:"deleted"`
}
