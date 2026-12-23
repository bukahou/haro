package changes

import (
	"cmp"
	"context"
	"errors"
	"slices"
)

// Source 是一个有改动记录的模块的服务层（memory.Keeper、calendar.Service、expenses.Service 实现）：person 只看得到、动得了自己的
// （记忆里管理员家的人再加上全家共用的）。
type Source interface {
	// ChangeKinds 是它管的几类。
	ChangeKinds() []Kind
	// Changes 列出 person 的改动（新的在前），见 Log.List。
	Changes(ctx context.Context, person string, query Query) ([]Change, error)
	// Change 是 person 的一次改动；没有时 ErrNotFound。
	Change(ctx context.Context, person, id string) (Change, error)
	// UndoChange 撤销、RedoChange 再找回，见 Log.Undo、Log.Redo；提交以后的事（重新挂提醒、补向量）也做好。
	UndoChange(ctx context.Context, person, id string) (Change, error)
	RedoChange(ctx context.Context, person, id string) (Change, error)
}

// Book 把几个模块的改动合在一起：按编号找到是哪个模块的，列的时候按时间排。
type Book struct{ sources []Source }

// NewBook 合起几个模块（没开的那块不放进来：它的改动当成没有）。
func NewBook(sources ...Source) Book { return Book{sources: sources} }

// Changes 列出 person 的改动，新的在前，最多 query.Limit 条。
func (b Book) Changes(ctx context.Context, person string, query Query) ([]Change, error) {
	var merged []Change
	for _, source := range b.sources {
		list, err := source.Changes(ctx, person, query)
		if err != nil {
			return nil, err
		}
		merged = append(merged, list...)
	}
	slices.SortFunc(merged, func(a, b Change) int { return cmp.Compare(b.ID, a.ID) })
	return merged[:min(len(merged), max(query.Limit, 0))], nil
}

// Change 是 person 的一次改动；没有时 ErrNotFound。
func (b Book) Change(ctx context.Context, person, id string) (Change, error) {
	return b.find(func(source Source) (Change, error) { return source.Change(ctx, person, id) })
}

// UndoChange 撤销 person 的一次改动。
func (b Book) UndoChange(ctx context.Context, person, id string) (Change, error) {
	return b.find(func(source Source) (Change, error) { return source.UndoChange(ctx, person, id) })
}

// RedoChange 把撤销了的一次改动再找回来。
func (b Book) RedoChange(ctx context.Context, person, id string) (Change, error) {
	return b.find(func(source Source) (Change, error) { return source.RedoChange(ctx, person, id) })
}

// find 逐个模块做，直到有一个认得这个编号（各模块只认自己那几类的）。
func (b Book) find(do func(Source) (Change, error)) (Change, error) {
	for _, source := range b.sources {
		if change, err := do(source); !errors.Is(err, ErrNotFound) {
			return change, err
		}
	}
	return Change{}, ErrNotFound
}
