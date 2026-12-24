package appserver

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/tools"
)

// 在一条日程、一笔账、一个调查、一件要办的页面上点「问 haro」：这一句带着它。先替模型看一次它现在的样子（同一个工具，只看得到本人的），
// 已经没有了的由工具说没有、haro 照实告诉主人。

// maxAboutID 是编号最多几个字（和契约一样）。
const maxAboutID = 64

// aboutOf 是这一句带着的那一条，和先替模型查的那一次；没带时都是 nil。写法不对时 invalid 写明哪里。
func (s *Server) aboutOf(ctx context.Context, account accounts.Account, given *appapi.AboutItem) (about *brain.About, lookup *brain.ToolCall, invalid *fieldIssue) {
	if given == nil {
		return nil, nil, nil
	}
	about = &brain.About{Kind: brain.AboutKind(given.Kind), ID: given.Id}
	if given.Id == "" || len(given.Id) > maxAboutID {
		return nil, nil, &fieldIssue{pointer: []string{"about", "id"}, rule: "invalid"}
	}
	if given.OccurrenceStart != nil {
		about.Start = given.OccurrenceStart.Format(time.RFC3339)
	}
	number, err := strconv.ParseInt(given.Id, 10, 64)
	numbered := err == nil && number > 0
	arguments := map[string]any{"id": given.Id}
	switch about.Kind {
	case brain.AboutEvent:
		if about.Start != "" {
			arguments["at"] = about.Start
		}
		lookup = &brain.ToolCall{Name: tools.ListCalendarTool, Arguments: arguments}
	case brain.AboutExpense:
		lookup = &brain.ToolCall{Name: tools.FindExpensesTool, Arguments: arguments}
	case brain.AboutTodo, brain.AboutResearch:
		if !numbered {
			return nil, nil, &fieldIssue{pointer: []string{"about", "id"}, rule: "invalid"}
		}
		lookup = &brain.ToolCall{Name: tools.ListTodosTool, Arguments: map[string]any{"id": number}}
		if about.Kind == brain.AboutResearch {
			lookup.Name = research.StatusTool
			lookup.Arguments["earlier"] = true // 他是在那一个的页面上点的：重新查过的话，那一个和最新的都给它看
		}
	default:
		return nil, nil, &fieldIssue{pointer: []string{"about", "kind"}, rule: "invalid"}
	}
	if about.Label, err = s.aboutLabel(ctx, account.OwnerPerson, about, number); err != nil {
		s.logger.Warn("读不出这一句带着的那一条叫什么：历史里不写名字", "kind", about.Kind, "err", err)
	}
	return about, lookup, nil
}

// aboutLabel 是那一条现在叫什么；没有了的、这一块没开的是空的。
func (s *Server) aboutLabel(ctx context.Context, person string, about *brain.About, number int64) (string, error) {
	var label string
	var err error
	switch {
	case about.Kind == brain.AboutEvent && s.opts.Calendar != nil:
		var event calendar.Event
		if event, err = s.opts.Calendar.Get(ctx, person, about.ID); err == nil {
			label = event.Title
		}
	case about.Kind == brain.AboutExpense && s.opts.Expenses != nil:
		var expense expenses.Expense
		if expense, err = s.opts.Expenses.Expense(ctx, person, about.ID); err == nil && len(expense.Items) > 0 {
			label = expense.Items[0].Name
		}
		label = cmp.Or(expense.Merchant, label)
	case about.Kind == brain.AboutTodo && s.opts.Todos != nil:
		var todo todos.Todo
		if todo, err = s.opts.Todos.Get(ctx, person, number); err == nil {
			label = todo.Title
		}
	case about.Kind == brain.AboutResearch && s.opts.Research != nil:
		var task research.Task
		if task, err = s.opts.Research.Task(ctx, person, number); err == nil {
			label = task.Question
		}
	}
	for _, gone := range []error{calendar.ErrNotFound, expenses.ErrNotFound, todos.ErrNotFound, research.ErrTaskNotFound} {
		if errors.Is(err, gone) {
			return "", nil
		}
	}
	return brain.VisibleLine(label), err
}

// turnAbout 写成给 App 显示的样子。
func turnAbout(about *brain.About) *appapi.TurnAbout {
	if about == nil {
		return nil
	}
	out := &appapi.TurnAbout{Kind: string(about.Kind), Id: about.ID, Label: optional(about.Label)}
	if start, err := time.Parse(time.RFC3339, about.Start); err == nil {
		out.OccurrenceStart = &start
	}
	return out
}
