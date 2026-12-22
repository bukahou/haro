package todos_test

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/todos"
)

// 原来的库文件（记事、日历，还没有要办的表）里加上要办的：原来的一条不少，两边都接着用；同一个文件里别的模块看不到、撤不了要办的改动，
// 反过来也是；不认得要办的那个版本接着写，不碍事。
func TestTodosJoinAnExistingDatabase(t *testing.T) {
	ctx, path := t.Context(), filepath.Join(t.TempDir(), "notes.db")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	open := func() (*calendar.Service, func()) {
		store, err := calendar.OpenStore(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return calendar.NewService(store, calendar.Options{Location: time.UTC, Logger: quiet}), func() { _ = store.Close() }
	}
	memory, err := notes.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer memory.Close()
	events, closeEvents := open()
	start := time.Date(2099, 1, 1, 10, 0, 0, 0, time.UTC)
	event, err := events.Create(ctx, "主人", calendar.Input{Title: "看牙医", Start: start, End: start.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	closeEvents()

	store, err := todos.OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	service := todos.NewService(store, todos.Options{Location: time.UTC, Logger: quiet})
	todo, err := service.Add(ctx, "主人", todos.Input{Title: "交电费"})
	if err != nil {
		t.Fatal(err)
	}
	ticked, err := service.Complete(ctx, "主人", todo.ID)
	if err != nil || ticked.Next != nil {
		t.Fatal(ticked, err)
	}

	events, closeEvents = open() // 不认得要办的那个版本：照常读写、列改动、撤销
	defer closeEvents()
	if kept, err := events.Get(ctx, "主人", event.ID); err != nil || kept.Title != "看牙医" {
		t.Errorf("原来的日程：%+v %v", kept, err)
	}
	list := func(source changes.Source) []changes.Change {
		t.Helper()
		found, err := source.Changes(context.Background(), "主人", changes.Query{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if theirs := list(events); len(theirs) != 1 || theirs[0].Kind != changes.KindEvent {
		t.Errorf("日历的改动：%+v", theirs)
	}
	own := list(service)
	if len(own) != 2 || own[0].Kind != changes.KindTodo {
		t.Fatalf("要办的改动：%+v", own)
	}
	if _, err := events.UndoChange(ctx, "主人", own[0].ID); err == nil {
		t.Error("日历撤了要办的改动")
	}
	if _, err := service.UndoChange(ctx, "主人", own[0].ID); err != nil {
		t.Error(err)
	}
	store.Close()
	again, err := todos.OpenStore(ctx, path) // 再升回来
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if kept, err := todos.NewService(again, todos.Options{Logger: quiet}).Get(ctx, "主人", todo.ID); err != nil || kept.Done() {
		t.Errorf("再升回来：%+v %v", kept, err)
	}
}
