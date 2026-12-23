package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorybook"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/retention"
)

// waitingHouse 是升到会彻底删的程序的一家：库在文件里（重启就是关掉再开），钟能拨。每一类都有一条四十天前、一条三十一天前删的。
type waitingHouse struct {
	t       *testing.T
	dir     string
	now     time.Time
	log     bytes.Buffer
	expired expiredData
	chat    *chat.Service
	book    *memorybook.Book
	close   func()
}

const longAgo, justDue = "四十天前的机密", "三十一天前的机密"

func (h *waitingHouse) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

// start 是服务端启动一次。
func (h *waitingHouse) start() {
	h.t.Helper()
	ctx := h.t.Context()
	clock := func() time.Time { return h.now }
	logger := slog.New(slog.NewTextHandler(&h.log, nil))
	kept := retention.NewWindow(30*24*time.Hour, retention.FirstWait, clock)
	conversations, err := conversationstore.OpenSQLite(ctx, filepath.Join(h.dir, "conversations.db"))
	h.must(err)
	remembered, err := notes.OpenSQLite(ctx, filepath.Join(h.dir, "notes.db"), notes.WithClock(clock), notes.WithRetention(kept))
	h.must(err)
	events, err := calendar.OpenStore(ctx, filepath.Join(h.dir, "notes.db"))
	h.must(err)
	background, err := backstory.Open(ctx, conversations, nil, time.Hour, logger)
	h.must(err)
	background.KeepRemovedFor(kept)
	h.expired = expiredData{kept: kept, conversations: conversations, book: brain.NewConversationBook(conversations, brain.Options{}, logger), background: background,
		memory:   memory.NewKeeper(remembered, nil, nil, 100, logger),
		calendar: calendar.NewService(events, calendar.Options{Location: time.UTC, Now: clock, Logger: logger, Retention: kept}), logger: logger}
	h.chat = chat.NewService(ctx, chat.Options{Store: conversations, Retention: kept, Logger: logger})
	h.book = memorybook.NewBook(memorybook.Options{Notes: h.expired.memory, Background: background, Conversations: conversations, Retention: kept, Now: clock, Logger: logger})
	h.close = func() { _, _, _ = events.Close(), remembered.Close(), conversations.Close() }
	_, err = kept.Count(ctx, h.expired.places()...)
	h.must(err)
}

func (h *waitingHouse) restart() {
	h.close()
	h.start()
}

// fill 加上每一类的一条，在 deleted 那时删掉。
func (h *waitingHouse) fill(name string, deleted time.Time) {
	ctx, present := h.t.Context(), h.now
	h.now = deleted
	defer func() { h.now = present }()
	store := h.expired.conversations
	_, err := store.CreateThread(ctx, "主人", name, false, h.now)
	h.must(err)
	outcome, err := h.expired.memory.Remember(ctx, "主人", memory.Input{Content: name + "记忆", Source: notes.SourceOwner, Carry: memory.CarryNone})
	h.must(err)
	event, err := h.expired.calendar.Create(ctx, "主人", calendar.Input{Title: name + "日程", Start: h.now, End: h.now})
	h.must(err)
	h.must(store.ReplaceGenerated(ctx, "主人", []conversationstore.BackstoryItem{{ID: name, Text: name + "背景"}}, nil, nil, h.now))
	h.must(store.DeleteThread(ctx, "主人", name, h.now))
	_, err = h.expired.memory.Forget(ctx, "主人", outcome.ID)
	h.must(err)
	h.must(h.expired.calendar.Delete(ctx, "主人", event.ID, calendar.Scope{}))
	h.must(store.DeleteBackstoryItem(ctx, "主人", name, h.now))
	// 只从这条对话来的背景：跟着它一起彻底删
	h.must(h.expired.conversations.ReplaceGenerated(ctx, "主人", []conversationstore.BackstoryItem{{ID: name + "跟着", Text: name + "跟着的背景", Sources: []conversationstore.TurnKey{{Thread: name, Seq: 1}}}},
		nil, nil, h.now))
}

// left 是每一类还剩几条满了期限的（没彻底删的）。
func (h *waitingHouse) left() string {
	h.t.Helper()
	ctx, before := h.t.Context(), h.expired.kept.FullBefore()
	var counts []string
	add := func(name string, full retention.Full, err error) {
		h.must(err)
		counts = append(counts, fmt.Sprintf("%s %d", name, full.Count))
	}
	full, err := h.expired.conversations.FullThreads(ctx, before)
	add("对话", full, err)
	full, err = h.expired.background.FullRemoved(ctx, before)
	add("背景", full, err)
	full, err = h.expired.memory.Full(ctx, before)
	add("记忆", full, err)
	full, err = h.expired.calendar.Full(ctx, before)
	add("日程", full, err)
	return strings.Join(counts, " ")
}

func newWaitingHouse(t *testing.T) *waitingHouse {
	h := &waitingHouse{t: t, dir: t.TempDir(), now: time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)}
	h.start()
	t.Cleanup(func() { h.close() })
	h.fill(longAgo, h.now.AddDate(0, 0, -40))
	h.fill(justDue, h.now.AddDate(0, 0, -31))
	return h
}

// 头三天只写日志：每一类满了期限的几条、最早是哪天删的，不写内容；什么都不删，早就满了期限的照样找回、撤销。第四天起彻底删。
func TestTheFirstPurgeWaitsThreeDays(t *testing.T) {
	h := newWaitingHouse(t)
	ctx := t.Context()
	const all = "对话 2 背景 2 记忆 2 日程 2"
	began := h.now
	for day := range 3 {
		h.now = began.Add(time.Duration(day) * 24 * time.Hour)
		if day == 1 {
			h.restart() // 重启不从头算，也不提前
		}
		h.log.Reset()
		left, err := h.expired.round(ctx)
		if h.must(err); left != time.Duration(3-day)*24*time.Hour {
			t.Errorf("第 %d 天还要等 %v", day+1, left)
		}
		line := h.log.String()
		for _, want := range []string{"conversations=2", "background=2", "background_with_conversations=2", "memories=2", "events=2", "conversations_oldest=2026-11-14", "background_oldest=2026-11-14", "memories_oldest=2026-11-14", "events_oldest=2026-11-14"} {
			if !strings.Contains(line, want) {
				t.Errorf("第 %d 天的日志里没有 %s：%s", day+1, want, line)
			}
		}
		if strings.Contains(line, "机密") {
			t.Errorf("日志里写了内容：%s", line)
		}
		if got := h.left(); got != all {
			t.Fatalf("第 %d 天就删了：%s", day+1, got)
		}
	}
	// 早就满了期限的一样列得出来、找得回来、撤销得了
	deleted, err := h.chat.Deleted(ctx, "主人")
	if h.must(err); len(deleted) != 2 || deleted[0].ID != justDue || deleted[1].ID != longAgo || !deleted[1].Until.Equal(began.Add(72*time.Hour)) {
		t.Errorf("删掉的对话：%+v", deleted)
	}
	if _, err := h.chat.Restore(ctx, "主人", longAgo); err != nil {
		t.Errorf("对话：%v", err)
	}
	page, err := h.book.Page(ctx, "主人")
	if h.must(err); len(page.Removed) != 4 {
		t.Fatalf("去掉的应列出 4 条（记忆、背景各两条）：%+v", page.Removed)
	}
	for _, item := range page.Removed {
		if !item.Until.Equal(began.Add(72 * time.Hour)) {
			t.Errorf("%s 写着留到 %v，应是等完那一刻", item.Text, item.Until)
		}
		if strings.HasPrefix(item.Text, longAgo) {
			if _, err := h.book.Restore(ctx, "主人", item.ID); err != nil {
				t.Errorf("%s：%v", item.Text, err)
			}
		}
	}
	deletions, err := h.expired.calendar.Changes(ctx, "主人", changes.Query{Limit: 10, Actions: []changes.Action{changes.ActionDeleted}})
	if h.must(err); len(deletions) != 2 {
		t.Fatalf("删日程的改动：%+v", deletions)
	}
	if _, err := h.expired.calendar.UndoChange(ctx, "主人", deletions[1].ID); err != nil {
		t.Errorf("撤销删日程：%v", err)
	}
	h.now = began.Add(72*time.Hour - time.Second)
	h.restart()
	if left, err := h.expired.round(ctx); err != nil || left != time.Second {
		t.Errorf("还差一秒：%v %v", left, err)
	}
	if got := h.left(); got != "对话 1 背景 1 记忆 1 日程 1" {
		t.Fatalf("差一秒也不删：%s", got)
	}
	h.now = h.now.Add(time.Second)
	h.log.Reset()
	if left, err := h.expired.round(ctx); err != nil || left != 0 {
		t.Fatalf("满三天：%v %v", left, err)
	}
	if line := h.log.String(); !strings.Contains(line, "conversations=1") || !strings.Contains(line, "background_with_conversations=1") { // 恢复了的那条、跟着它的不删
		t.Errorf("删了几条：%s", line)
	}
	if got := h.left(); got != "对话 0 背景 0 记忆 0 日程 0" {
		t.Errorf("第四天该删了：%s", got)
	}
	if _, err := h.chat.Restore(ctx, "主人", justDue); err == nil {
		t.Error("彻底删了的不该恢复得了")
	}
	if deleted, err := h.chat.Deleted(ctx, "主人"); err != nil || len(deleted) != 0 {
		t.Errorf("恢复了的、彻底删了的都不列：%+v %v", deleted, err)
	}
	if page, err = h.book.Page(ctx, "主人"); err != nil || len(page.Removed) != 0 {
		t.Errorf("去掉的应空了：%+v %v", page.Removed, err)
	}
}

// 等的时候系统时间往前跳了一年：早就删的、刚删的都不删。
func TestAClockJumpDoesNotTriggerTheFirstPurge(t *testing.T) {
	h := newWaitingHouse(t)
	began := h.now
	h.now = began.Add(24 * time.Hour)
	if _, err := h.expired.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.now = began.AddDate(1, 0, 0)
	if left, err := h.expired.round(t.Context()); err != nil || left != 24*time.Hour {
		t.Errorf("跳了一年还要等 %v：%v", left, err)
	}
	h.restart()
	if got := h.left(); got != "对话 2 背景 2 记忆 2 日程 2" {
		t.Errorf("时间跳了就删了：%s", got)
	}
}
