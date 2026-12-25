package todos

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/retention"
)

// 满期限的彻底删：行、改动记录里存着的内容都没了，库文件里也找不到；没到期的、在用的、别人的一件不动；到期的（还没清到的也算）撤销不了，没到期的写明留到什么时候。
// 第一次彻底删之前自己等自己的三天，库里别的几类早就等够了也一样。
func TestPurgeDeletedTodos(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	store, err := OpenStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, now := t.Context(), time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	kept := retention.NewWindow(30*24*time.Hour, 0, clock)
	service := NewService(store, Options{Location: time.UTC, Now: clock, Logger: slog.New(slog.DiscardHandler), Retention: kept})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	add := func(person, title string) Todo {
		t.Helper()
		todo, err := service.Add(ctx, person, Input{Title: title})
		must(err)
		return todo
	}
	remove := func(person string, id int64) string {
		t.Helper()
		_, err := service.Delete(ctx, person, id)
		must(err)
		list, err := service.Changes(ctx, person, changes.Query{Limit: 1})
		must(err)
		return list[0].ID
	}
	due, late, others := add("主人", "到期的机密"), add("主人", "还没到期的"), add("太太", "别人的")
	add("主人", "在用的")
	dueChange := remove("主人", due.ID)
	now = now.Add(24 * time.Hour)
	lateChange := remove("主人", late.ID)
	remove("太太", others.ID)
	now = now.Add(29 * 24 * time.Hour) // 第一件正好满三十天
	if full, err := service.Full(ctx, kept.FullBefore()); err != nil || full.Count != 1 {
		t.Errorf("满了期限的：%+v %v", full, err)
	}
	if change, err := service.Change(ctx, "主人", lateChange); err != nil || !change.Status.CanUndo || !change.Status.Until.Equal(now.Add(24*time.Hour)) {
		t.Errorf("没到期的写明留到什么时候：%+v %v", change.Status, err)
	}
	if _, err := service.UndoChange(ctx, "主人", dueChange); !errors.Is(err, changes.ErrExpired) {
		t.Errorf("到期了、还没清到的也撤不了：%v", err)
	}
	if purged, err := service.Purge(ctx, kept.ExpiredBefore()); err != nil || purged != 1 {
		t.Fatalf("清了 %d 件：%v", purged, err)
	}
	must(checkpoint(ctx, store))
	data, err := os.ReadFile(path)
	must(err)
	if bytes.Contains(data, []byte("到期的机密")) || !bytes.Contains(data, []byte("还没到期的")) || !bytes.Contains(data, []byte("别人的")) || !bytes.Contains(data, []byte("在用的")) {
		t.Error("库文件里：到期的应没了，别的应都在")
	}
	if _, err := service.UndoChange(ctx, "主人", lateChange); err != nil {
		t.Errorf("没到期的撤得了：%v", err)
	}

	for range 5 { // 库里别的几类早就等够了
		_, err := retention.WaitedIn(ctx, store.db, now)
		must(err)
		now = now.Add(24 * time.Hour)
	}
	if waited, err := service.WaitedToPurge(ctx, now); err != nil || waited != 0 {
		t.Errorf("要办的自己从头等：%v %v", waited, err)
	}
	forever := NewService(store, Options{Location: time.UTC, Now: clock, Logger: slog.New(slog.DiscardHandler)})
	last := remove("主人", late.ID)
	now = now.AddDate(3, 0, 0)
	if _, err := forever.UndoChange(ctx, "主人", last); err != nil {
		t.Errorf("没有期限的一直撤得了：%v", err)
	}
}

func checkpoint(ctx context.Context, store *Store) error {
	_, err := store.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// 重复的打过勾，出来的下一次后来删了（自己删的、取消打勾收回去的、撤销打勾收回去的）：满期限彻底删以后，那几次改动照样读得出来 —— 是打勾、取消打勾，下一次是哪件没有了。
func TestTicksOutliveThePurgedNextTodo(t *testing.T) {
	for name, remove := range map[string]func(s *Service, done Completion) error{
		"自己删的": func(s *Service, done Completion) error {
			_, err := s.Delete(t.Context(), owner, done.Next.ID)
			return err
		},
		"取消打勾": func(s *Service, done Completion) error {
			_, err := s.Reopen(t.Context(), owner, done.Todo.ID)
			return err
		},
		"撤销打勾": func(s *Service, _ Completion) error {
			list, err := s.Changes(t.Context(), owner, changes.Query{Limit: 1})
			if err == nil {
				_, err = s.UndoChange(t.Context(), owner, list[0].ID)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, hand := newTodos(t, time.Date(2026, 12, 7, 10, 0, 0, 0, tokyo))
			todo := add(t, s, "倒垃圾", OnDate(day(2026, 12, 7)), "FREQ=WEEKLY")
			done, err := s.Complete(t.Context(), owner, todo.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := remove(s, done); err != nil {
				t.Fatal(err)
			}
			hand.set(time.Date(2027, 1, 10, 10, 0, 0, 0, tokyo))
			if purged, err := s.Purge(t.Context(), hand.now().AddDate(0, 0, -30)); err != nil || purged != 1 {
				t.Fatalf("清了 %d 件：%v", purged, err)
			}
			list, err := s.Changes(t.Context(), owner, changes.Query{Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			ticks := 0
			for _, change := range list {
				tick, err := TickOf(change, tokyo)
				if err != nil || tick.Next != nil {
					t.Errorf("%s：%+v %v", change.Action, tick, err)
				}
				if tick.Done || tick.Reopened {
					ticks++
				}
			}
			if want := map[string]int{"自己删的": 1, "取消打勾": 2, "撤销打勾": 2}[name]; ticks != want {
				t.Errorf("认得出 %d 次打勾，应是 %d 次", ticks, want)
			}
		})
	}
}
