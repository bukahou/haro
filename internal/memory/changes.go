package memory

import (
	"context"
	"strconv"

	"github.com/bukahou/haro/internal/changes"
)

// 记住的事的改动记录：记在记事库里（internal/notes），撤销、找回从这里进 —— 提交以后还要把索引里的向量跟上。

var _ changes.Source = (*Keeper)(nil)

// viewer：看得到、撤得了自己的；管理员家的人再加上全家共用的（和记住的事本身同一条规则）。
func (k *Keeper) viewer(person string) changes.Viewer {
	return changes.Viewer{Actor: person, Owners: k.notes.Owners(person)}
}

// ChangeKinds 实现 changes.Source。
func (k *Keeper) ChangeKinds() []changes.Kind { return k.notes.ChangeLog().Kinds() }

// Changes 实现 changes.Source。
func (k *Keeper) Changes(ctx context.Context, person string, query changes.Query) ([]changes.Change, error) {
	return k.notes.ChangeLog().List(ctx, k.viewer(person), query)
}

// Change 实现 changes.Source。
func (k *Keeper) Change(ctx context.Context, person, id string) (changes.Change, error) {
	return k.notes.ChangeLog().Get(ctx, k.viewer(person), id)
}

// UndoChange 实现 changes.Source。
func (k *Keeper) UndoChange(ctx context.Context, person, id string) (changes.Change, error) {
	k.changing.Lock()
	defer k.changing.Unlock()
	change, err := k.notes.ChangeLog().Undo(ctx, k.viewer(person), id)
	return change, k.followUp(ctx, person, change, err)
}

// RedoChange 实现 changes.Source。
func (k *Keeper) RedoChange(ctx context.Context, person, id string) (changes.Change, error) {
	k.changing.Lock()
	defer k.changing.Unlock()
	change, err := k.notes.ChangeLog().Redo(ctx, k.viewer(person), id)
	return change, k.followUp(ctx, person, change, err)
}

// followUp 写回去以后让索引跟上；没写成的（err）原样交回。
func (k *Keeper) followUp(ctx context.Context, person string, change changes.Change, err error) error {
	if err != nil {
		return err
	}
	k.logger.Info("撤销或找回了一次改动", "change", change.ID, "person", person, "state", change.Status.State)
	var ids []int64
	for _, item := range change.Items {
		if id, err := strconv.ParseInt(item.ID, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	written, err := k.notes.Get(ctx, person, ids)
	if err != nil { // 已经写回去了：索引里的下次启动会重新载入，查的时候也会核对忘没忘掉
		k.logger.Warn("撤销以后读不出那几条记忆：按意思找暂时对不上", "change", change.ID, "err", err)
		return nil
	}
	for _, note := range written {
		k.reindex(ctx, note)
	}
	return nil
}
