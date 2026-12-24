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
	"github.com/bukahou/haro/internal/changeview"
)

// 日程的工具名（只在这里定义一处）。
const (
	ListCalendarTool        = "list_calendar"
	AddCalendarEventTool    = "add_calendar_event"
	UpdateCalendarEventTool = "update_calendar_event"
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
	Get(ctx context.Context, person, id string) (calendar.Event, error)
	OccurrencesWithin(ctx context.Context, person string, from, to time.Time, total int) ([]calendar.Occurrence, error)
	Add(ctx context.Context, person string, input calendar.Input) (calendar.Saved, error)
	Edit(ctx context.Context, person, id string, patch calendar.Patch, scope calendar.Scope) (calendar.Saved, error)
	Preview(ctx context.Context, person, id string, patch calendar.Patch, scope calendar.Scope) (before, after calendar.Event, applied calendar.Scope, err error)
	Removing(ctx context.Context, person, id string, scope calendar.Scope) (calendar.Event, calendar.Scope, error)
	Delete(ctx context.Context, person, id string, scope calendar.Scope) error
}

type listCalendarInput struct {
	From string `json:"from,omitempty" jsonschema:"按时间段查：从什么时候起（RFC 3339，带时区偏移，例如 2026-11-29T00:00:00+09:00；按情况说明里现在的日期和时间算）"`
	To   string `json:"to,omitempty" jsonschema:"按时间段查：到什么时候为止（不含；RFC 3339，带时区偏移）"`
	ID   string `json:"id,omitempty" jsonschema:"知道编号时只看这一条（不用填 from、to）"`
	At   string `json:"at,omitempty" jsonschema:"和 id 一起：重复的日程看哪一次，那一次的开始"`
}

// oneEvent 是编号为 in.ID 的那一条（重复的可以指明哪一次）；没有的、删了的、别人的说「没有」。
func (in listCalendarInput) oneEvent(ctx context.Context, events Calendar) (calendar.Occurrence, error) {
	event, err := events.Get(ctx, brain.SpeakerFrom(ctx), in.ID)
	if errors.Is(err, calendar.ErrNotFound) {
		return calendar.Occurrence{}, brain.NoRetry(errors.New("没有这条日程了（删掉了，或者手机上去掉了）：照实告诉主人"))
	} else if err != nil {
		return calendar.Occurrence{}, err
	}
	at, err := time.Parse(time.RFC3339, in.At)
	if err != nil || event.Rule == "" {
		return calendar.Occurrence{Event: event, Start: event.Start, End: event.End}, nil
	}
	occurrences, err := events.OccurrencesWithin(ctx, brain.SpeakerFrom(ctx), at, at.Add(time.Second), maxCalendarEntries)
	if err != nil {
		return calendar.Occurrence{}, err
	}
	for _, occurrence := range occurrences {
		if occurrence.Event.ID == event.ID && occurrence.Start.Equal(at) {
			return occurrence, nil
		}
	}
	return calendar.Occurrence{}, brain.NoRetry(errors.New("这条日程还在，但是那一次没有了（单独删掉了，或者改了时间）：照实告诉主人；要看改到什么时候，按时间段查"))
}

// entryOf 是交给模型的一次；字是别人写的，这一轮就算看过。
func entryOf(ctx context.Context, occurrence calendar.Occurrence, location *time.Location) calendarEntry {
	event := occurrence.Event
	entry := calendarEntry{Title: event.Title, AllDay: event.AllDay, Location: event.Location, Notes: event.Notes, Calendar: event.CalendarName}
	noteFromOutside(ctx, !event.Editable() || event.FromOutside) // 手机日历同步来的，可能是别人发的邀请
	if event.Editable() {
		entry.ID, entry.RRule, entry.Alerts, entry.Important = event.ID, event.Rule, minutesOf(event.Alerts), event.Important
	}
	if event.AllDay {
		entry.Start = occurrence.Start.Format(time.DateOnly)
		if last := occurrence.End.AddDate(0, 0, -1); last.After(occurrence.Start) {
			entry.End = last.Format(time.DateOnly)
		}
		return entry
	}
	entry.Start = occurrence.Start.In(location).Format(time.RFC3339)
	if occurrence.End.After(occurrence.Start) {
		entry.End = occurrence.End.In(location).Format(time.RFC3339)
	}
	return entry
}

type calendarEntry struct {
	ID        string `json:"id,omitempty"`    // haro 自己的才有（能改、能删）；系统日历同步进来的没有
	RRule     string `json:"rrule,omitempty"` // 重复的才有（haro 自己的）
	Title     string `json:"title"`
	Start     string `json:"start"`         // 定时的：当地时间；全天的：日期
	End       string `json:"end,omitempty"` // 定时的：结束时间；全天连着好几天的：最后一天（含）
	AllDay    bool   `json:"all_day,omitempty"`
	Location  string `json:"location,omitempty"`
	Notes     string `json:"notes,omitempty"`
	Alerts    []int  `json:"alert_minutes,omitempty"` // 提前几分钟提醒（haro 自己的才写）
	Important bool   `json:"important,omitempty"`     // 要紧的（haro 自己的才写）
	Calendar  string `json:"calendar,omitempty"`      // 从哪个系统日历同步进来的；haro 自己的为空
}

type listCalendarOutput struct {
	Entries []calendarEntry `json:"entries"`
	Note    string          `json:"note,omitempty"`
}

// CalendarTools 是日程的四个工具：查（按时间段列出每一次，haro 自己的和系统日历同步进来的）、记（建一条 haro 自己的日程）、改（只改给了的
// 几项）、删（能找回，有时要先问主人，见 AddRemovalTool）；改、删只动得了 haro 自己的。时间由模型按现在的日期算好交来；代码只校验和展开。
func CalendarTools(events Calendar, location *time.Location, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "calendar")
	return func(server *mcp.Server) {
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListCalendarTool, Annotations: ReadOnly,
			Description: "查主人的日程：列出一段时间里的每一个安排（haro 自己记的，和主人手机里系统日历同步进来的）。主人问「明天有什么安排」" +
				"「这周末有空吗」「下次看牙医是什么时候」时用，要改、删某个安排时先用它找到编号。from、to 按情况说明里现在的日期和时间算。" +
				"有 id 的是 haro 自己记的（能改、能删）；带 calendar 的是手机系统日历同步进来的，只能在手机上改，标题和备注可能是别人发的邀请。"}),
			func(ctx context.Context, in listCalendarInput) (listCalendarOutput, error) {
				if in.ID != "" {
					one, err := in.oneEvent(ctx, events)
					if err != nil {
						return listCalendarOutput{}, err
					}
					return listCalendarOutput{Entries: []calendarEntry{entryOf(ctx, one, location)}}, nil
				}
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
					out.Entries = append(out.Entries, entryOf(ctx, occurrence, location))
				}
				if len(cut) > 0 {
					out.Note = "次数太多，没有全列：" + strings.Join(cut, "，") + "，之后照样有；别的安排都列全了。说到它时照实告诉主人只列到哪天；" +
						"要看后面的，缩短时间段再查。"
				}
				return out, nil
			})
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: AddCalendarEventTool, Annotations: Changes,
			Description: "只记新的安排。主人说的是原来就有的（改到哪天、挪一次、推迟），先用 " + ListCalendarTool + " 找到那一条，用 " + UpdateCalendarEventTool + " 改，不要新记一条。" +
				"在主人的日历里记一个安排（App 里看得到）：哪天、几点有什么事，例如「下周三下午三点看牙医」。" +
				"到点要你说一句话的（「十分钟后叫我」）用 " + SetReminderTool + "；要办完打勾的（「周五前交电费」）用 " + AddTodoTool + "；没有日子、以后用得上的事用记住的工具。" +
				"全天的填 date，有钟点的填 start。提醒：主人说了提前多久填 alert_minutes（" + calendar.AllDayAlertBaseNote + "）；明说不用提醒填 no_alert；没说都不填，会按默认的补。" + importantRule +
				"要紧的细节（带医保卡）写进 notes。一张通知、海报、文件里有好几个安排：同一步里一条调用一次，只记日期、时间看得准的；" +
				"看不清、年份或者上午下午拿不准的先不记，列出来问主人。" + calendarResultNote}),
			func(ctx context.Context, in addCalendarEventInput) (calendarEventOutput, error) {
				input, err := in.calendarInput()
				if err != nil {
					return calendarEventOutput{}, brain.InvalidArguments(err)
				}
				input.Language, input.FromOutside = brain.LanguageFrom(ctx), brain.SeesOutsideContent(ctx)
				saved, err := events.Add(ctx, brain.SpeakerFrom(ctx), input)
				logger.Info("记日程", "id", saved.Event.ID, "all_day", input.AllDay, "repeats", input.Rule != "", "alerts", len(saved.Event.Alerts),
					"conflicts", len(saved.Conflicts), "err", err)
				if err != nil {
					return calendarEventOutput{}, calendarFailure(err)
				}
				return savedView(ctx, saved, location), nil
			})
		AddAskedChangeTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: UpdateCalendarEventTool,
			Description: "改 haro 记的一个安排：id 用 " + ListCalendarTool + "、记日程结果里的，只填要改的几项（改开始、没填结束的，时长不变）。" +
				"手机日历同步进来的没有 id，改不了：请主人在手机日历里改。重复的安排必须填 scope 和 at；主人没说清是只改这一次还是以后都改，先问他，不要自己定。" +
				"挪到别的星期几、以后都改的，rrule 也一起给。结果和记日程的一样说；只改了几次的会另建一条，之后用结果里的新 id。"}),
			func(ctx context.Context, in updateCalendarEventInput) ([]brain.ActionItem, error) {
				patch, scope, err := in.patch()
				if err != nil {
					return nil, brain.InvalidArguments(err)
				}
				patch.FromOutside = brain.SeesOutsideContent(ctx)
				before, after, scope, err := events.Preview(ctx, brain.SpeakerFrom(ctx), in.ID, patch, scope)
				if err != nil {
					return nil, calendarFailure(err)
				}
				return eventEditItems(before, after, scope, location), nil
			},
			func(ctx context.Context, in updateCalendarEventInput) (calendarEventOutput, error) {
				patch, scope, err := in.patch()
				if err != nil {
					return calendarEventOutput{}, brain.InvalidArguments(err)
				}
				patch.FromOutside = brain.SeesOutsideContent(ctx)
				saved, err := events.Edit(ctx, brain.SpeakerFrom(ctx), in.ID, patch, scope)
				logger.Info("改日程", "id", in.ID, "scope", scope.Kind, "now", saved.Event.ID, "conflicts", len(saved.Conflicts), "err", err)
				if err != nil {
					return calendarEventOutput{}, calendarFailure(err)
				}
				return savedView(ctx, saved, location), nil
			})
		AddRemovalTool(server, &mcp.Tool{Name: DeleteCalendarEventTool,
			Description: "按编号删 haro 记的一个安排。先用 " + ListCalendarTool + " 找到 id（手机系统日历同步进来的没有 id，删不了，请主人在手机上删）。" +
				"重复的安排必须填 scope（只删这一次 this、这一次和以后 future，at 照 " + ListCalendarTool + " 结果里那一次的 start 原样填；整个系列 all）；" +
				"主人没说清删哪几次，先问他，不要自己定。"},
			func(ctx context.Context, in deleteCalendarEventInput) ([]brain.ActionItem, error) {
				scope, err := scopeOf(in.Scope, in.At)
				if err != nil {
					return nil, brain.InvalidArguments(err)
				}
				event, scope, err := events.Removing(ctx, brain.SpeakerFrom(ctx), in.ID, scope)
				if err != nil {
					return nil, calendarFailure(err)
				}
				return []brain.ActionItem{changeview.EventItem(event, scope)}, nil
			},
			func(ctx context.Context, in deleteCalendarEventInput) (deleteCalendarEventOutput, error) {
				scope, err := scopeOf(in.Scope, in.At)
				if err != nil {
					return deleteCalendarEventOutput{}, brain.InvalidArguments(err)
				}
				err = events.Delete(ctx, brain.SpeakerFrom(ctx), in.ID, scope)
				logger.Info("删日程", "id", in.ID, "scope", scope.Kind, "err", err)
				if err != nil {
					return deleteCalendarEventOutput{}, calendarFailure(err)
				}
				return deleteCalendarEventOutput{Deleted: true}, nil
			})
	}
}

// eventEditItems 是给主人看的一次修改：动的是哪一条，每一项改成什么。
func eventEditItems(before, after calendar.Event, scope calendar.Scope, location *time.Location) []brain.ActionItem {
	return append([]brain.ActionItem{changeview.EventItem(before, scope)}, changeview.EventFields(before, after, scope, location)...)
}

// calendarResultNote 是记、改日程的结果怎么跟主人说。
const calendarResultNote = "说完办了什么，再按结果顺口说会在什么时候提醒（next_alerts，没有就是不提醒）、和哪些安排时间撞了（conflicts；照样记下了）。"

// calendarFailure 把日历的错误换成交给模型的：编号不对、参数不合规的叫它改正再调。
func calendarFailure(err error) error {
	switch {
	case errors.Is(err, calendar.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的日程：先用 " + ListCalendarTool + " 找到 id"))
	case errors.Is(err, calendar.ErrReadOnly):
		return brain.InvalidArguments(errors.New("这是手机系统日历同步进来的安排，haro 动不了：请主人在手机日历里改"))
	case errors.Is(err, calendar.ErrScopeNeeded):
		return brain.InvalidArguments(errors.New("这是重复的，要填 scope：主人没说清是只这一次、还是以后都算的话，先问他"))
	case errors.Is(err, calendar.ErrInvalid):
		return brain.InvalidArguments(err)
	}
	return err
}

// listedAt 是一次的日期和钟点（全天的只有日期），当地时间。
func listedAt(occurrence calendar.Occurrence, location *time.Location) string {
	if occurrence.Event.AllDay {
		return occurrence.Start.Format(time.DateOnly)
	}
	return occurrence.Start.In(location).Format("2006-01-02 15:04")
}

// calendarTime 是日程的时间写法：全天的填日期，有钟点的填时刻（记、改共用）。
type calendarTime struct {
	Date    string `json:"date,omitempty" jsonschema:"全天的：哪一天（YYYY-MM-DD）。和 start 二选一"`
	EndDate string `json:"end_date,omitempty" jsonschema:"全天连着好几天的：最后一天（含）"`
	Start   string `json:"start,omitempty" jsonschema:"有钟点的：开始（RFC 3339，带时区偏移，例如 2026-12-03T15:00:00+09:00）"`
	End     string `json:"end,omitempty" jsonschema:"有钟点的：结束（同上）；主人没说就不填"`
}

// when 把写法换成开始、结束：没写的是零值。
func (in calendarTime) when() (calendar.When, error) {
	var when calendar.When
	var err error
	switch {
	case (in.Date != "" || in.EndDate != "") && (in.Start != "" || in.End != ""):
		return when, errors.New("全天的填 date、end_date，有钟点的填 start、end，不要混着填")
	case in.Date != "" || in.EndDate != "":
		when.AllDay = true
		if in.Date != "" {
			if when.Start, err = time.Parse(time.DateOnly, in.Date); err != nil {
				return when, errors.New("date 要写成 YYYY-MM-DD")
			}
		}
		if in.EndDate != "" {
			last, err := time.Parse(time.DateOnly, in.EndDate)
			if err != nil || last.Before(when.Start) {
				return when, errors.New("end_date 要写成 YYYY-MM-DD，而且不早于 date")
			}
			when.End = last.AddDate(0, 0, 1)
		}
	default:
		if in.Start != "" {
			if when.Start, err = time.Parse(time.RFC3339, in.Start); err != nil {
				return when, errors.New("start 要是 RFC 3339 的时间、带时区偏移")
			}
		}
		if in.End != "" {
			if when.End, err = time.Parse(time.RFC3339, in.End); err != nil {
				return when, errors.New("end 要是 RFC 3339 的时间、带时区偏移")
			}
		}
	}
	return when, nil
}

type addCalendarEventInput struct {
	Title string `json:"title" jsonschema:"标题：简短，用主人说话的语言（例如「看牙医」）"`
	calendarTime
	Location          string `json:"location,omitempty" jsonschema:"地点（主人说了才填）"`
	Notes             string `json:"notes,omitempty" jsonschema:"备注（主人说了要记的细节）"`
	RRule             string `json:"rrule,omitempty" jsonschema:"重复的：RFC 5545 的重复规则一行（例如 FREQ=WEEKLY;BYDAY=WE）"`
	AlertMinutes      []int  `json:"alert_minutes,omitempty" jsonschema:"主人说了提前多久提醒：提前几分钟（0 = 到点时，可以有几个）"`
	NoAlert           bool   `json:"no_alert,omitempty" jsonschema:"主人明说不用提醒"`
	ExtraAlertMinutes []int  `json:"extra_alert_minutes,omitempty" jsonschema:"主人没说提醒，但要准备或出远门：你觉得该在默认的之外再早提醒一次时填"`
	Important         bool   `json:"important,omitempty" jsonschema:"要紧的才填 true（什么算要紧见工具说明）"`
}

// calendarInput 把参数换成日程：date、start 正好一个（没说结束的，全天是一天、有钟点的没有时长）；提醒在终端、手机都响。
func (in addCalendarEventInput) calendarInput() (calendar.Input, error) {
	if (in.Date == "") == (in.Start == "") {
		return calendar.Input{}, errors.New("date（全天）、start（有钟点）正好填一个")
	}
	when, err := in.when()
	if err != nil {
		return calendar.Input{}, err
	}
	input := calendar.Input{Title: in.Title, Location: in.Location, Notes: in.Notes, Rule: in.RRule, Start: when.Start, End: when.End, AllDay: when.AllDay,
		Important: &in.Important}
	if input.End.IsZero() {
		input.End = input.Start // 全天的由日历补成一天
	}
	said := len(in.AlertMinutes) > 0
	switch {
	case said && in.NoAlert, len(in.ExtraAlertMinutes) > 0 && (said || in.NoAlert):
		return calendar.Input{}, errors.New("alert_minutes（主人说了提前多久）、no_alert（明说不用）、extra_alert_minutes（没说、你想多加一次）只能填一个")
	case said:
		input.Alerts, input.AlertTerminal, input.AlertPhone = leadsOf(in.AlertMinutes), true, true
	case !in.NoAlert:
		input.Alerts, input.DefaultAlerts = leadsOf(in.ExtraAlertMinutes), true
	}
	return input, nil
}

func leadsOf(minutes []int) []time.Duration {
	var leads []time.Duration
	for _, minute := range minutes {
		leads = append(leads, time.Duration(minute)*time.Minute)
	}
	return leads
}

func minutesOf(leads []time.Duration) []int {
	var minutes []int
	for _, lead := range leads {
		minutes = append(minutes, int(lead/time.Minute))
	}
	return minutes
}

type updateCalendarEventInput struct {
	ID    string `json:"id" jsonschema:"日程的编号"`
	Scope string `json:"scope,omitempty" jsonschema:"重复的改哪几次：this 只这一次、future 这一次和以后、all 整个系列"`
	At    string `json:"at,omitempty" jsonschema:"重复的：说的是哪一次，照查日程结果里那一次的 start 原样填；新的时间也按这一次的写"`
	Title string `json:"title,omitempty" jsonschema:"新的标题"`
	calendarTime
	Location     *string `json:"location,omitempty" jsonschema:"新的地点；空串 = 去掉"`
	Notes        *string `json:"notes,omitempty" jsonschema:"新的备注（整段换掉，原来的要留就一起写上）；空串 = 去掉"`
	RRule        *string `json:"rrule,omitempty" jsonschema:"新的重复规则；空串 = 不再重复"`
	AlertMinutes []int   `json:"alert_minutes,omitempty" jsonschema:"提醒改成提前几分钟（整组换掉）"`
	NoAlert      bool    `json:"no_alert,omitempty" jsonschema:"不用提醒了"`
	Important    *bool   `json:"important,omitempty" jsonschema:"改成要紧（true）、不要紧（false）"`
}

// patch 把参数换成要改的几项和管到哪；一项都没给时报错。
func (in updateCalendarEventInput) patch() (calendar.Patch, calendar.Scope, error) {
	scope, err := scopeOf(in.Scope, in.At)
	if err != nil {
		return calendar.Patch{}, scope, err
	}
	patch := calendar.Patch{Location: in.Location, Notes: in.Notes, Rule: in.RRule, Important: in.Important}
	if in.Title != "" {
		patch.Title = &in.Title
	}
	if in.calendarTime != (calendarTime{}) {
		when, err := in.when()
		if err != nil {
			return patch, scope, err
		}
		patch.When = &when
	}
	switch leads := leadsOf(in.AlertMinutes); {
	case len(leads) > 0 && in.NoAlert:
		return patch, scope, errors.New("alert_minutes 和 no_alert 只能填一个")
	case len(leads) > 0 || in.NoAlert:
		patch.Alerts = &leads
	}
	if patch == (calendar.Patch{}) {
		return patch, scope, errors.New("要改什么没有填")
	}
	return patch, scope, nil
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
	Important    bool   `json:"important,omitempty"`
}

type calendarEventOutput struct {
	Event      calendarEventJSON  `json:"event"`
	NextAlerts []string           `json:"next_alerts,omitempty"` // 接下来各在什么时候提醒（每个提醒的下一次）
	Conflicts  []calendarConflict `json:"conflicts,omitempty"`   // 时间撞上的安排
}

type calendarConflict struct {
	Title    string `json:"title"`
	Start    string `json:"start"`
	End      string `json:"end,omitempty"`
	Calendar string `json:"calendar,omitempty"` // 从哪个系统日历同步进来的
}

func savedView(ctx context.Context, saved calendar.Saved, location *time.Location) calendarEventOutput {
	out := calendarEventOutput{Event: eventView(ctx, saved.Event, location)}
	for _, at := range saved.NextAlerts {
		out.NextAlerts = append(out.NextAlerts, at.In(location).Format(time.RFC3339))
	}
	for _, conflict := range saved.Conflicts {
		noteFromOutside(ctx, conflict.Calendar != "" || conflict.FromOutside) // 手机日历同步来的，标题是别人写的
		view := calendarConflict{Title: conflict.Title, Start: conflict.Start.In(location).Format(time.RFC3339), Calendar: conflict.Calendar}
		if conflict.End.After(conflict.Start) {
			view.End = conflict.End.In(location).Format(time.RFC3339)
		}
		out.Conflicts = append(out.Conflicts, view)
	}
	return out
}

// eventView 是交给模型的一条日程；字是别人写的，这一轮就算看过。
func eventView(ctx context.Context, event calendar.Event, location *time.Location) calendarEventJSON {
	noteFromOutside(ctx, event.FromOutside)
	view := calendarEventJSON{ID: event.ID, Title: event.Title, AllDay: event.AllDay, Location: event.Location, Notes: event.Notes, RRule: event.Rule, Important: event.Important}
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
	view.AlertMinutes = minutesOf(event.Alerts)
	return view
}

type deleteCalendarEventInput struct {
	ID    string `json:"id" jsonschema:"日程的编号（查日程结果里的 id）"`
	Scope string `json:"scope,omitempty" jsonschema:"重复的安排删到哪：this 只这一次、future 这一次和以后、all 整个系列"`
	At    string `json:"at,omitempty" jsonschema:"scope 是 this、future 时：那一次的 start（照查日程的结果原样填）"`
}

// scopeOf 把参数换成管到哪：this、future 要带那一次的开始（定时的是 RFC 3339，全天的是日期），all 可以带。
func scopeOf(kind, at string) (calendar.Scope, error) {
	scope := calendar.Scope{Kind: kind}
	switch kind {
	case "", calendar.ScopeAll, calendar.ScopeThis, calendar.ScopeFuture:
	default:
		return scope, errors.New("scope 只能是 this、future、all")
	}
	if at == "" {
		if kind == calendar.ScopeThis || kind == calendar.ScopeFuture {
			return scope, errors.New("scope 是 this、future 时 at 要填那一次的 start（照查日程的结果原样填）")
		}
		return scope, nil
	}
	var err error
	if scope.At, err = time.Parse(time.RFC3339, at); err != nil {
		if scope.At, err = time.Parse(time.DateOnly, at); err != nil {
			return scope, errors.New("at 要照查日程结果里那一次的 start 原样填")
		}
	}
	return scope, nil
}

type deleteCalendarEventOutput struct {
	Deleted bool `json:"deleted"`
}
