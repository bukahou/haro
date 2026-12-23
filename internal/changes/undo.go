package changes

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"time"
)

// Undo 撤销一次改动：新增的删掉、改了的改回去、删了的恢复；撤销本身也记一条。动过的几条要么都写回去，要么都不动。
// 撤不了时返回原因（ErrChanged、ErrUndone、ErrExpired、ErrPast……，见 Status.Reason），看不到这一条时 ErrNotFound。
// 比较和写回在同一个事务里：同时撤两次只有一次成功。返回撤完以后的这次改动。
func (l *Log) Undo(ctx context.Context, viewer Viewer, id string) (Change, error) {
	return l.rewrite(ctx, viewer, id, false, nil)
}

// Along 是撤销、找回时在同一个事务里跟着做的：那样东西连着的、自己没有改动记录的（账目来自的小票）。每一条都写回去以后调用，
// 返回错误时整个不做。
type Along func(ctx context.Context, tx *sql.Tx, change Change) error

// UndoAlong 同 Undo，另外跟着做 along。
func (l *Log) UndoAlong(ctx context.Context, viewer Viewer, id string, along Along) (Change, error) {
	return l.rewrite(ctx, viewer, id, false, along)
}

// RedoAlong 同 Redo，另外跟着做 along。
func (l *Log) RedoAlong(ctx context.Context, viewer Viewer, id string, along Along) (Change, error) {
	return l.rewrite(ctx, viewer, id, true, along)
}

// Redo 把撤销了的一次改动再找回来（写回改后的样子），条件和撤销一样：撤销以后没再动过。没撤销过的返回 ErrNotUndone。
func (l *Log) Redo(ctx context.Context, viewer Viewer, id string) (Change, error) {
	return l.rewrite(ctx, viewer, id, true, nil)
}

func (l *Log) rewrite(ctx context.Context, viewer Viewer, id string, redo bool, along Along) (Change, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Change{}, err
	}
	defer func() { _ = tx.Rollback() }()
	found, err := selectOne(ctx, tx, viewer.Owners, l.kinds, id)
	if err != nil {
		return Change{}, err
	}
	if len(found) == 0 {
		return Change{}, ErrNotFound
	}
	change := found[0]
	if err := l.inspect(ctx, tx, &change); err != nil {
		return Change{}, err
	}
	switch status := change.Status; {
	case redo && status.CanRedo, !redo && status.CanUndo:
	case redo && status.State == StateCurrent:
		return Change{}, ErrNotUndone
	case !redo && status.State == StateUndone:
		return Change{}, ErrUndone
	default:
		return Change{}, cmp.Or(status.Reason, ErrChanged)
	}
	items := slices.Clone(change.Items)
	if !redo { // 倒着写回去：后做的先撤
		slices.Reverse(items)
	}
	recorder := &Recorder{log: l, tx: tx}
	for _, item := range change.Items { // 主要的那条照样在前
		if err := recorder.Watch(ctx, item.Type, item.ID); err != nil {
			return Change{}, err
		}
	}
	for _, item := range items {
		subject, err := l.subject(item.Type)
		if err != nil {
			return Change{}, err
		}
		if err := subject.write(ctx, tx, item.ID, item.target(redo)); err != nil {
			return Change{}, err
		}
	}
	if along != nil {
		if err := along(ctx, tx, change); err != nil {
			return Change{}, err
		}
	}
	record, err := recorder.finish(ctx, About{Person: change.Person, Actor: viewer.Actor, Kind: change.Kind, Action: rewriting(change.Action, redo),
		Scope: change.Scope, Occurrence: change.Occurrence}, change.ID)
	if err != nil {
		return Change{}, err
	}
	if err := l.inspect(ctx, tx, &change); err != nil {
		return Change{}, err
	}
	if err := tx.Commit(); err != nil {
		return Change{}, err
	}
	notify(ctx, record)
	return change, nil
}

// target 是撤销（redo = 找回）时这一条要写成的样子。
func (i Item) target(redo bool) []byte {
	if redo {
		return i.After
	}
	return i.Before
}

// rewriting 是撤销（redo = 找回）一次 action 算做了什么。
func rewriting(action Action, redo bool) Action {
	switch {
	case action == ActionUpdated:
		return ActionUpdated
	case (action == ActionDeleted) == redo: // 撤销新增、恢复；找回删除
		return ActionDeleted
	default:
		return ActionRestored
	}
}

// inspect 拿现在的样子和记下的比，填好 Items 的 Current 和 Status。
func (l *Log) inspect(ctx context.Context, tx *sql.Tx, change *Change) error {
	asAfter, asBefore, cleared := true, true, false
	for i := range change.Items {
		item := &change.Items[i]
		subject, err := l.subject(item.Type)
		if err != nil {
			return err
		}
		if item.Current, err = subject.current(ctx, tx, item.ID); err != nil {
			return err
		}
		before, err := subject.normalize(item.Before)
		if err != nil {
			return err
		}
		after, err := subject.normalize(item.After)
		if err != nil {
			return err
		}
		cleared = cleared || item.Cleared
		asBefore = asBefore && same(item.Current, before)
		asAfter = asAfter && same(item.Current, after)
	}
	gone := goneItem(change.Items)
	undone := false
	if gone != nil {
		var err error
		if undone, err = lastWasUndoOf(ctx, tx, *gone, change.ID); err != nil {
			return err
		}
	}
	status := &change.Status
	*status = Status{Reason: ErrChanged}
	switch {
	case cleared: // 内容清掉了，比不了：删除的还算数，别的就是后来删掉了
		status.State, status.Reason = StateDeleted, ErrExpired
		if change.Action == ActionDeleted {
			status.State = StateCurrent
		}
		return nil
	case asAfter:
		status.State = StateCurrent
		return l.checkTargets(ctx, tx, change, false)
	case gone != nil && !undone:
		status.State = StateDeleted
		return nil
	case asBefore:
		status.State = StateUndone
		return l.checkTargets(ctx, tx, change, true)
	case undone:
		status.State = StateUndone
		return nil
	default:
		status.State = StateChanged
		return nil
	}
}

// checkTargets 问各个模块写不写得回去，填好能不能撤销（redo = 找回）、最晚到什么时候。写不回去的、问的时候出错的都写成原因，
// 不当成这里出错：一条旧记录有问题，不能让主人正在做的改动、整个清单跟着失败。
func (l *Log) checkTargets(ctx context.Context, tx *sql.Tx, change *Change, redo bool) error {
	var until time.Time
	for _, item := range change.Items {
		subject, err := l.subject(item.Type)
		if err != nil {
			return err
		}
		limit, err := subject.check(ctx, tx, item.ID, item.target(redo))
		if err != nil {
			change.Status.Reason = err
			return nil
		}
		if !limit.IsZero() && (until.IsZero() || limit.Before(until)) {
			until = limit
		}
	}
	change.Status.CanUndo, change.Status.CanRedo, change.Status.Reason, change.Status.Until = !redo, redo, nil, until
	return nil
}

// goneItem：这次改动留着的东西，现在都没了时返回其中一条，不然返回 nil。主要的那条是这次新建的，只看新建的几条（只改这一次时另建的
// 那条删掉了就算，原来的系列还在）；不是的都看（打勾时跟着出来的下一次删掉了，打勾的那条还在，不算没了）。
func goneItem(items []Item) *Item {
	var kept, created []*Item
	for i := range items {
		if item := &items[i]; item.After != nil {
			kept = append(kept, item)
			if item.Before == nil {
				created = append(created, item)
			}
		}
	}
	if len(created) > 0 && items[0].Before == nil {
		kept = created
	}
	if len(kept) == 0 || slices.ContainsFunc(kept, func(item *Item) bool { return item.Current != nil }) {
		return nil
	}
	return kept[0]
}
