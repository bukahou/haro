package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 每样东西各有三份：到期的（删了 31 天）、没到期的（删了 29 天）、在用的。清一次只有到期的没了，图片的文件也是；日志写了几条、不写内容；再清一次什么都不删。
func TestPurgeRemovesOnlyWhatIsDue(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Now().Truncate(time.Second)
	clock := now.AddDate(0, 0, -31)
	at := func() time.Time { return clock }
	conversations, err := conversationstore.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conversations.Close() })
	images, err := attachments.OpenFiles(filepath.Join(dir, "images"))
	if err != nil {
		t.Fatal(err)
	}
	remembered, err := notes.OpenSQLite(ctx, filepath.Join(dir, "notes.db"), notes.WithClock(at))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remembered.Close() })
	events, err := calendar.OpenStore(ctx, filepath.Join(dir, "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = events.Close() })
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	schedule := calendar.NewService(events, calendar.Options{Location: time.UTC, Now: at, Logger: logger})
	keeper := memory.NewKeeper(remembered, nil, nil, 100, logger)
	background, err := backstory.Open(ctx, conversations, nil, time.Hour, logger)
	if err != nil {
		t.Fatal(err)
	}
	kept := retention.NewWindow(30*24*time.Hour, 0, at)
	background.KeepRemovedFor(kept)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const due, edge, live = "到期的机密", "没到期的", "在用的"
	notesOf, eventsOf, pictures := map[string]int64{}, map[string]string{}, map[string]string{}
	var items []conversationstore.BackstoryItem
	for i, name := range []string{due, edge, live} {
		_, err := conversations.CreateThread(ctx, "主人", name, false, clock)
		must(err)
		must(conversations.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: name, TurnCount: i + 1, UpdatedAt: clock, History: []brain.ConversationTurn{
			{Seq: i + 1, At: clock.Add(time.Duration(i) * time.Minute), Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: name + "说的"}}}}}))
		pictures[name] = fmt.Sprintf("%032x", i+1)
		must(images.Write(pictures[name], []byte("jpeg")))
		must(conversations.AddAttachment(ctx, conversationstore.Attachment{ID: pictures[name], Person: "主人", Thread: name, CreatedAt: clock}))
		outcome, err := keeper.Remember(ctx, "主人", memory.Input{Content: name + "记忆", Source: notes.SourceOwner, Carry: memory.CarryNone})
		must(err)
		notesOf[name] = outcome.ID
		event, err := schedule.Create(ctx, "主人", calendar.Input{Title: name + "日程", Start: clock, End: clock})
		must(err)
		eventsOf[name] = event.ID
		items = append(items, conversationstore.BackstoryItem{ID: name, Text: name + "背景"})
	}
	must(conversations.ReplaceGenerated(ctx, "主人", items, nil, nil, clock))
	remove := func(name string) {
		must(conversations.DeleteThread(ctx, "主人", name, clock))
		_, err := keeper.Forget(ctx, "主人", notesOf[name])
		must(err)
		must(schedule.Delete(ctx, "主人", eventsOf[name], calendar.Scope{}))
		must(conversations.DeleteBackstoryItem(ctx, "主人", name, clock))
	}
	remove(due)
	clock = now.AddDate(0, 0, -29)
	remove(edge)
	clock = now
	expired := expiredData{kept: kept, conversations: conversations, book: brain.NewConversationBook(conversations, brain.Options{}, logger), images: images, background: background,
		memory: keeper, calendar: schedule, logger: logger}
	log.Reset()
	must(expired.purge(ctx))
	line := log.String()
	for _, want := range []string{"conversations=1", "turns=1", "pictures=1", "background=1", "memories=1", "events=1", "failed=0"} {
		if !strings.Contains(line, want) {
			t.Errorf("日志里没有 %s：%s", want, line)
		}
	}
	if strings.Contains(line, "机密") {
		t.Errorf("日志里写了内容：%s", line)
	}
	if _, err := images.Read(pictures[due]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("到期的图还在：%v", err)
	}
	for _, name := range []string{edge, live} {
		if _, err := images.Read(pictures[name]); err != nil {
			t.Errorf("%s的图：%v", name, err)
		}
		if turns, err := conversations.ThreadTurns(ctx, "主人", name, 0, 10); err != nil || len(turns) != 1 {
			t.Errorf("%s的对话：%v %v", name, turns, err)
		}
	}
	must(conversations.RestoreThread(ctx, "主人", edge, time.Time{}))
	if _, err := keeper.Restore(ctx, "主人", notesOf[edge]); err != nil {
		t.Errorf("没到期的记忆：%v", err)
	}
	if _, err := keeper.Restore(ctx, "主人", notesOf[due]); err == nil {
		t.Error("到期的记忆不该找得回来")
	}
	must(background.Restore(ctx, "主人", edge))
	if _, err := schedule.Get(ctx, "主人", eventsOf[live]); err != nil {
		t.Error(err)
	}
	log.Reset()
	must(expired.purge(ctx))
	if line := log.String(); !strings.Contains(line, "conversations=0") || !strings.Contains(line, "memories=0") || !strings.Contains(line, "events=0") || !strings.Contains(line, "background=0") {
		t.Errorf("第二次不该再删：%s", line)
	}
	// 没开的几处不清，也不出错
	must(expiredData{kept: kept, logger: logger}.purge(ctx))
}

// 每个库的备份各清各的；一个库的目录没有了，别的照清。
func TestExpiredBackupsAreCleared(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	old := now.Add(-sqliteschema.MaxBackupAge - time.Hour)
	for name, at := range map[string]time.Time{"a.db.before-schema-v1": old, "a.db.before-schema-v2": now, "b.db.before-schema-v1": old} {
		file := filepath.Join(dir, name)
		if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Chtimes(file, at, at)); err != nil {
			t.Fatal(err)
		}
	}
	pruneBackups([]databaseFile{{path: filepath.Join(dir, "没有了", "x.db")}, {path: filepath.Join(dir, "a.db")}, {path: filepath.Join(dir, "b.db")}}, now, slog.New(slog.DiscardHandler))
	left, err := filepath.Glob(filepath.Join(dir, "*"))
	if want := []string{filepath.Join(dir, "a.db.before-schema-v2"), filepath.Join(dir, "b.db.before-schema-v1")}; err != nil || !slices.Equal(left, want) {
		t.Errorf("%v %v", left, err)
	}
}
