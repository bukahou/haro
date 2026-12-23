package memory

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/notes"
)

// 清理和撤销、恢复、新记同时来：撤销、恢复说成了的一定还在，没说成的彻底没了；新记的、在用的一条不少。
func TestPurgeWhileRestoring(t *testing.T) {
	store, err := notes.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	keeper := NewKeeper(store, nil, nil, 500, quiet)
	ctx := t.Context()
	const count = 60
	var ids []int64
	for i := range count {
		outcome, err := keeper.Remember(ctx, "主人", Input{Content: fmt.Sprintf("第 %02d 条", i), Source: notes.SourceOwner, Carry: CarryNone})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := keeper.Forget(ctx, "主人", outcome.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, outcome.ID)
	}
	list, err := keeper.Changes(ctx, "主人", changes.Query{Limit: count, Actions: []changes.Action{changes.ActionDeleted}})
	if err != nil || len(list) != count {
		t.Fatal(len(list), err)
	}
	cutoff := time.Now().Add(time.Minute) // 都算到期了
	back := make([]bool, count)
	var work sync.WaitGroup
	work.Go(func() {
		time.Sleep(3 * time.Millisecond) // 先让别人恢复几条
		for range 5 {
			if _, err := keeper.Purge(ctx, cutoff); err != nil {
				t.Error(err)
			}
		}
	})
	work.Go(func() {
		for i := 0; i < count; i += 2 {
			_, err := keeper.Restore(ctx, "主人", ids[i])
			if back[i] = err == nil; err != nil && !errors.Is(err, notes.ErrNotFound) {
				t.Error(err)
			}
		}
	})
	work.Go(func() {
		for i := 1; i < count; i += 2 {
			_, err := keeper.UndoChange(ctx, "主人", list[count-1-i].ID) // 新的在前
			if back[i] = err == nil; err != nil && !errors.Is(err, changes.ErrExpired) {
				t.Error(err)
			}
		}
	})
	work.Go(func() {
		for i := range 20 {
			if _, err := keeper.Remember(ctx, "主人", Input{Content: fmt.Sprintf("新记的 %d", i), Source: notes.SourceOwner, Carry: CarryNone}); err != nil {
				t.Error(err)
			}
		}
	})
	work.Wait()
	found, err := keeper.Notes(ctx, "主人", ids)
	if err != nil {
		t.Fatal(err)
	}
	live := map[int64]bool{}
	for _, note := range found {
		live[note.ID] = note.DeletedAt.IsZero()
	}
	restored := 0
	for i, id := range ids {
		if live[id] != back[i] {
			t.Errorf("第 %d 条：说恢复了 %v，在用 %v", i, back[i], live[id])
		}
		if back[i] {
			restored++
		}
	}
	if all, _, err := store.List(ctx, "主人", 0, 1000); err != nil || len(all) != restored+20 {
		t.Errorf("在用的 %d 条，应是恢复的 %d + 新记的 20：%v", len(all), restored, err)
	}
	t.Logf("恢复成了 %d 条", restored)
}
