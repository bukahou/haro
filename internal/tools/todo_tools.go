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
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/todos"
)

// TodoDesk 是要办的工具要用的（todos.Service 实现）。
type TodoDesk interface {
	Add(ctx context.Context, person string, input todos.Input) (todos.Todo, error)
	Get(ctx context.Context, person string, id int64) (todos.Todo, error)
	Open(ctx context.Context, person string) ([]todos.Todo, error)
	Done(ctx context.Context, person string, after todos.DonePosition, limit int) ([]todos.Todo, error)
	Preview(ctx context.Context, person string, id int64, patch todos.Patch) (before, after todos.Todo, err error)
	Edit(ctx context.Context, person string, id int64, patch todos.Patch) (todos.Todo, error)
	Complete(ctx context.Context, person string, id int64) (todos.Completion, error)
	Reopen(ctx context.Context, person string, id int64) (todos.Todo, error)
	Delete(ctx context.Context, person string, id int64) (todos.Todo, error)
	StandingOf(todo todos.Todo) todos.Standing
	Today() time.Time // 今天，只当日期用
	Location() *time.Location
}

// 要办的工具名（只在这里定义一处）。
const (
	ListTodosTool     = "list_todos"
	AddTodoTool       = "add_todo"
	UpdateTodoTool    = "update_todo"
	CompleteTodosTool = "complete_todos"
	DeleteTodosTool   = "delete_todos"
)

// 一次最多给模型几件：没办的、最近办完的。再多的写在结果里（more）。定值
const (
	listedOpenTodos = 60
	listedDoneTodos = 20
)

// 查哪一种。
const (
	showOpenTodos    = "open"
	showOverdueTodos = "overdue"
	showDoneTodos    = "done"
)

// TodoTools 是要办的五个工具：查、加、改（看过别人写的内容时先问）、打勾和取消打勾（改得回来；看过别人写的内容、一下子又很多件时才问，见
// AddBatchTool）、删（能找回，有时要先问主人，见 AddRemovalTool）。日程、提醒、要办的、记住的怎么分写在加的说明里，由模型判断。
// nagClocks 是平常到期那天几点催（todos.Service.NagClocks，按服务端默认的安静时段）；空 = 不催。自己改过安静时段的那家由 TodoNagNote 补一句。
func TodoTools(desk TodoDesk, nagClocks []time.Duration, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "todos")
	nagNote := nagNoteFor(nagClocks)
	return func(server *mcp.Server) {
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListTodosTool, Annotations: ReadOnly,
			Description: "查主人要办的（先到期的在前）。主人问还有什么没办，或者要打勾、改、删某一件而情况说明里没有它的编号时用。"}),
			func(ctx context.Context, in listTodosInput) (listTodosOutput, error) {
				return in.list(ctx, desk)
			})
		AddTool(server, &mcp.Tool{Name: AddTodoTool, Annotations: Changes,
			Description: "记一件要办的：做完要打勾的事（「周五前交电费」「买牛奶」），没说日子也能记。哪天几点有什么事用 " + AddCalendarEventTool +
				"；到点说一句话用 " + SetReminderTool + "；不用办、只要记住的用记住的工具。" + nagNote + "记好后简短说一声。"},
			func(ctx context.Context, in addTodoInput) (todoOutput, error) {
				due, err := deadlineOf(in.Due, in.Past, desk)
				if err != nil {
					return todoOutput{}, err
				}
				if err := in.checkSameTitle(ctx, desk); err != nil {
					return todoOutput{}, err
				}
				todo, err := desk.Add(ctx, brain.SpeakerFrom(ctx), todos.Input{Title: in.Title, Notes: in.Notes, Due: due, Rule: in.RRule,
					Source: todos.SourceChat, Language: brain.LanguageFrom(ctx), FromOutside: brain.SeesOutsideContent(ctx)})
				logger.Info("记要办的", "id", todo.ID, "due", in.Due != "", "repeats", in.RRule != "", "err", err)
				if err != nil {
					return todoOutput{}, todoFailure(err)
				}
				return todoOutput{Todo: todoView(ctx, desk, todo)}, nil
			})
		AddAskedChangeTool(server, &mcp.Tool{Name: UpdateTodoTool,
			Description: "改一件要办的，只填要改的。重复的：只填 due 是只挪这一次；以后都改的，due 和 rrule 一起填。"},
			func(ctx context.Context, in updateTodoInput) ([]brain.ActionItem, error) {
				patch, err := in.patch(ctx, desk)
				if err != nil {
					return nil, err
				}
				before, after, err := desk.Preview(ctx, brain.SpeakerFrom(ctx), in.ID, patch)
				if err != nil {
					return nil, todoFailure(err)
				}
				return append([]brain.ActionItem{changeview.TodoItem(before, in.scope())}, changeview.TodoFields(before, after, desk.Location())...), nil
			},
			func(ctx context.Context, in updateTodoInput) (todoOutput, error) {
				patch, err := in.patch(ctx, desk)
				if err != nil {
					return todoOutput{}, err
				}
				todo, err := desk.Edit(ctx, brain.SpeakerFrom(ctx), in.ID, patch)
				logger.Info("改要办的", "id", in.ID, "err", err)
				if err != nil {
					return todoOutput{}, todoFailure(err)
				}
				return todoOutput{Todo: todoView(ctx, desk, todo)}, nil
			})
		AddBatchTool(server, &mcp.Tool{Name: CompleteTodosTool,
			Description: "主人说办完了，就给那几件打勾；打错了 undo 填 true 取消。重复的会自己出下一次（next_due），告诉他下一次是什么时候。"},
			func(ctx context.Context, in completeTodosInput) ([]brain.ActionItem, error) {
				return in.describe(ctx, desk)
			},
			func(ctx context.Context, in completeTodosInput) (completeTodosOutput, error) {
				return in.tick(ctx, desk, logger)
			})
		AddRemovalTool(server, &mcp.Tool{Name: DeleteTodosTool,
			Description: "按编号删要办的（能找回）：不办了的才删，办完了的用打勾。重复的删了以后也不再出；只是这一次不办，打勾就行。"},
			func(ctx context.Context, in deleteTodosInput) ([]brain.ActionItem, error) {
				if len(in.IDs) == 0 {
					return nil, errNoTodoIDs
				}
				var items []brain.ActionItem
				for _, id := range uniqueIDs(in.IDs) {
					todo, err := desk.Get(ctx, brain.SpeakerFrom(ctx), id)
					if errors.Is(err, todos.ErrNotFound) {
						continue
					}
					if err != nil {
						return nil, err
					}
					items = append(items, changeview.TodoItem(todo, calendar.ScopeAll))
				}
				return items, nil
			},
			func(ctx context.Context, in deleteTodosInput) (deleteTodosOutput, error) {
				out := deleteTodosOutput{Deleted: []todoJSON{}}
				for _, id := range uniqueIDs(in.IDs) {
					todo, err := desk.Delete(ctx, brain.SpeakerFrom(ctx), id)
					logger.Info("删要办的", "id", id, "err", err)
					switch {
					case errors.Is(err, todos.ErrNotFound):
						out.NotFound = append(out.NotFound, id)
					case err != nil:
						return out, err
					default:
						out.Deleted = append(out.Deleted, todoView(ctx, desk, todo))
					}
				}
				return out, nil
			})
	}
}

// TodoNagNote 给自己改过安静时段的那家在加的说明后面补一句实际几点提醒；和平常（usual）一样的不补：说明、提示词缓存都不变。
// clocks 是这个人那家到期那天几点催。
func TodoNagNote(usual []time.Duration, clocks func(person string) []time.Duration) Personalizer {
	return func(_ context.Context, person string) (string, error) {
		his := clocks(person)
		switch {
		case slices.Equal(usual, his):
			return "", nil
		case len(his) == 0:
			return "他家的安静时段盖住了上面说的钟点：到期那天你不会自己提醒他，问他要不要另定一个提醒。", nil
		}
		return "他家的安静时段不一样，上面说的钟点换成这样：" + nagNoteFor(his), nil
	}
}

// nagNoteFor 是加的说明里「会自己提醒」的那几句：钟点照配置写。
func nagNoteFor(clocks []time.Duration) string {
	if len(clocks) == 0 {
		return ""
	}
	var times []string
	for _, clock := range clocks {
		times = append(times, fmt.Sprintf("%02d:%02d", int(clock.Hours()), int(clock.Minutes())%60))
	}
	first, last := times[0], times[len(times)-1]
	return "到期那天 " + strings.Join(times, "、") + " 还没办，你会自己提醒他（" + first + " 或更早到期的，前一天 " + last + " 先说），不用再定提醒；" +
		"到期以前赶不上下一次的（现在已经过了 " + last + "，当晚或第二天 " + first + " 以前就到期），问他要不要另定一个提醒。"
}

var errNoTodoIDs = brain.InvalidArguments(errors.New("ids 不能为空：要说清楚是哪几件"))

type listTodosInput struct {
	Show string `json:"show,omitempty" jsonschema:"open 没办的（不填就是它）、overdue 只看过期的、done 最近办完的"`
	ID   int64  `json:"id,omitempty" jsonschema:"知道编号时只看这一件（办完了的也看得到）"`
}

func (in listTodosInput) list(ctx context.Context, desk TodoDesk) (listTodosOutput, error) {
	if in.ID != 0 {
		one, err := desk.Get(ctx, brain.SpeakerFrom(ctx), in.ID)
		if errors.Is(err, todos.ErrNotFound) {
			return listTodosOutput{}, brain.NoRetry(errors.New("没有这一件了（删掉了）：照实告诉主人"))
		} else if err != nil {
			return listTodosOutput{}, err
		}
		return listTodosOutput{Todos: []todoJSON{todoView(ctx, desk, one)}}, nil
	}
	var list []todos.Todo
	var err error
	limit := listedOpenTodos
	switch in.Show {
	case "", showOpenTodos, showOverdueTodos:
		list, err = desk.Open(ctx, brain.SpeakerFrom(ctx))
	case showDoneTodos:
		limit = listedDoneTodos
		list, err = desk.Done(ctx, brain.SpeakerFrom(ctx), todos.DonePosition{}, limit+1)
	default:
		return listTodosOutput{}, brain.InvalidArguments(errors.New("show 只能是 open、overdue、done"))
	}
	if err != nil {
		return listTodosOutput{}, err
	}
	out := listTodosOutput{Todos: []todoJSON{}}
	for _, todo := range list {
		if in.Show == showOverdueTodos && desk.StandingOf(todo) != todos.StandingOverdue {
			continue
		}
		if out.More = len(out.Todos) == limit; out.More {
			break
		}
		out.Todos = append(out.Todos, todoView(ctx, desk, todo))
	}
	return out, nil
}

type listTodosOutput struct {
	Todos []todoJSON `json:"todos"`
	More  bool       `json:"more,omitempty"` // 还有，没列完
}

// todoJSON 是交给模型的一件要办的。
type todoJSON struct {
	ID         int64  `json:"id"`
	Title      string `json:"title"`
	Notes      string `json:"notes,omitempty"`
	Due        string `json:"due,omitempty"`         // 只有日期的写日期，有钟点的写当地时间
	DueWeekday string `json:"due_weekday,omitempty"` // 期限那天是星期几：离得远的日子模型自己推会错
	RRule      string `json:"rrule,omitempty"`
	State      string `json:"state,omitempty"` // overdue 过期、today 今天到期、later 以后、undated 没有期限、done 办完了
	DoneAt     string `json:"done_at,omitempty"`
}

// todoView 是交给模型的一件要办的；字是别人写的，这一轮就算看过。
func todoView(ctx context.Context, desk TodoDesk, todo todos.Todo) todoJSON {
	noteFromOutside(ctx, todo.FromOutside)
	view := todoSnapshot(todo, desk.Location())
	view.State = string(desk.StandingOf(todo))
	return view
}

// todoSnapshot 是一件要办的那时的样子（改动记录里的），不写现在算哪一种。
func todoSnapshot(todo todos.Todo, location *time.Location) todoJSON {
	view := todoJSON{ID: todo.ID, Title: todo.Title, Notes: todo.Notes, Due: dueText(todo.Due, location), DueWeekday: dueWeekday(todo.Due, location), RRule: todo.Repeat.Rule}
	if todo.Done() {
		view.DoneAt = todo.DoneAt.In(location).Format(time.RFC3339)
	}
	return view
}

func dueText(due todos.Deadline, location *time.Location) string {
	switch {
	case due.IsZero():
		return ""
	case due.DateOnly:
		return due.At.Format(time.DateOnly)
	}
	return due.At.In(location).Format(time.RFC3339)
}

func dueWeekday(due todos.Deadline, location *time.Location) string {
	if due.IsZero() {
		return ""
	}
	return brain.WeekdayName(due.Day(location))
}

// deadlineOf 解析期限：只有日期，或者带时区偏移的时间；空的是没有。早就过去了的（一个月以前）多半是年份写错了，请模型再看一遍；
// past = 它说了真是那天。
func deadlineOf(text string, past bool, desk TodoDesk) (todos.Deadline, error) {
	if text == "" {
		return todos.Deadline{}, nil
	}
	var due todos.Deadline
	if day, err := time.Parse(time.DateOnly, text); err == nil {
		due = todos.OnDate(day)
	} else if at, err := time.Parse(time.RFC3339, text); err == nil {
		due = todos.At(at)
	} else {
		return due, brain.InvalidArguments(errors.New("due 要写成日期（YYYY-MM-DD），或者 RFC 3339 的时间、带时区偏移"))
	}
	if day, today := due.Day(desk.Location()), desk.Today(); !past && day.Before(today.AddDate(0, -1, 0)) {
		return due, brain.InvalidArguments(fmt.Errorf("没有记、没有改：期限写的 %s早就过去了，今天是 %s。年份写错了的话改对再来；主人说的真是那天，past 填 true 再来",
			datedText(day), datedText(today)))
	}
	return due, nil
}

// datedText 是写给模型的一个日期，带着星期几。
func datedText(day time.Time) string {
	return day.Format(time.DateOnly) + "（" + brain.WeekdayName(day) + "）"
}

type addTodoInput struct {
	Title string `json:"title" jsonschema:"要办什么：简短，用主人说话的语言"`
	Notes string `json:"notes,omitempty" jsonschema:"备注（主人说了要记的细节）"`
	Due   string `json:"due,omitempty" jsonschema:"期限（主人说了才填）：只说了哪天的（「周五前」）只写日期 YYYY-MM-DD；说了几点的写 RFC 3339、带时区偏移，「今晚 12 点前」写今天 23:59，不写明天 0 点"`
	RRule string `json:"rrule,omitempty" jsonschema:"重复的：RFC 5545 一行（例如 FREQ=WEEKLY;BYDAY=MO；每月最后一天用 BYMONTHDAY=-1），due 填这一次"`
	// Past：期限真的早就过去了
	Past bool `json:"past,omitempty" jsonschema:"期限是一个多月以前、主人说的真是那天时才填 true"`
	// Another：没办的里有同名的，还是要另记一件
	Another bool `json:"another,omitempty" jsonschema:"没办的里已经有同名的、主人确实要另记一件时才填 true"`
}

// checkSameTitle：没办的里已经有同名的，先不记，把那件交回去：主人多半是在说它（换个日子、加点细节），由模型选改那件还是另记。
func (in addTodoInput) checkSameTitle(ctx context.Context, desk TodoDesk) error {
	if in.Another {
		return nil
	}
	open, err := desk.Open(ctx, brain.SpeakerFrom(ctx))
	if err != nil {
		return err
	}
	title := strings.Join(strings.Fields(in.Title), " ")
	for _, todo := range open {
		if todo.Title != title {
			continue
		}
		noteFromOutside(ctx, todo.FromOutside)
		due := "没有期限"
		if !todo.Due.IsZero() {
			due = "期限 " + dueText(todo.Due, desk.Location()) + "（" + dueWeekday(todo.Due, desk.Location()) + "）"
		}
		return brain.InvalidArguments(fmt.Errorf("还没记：没办的里已经有「%s」（编号 %d，%s）。主人说的是那件就用 %s 改它；确实是另一件，another 填 true 再记",
			title, todo.ID, due, UpdateTodoTool))
	}
	return nil
}

type todoOutput struct {
	Todo todoJSON `json:"todo"`
}

type updateTodoInput struct {
	ID    int64   `json:"id" jsonschema:"要办的编号"`
	Title string  `json:"title,omitempty"`
	Notes *string `json:"notes,omitempty" jsonschema:"整段换掉；空串 = 去掉"`
	Due   *string `json:"due,omitempty" jsonschema:"写法同记的时候；空串 = 去掉期限"`
	RRule *string `json:"rrule,omitempty" jsonschema:"空串 = 不再重复"`
	Past  bool    `json:"past,omitempty" jsonschema:"同记的时候"`
}

// scope 是重复的这样改动到哪：只给期限的只挪这一次；标题、备注以后也跟着，规则给了的是以后都改。又改字又只挪这一次的说不成一句，不写。
func (in updateTodoInput) scope() string {
	switch {
	case in.Due == nil || in.RRule != nil:
		return calendar.ScopeAll
	case in.Title == "" && in.Notes == nil:
		return calendar.ScopeThis
	}
	return ""
}

// patch 把参数换成要改的几项；一项都没给时报错。
func (in updateTodoInput) patch(ctx context.Context, desk TodoDesk) (todos.Patch, error) {
	patch := todos.Patch{Notes: in.Notes, Rule: in.RRule}
	if in.Title != "" {
		patch.Title = &in.Title
	}
	if in.Due != nil {
		due, err := deadlineOf(*in.Due, in.Past, desk)
		if err != nil {
			return patch, err
		}
		patch.Due = &due
	}
	if patch == (todos.Patch{}) {
		return patch, brain.InvalidArguments(errors.New("要改什么没有填"))
	}
	patch.FromOutside = brain.SeesOutsideContent(ctx)
	return patch, nil
}

type completeTodosInput struct {
	IDs  []int64 `json:"ids" jsonschema:"哪几件的编号"`
	Undo bool    `json:"undo,omitempty" jsonschema:"取消打勾"`
}

// tickedTodo 是打了勾、取消了打勾的一件。
type tickedTodo struct {
	todoJSON
	NextDue        string `json:"next_due,omitempty"` // 重复的：下一次的期限
	NextDueWeekday string `json:"next_due_weekday,omitempty"`
}

type completeTodosOutput struct {
	Changed []tickedTodo `json:"changed"`
	Skipped []skipped    `json:"skipped,omitempty"` // 没做的和为什么
}

type skipped struct {
	ID     int64  `json:"id"`
	Reason string `json:"reason"`
}

// describe 是要动的几件：没有的、本来就是那样的不算（做的时候写明为什么没做）。
func (in completeTodosInput) describe(ctx context.Context, desk TodoDesk) ([]brain.ActionItem, error) {
	if len(in.IDs) == 0 {
		return nil, errNoTodoIDs
	}
	var items []brain.ActionItem
	for _, id := range uniqueIDs(in.IDs) {
		todo, err := desk.Get(ctx, brain.SpeakerFrom(ctx), id)
		switch {
		case errors.Is(err, todos.ErrNotFound), err == nil && todo.Done() != in.Undo:
			continue
		case err != nil:
			return nil, err
		}
		items = append(items, changeview.TodoItem(todo, calendar.ScopeThis))
	}
	if in.Undo && len(items) > 0 {
		items = append(items, changeview.TodoReopened())
	}
	return items, nil
}

// tick 逐件打勾、取消打勾；做不了的那几件写明为什么，别的照做。
func (in completeTodosInput) tick(ctx context.Context, desk TodoDesk, logger *slog.Logger) (completeTodosOutput, error) {
	out := completeTodosOutput{Changed: []tickedTodo{}}
	for _, id := range uniqueIDs(in.IDs) {
		var done todos.Completion
		var err error
		if in.Undo {
			done.Todo, err = desk.Reopen(ctx, brain.SpeakerFrom(ctx), id)
		} else {
			done, err = desk.Complete(ctx, brain.SpeakerFrom(ctx), id)
		}
		logger.Info("给要办的打勾", "id", id, "undo", in.Undo, "next", done.Next != nil, "err", err)
		switch {
		case errors.Is(err, todos.ErrNotFound), errors.Is(err, todos.ErrDone), errors.Is(err, todos.ErrNotDone), errors.Is(err, todos.ErrNextMoved):
			out.Skipped = append(out.Skipped, skipped{ID: id, Reason: err.Error()})
			continue
		case err != nil:
			return out, err
		}
		ticked := tickedTodo{todoJSON: todoView(ctx, desk, done.Todo)}
		if done.Next != nil {
			ticked.NextDue, ticked.NextDueWeekday = dueText(done.Next.Due, desk.Location()), dueWeekday(done.Next.Due, desk.Location())
		}
		out.Changed = append(out.Changed, ticked)
	}
	return out, nil
}

type deleteTodosInput struct {
	IDs []int64 `json:"ids" jsonschema:"哪几件的编号"`
}

type deleteTodosOutput struct {
	Deleted  []todoJSON `json:"deleted"`
	NotFound []int64    `json:"not_found,omitempty"`
}

// todoFailure 把要办的错误换成交给模型的：编号不对、参数不合规的叫它改正再调。
func todoFailure(err error) error {
	switch {
	case errors.Is(err, todos.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的要办的：先用 " + ListTodosTool + " 找到 id"))
	case errors.Is(err, todos.ErrDone):
		return brain.InvalidArguments(errors.New("这一件已经办完了，期限和重复改不了：要改的是重复的下一次的话，改下一次那一件；打错了勾的先取消"))
	case errors.Is(err, todos.ErrInvalid), errors.Is(err, todos.ErrFull):
		return brain.InvalidArguments(err)
	}
	return err
}
