package main

import (
	"bytes"
	"errors"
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
	"github.com/bukahou/haro/internal/todos"
)

// waitingHouse 是升到会彻底删的程序的一家：库在文件里（重启就是关掉再开），钟能拨。每一类都有一条四十天前、一条三十一天前删的。
type waitingHouse struct {
	t       *testing.T
	dir     string
	now     time.Time
	log     bytes.Buffer
	expired expiredData
	tasks   expiredData // 要办的：自己等自己的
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
	taskStore, err := todos.OpenStore(ctx, filepath.Join(h.dir, "notes.db"))
	h.must(err)
	keptTasks := retention.NewWindow(30*24*time.Hour, retention.FirstWait, clock)
	h.tasks = expiredData{kept: keptTasks, todos: todos.NewService(taskStore, todos.Options{Location: time.UTC, Now: clock, Logger: logger, Retention: keptTasks}), logger: logger}
	background, err := backstory.Open(ctx, conversations, nil, time.Hour, logger)
	h.must(err)
	background.KeepRemovedFor(kept)
	h.expired = expiredData{kept: kept, conversations: conversations, book: brain.NewConversationBook(conversations, brain.Options{}, logger), background: background,
		memory:   memory.NewKeeper(remembered, nil, nil, 100, logger),
		calendar: calendar.NewService(events, calendar.Options{Location: time.UTC, Now: clock, Logger: logger, Retention: kept}), logger: logger}
	h.chat = chat.NewService(ctx, chat.Options{Store: conversations, Retention: kept, Logger: logger})
	h.book = memorybook.NewBook(memorybook.Options{Notes: h.expired.memory, Background: background, Conversations: conversations, Retention: kept, Now: clock, Logger: logger})
	h.close = func() { _, _, _, _ = taskStore.Close(), events.Close(), remembered.Close(), conversations.Close() }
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

// 要办的比别的几类晚开始彻底删：升上来以后它自己从头等三天（只数不删，早就删了的照样撤销得了），别的几类照原来的日子清，不跟着重新等。
func TestTodosWaitTheirOwnThreeDays(t *testing.T) {
	h := newWaitingHouse(t)
	ctx, present := t.Context(), h.now
	var changed []string
	for _, days := range []int{-40, -31, -29} {
		h.now = present.AddDate(0, 0, days)
		task, err := h.tasks.todos.Add(ctx, "主人", todos.Input{Title: fmt.Sprintf("%d 天的机密", -days)})
		h.must(err)
		_, err = h.tasks.todos.Delete(ctx, "主人", task.ID)
		h.must(err)
		list, err := h.tasks.todos.Changes(ctx, "主人", changes.Query{Limit: 1})
		h.must(err)
		changed = append(changed, list[0].ID)
	}
	h.now = present
	for range 3 { // 旧的一版：别的几类等够了，要办的还没有人数过
		_, err := purgeRound(ctx, []expiredData{h.expired})
		h.must(err)
		h.now = h.now.Add(24 * time.Hour)
	}
	h.restart() // 升上来
	rounds := []expiredData{h.expired, h.tasks}
	h.log.Reset()
	next, err := purgeRound(ctx, rounds)
	if h.must(err); next != purgeInterval {
		t.Errorf("还要等三天的不用提前来：%v", next)
	}
	if got := h.left(); got != "对话 0 背景 0 记忆 0 日程 0" {
		t.Errorf("别的几类该照原来的日子删：%s", got)
	}
	if line := h.log.String(); !strings.Contains(line, "todos=3") || !strings.Contains(line, "todos_oldest=2026-11-14") || strings.Contains(line, "机密") || strings.Contains(line, "todos=0") {
		t.Errorf("只数不删，写几条、不写内容：%s", line)
	}
	if _, err := h.tasks.todos.UndoChange(ctx, "主人", changed[0]); err != nil {
		t.Errorf("等的这几天，早就删了的还撤销得了：%v", err)
	}
	began := h.now
	h.now = began.Add(24 * time.Hour)
	_, err = purgeRound(ctx, rounds)
	h.must(err)
	h.now = began.Add(72*time.Hour - time.Minute)
	h.restart()
	rounds = []expiredData{h.expired, h.tasks}
	if next, err = purgeRound(ctx, rounds); err != nil || next > 24*time.Hour {
		t.Errorf("%v %v", next, err)
	}
	if full, err := h.tasks.todos.Full(ctx, h.tasks.kept.FullBefore()); err != nil || full.Count != 2 {
		t.Fatalf("不到三天就删了：%+v %v", full, err)
	}
	h.now = h.now.Add(24 * time.Hour)
	h.log.Reset()
	_, err = purgeRound(ctx, rounds)
	h.must(err)
	if full, err := h.tasks.todos.Full(ctx, h.tasks.kept.FullBefore()); err != nil || full.Count != 0 || !strings.Contains(h.log.String(), "todos=2") {
		t.Errorf("满三天该删了：%+v %v %s", full, err, h.log.String())
	}
	if _, err := h.tasks.todos.UndoChange(ctx, "主人", changed[1]); !errors.Is(err, changes.ErrExpired) {
		t.Errorf("彻底删了的撤销不了：%v", err)
	}
	if list, err := h.tasks.todos.Open(ctx, "主人"); err != nil || len(list) != 1 {
		t.Errorf("撤销回来的那件还在：%+v %v", list, err)
	}
}

// 接线：要办的用自己的那一份期限（撤销得了多久也照它），别的几类用原来的；没开要办的没有那一份。
func TestTodosHaveTheirOwnWindow(t *testing.T) {
	deps := services{removed: retention.NewWindow(time.Hour, 0, time.Now), removedTodos: retention.NewWindow(time.Hour, 0, time.Now)}
	rounds := expiredRounds(deps, tooling{todos: &todos.Service{}}, nil, nil, slog.New(slog.DiscardHandler))
	if len(rounds) != 2 || rounds[0].kept != deps.removed || rounds[0].todos != nil || rounds[1].kept != deps.removedTodos || rounds[1].todos == nil {
		t.Errorf("%+v", rounds)
	}
	if rounds = expiredRounds(deps, tooling{}, nil, nil, slog.New(slog.DiscardHandler)); len(rounds) != 1 {
		t.Errorf("没开要办的：%d 份", len(rounds))
	}
}
