package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/watches"
)

// 改动记录的工具名（只在这里定义一处）。
const (
	ListChangesTool = "list_changes"
	UndoChangeTool  = "undo_change"
)

// listedChanges 是一次列几次改动（再往前的翻页）。定值
const listedChanges = 10

// ChangeBook 是改动记录的工具要用的（changes.Book 实现）。
type ChangeBook interface {
	Changes(ctx context.Context, person string, query changes.Query) ([]changes.Change, error)
	Change(ctx context.Context, person, id string) (changes.Change, error)
	UndoChange(ctx context.Context, person, id string) (changes.Change, error)
	RedoChange(ctx context.Context, person, id string) (changes.Change, error)
}

// ChangeTools 是改动记录的两个工具：看最近改了什么（对话、App、网页里改的都算），按编号撤销、再找回。
func ChangeTools(book ChangeBook, location *time.Location, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "changes")
	return func(server *mcp.Server) {
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListChangesTool, Annotations: ReadOnly,
			Description: "看主人最近改了什么：日程、提醒、记忆、账目、固定支出、要办的、盯着的的新增、修改、删除（App 里改的也算），新的在前。" +
				"主人说「刚才那个别删」「改回去」「昨天删的那条是什么」时，先用它找到是哪一次，再用 " + UndoChangeTool + "。"}),
			func(ctx context.Context, in listChangesInput) (listChangesOutput, error) {
				query := changes.Query{Before: in.Before, Limit: listedChanges + 1} // 多取一条：看还有没有更早的
				switch kind := changes.Kind(in.Kind); kind {
				case "":
				case changes.KindEvent, changes.KindReminder, changes.KindMemory, changes.KindExpense, changes.KindTodo, changes.KindWatch, changes.KindFixedCost:
					query.Kinds = []changes.Kind{kind}
				default:
					return listChangesOutput{}, brain.InvalidArguments(errors.New("kind 只能是 event、reminder、memory、expense、todo、watch、fixed_cost"))
				}
				list, err := book.Changes(ctx, brain.SpeakerFrom(ctx), query)
				if err != nil {
					return listChangesOutput{}, err
				}
				out := listChangesOutput{Changes: []changeJSON{}, More: len(list) > listedChanges}
				for _, change := range list[:min(len(list), listedChanges)] {
					view, err := changeView(ctx, change, location)
					if err != nil {
						return listChangesOutput{}, err
					}
					out.Changes = append(out.Changes, view)
				}
				return out, nil
			})
		AddRemovalTool(server, &mcp.Tool{Name: UndoChangeTool,
			Description: "撤销一次改动：新增的去掉，改了的改回去，删了的找回来。id 用 " + ListChangesTool + " 结果里的；说不准主人指的是哪一次就先问他。" +
				"撤销了又反悔的，同一个 id、redo 填 true 再找回来。结果里 done 为 false 时没有撤成，按 reason 照实告诉主人。"},
			func(ctx context.Context, in undoChangeInput) ([]brain.ActionItem, error) {
				change, err := book.Change(ctx, brain.SpeakerFrom(ctx), in.ID)
				if errors.Is(err, changes.ErrNotFound) {
					return nil, errNoSuchChange
				}
				if err != nil || !takesAway(change, in.Redo) {
					return nil, err
				}
				return changedItems(change, location)
			},
			func(ctx context.Context, in undoChangeInput) (undoChangeOutput, error) {
				do := book.UndoChange
				if in.Redo {
					do = book.RedoChange
				}
				change, err := do(ctx, brain.SpeakerFrom(ctx), in.ID)
				logger.Info("撤销改动", "change", in.ID, "redo", in.Redo, "kind", change.Kind, "err", err)
				if errors.Is(err, changes.ErrNotFound) {
					return undoChangeOutput{}, errNoSuchChange
				}
				for _, reason := range []error{changes.ErrChanged, changes.ErrUndone, changes.ErrNotUndone, changes.ErrExpired, changes.ErrPast, changes.ErrFull} {
					if errors.Is(err, reason) {
						return undoChangeOutput{Reason: reason.Error()}, nil
					}
				}
				if err != nil {
					return undoChangeOutput{}, err
				}
				view, err := changeView(ctx, change, location)
				if err != nil {
					return undoChangeOutput{}, err
				}
				return undoChangeOutput{Done: true, Change: &view}, nil
			})
	}
}

var errNoSuchChange = brain.InvalidArguments(errors.New("没有这个编号的改动：先用 " + ListChangesTool + " 找到 id"))

// takesAway 判断撤销（redo：再找回）这次改动会不会让一样东西没有了：撤销新增、恢复，或者把撤销了的删除再做一遍，等于删掉它。
// 现在撤不了的不算（什么都不会做，由撤销那一步说明原因）。
func takesAway(change changes.Change, redo bool) bool {
	if redo {
		return change.Status.CanRedo && change.Action == changes.ActionDeleted
	}
	return change.Status.CanUndo && (change.Action == changes.ActionCreated || change.Action == changes.ActionRestored)
}

// changedItems 是撤销这次改动会没有了的几条（给主人看的）：一次记了好几条记忆的（搬过来的）每条都写，太多了的只能在 App 里撤。
func changedItems(change changes.Change, location *time.Location) ([]brain.ActionItem, error) {
	main, err := changedItem(change, location)
	if err != nil || change.Kind != changes.KindMemory {
		return []brain.ActionItem{main}, err
	}
	items := []brain.ActionItem{main}
	for _, item := range change.Items[1:] {
		state := item.After
		if change.Action == changes.ActionDeleted {
			state = item.Before
		}
		if state == nil || (item.Before == nil) == (item.After == nil) { // 只改了内容的撤销以后还在
			continue
		}
		note, err := notes.NoteInChange(change, item, state)
		if err != nil {
			return nil, err
		}
		items = append(items, changeview.NoteItem(note))
	}
	if len(items) > maxRemovedAtOnce {
		return nil, brain.InvalidArguments(fmt.Errorf("这一次一共记了 %d 条，对话里列不下、没有撤：请主人到 App、网页「最近的改动」里撤这一次，一下就都撤了", len(items)))
	}
	return items, nil
}

// changedItem 是一次改动动到的那一条（给主人看的）。
func changedItem(change changes.Change, location *time.Location) (brain.ActionItem, error) {
	main := change.Items[0]
	state := main.After
	if change.Action == changes.ActionDeleted {
		state = main.Before
	}
	if state == nil || main.Cleared {
		return brain.ActionItem{}, changes.ErrExpired
	}
	switch change.Kind {
	case changes.KindMemory:
		note, err := notes.NoteInChange(change, main, state)
		return changeview.NoteItem(note), err
	case changes.KindExpense:
		expense, err := expenses.ExpenseInChange(change, main, state)
		return changeview.ExpenseItem(expense), err
	case changes.KindTodo:
		todo, err := todos.TodoInChange(change, main, state, location)
		return changeview.TodoItem(todo, calendar.ScopeAll), err
	case changes.KindWatch:
		watch, err := watches.WatchInChange(change, main, state)
		return changeview.WatchItem(watch), err
	case changes.KindFixedCost:
		fixed, err := expenses.FixedInChange(change, main, state)
		return changeview.FixedCostItem(fixed), err
	}
	event, err := calendar.EventInChange(change, main, state)
	return changeview.EventItem(event, calendar.Scope{Kind: change.Scope, At: change.Occurrence}), err
}

type listChangesInput struct {
	Kind   string `json:"kind,omitempty" jsonschema:"只看一类：event 日程、reminder 提醒、memory 记忆、expense 账目、todo 要办的、watch 盯着的、fixed_cost 固定支出；不填 = 都看"`
	Before string `json:"before,omitempty" jsonschema:"再往前翻：上一次结果里最后一条的 id"`
}

type undoChangeInput struct {
	ID   string `json:"id" jsonschema:"哪一次改动"`
	Redo bool   `json:"redo,omitempty" jsonschema:"把撤销了的这一次再找回来"`
}

// changeJSON 是交给模型的一次改动。Before、After 是改前、改后的样子（日程、提醒是一条日程，另有记忆、账目、要办的）；没有那一边的不写。
type changeJSON struct {
	ID     string `json:"id"`
	At     string `json:"at"`
	Kind   string `json:"kind"`
	Action string `json:"action"`          // created / updated / deleted / restored
	Scope  string `json:"scope,omitempty"` // 重复的日程动了哪几次
	Undoes string `json:"undoes,omitempty"`
	Before any    `json:"before,omitempty"`
	After  any    `json:"after,omitempty"`
	// Items：一次动了几条（搬过来的、合起来的；Before、After 只写第一条）；只动一条的不写
	Items int    `json:"items,omitempty"`
	State string `json:"state"` // current / changed / deleted / undone
	// CanUndo、CanRedo 都为 false 时 Reason 写明为什么
	CanUndo bool   `json:"can_undo,omitempty"`
	CanRedo bool   `json:"can_redo,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type listChangesOutput struct {
	Changes []changeJSON `json:"changes"`
	More    bool         `json:"more,omitempty"` // 还有更早的
}

type undoChangeOutput struct {
	Done   bool        `json:"done"`
	Reason string      `json:"reason,omitempty"`
	Change *changeJSON `json:"change,omitempty"`
}

func changeView(ctx context.Context, change changes.Change, location *time.Location) (changeJSON, error) {
	view := changeJSON{ID: change.ID, At: change.At.In(location).Format(time.RFC3339), Kind: string(change.Kind), Action: string(change.Action),
		Scope: change.Scope, Undoes: change.Undoes, State: string(change.Status.State), CanUndo: change.Status.CanUndo, CanRedo: change.Status.CanRedo}
	if !view.CanUndo && !view.CanRedo && change.Status.Reason != nil {
		view.Reason = change.Status.Reason.Error()
	}
	main := change.Items[0]
	if len(change.Items) > 1 && change.Kind == changes.KindMemory {
		view.Items = len(change.Items)
	}
	if main.Cleared {
		return view, nil
	}
	var err error
	if change.Kind == changes.KindEvent || change.Kind == changes.KindReminder {
		view.Before, view.After, err = eventSides(ctx, change, location)
		return view, err
	}
	if view.Before, err = itemView(ctx, change, main, main.Before, location); err == nil {
		view.After, err = itemView(ctx, change, main, main.After, location)
	}
	return view, err
}

// itemView 是一条记忆、一笔账、一件要办的在 state 时的样子；那时没有这一条是 nil。
func itemView(ctx context.Context, change changes.Change, item changes.Item, state json.RawMessage, location *time.Location) (any, error) {
	if state == nil {
		return nil, nil
	}
	switch change.Kind {
	case changes.KindMemory:
		note, err := notes.NoteInChange(change, item, state)
		return memoryView(note, location), err
	case changes.KindTodo:
		todo, err := todos.TodoInChange(change, item, state, location)
		noteFromOutside(ctx, todo.FromOutside)
		return todoSnapshot(todo, location), err
	case changes.KindWatch:
		watch, err := watches.WatchInChange(change, item, state)
		noteFromOutside(ctx, watch.FromOutside)
		return watchSnapshot(watch, location), err
	case changes.KindFixedCost:
		fixed, err := expenses.FixedInChange(change, item, state)
		view := fixedCostDesk{}.see(ctx, fixed)
		view.Next, view.State = "", "" // 那时的样子里没有记到哪了
		if fixed.Paused {
			view.State = "paused"
		}
		return view, err
	}
	expense, err := expenses.ExpenseInChange(change, item, state)
	return expenseDesk{location: location}.viewNamed(ctx, expense, nil), err
}

// eventSides 是一条日程改前、改后的样子（见 calendar.SidesOfChange）。
func eventSides(ctx context.Context, change changes.Change, location *time.Location) (before, after any, err error) {
	sides, err := calendar.SidesOfChange(change)
	if err != nil {
		return nil, nil, err
	}
	if sides.Before != nil {
		before = eventView(ctx, *sides.Before, location)
	}
	if sides.After != nil {
		after = eventView(ctx, *sides.After, location)
	}
	return before, after, nil
}
