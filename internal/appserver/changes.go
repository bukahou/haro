package appserver

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/watches"
)

// 最近的改动：对话、App、网页里做的新增、修改、删除，和撤销、找回。对话里的改动卡片、接口给的是同一个 appapi.Change，都写好了能直接显示。

// Changes 是改动记录（changes.Book 实现，每一块开着的模块都在里面）。
type Changes interface {
	Changes(ctx context.Context, person string, query changes.Query) ([]changes.Change, error)
	Change(ctx context.Context, person, id string) (changes.Change, error)
	UndoChange(ctx context.Context, person, id string) (changes.Change, error)
	RedoChange(ctx context.Context, person, id string) (changes.Change, error)
}

// blocks 里写的「认得哪些改动的卡片」（契约参数 Blocks）。旧版 App 遇到不认得的类别会出错，所以每加一类用一个新的值，写明了才给。
const (
	blockChange     = "change"            // 0.27.0 的四类
	blockTodoChange = "change_todo"       // 要办的
	blockWatch      = "change_watch"      // 盯着的
	blockFixedCost  = "change_fixed_cost" // 固定支出
	blockReceipt    = "receipt"           // 对话里交的小票
	blockMemory     = "memory"            // 记忆页的入口
	blockMail       = "mail"              // 起草的邮件
	blockEventGroup = "event_group"       // 连着记的几条日程合成一张
)

// contractKinds 是契约里有的几类改动，各自要在 blocks 里写哪个值才给卡片。这里没有的（还没写进契约）一律不给。
var contractKinds = []struct {
	kind  changes.Kind
	block string
}{{changes.KindEvent, blockChange}, {changes.KindReminder, blockChange}, {changes.KindExpense, blockChange}, {changes.KindMemory, blockChange},
	{changes.KindTodo, blockTodoChange}, {changes.KindWatch, blockWatch}, {changes.KindFixedCost, blockFixedCost}}

// firstKinds 是最早的四类：最近的改动没写明要哪几类时只给它们，后来加的要写明。
var firstKinds = kindsOfBlock(blockChange)

func kindsOfBlock(block string) []changes.Kind {
	var kinds []changes.Kind
	for _, known := range contractKinds {
		if known.block == block {
			kinds = append(kinds, known.kind)
		}
	}
	return kinds
}

// knownBlocks 是这次请求写明认得的块。
type knownBlocks []string

func (b knownBlocks) has(block string) bool { return slices.Contains(b, block) }

// shows 判断对话里记着的一次改动给不给卡片。
func (b knownBlocks) shows(ref brain.ChangeRef) bool {
	for _, known := range contractKinds {
		if string(known.kind) == ref.Kind {
			return b.has(known.block)
		}
	}
	return false
}

// changeWriter 把 person 的改动写成给 App 的样子；一次请求建一个（分类的名字只查一次）。
type changeWriter struct {
	server     *Server
	language   string
	person     string
	categories *categoryNamer
}

func (s *Server) changeWriter(ctx context.Context, person string) *changeWriter {
	return &changeWriter{server: s, language: s.languageOf(ctx), person: person}
}

func (w *changeWriter) say(key string, values map[string]string) string {
	return w.server.texts.say(w.language, key, values)
}

// title 是卡片的标题。
func (w *changeWriter) title(kind, action string) string {
	return w.say("change.title."+kind+"."+action, nil)
}

// card 是历史里记着的一次改动现在的样子：对话只记了编号。读不到的（那一块关着、记录没有了、读出错）照实说看不到，这一页照样给。
func (w *changeWriter) card(ctx context.Context, ref brain.ChangeRef) appapi.Change {
	if w.server.opts.Changes != nil {
		change, err := w.server.opts.Changes.Change(ctx, w.person, ref.ID)
		if err == nil {
			var written appapi.Change
			if written, err = w.write(ctx, change); err == nil {
				return written
			}
		}
		if !errors.Is(err, changes.ErrNotFound) {
			w.server.logger.Warn("读一次改动出错：卡片上说看不到", "change", ref.ID, "err", err)
			return w.unseen(ref, true)
		}
	}
	return w.unseen(ref, w.server.changesClosed([]changes.Kind{changes.Kind(ref.Kind)}))
}

// unseen 是看不到内容的一次改动；unavailable 表示存它的库现在打不开（不是记录没有了）。
func (w *changeWriter) unseen(ref brain.ChangeRef, unavailable bool) appapi.Change {
	reason, note := w.say("change.reason.unknown", nil), w.say("change.state.unknown", nil)
	if unavailable {
		reason = w.say("change.reason.unavailable", nil)
		note = reason
	}
	return appapi.Change{ChangeId: ref.ID, Kind: ref.Kind, Action: ref.Action, Title: w.title(ref.Kind, ref.Action), State: appapi.ChangeStateUnknown,
		StateNote: &note, Fields: []appapi.ChangeField{}, Conflicts: []appapi.ChangeConflict{}, Undo: appapi.ChangeUndo{Reason: &reason}, Unavailable: unavailable}
}

// write 写一次改动。
func (w *changeWriter) write(ctx context.Context, change changes.Change) (appapi.Change, error) {
	at := change.At
	out := appapi.Change{ChangeId: change.ID, At: &at, Kind: string(change.Kind), Action: string(change.Action), Scope: optional(change.Scope),
		Title: w.title(string(change.Kind), string(change.Action)), State: string(change.Status.State), Fields: []appapi.ChangeField{},
		Conflicts: []appapi.ChangeConflict{}, Undo: w.undo(change.Status)}
	if change.Status.State != changes.StateCurrent {
		out.StateNote = optional(w.say("change.state."+string(change.Status.State), nil))
	}
	var err error
	if out.Item, out.Before, err = w.items(ctx, change); err != nil {
		return appapi.Change{}, err
	}
	var category changeview.CategoryNamer
	if change.Kind == changes.KindExpense || change.Kind == changes.KindFixedCost {
		namer, err := w.categoryNamer(ctx)
		if err != nil {
			return appapi.Change{}, err
		}
		category = func(key string) brain.ItemValue { return changeview.CategoryValue(key, namer.custom) }
	}
	fields, err := changeview.Fields(change, w.location(), category)
	if err != nil {
		return appapi.Change{}, err
	}
	var tick todos.Tick
	if change.Kind == changes.KindTodo {
		if tick, err = todos.TickOf(change, w.location()); err != nil {
			return appapi.Change{}, err
		}
	}
	title, nextField := w.todoTick(tick)
	filing, err := expenses.FilingInChange(change)
	if err != nil {
		return appapi.Change{}, err
	}
	if filing.FiledBy != "" { // 小票入账：写明是直接入的、主人确认的，还是合进了先前记的
		title = w.say("receipt.change."+filedKey(filing.FiledBy, filing.Merged), nil)
	}
	if auto, err := expenses.FixedInFiling(change); err != nil {
		return appapi.Change{}, err
	} else if auto {
		title = w.say("fixed_cost.change.recorded", nil)
	}
	if change.Kind == changes.KindMemory {
		title = w.memoryTitle(change)
	}
	if todos.PostponedInChange(change) {
		title = w.say("change.title.todo.postponed", nil)
	}
	out.Title = cmp.Or(title, out.Title)
	for _, field := range w.server.opts.Phrases.ConfirmationItems(w.language, fields) {
		out.Fields = append(out.Fields, appapi.ChangeField{Label: field.Label, Before: optional(field.Before), After: optional(field.After)})
	}
	if nextField != nil {
		out.Fields = append(out.Fields, *nextField)
	}
	conflicts, err := calendar.ConflictsInChange(change)
	if err != nil {
		return appapi.Change{}, err
	}
	for _, conflict := range conflicts {
		line := w.line(brain.ActionItem{Label: conflict.Title, At: conflict.Start, End: conflict.End})
		out.Conflicts = append(out.Conflicts, appapi.ChangeConflict{EventId: conflict.EventID, Title: conflict.Title, Start: conflict.Start, End: conflict.End,
			CalendarName: optional(conflict.Calendar), Text: line.Label + w.server.opts.Phrases.Say(w.language, brain.PhraseItemComma, nil) + line.Detail})
	}
	if len(conflicts) > 0 {
		out.ConflictsNote = optional(w.say("change.conflicts", nil))
	}
	return out, nil
}

func (w *changeWriter) location() *time.Location {
	if w.server.opts.Calendar == nil {
		return time.Local
	}
	return w.server.opts.Calendar.Location()
}

func (w *changeWriter) categoryNamer(ctx context.Context) (categoryNamer, error) {
	if w.categories == nil {
		namer, err := w.server.categoryNamer(ctx, w.person)
		if err != nil {
			return namer, err
		}
		w.categories = &namer
	}
	return *w.categories, nil
}

func (w *changeWriter) line(item brain.ActionItem) brain.ConfirmationItem {
	return w.server.opts.Phrases.ConfirmationItems(w.language, []brain.ActionItem{item})[0]
}

func (w *changeWriter) item(summary brain.ActionItem) *appapi.ChangeItem {
	line := w.line(summary)
	return &appapi.ChangeItem{Label: line.Label, Detail: optional(line.Detail)}
}

// memoryTitle 是一次动了好几条的标题：搬过来的、合起来的；平常的一条为空（按类别写）。
func (w *changeWriter) memoryTitle(change changes.Change) string {
	if count := notes.ImportedInChange(change); count > 0 {
		return w.say("memory.change.imported", countOf(count))
	}
	if notes.CombinedInChange(change) {
		return w.say("memory.change.combined", nil)
	}
	return ""
}

// alsoTouchedListed：一次动了好几条的，除了主要的那条再写出几条。定值
const alsoTouchedListed = 3

// alsoTouched 是一次记下、改了、忘掉了好几条的另外几条（只是不再每次带着的不算），写成一行：前几条写出来，再多的只写一共几条；只有一条的为 nil。
func (w *changeWriter) alsoTouched(change changes.Change) *string {
	var labels []string
	others := 0
	for _, item := range change.Items[1:] {
		before, gone := notes.NoteInChange(change, item, item.Before)
		note, err := notes.NoteInChange(change, item, item.After)
		switch {
		case gone != nil && err != nil: // 已经彻底删掉了：不写
			return nil
		case gone == nil && err == nil && before.Content == note.Content:
			continue
		case err != nil:
			note = before
		}
		if others++; others <= alsoTouchedListed {
			labels = append(labels, w.line(changeview.NoteItem(note)).Label)
		}
	}
	if others == 0 {
		return nil
	}
	key := "memory.change.with"
	if others > alsoTouchedListed {
		key = "memory.change.with_more"
	}
	return optional(w.say(key, map[string]string{"items": strings.Join(labels, w.say("list_separator", nil)), "count": strconv.Itoa(others + 1)}))
}

// items 是动到的那一条现在的样子（现在没有了的是没有之前最后的样子）、改之前的样子（改了的才有）；内容彻底清掉了的都没有。
func (w *changeWriter) items(ctx context.Context, change changes.Change) (item, before *appapi.ChangeItem, err error) {
	main := change.Items[0]
	if main.Cleared {
		return nil, nil, nil
	}
	now := main.Current
	switch {
	case change.Action == changes.ActionDeleted:
		now = main.Before
	case now == nil:
		now = main.After
	}
	updated := change.Action == changes.ActionUpdated
	switch change.Kind {
	case changes.KindTodo:
		todo, err := todos.TodoInChange(change, main, now, w.location())
		if err != nil {
			return nil, nil, err
		}
		if main.Current != nil && change.Action != changes.ActionDeleted { // 还在的写现在的样子，和清单里的一致
			todo = w.server.opts.Todos.Current(todo)
		}
		if item = w.todoItem(todo); !updated {
			return item, nil, nil
		}
		was, err := todos.TodoInChange(change, main, main.Before, w.location())
		if err != nil {
			return nil, nil, err
		}
		return item, w.todoItem(was), nil
	case changes.KindWatch:
		watch, err := watches.WatchInChange(change, main, now)
		if err != nil {
			return nil, nil, err
		}
		item = w.item(changeview.WatchItem(watch))
		item.WatchId = &watch.ID
		if !updated {
			return item, nil, nil
		}
		was, err := watches.WatchInChange(change, main, main.Before)
		if err != nil {
			return nil, nil, err
		}
		return item, w.item(changeview.WatchItem(was)), nil
	case changes.KindFixedCost:
		show := func(state []byte) (*appapi.ChangeItem, error) {
			fixed, err := expenses.FixedInChange(change, main, state)
			if err != nil {
				return nil, err
			}
			next, err := w.server.opts.FixedCosts.NextInChange(ctx, fixed)
			shown := w.item(changeview.FixedCostItem(fixed))
			shown.FixedCostNext = dateOrNil(next)
			return shown, err
		}
		if item, err = show(now); err != nil {
			return nil, nil, err
		}
		if item.FixedCostId = &main.ID; updated {
			before, err = show(main.Before)
		}
		return item, before, err
	case changes.KindMemory:
		show := func(state []byte) (*appapi.ChangeItem, error) {
			note, err := notes.NoteInChange(change, main, state)
			if err != nil {
				return nil, err
			}
			shown, view := w.item(changeview.NoteItem(note)), noteOf(note)
			shown.Note, shown.Detail = &view, w.alsoTouched(change)
			return shown, nil
		}
		if item, err = show(now); err == nil && updated {
			before, err = show(main.Before)
		}
		return item, before, err
	case changes.KindExpense:
		namer, err := w.categoryNamer(ctx)
		if err != nil {
			return nil, nil, err
		}
		show := func(state []byte) (*appapi.ChangeItem, error) {
			expense, err := expenses.ExpenseInChange(change, main, state)
			if err != nil {
				return nil, err
			}
			shown, view := w.item(changeview.ExpenseItem(expense)), namer.expense(expense)
			shown.Expense = &view
			return shown, nil
		}
		if item, err = show(now); err == nil && updated {
			before, err = show(main.Before)
		}
		return item, before, err
	}
	occurrence, err := calendar.OccurrenceOfChange(change, w.location(), time.Now())
	if err != nil {
		return nil, nil, err
	}
	item = w.occurrence(occurrence, calendar.Scope{Kind: change.Scope, At: change.Occurrence})
	if !updated {
		return item, nil, nil
	}
	sides, err := calendar.SidesOfChange(change)
	if err != nil || sides.Before == nil {
		return item, nil, err
	}
	return item, w.occurrence(calendar.Occurrence{Event: *sides.Before, Start: sides.Before.Start, End: sides.Before.End},
		calendar.Scope{Kind: change.Scope, At: change.Occurrence}), nil
}

func (w *changeWriter) occurrence(occurrence calendar.Occurrence, scope calendar.Scope) *appapi.ChangeItem {
	summary := changeview.EventItem(occurrence.Event, scope)
	summary.At, summary.End = occurrence.Start, occurrence.End
	shown := w.item(summary)
	if occurrence.Event.Origin != calendar.OriginReminder { // 提醒就是到点说，不用再写一遍
		shown.Alerts = optional(w.server.opts.Phrases.ValueText(w.language, changeview.AlertsValue(occurrence.Event)))
	}
	shown.Occurrence = &appapi.Occurrence{Event: eventOf(occurrence.Event), Start: occurrence.Start, End: occurrence.End, Recurring: occurrence.Event.Rule != ""}
	return shown
}

// undo 是能不能撤、最晚到什么时候、撤不了的原因。
func (w *changeWriter) undo(status changes.Status) appapi.ChangeUndo {
	out := appapi.ChangeUndo{Available: status.CanUndo, RedoAvailable: status.CanRedo}
	if !status.CanUndo && !status.CanRedo {
		out.Reason = optional(w.reason(status.Reason))
		return out
	}
	if !status.Until.IsZero() {
		until := status.Until
		out.Until = &until
		out.UntilNote = optional(w.say("change.until", map[string]string{"date": w.server.opts.Phrases.TimeText(w.language, until, until, false)}))
	}
	return out
}

// undoRefusals 是撤不了、找不回来的几种原因（按错误的类型分）和说明的键。
var undoRefusals = []struct {
	err  error
	text string
}{{changes.ErrChanged, "change.reason.changed"}, {changes.ErrUndone, "change.reason.undone"}, {changes.ErrNotUndone, "change.reason.not_undone"},
	{changes.ErrExpired, "change.reason.expired"}, {changes.ErrPast, "change.reason.past"}, {changes.ErrFull, "change.reason.full"}}

// reason 是撤不了的原因；不是那几种的（问模块的时候出错了）是「现在撤不了」。
func (w *changeWriter) reason(err error) string {
	for _, refusal := range undoRefusals {
		if errors.Is(err, refusal.err) {
			return w.say(refusal.text, nil)
		}
	}
	return w.say("change.reason.failed", nil)
}

// changesClosed 判断这几类改动（空 = 全部）里有没有哪一类现在读不到：存它的库打不开、单独关掉了。
func (s *Server) changesClosed(kinds []changes.Kind) bool {
	if !s.closed(appapi.UnavailableFeatureExpenses) {
		return false
	}
	for _, kind := range kinds {
		if kind == changes.KindExpense {
			return true
		}
	}
	return len(kinds) == 0
}

// changeProblem 是取、撤销一次改动出错时的回答。编号看不出是哪一块的：有一块关着时，找不到的可能就在那一块里，不能说没有。
func (s *Server) changeProblem(ctx context.Context, what string, err error) problemReply {
	if errors.Is(err, changes.ErrNotFound) {
		if s.changesClosed(nil) {
			return s.fail(ctx, http.StatusServiceUnavailable, appapi.ErrorCodeFeatureUnavailable, nil)
		}
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
	}
	for _, refusal := range undoRefusals {
		if errors.Is(err, refusal.err) {
			return s.conflict(ctx, s.texts.say(s.languageOf(ctx), refusal.text, nil))
		}
	}
	return s.internalError(ctx, what, err)
}

// conflict 是写明原因的 409。
func (s *Server) conflict(ctx context.Context, detail string) problemReply {
	reply := s.fail(ctx, http.StatusConflict, appapi.ErrorCodeConflict, nil)
	reply.problem.Detail = &detail
	return reply
}

// ListChanges 实现 appapi.StrictServerInterface。
func (s *Server) ListChanges(ctx context.Context, request appapi.ListChangesRequestObject) (appapi.ListChangesResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Changes == nil {
		return s.notImplemented(ctx), nil
	}
	query := changes.Query{Before: deref(request.Params.Before), Limit: pageSize + 1, SkipUndos: true} // 多取一条：看还有没有更早的
	for _, kind := range deref(request.Params.Kind) {
		query.Kinds = append(query.Kinds, changes.Kind(kind))
	}
	if len(query.Kinds) == 0 {
		query.Kinds = firstKinds
	}
	for _, action := range deref(request.Params.Action) {
		query.Actions = append(query.Actions, changes.Action(action))
	}
	list, err := s.opts.Changes.Changes(ctx, account.OwnerPerson, query)
	if err != nil {
		return s.internalError(ctx, "读改动", err), nil
	}
	page := appapi.ChangePage{Changes: []appapi.Change{}, Unavailable: []appapi.UnavailableFeature{}}
	if s.changesClosed(query.Kinds) {
		page.Unavailable = append(page.Unavailable, appapi.UnavailableFeatureExpenses)
	}
	if len(list) > pageSize {
		list = list[:pageSize]
		page.NextBefore = &list[pageSize-1].ID
	}
	writer := s.changeWriter(ctx, account.OwnerPerson)
	for _, change := range list {
		written, err := writer.write(ctx, change)
		if err != nil {
			return s.internalError(ctx, "写改动", err), nil
		}
		page.Changes = append(page.Changes, written)
	}
	return appapi.ListChanges200JSONResponse(page), nil
}

// oneChange 做一件事（取、撤销、找回），把那次改动写成给 App 的样子；出错时交回回答。
func (s *Server) oneChange(ctx context.Context, what string, do func(book Changes, person string) (changes.Change, error)) (appapi.Change, *problemReply) {
	account, denied := s.me(ctx)
	if denied != nil {
		return appapi.Change{}, denied
	}
	if s.opts.Changes == nil {
		reply := s.notImplemented(ctx)
		return appapi.Change{}, &reply
	}
	change, err := do(s.opts.Changes, account.OwnerPerson)
	if err != nil {
		reply := s.changeProblem(ctx, what, err)
		return appapi.Change{}, &reply
	}
	written, err := s.changeWriter(ctx, account.OwnerPerson).write(ctx, change)
	if err != nil {
		reply := s.internalError(ctx, what, err)
		return appapi.Change{}, &reply
	}
	return written, nil
}

// GetChange 实现 appapi.StrictServerInterface。
func (s *Server) GetChange(ctx context.Context, request appapi.GetChangeRequestObject) (appapi.GetChangeResponseObject, error) {
	change, problem := s.oneChange(ctx, "读一次改动", func(book Changes, person string) (changes.Change, error) {
		return book.Change(ctx, person, request.ChangeId)
	})
	if problem != nil {
		return *problem, nil
	}
	return appapi.GetChange200JSONResponse(change), nil
}

// UndoChange 实现 appapi.StrictServerInterface。
func (s *Server) UndoChange(ctx context.Context, request appapi.UndoChangeRequestObject) (appapi.UndoChangeResponseObject, error) {
	change, problem := s.oneChange(ctx, "撤销改动", func(book Changes, person string) (changes.Change, error) {
		change, err := book.UndoChange(ctx, person, request.ChangeId)
		s.logger.Info("撤销改动", "change", request.ChangeId, "kind", change.Kind, "err", err)
		return change, err
	})
	if problem != nil {
		return *problem, nil
	}
	return appapi.UndoChange200JSONResponse(change), nil
}

// RedoChange 实现 appapi.StrictServerInterface。
func (s *Server) RedoChange(ctx context.Context, request appapi.RedoChangeRequestObject) (appapi.RedoChangeResponseObject, error) {
	change, problem := s.oneChange(ctx, "找回撤销了的改动", func(book Changes, person string) (changes.Change, error) {
		change, err := book.RedoChange(ctx, person, request.ChangeId)
		s.logger.Info("找回撤销了的改动", "change", request.ChangeId, "kind", change.Kind, "err", err)
		return change, err
	})
	if problem != nil {
		return *problem, nil
	}
	return appapi.RedoChange200JSONResponse(change), nil
}

// confirmationCard 是给 App 的一次要确认的操作：做什么、动哪几条、现在怎样，都从存着的那次操作里取，不看模型怎么说。
// found 为 false：很早以前的、没有记下来的，不知道结果，不能点。
func (s *Server) confirmationCard(ctx context.Context, card brain.Card, action brain.ConfirmationRecord, found bool) appapi.ConfirmationCard {
	language, now := s.languageOf(ctx), time.Now()
	out := appapi.ConfirmationCard{ActionId: card.ActionID, Label: s.opts.Phrases.ToolLabel(language, brain.ToolCall{Name: cmp.Or(action.Tool, card.Tool)}, ""),
		ExpiresAt: card.ExpiresAt, State: appapi.ConfirmationStateUnknown, Items: []appapi.ConfirmationItem{}}
	if found {
		state := action.StateAt(now)
		out.ExpiresAt, out.Source, out.State = action.ExpiresAt, optional(action.Source), string(state)
		out.Open, out.CanRetry = state == brain.ConfirmationOpen, action.CanRetryAt(now)
		if action.Reason != "" {
			out.Reason = optional(s.texts.say(language, "confirmation.reason."+string(action.Reason), nil))
		}
		for _, item := range s.opts.Phrases.ConfirmationItems(language, action.Items) {
			out.Items = append(out.Items, appapi.ConfirmationItem{Label: item.Label, Detail: optional(item.Detail), Before: optional(item.Before),
				After: optional(item.After)})
		}
		if action.Items == nil && action.Arguments == nil {
			out.ItemsNote = optional(s.texts.say(language, "confirmation.items_cleared", map[string]string{"days": daysText(brain.KeepConfirmationContent)}))
		}
	}
	label := out.State
	if action.State == brain.ConfirmationConfirmed && action.FinishedAt.IsZero() && found {
		label = "running"
	}
	out.StateLabel = s.texts.say(language, "confirmation.state."+label, nil)
	return out
}

// joined 把几个名字按语言连起来。
func (s *Server) joined(language string, names []string) string {
	return strings.Join(names, s.texts.say(language, "list_separator", nil))
}
