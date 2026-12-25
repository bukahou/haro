package tools

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/reminders"
)

// ReminderDesk 是提醒的工具要用的（calendar.ReminderDesk 实现：提醒存成日程）。
type ReminderDesk interface {
	Set(ctx context.Context, person string, request reminders.Request) (reminders.Reminder, error)
	Update(ctx context.Context, person string, id int64, edit reminders.Edit, scope string) (reminders.Reminder, error)
	Preview(ctx context.Context, person string, id int64, edit reminders.Edit, scope string) (before, after calendar.Event, applied calendar.Scope, err error)
	List(ctx context.Context, person string, withCancelled bool) (reminders.Listing, error)
	Cancel(ctx context.Context, person string, id int64) (reminders.Reminder, error)
	Restore(ctx context.Context, person string, id int64) (reminders.Reminder, error)
	Location() *time.Location
	Now() time.Time
}

// 提醒的工具名（只在这里定义一处）。
const (
	SetReminderTool     = "set_reminder"
	ListRemindersTool   = "list_reminders"
	UpdateReminderTool  = "update_reminder"
	CancelReminderTool  = "cancel_reminder"
	RestoreReminderTool = "restore_reminder"
)

// importantRule 是什么算要紧，写给模型看（定提醒、记日程共用）。
const importantRule = "误了就补不回来的（吃药、赶车、接人）important 填 true：说完没人应，过几分钟你会再说一遍；拿不准的不填；主人说要紧就填。"

// ReminderTools 是提醒的五个工具：定、查、改、取消（能找回，有时要先问主人，见 AddRemovalTool）、恢复。时间由模型算好交来（多少秒以后，或带时区的
// RFC 3339），重复规则用 RFC 5545 的 RRULE；代码只校验和推算，不理解「明早」「每周一」这样的话。
// 提醒按人记：只能查、取消、恢复自己的。
func ReminderTools(desk ReminderDesk, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "reminders")
	return func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: SetReminderTool, Annotations: Changes,
			Description: "定一个提醒：到点由你主动说出来（睡着时也会说）。主人说「十分钟后叫我」「明早七点提醒我吃药」「每周一提醒我倒垃圾」时用。" +
				"text 写到点时要直接对主人说的完整一句话，用主人说话的语言（例如「该吃药了」）。" +
				"时间二选一：after_seconds（多少秒以后，「十分钟后」这种用它）；at（RFC 3339，带时区偏移，例如 2026-11-27T07:00:00+09:00，" +
				"「明早七点」这种用它，按情况说明里现在的日期和时间算）。每天、每周这种重复的再加 rrule（RFC 5545，例如 FREQ=DAILY、" +
				"FREQ=WEEKLY;BYDAY=MO），第一次到点的时间用 at 给。" + importantRule + "定好后简短告诉主人什么时候提醒；这不是记事，不用说「记下了」。" +
				"哪天几点有什么事（看牙医、开会）是安排，用 " + AddCalendarEventTool + "（它会提前提醒）；要办完打勾的用 " + AddTodoTool + "。"},
			func(ctx context.Context, in setReminderInput) (reminderOutput, error) {
				request := reminders.Request{Text: in.Text, Rule: in.RRule, Important: in.Important, FromOutside: brain.SeesOutsideContent(ctx)}
				if in.AfterSeconds != nil {
					request.After = time.Duration(*in.AfterSeconds) * time.Second
				}
				var err error
				if request.At, err = reminderTime(in.At); err != nil {
					return reminderOutput{}, err
				}
				reminder, err := desk.Set(ctx, brain.SpeakerFrom(ctx), request)
				logger.Info("定提醒", "id", reminder.ID, "err", err)
				if err != nil {
					return reminderOutput{}, err
				}
				return reminderOutput{Reminder: reminderView(ctx, reminder, desk)}, nil
			})
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListRemindersTool, Annotations: ReadOnly,
			Description: "列出主人在用的提醒（带编号，按下一次到点排；in_seconds 是离下一次到点还有多少秒）。" +
				"主人问有哪些提醒、还有多久、要取消或改某个提醒时，先用它找到编号。" +
				"带 event_id 的是日程带的提醒，要改用 " + UpdateCalendarEventTool + " 改那条日程。主人要找回取消了的提醒时 include_cancelled 填 true。"}),
			func(ctx context.Context, in listRemindersInput) (reminderListOutput, error) {
				listing, err := desk.List(ctx, brain.SpeakerFrom(ctx), in.IncludeCancelled)
				if err != nil {
					return reminderListOutput{}, err
				}
				out := reminderListOutput{Reminders: []reminderJSON{}}
				for _, reminder := range listing.Active {
					out.Reminders = append(out.Reminders, reminderView(ctx, reminder, desk))
				}
				if in.IncludeCancelled {
					out.Cancelled = []reminderJSON{}
					for _, reminder := range listing.Cancelled {
						out.Cancelled = append(out.Cancelled, reminderView(ctx, reminder, desk))
					}
				}
				return out, nil
			})
		AddAskedChangeTool(server, &mcp.Tool{Name: UpdateReminderTool,
			Description: "改一个在用的提醒：时间、到点说的话、重复规则、要不要紧，只填要改的。id 用 " + ListRemindersTool + "、定提醒结果里的；时间的写法和定提醒一样，" +
				"是下一次改到什么时候。重复的必须填 scope；主人没说清是只改下一次还是以后都改，先问他。改好后告诉主人什么时候提醒，之后用结果里的 id。"},
			func(ctx context.Context, in updateReminderInput) ([]brain.ActionItem, error) {
				edit, err := in.edit(desk.Now())
				if err != nil {
					return nil, brain.InvalidArguments(err)
				}
				edit.FromOutside = brain.SeesOutsideContent(ctx)
				before, after, scope, err := desk.Preview(ctx, brain.SpeakerFrom(ctx), in.ID, edit, in.Scope)
				if err != nil {
					return nil, updateReminderFailure(err)
				}
				return eventEditItems(before, after, scope, desk.Location()), nil
			},
			func(ctx context.Context, in updateReminderInput) (reminderOutput, error) {
				edit, err := in.edit(desk.Now())
				if err != nil {
					return reminderOutput{}, brain.InvalidArguments(err)
				}
				edit.FromOutside = brain.SeesOutsideContent(ctx)
				reminder, err := desk.Update(ctx, brain.SpeakerFrom(ctx), in.ID, edit, in.Scope)
				logger.Info("改提醒", "id", in.ID, "scope", in.Scope, "now", reminder.ID, "err", err)
				if err != nil {
					return reminderOutput{}, updateReminderFailure(err)
				}
				return reminderOutput{Reminder: reminderView(ctx, reminder, desk)}, nil
			})
		AddRemovalTool(server, &mcp.Tool{Name: CancelReminderTool,
			Description: "按编号取消提醒（取消后可以恢复），一次可以取消多个。先用 " + ListRemindersTool + " 找到编号。" +
				"结果里 not_found 是没有的编号，要如实告诉主人。"},
			func(ctx context.Context, in cancelRemindersInput) ([]brain.ActionItem, error) {
				if len(in.IDs) == 0 {
					return nil, brain.InvalidArguments(errors.New("ids 不能为空：要说清楚取消哪几个"))
				}
				listing, err := desk.List(ctx, brain.SpeakerFrom(ctx), false)
				var items []brain.ActionItem
				for _, id := range uniqueIDs(in.IDs) {
					for _, reminder := range listing.Active {
						if reminder.ID == id {
							items = append(items, reminderItem(reminder))
						}
					}
				}
				return items, err
			},
			func(ctx context.Context, in cancelRemindersInput) (cancelRemindersOutput, error) {
				out := cancelRemindersOutput{Cancelled: []reminderJSON{}, NotFound: []int64{}}
				for _, id := range uniqueIDs(in.IDs) {
					reminder, err := desk.Cancel(ctx, brain.SpeakerFrom(ctx), id)
					logger.Info("取消提醒", "id", id, "err", err)
					switch {
					case errors.Is(err, reminders.ErrNotFound):
						out.NotFound = append(out.NotFound, id)
					case err != nil:
						return out, err
					default:
						out.Cancelled = append(out.Cancelled, reminderView(ctx, reminder, desk))
					}
				}
				return out, nil
			})
		AddTool(server, &mcp.Tool{Name: RestoreReminderTool, Annotations: Changes,
			Description: "按编号恢复一个取消了的提醒。先用 " + ListRemindersTool + "（include_cancelled 填 true）找到编号。" +
				"一次性的提醒时间已经过了就恢复不了，告诉主人要重新定。"},
			func(ctx context.Context, in restoreReminderInput) (reminderOutput, error) {
				reminder, err := desk.Restore(ctx, brain.SpeakerFrom(ctx), in.ID)
				logger.Info("恢复提醒", "id", in.ID, "err", err)
				if errors.Is(err, reminders.ErrNotFound) {
					return reminderOutput{}, brain.InvalidArguments(errors.New("没有这个编号的取消了的提醒"))
				}
				if err != nil {
					return reminderOutput{}, err
				}
				return reminderOutput{Reminder: reminderView(ctx, reminder, desk)}, nil
			})
	}
}

// reminderItem 是给主人看的一条提醒；取消重复的是整个都不再响。
func reminderItem(reminder reminders.Reminder) brain.ActionItem {
	item := brain.ActionItem{Label: reminder.Text, At: reminder.NextAt, FromOutside: reminder.FromOutside}
	if reminder.Rule != "" {
		item.Scope = calendar.ScopeAll
	}
	return item
}

// reminderTime 解析提醒的时间；没填是零值。
func reminderTime(text string) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, brain.InvalidArguments(errors.New("at 要是 RFC 3339 的时间、带时区偏移（例如 2026-11-27T07:00:00+09:00）"))
	}
	return at, nil
}

// edit 把参数换成要改的几项；now 是 after_seconds 从什么时候起算。
func (in updateReminderInput) edit(now time.Time) (reminders.Edit, error) {
	edit := reminders.Edit{Rule: in.RRule, Important: in.Important}
	if in.Text != "" {
		edit.Text = &in.Text
	}
	var err error
	if edit.At, err = reminderTime(in.At); err != nil {
		return edit, err
	}
	if in.AfterSeconds != nil {
		if in.At != "" {
			return edit, errors.New("after_seconds 和 at 只能填一个")
		}
		edit.At = now.Add(time.Duration(*in.AfterSeconds) * time.Second)
	}
	if edit == (reminders.Edit{}) {
		return edit, errors.New("要改什么没有填")
	}
	switch in.Scope {
	case "", calendar.ScopeThis, calendar.ScopeAll:
		return edit, nil
	}
	return edit, errors.New("scope 只能是 this（只改下一次）、all（以后都改）")
}

// updateReminderFailure 把改提醒的错误换成交给模型的：说清该改哪个参数、该用哪个工具。
func updateReminderFailure(err error) error {
	switch {
	case errors.Is(err, reminders.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的在用的提醒：先用 " + ListRemindersTool + " 找到编号"))
	case errors.Is(err, calendar.ErrOfEvent):
		return brain.InvalidArguments(errors.New("这是一条日程带的提醒：用 " + UpdateCalendarEventTool + " 改那条日程（event_id）的 alert_minutes"))
	case errors.Is(err, calendar.ErrScopeNeeded):
		return brain.InvalidArguments(errors.New("这是重复的提醒，要填 scope：主人没说清是只改下一次还是以后都改的话，先问他"))
	case errors.Is(err, calendar.ErrInvalid), errors.Is(err, calendar.ErrReminderEnded):
		return brain.InvalidArguments(err)
	}
	return err
}

type updateReminderInput struct {
	ID           int64   `json:"id" jsonschema:"提醒的编号"`
	Text         string  `json:"text,omitempty" jsonschema:"新的、到点时要说的完整一句话"`
	AfterSeconds *int64  `json:"after_seconds,omitempty" jsonschema:"改到多少秒以后（和 at 二选一）"`
	At           string  `json:"at,omitempty" jsonschema:"改到什么时候：RFC 3339，带时区偏移"`
	RRule        *string `json:"rrule,omitempty" jsonschema:"新的重复规则；空串 = 不再重复"`
	Important    *bool   `json:"important,omitempty" jsonschema:"改成要紧（true）、不要紧（false）"`
	Scope        string  `json:"scope,omitempty" jsonschema:"重复的改哪几次：this 只改下一次、all 以后都改"`
}

type setReminderInput struct {
	Text         string `json:"text" jsonschema:"到点时要直接对主人说的完整一句话（主人说话的语言）"`
	AfterSeconds *int64 `json:"after_seconds,omitempty" jsonschema:"多少秒以后提醒（和 at 二选一）"`
	At           string `json:"at,omitempty" jsonschema:"什么时候提醒：RFC 3339，带时区偏移（和 after_seconds 二选一）"`
	RRule        string `json:"rrule,omitempty" jsonschema:"重复规则（RFC 5545 RRULE，例如 FREQ=DAILY）；不重复就不填"`
	Important    bool   `json:"important,omitempty" jsonschema:"要紧的才填 true（什么算要紧见工具说明）"`
}

type listRemindersInput struct {
	IncludeCancelled bool `json:"include_cancelled,omitempty" jsonschema:"同时列出最近取消的（找回用）"`
}

type cancelRemindersInput struct {
	IDs []int64 `json:"ids" jsonschema:"要取消的提醒的编号（list_reminders 结果里的 id），一次可以多个"`
}

type restoreReminderInput struct {
	ID int64 `json:"id" jsonschema:"要恢复的提醒的编号（list_reminders 带上 include_cancelled 时结果里的 id）"`
}

// reminderJSON 是交给模型的一条提醒（时间按服务端的时区写）。
type reminderJSON struct {
	ID          int64  `json:"id"`
	Text        string `json:"text"`
	NextAt      string `json:"next_at,omitempty"`      // 下一次到点；不会再到点时不写
	NextWeekday string `json:"next_weekday,omitempty"` // 那天是星期几：离得远的日子模型自己推会错
	InSeconds   *int64 `json:"in_seconds,omitempty"`   // 离下一次到点还有多少秒（在用的才有）
	RRule       string `json:"rrule,omitempty"`
	Important   bool   `json:"important,omitempty"`
	EventID     string `json:"event_id,omitempty"` // 是一条日程带的提醒时：那条日程的编号
	CancelledAt string `json:"cancelled_at,omitempty"`
}

type reminderOutput struct {
	Reminder reminderJSON `json:"reminder"`
}

type reminderListOutput struct {
	Reminders []reminderJSON `json:"reminders"`
	Cancelled []reminderJSON `json:"cancelled,omitempty"`
}

type cancelRemindersOutput struct {
	Cancelled []reminderJSON `json:"cancelled"`
	NotFound  []int64        `json:"not_found"`
}

// reminderView 是交给模型的一条提醒；要说的话是别人写的，这一轮就算看过。
func reminderView(ctx context.Context, reminder reminders.Reminder, desk ReminderDesk) reminderJSON {
	noteFromOutside(ctx, reminder.FromOutside)
	location := desk.Location()
	view := reminderJSON{ID: reminder.ID, Text: reminder.Text, RRule: reminder.Rule, Important: reminder.Important}
	if reminder.OfEvent {
		view.EventID = reminder.EventID
	}
	if !reminder.NextAt.IsZero() {
		next := reminder.NextAt.In(location)
		view.NextAt, view.NextWeekday = next.Format(time.RFC3339), brain.WeekdayName(next)
		if reminder.Active() {
			in := int64(reminder.NextAt.Sub(desk.Now()).Seconds())
			view.InSeconds = &in
		}
	}
	if !reminder.CancelledAt.IsZero() {
		view.CancelledAt = reminder.CancelledAt.In(location).Format(time.RFC3339)
	}
	return view
}
