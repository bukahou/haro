package appserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/todos"
)

// 要办的：分组、期限和重复怎么说、那个勾能不能点、为什么点不了，都在这里写好，App 直接显示。算哪一组只问 todos.Service（和 haro 说的、催的
// 是同一个判断）。只有日期的期限是家里的时区里的那一天，进出都不换算。

// Todos 是要办的（todos.Service 实现）。
type Todos interface {
	Add(ctx context.Context, person string, input todos.Input) (todos.Todo, error)
	Get(ctx context.Context, person string, id int64) (todos.Todo, error)
	Open(ctx context.Context, person string) ([]todos.Todo, error)
	Done(ctx context.Context, person string, after todos.DonePosition, limit int) ([]todos.Todo, error)
	DoneCount(ctx context.Context, person string) (int, error)
	Edit(ctx context.Context, person string, id int64, patch todos.Patch) (todos.Todo, error)
	CompleteOccurrence(ctx context.Context, person string, id int64, occurrence string) (todos.Completion, error)
	Postpone(ctx context.Context, person string, id int64, occurrence string) (todos.Todo, error)
	Reopen(ctx context.Context, person string, id int64) (todos.Todo, error)
	CheckReopen(ctx context.Context, todo todos.Todo) error
	Delete(ctx context.Context, person string, id int64) (todos.Todo, error)
	Current(todo todos.Todo) todos.Todo
	StandingOf(todo todos.Todo) todos.Standing
	DaysLeft(todo todos.Todo) int
	Today() time.Time
	Location() *time.Location
	NagClocks(quiet quiethours.Hours) []time.Duration
	UpcomingNags(ctx context.Context, person string, until time.Time, language string) ([]todos.UpcomingNag, error)
}

// openStandings 是没办的分几组，照这个顺序给。
var openStandings = []todos.Standing{todos.StandingOverdue, todos.StandingToday, todos.StandingLater, todos.StandingUndated}

// todoWriter 把要办的写成给 App 的样子。
type todoWriter struct {
	server   *Server
	language string
}

func (s *Server) todoWriter(ctx context.Context) todoWriter {
	return todoWriter{server: s, language: s.languageOf(ctx)}
}

func (w todoWriter) say(key string, values map[string]string) string {
	return w.server.texts.say(w.language, key, values)
}

// todo 是能打勾、能取消的一件（列表、详情用）。
func (w todoWriter) todo(ctx context.Context, todo todos.Todo) (appapi.Todo, error) {
	out := w.view(todo)
	if !todo.Done() {
		out.CanToggle = true
		return out, nil
	}
	switch err := w.server.opts.Todos.CheckReopen(ctx, todo); {
	case err == nil:
		out.CanToggle = true
	case errors.Is(err, todos.ErrNextMoved):
		out.ToggleNote = optional(w.say("todo.next_moved", nil))
	default:
		return appapi.Todo{}, err
	}
	return out, nil
}

// view 是一件要办的样子，不看那个勾能不能点（改动卡片里的只用来看）。
func (w todoWriter) view(todo todos.Todo) appapi.Todo {
	out := appapi.Todo{TodoId: todo.ID, Title: todo.Title, Notes: todo.Notes, Rrule: optional(todo.Repeat.Rule), RepeatLabel: optional(w.repeat(todo)),
		Standing: string(w.server.opts.Todos.StandingOf(todo)), CreatedAt: todo.CreatedAt, UpdatedAt: todo.UpdatedAt}
	if !todo.Due.IsZero() {
		out.Due, out.DueDateLabel = dueOf(todo.Due), optional(w.dueDate(todo.Due))
		if !todo.Done() {
			out.DueLabel = optional(w.dueFromNow(todo))
		}
	}
	if todo.Done() {
		at := todo.DoneAt
		out.DoneAt = &at
		out.DoneLabel = optional(w.say("todo.done_at", map[string]string{"time": w.server.opts.Phrases.TimeText(w.language, at, at, false)}))
	}
	return out
}

// repeat 是怎么重复；不重复的为空。
func (w todoWriter) repeat(todo todos.Todo) string {
	if !todo.Repeats() {
		return ""
	}
	return w.server.opts.Phrases.ValueText(w.language, changeview.TodoRepeat(todo, w.server.opts.Todos.Location()))
}

// dueDate 是期限是哪天（有钟点的带上钟点）。
func (w todoWriter) dueDate(due todos.Deadline) string {
	if due.DateOnly {
		return w.server.opts.Phrases.TimeText(w.language, due.At, due.At.AddDate(0, 0, 1), true)
	}
	return w.server.opts.Phrases.TimeText(w.language, due.At, due.At, false)
}

// dueFromNow 是没办的一件的期限离现在多远：过期几天、今天、明天、后天、这周几、下周几（周一算一周的开始），再远的写日期；有钟点的带上钟点
// （过期的不带）。
func (w todoWriter) dueFromNow(todo todos.Todo) string {
	service := w.server.opts.Todos
	days, today := service.DaysLeft(todo), service.Today()
	leftThisWeek := 6 - (int(today.Weekday())+6)%7 // 今天离这个周日还有几天
	weekday := func() map[string]string {
		return map[string]string{"weekday": w.server.opts.Phrases.WeekdayName(w.language, todo.Due.Day(service.Location()).Weekday())}
	}
	var day string
	switch {
	case days == -1:
		return w.say("todo.due.overdue_one", nil)
	case days < 0:
		return w.say("todo.due.overdue", map[string]string{"days": strconv.Itoa(-days)})
	case days == 0:
		day = w.say("todo.due.today", nil)
	case days == 1:
		day = w.say("todo.due.tomorrow", nil)
	case days == 2:
		day = w.say("todo.due.in_two_days", nil)
	case days <= leftThisWeek:
		day = w.say("todo.due.this_week", weekday())
	case days <= leftThisWeek+7:
		day = w.say("todo.due.next_week", weekday())
	default:
		return w.dueDate(todo.Due)
	}
	if todo.Due.DateOnly {
		return day
	}
	return w.say("todo.due.at_time", map[string]string{"day": day, "time": todo.Due.At.In(service.Location()).Format("15:04")})
}

func dueOf(due todos.Deadline) *appapi.TodoDue {
	if due.DateOnly {
		return &appapi.TodoDue{Date: &openapi_types.Date{Time: due.At}}
	}
	at := due.At
	return &appapi.TodoDue{At: &at}
}

// deadlineOf 是请求里的期限：两项正好填一项。
func deadlineOf(due appapi.TodoDue) (todos.Deadline, *fieldIssue) {
	switch {
	case due.Date != nil && due.At != nil:
		return todos.Deadline{}, &fieldIssue{pointer: []string{"due", "at"}, rule: "exclusive", values: map[string]string{"other": "date"}}
	case due.Date != nil:
		return todos.OnDate(due.Date.Time), nil
	case due.At != nil:
		return todos.At(*due.At), nil
	}
	return todos.Deadline{}, &fieldIssue{pointer: []string{"due"}, rule: "required"}
}

// todoConflicts 是现在的状态不允许的几种（按错误的类型分）和说明的键。
var todoConflicts = []struct {
	err  error
	text string
}{{todos.ErrFull, "todo.full"}, {todos.ErrDone, "todo.done_already"}, {todos.ErrNotDone, "todo.not_done"}, {todos.ErrNextMoved, "todo.next_moved"},
	{todos.ErrNotDue, "todo.not_due"}, {todos.ErrOtherOccurrence, "todo.other_occurrence"}}

// todoProblem 是要办的错误对应的回答（按错误的类型分）；认不出的是 500。
func (s *Server) todoProblem(ctx context.Context, what string, err error) problemReply {
	switch {
	case errors.Is(err, todos.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
	case errors.Is(err, todos.ErrInvalid):
		if issue, ok := businessIssue(err); ok {
			if issue.rule == "rrule_start" { // 日程的说明写的是「开始时间」
				issue.rule = "rrule_due"
			}
			return s.invalid(ctx, issue)
		}
		return s.fail(ctx, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": err.Error()})
	}
	for _, conflict := range todoConflicts {
		if errors.Is(err, conflict.err) {
			return s.conflict(ctx, s.texts.say(s.languageOf(ctx), conflict.text, map[string]string{"limit": strconv.Itoa(todos.MaxOpenPerPerson)}))
		}
	}
	return s.internalError(ctx, what, err)
}

// todoOwner 是这次请求的账号管着的人；没开要办的时回 501。
func (s *Server) todoOwner(ctx context.Context) (string, *problemReply) {
	account, denied := s.me(ctx)
	if denied != nil {
		return "", denied
	}
	if s.opts.Todos == nil {
		reply := s.notImplemented(ctx)
		return "", &reply
	}
	return account.OwnerPerson, nil
}

// donePosition、doneCursor 是办完的清单往前翻的位置在接口里的写法（办完的时刻-编号，客户端原样交回）。
func doneCursor(position todos.DonePosition) string {
	return fmt.Sprintf("%d-%d", position.At.Unix(), position.ID)
}

func donePosition(cursor string) (todos.DonePosition, bool) {
	at, id, _ := strings.Cut(cursor, "-")
	seconds, errAt := strconv.ParseInt(at, 10, 64)
	number, errID := strconv.ParseInt(id, 10, 64)
	return todos.DonePosition{At: time.Unix(seconds, 0).UTC(), ID: number}, errAt == nil && errID == nil
}

// ListTodos 实现 appapi.StrictServerInterface。
func (s *Server) ListTodos(ctx context.Context, request appapi.ListTodosRequestObject) (appapi.ListTodosResponseObject, error) {
	person, problem := s.todoOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	page := appapi.TodoPage{Groups: []appapi.TodoGroup{}, Today: openapi_types.Date{Time: s.opts.Todos.Today()}}
	writer := s.todoWriter(ctx)
	if deref(request.Params.State) == appapi.ListTodosParamsStateDone {
		var after todos.DonePosition
		if request.Params.Before != nil {
			var ok bool
			if after, ok = donePosition(*request.Params.Before); !ok {
				return s.invalid(ctx, fieldIssue{parameter: "before", rule: "format"}), nil
			}
		}
		list, err := s.opts.Todos.Done(ctx, person, after, pageSize+1) // 多取一件：看还有没有更早的
		if err != nil {
			return s.todoProblem(ctx, "读办完的", err), nil
		}
		if len(list) > pageSize {
			list = list[:pageSize]
			next := doneCursor(todos.PositionOf(list[pageSize-1]))
			page.NextBefore = &next
		}
		count, err := s.opts.Todos.DoneCount(ctx, person)
		if err != nil {
			return s.todoProblem(ctx, "数办完的", err), nil
		}
		if page.Groups, err = writer.addGroup(ctx, page.Groups, todos.StandingDone, list, count); err != nil {
			return s.todoProblem(ctx, "写办完的", err), nil
		}
		return appapi.ListTodos200JSONResponse(page), nil
	}
	if request.Params.Before != nil {
		return s.invalid(ctx, fieldIssue{parameter: "before", rule: "exclusive", values: map[string]string{"other": "state=open"}}), nil
	}
	open, err := s.opts.Todos.Open(ctx, person)
	if err != nil {
		return s.todoProblem(ctx, "读要办的", err), nil
	}
	grouped := map[todos.Standing][]todos.Todo{}
	for _, todo := range open {
		standing := s.opts.Todos.StandingOf(todo)
		grouped[standing] = append(grouped[standing], todo)
	}
	for _, standing := range openStandings {
		if page.Groups, err = writer.addGroup(ctx, page.Groups, standing, grouped[standing], len(grouped[standing])); err != nil {
			return s.todoProblem(ctx, "写要办的", err), nil
		}
	}
	return appapi.ListTodos200JSONResponse(page), nil
}

// addGroup 接上一组；空的不加。count 是这一组一共几件。
func (w todoWriter) addGroup(ctx context.Context, groups []appapi.TodoGroup, standing todos.Standing, list []todos.Todo, count int) ([]appapi.TodoGroup, error) {
	if len(list) == 0 {
		return groups, nil
	}
	group := appapi.TodoGroup{Standing: string(standing), Label: w.say("todo.group."+string(standing), nil), Count: count, Todos: make([]appapi.Todo, 0, len(list))}
	for _, todo := range list {
		written, err := w.todo(ctx, todo)
		if err != nil {
			return nil, err
		}
		group.Todos = append(group.Todos, written)
	}
	return append(groups, group), nil
}

// CreateTodo 实现 appapi.StrictServerInterface。
func (s *Server) CreateTodo(ctx context.Context, request appapi.CreateTodoRequestObject) (appapi.CreateTodoResponseObject, error) {
	person, problem := s.todoOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	input := todos.Input{Title: request.Body.Title, Notes: deref(request.Body.Notes), Rule: deref(request.Body.Rrule), Source: todos.SourceApp,
		Language: s.languageOf(ctx)}
	if request.Body.Due != nil {
		due, issue := deadlineOf(*request.Body.Due)
		if issue != nil {
			return s.invalid(ctx, *issue), nil
		}
		input.Due = due
	}
	created, err := s.opts.Todos.Add(ctx, person, input)
	if err != nil {
		return s.todoProblem(ctx, "记要办的", err), nil
	}
	written, err := s.todoWriter(ctx).todo(ctx, created)
	if err != nil {
		return s.todoProblem(ctx, "写要办的", err), nil
	}
	return appapi.CreateTodo201JSONResponse(written), nil
}

// oneTodo 做一件事（取、改、取消打勾），把那一件写成给 App 的样子；出错时交回回答。
func (s *Server) oneTodo(ctx context.Context, what string, do func(person string) (todos.Todo, error)) (appapi.Todo, *problemReply) {
	person, problem := s.todoOwner(ctx)
	if problem != nil {
		return appapi.Todo{}, problem
	}
	todo, err := do(person)
	if err != nil {
		reply := s.todoProblem(ctx, what, err)
		return appapi.Todo{}, &reply
	}
	written, err := s.todoWriter(ctx).todo(ctx, todo)
	if err != nil {
		reply := s.todoProblem(ctx, what, err)
		return appapi.Todo{}, &reply
	}
	return written, nil
}

// GetTodo 实现 appapi.StrictServerInterface。
func (s *Server) GetTodo(ctx context.Context, request appapi.GetTodoRequestObject) (appapi.GetTodoResponseObject, error) {
	todo, problem := s.oneTodo(ctx, "读要办的", func(person string) (todos.Todo, error) { return s.opts.Todos.Get(ctx, person, request.TodoId) })
	if problem != nil {
		return *problem, nil
	}
	return appapi.GetTodo200JSONResponse(todo), nil
}

// patchOf 是请求里要改的几项：没填的不动，清空的写法见契约的 TodoPatch。
func patchOf(body appapi.TodoPatch) (todos.Patch, *fieldIssue) {
	patch := todos.Patch{Title: body.Title, Notes: body.Notes, Rule: body.Rrule, ByOwner: true}
	switch {
	case body.Due != nil && deref(body.ClearDue):
		return patch, &fieldIssue{pointer: []string{"clear_due"}, rule: "exclusive", values: map[string]string{"other": "due"}}
	case body.Due != nil:
		due, issue := deadlineOf(*body.Due)
		if issue != nil {
			return patch, issue
		}
		patch.Due = &due
	case deref(body.ClearDue):
		patch.Due = &todos.Deadline{}
	}
	return patch, nil
}

// UpdateTodo 实现 appapi.StrictServerInterface。
func (s *Server) UpdateTodo(ctx context.Context, request appapi.UpdateTodoRequestObject) (appapi.UpdateTodoResponseObject, error) {
	patch, issue := patchOf(*request.Body)
	if issue != nil {
		return s.invalid(ctx, *issue), nil
	}
	person, problem := s.todoOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	todo, err := s.opts.Todos.Edit(ctx, person, request.TodoId, patch)
	if errors.Is(err, todos.ErrDone) {
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "todo.done_locked", nil)), nil
	}
	if err != nil {
		return s.todoProblem(ctx, "改要办的", err), nil
	}
	written, err := s.todoWriter(ctx).todo(ctx, todo)
	if err != nil {
		return s.todoProblem(ctx, "写要办的", err), nil
	}
	return appapi.UpdateTodo200JSONResponse(written), nil
}

// DeleteTodo 实现 appapi.StrictServerInterface。
func (s *Server) DeleteTodo(ctx context.Context, request appapi.DeleteTodoRequestObject) (appapi.DeleteTodoResponseObject, error) {
	person, problem := s.todoOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	if _, err := s.opts.Todos.Delete(ctx, person, request.TodoId); err != nil {
		return s.todoProblem(ctx, "删要办的", err), nil
	}
	return appapi.DeleteTodo204Response{}, nil
}

// CompleteTodo 实现 appapi.StrictServerInterface。
func (s *Server) CompleteTodo(ctx context.Context, request appapi.CompleteTodoRequestObject) (appapi.CompleteTodoResponseObject, error) {
	person, problem := s.todoOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	done, err := s.opts.Todos.CompleteOccurrence(ctx, person, request.TodoId, deref(request.Params.TodoOccurrence))
	if err != nil {
		return s.todoProblem(ctx, "打勾", err), nil
	}
	writer := s.todoWriter(ctx)
	out := appapi.TodoCompletion{Message: writer.say("todo.completed", nil)}
	if out.Todo, err = writer.todo(ctx, done.Todo); err != nil {
		return s.todoProblem(ctx, "写打了勾的", err), nil
	}
	switch {
	case done.Next != nil:
		next, err := writer.todo(ctx, *done.Next)
		if err != nil {
			return s.todoProblem(ctx, "写下一次", err), nil
		}
		out.Next, out.Message = &next, writer.say("todo.completed_next", map[string]string{"day": writer.dueFromNow(*done.Next)})
	case done.Todo.Repeats():
		out.Message = writer.say("todo.completed_last", nil)
	}
	return appapi.CompleteTodo200JSONResponse(out), nil
}

// PostponeTodo 实现 appapi.StrictServerInterface。
func (s *Server) PostponeTodo(ctx context.Context, request appapi.PostponeTodoRequestObject) (appapi.PostponeTodoResponseObject, error) {
	todo, problem := s.oneTodo(ctx, "挪到明天", func(person string) (todos.Todo, error) {
		return s.opts.Todos.Postpone(ctx, person, request.TodoId, deref(request.Params.TodoOccurrence))
	})
	if problem != nil {
		return *problem, nil
	}
	return appapi.PostponeTodo200JSONResponse(todo), nil
}

// ReopenTodo 实现 appapi.StrictServerInterface。
func (s *Server) ReopenTodo(ctx context.Context, request appapi.ReopenTodoRequestObject) (appapi.ReopenTodoResponseObject, error) {
	todo, problem := s.oneTodo(ctx, "取消打勾", func(person string) (todos.Todo, error) { return s.opts.Todos.Reopen(ctx, person, request.TodoId) })
	if problem != nil {
		return *problem, nil
	}
	return appapi.ReopenTodo200JSONResponse(todo), nil
}

// todoCounts 是没办的几件里今天到期、过期的各几件。
func (s *Server) todoCounts(ctx context.Context, person string) (open, today, overdue int, err error) {
	list, err := s.opts.Todos.Open(ctx, person)
	for _, todo := range list {
		switch s.opts.Todos.StandingOf(todo) {
		case todos.StandingToday:
			today++
		case todos.StandingOverdue:
			overdue++
		}
	}
	return len(list), today, overdue, err
}

// defaultQuiet 是服务端默认的安静时段；没设的是零值。
func (s *Server) defaultQuiet() quiethours.Hours {
	quiet := s.opts.QuietHours
	if quiet == nil {
		return quiethours.Hours{}
	}
	return quiethours.Hours{Start: quiet.Start, End: quiet.End, Location: s.opts.Todos.Location()}
}

// todoSettings 是 client-config 里的那一块（服务端的默认）；没开时为 nil。
func (s *Server) todoSettings(ctx context.Context) *appapi.TodoSettings {
	if s.opts.Todos == nil {
		return nil
	}
	settings := appapi.TodoSettings{TimeZone: s.opts.TimeZone}
	settings.NagTimes, settings.NagNote = s.nagTimes(s.languageOf(ctx), s.defaultQuiet())
	return &settings
}

// 手机的提醒清单里的几类（契约的 PhoneAlertKind）。日程和提醒总是给，别的要在 include 里写明：旧版 App 会把不认得的也当成日程排上。
const (
	phoneAlertEvent = "event"
	phoneAlertTodo  = "todo"
)

var phoneAlertKinds = []string{phoneAlertEvent, phoneAlertTodo}

// todoAlerts 是 person 到 until 为止要办的几次催，写成手机的提醒。
func (s *Server) todoAlerts(ctx context.Context, person string, until time.Time) ([]appapi.PhoneAlert, error) {
	language := s.languageOf(ctx)
	nags, err := s.opts.Todos.UpcomingNags(ctx, person, until, language)
	if err != nil {
		return nil, err
	}
	alerts := make([]appapi.PhoneAlert, 0, len(nags))
	for _, nag := range nags {
		text, actions := nag.Text, make([]appapi.TodoAlertAction, 0, len(nag.Actions))
		for _, action := range nag.Actions {
			actions = append(actions, string(action))
		}
		alerts = append(alerts, appapi.PhoneAlert{Kind: phoneAlertTodo, Title: s.texts.say(language, "todo.alert_title", nil), Body: &text, At: nag.At,
			OccurrenceStart: nag.At, TodoIds: nag.Todos, TodoOccurrence: optional(nag.Occurrence), TodoActions: actions})
	}
	return alerts, nil
}

// todoTick 是打勾、取消打勾的卡片：有自己的标题，重复的多写一项下一次。不是打勾的 title 为空。
func (w *changeWriter) todoTick(tick todos.Tick) (title string, next *appapi.ChangeField) {
	switch {
	case tick.Done:
		title = w.say("change.title.todo.done", nil)
	case tick.Reopened:
		title = w.say("change.title.todo.reopened", nil)
	default:
		return "", nil
	}
	if tick.Next != nil {
		date := optional(w.todos().dueDate(tick.Next.Due))
		next = &appapi.ChangeField{Label: w.say("todo.next_field", nil), After: date}
		if tick.Reopened {
			next.Before, next.After = date, nil
		}
	}
	return title, next
}

func (w *changeWriter) todos() todoWriter { return todoWriter{server: w.server, language: w.language} }

// todoItem 是改动卡片上的一件要办的：重复的写怎么重复。
func (w *changeWriter) todoItem(todo todos.Todo) *appapi.ChangeItem {
	summary := changeview.TodoItem(todo, "")
	summary.Detail = w.todos().repeat(todo)
	shown, view := w.item(summary), w.todos().view(todo)
	shown.Todo = &view
	return shown
}
