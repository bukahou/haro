package main

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/retention"
)

// readyMailer 只让起草。
type readyMailer struct{ outgoingmail.Mailer }

func (readyMailer) Ready(context.Context, string) error                  { return nil }
func (readyMailer) SentTo(context.Context, string, string) (bool, error) { return true, nil }

// 升上来头三天只数不清（重启接着数），写几条、最早哪天建的；第四天起清：空的连没发的文件一起没，没满一天的、起草过邮件的、从里面记下过事的留着。
func TestEmptyThreadsWaitThreeDaysThenGo(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	now := time.Now().Truncate(time.Second)
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	remembered, err := notes.OpenSQLite(ctx, filepath.Join(dir, "notes.db"))
	must(err)
	t.Cleanup(func() { _ = remembered.Close() })
	keeper := memory.NewKeeper(remembered, nil, nil, 100, slog.New(slog.DiscardHandler))
	drafts, err := outgoingmail.OpenStore(ctx, filepath.Join(dir, "connectors.db"))
	must(err)
	mails := outgoingmail.NewService(ctx, drafts, outgoingmail.Options{Mailer: readyMailer{}, AskedTTL: time.Minute, Location: time.UTC, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { _ = mails.Close() })
	images, err := attachments.OpenFiles(filepath.Join(dir, "images"))
	must(err)
	var empties emptyThreads
	start := func() func() {
		store, err := conversationstore.OpenSQLite(ctx, filepath.Join(dir, "conversations.db"))
		must(err)
		empties = emptyThreads{kept: retention.NewWindow(chat.EmptyKept, retention.FirstWait, func() time.Time { return now }), store: store, logger: logger,
			chat: chat.NewService(ctx, chat.Options{Store: store, Images: images, Open: brain.NewConversationBook(store, brain.Options{}, logger),
				References: []func(context.Context, string, string) (bool, error){mails.WrittenIn, keeper.WrittenIn}, Logger: logger})}
		return func() { _ = store.Close() }
	}
	stop := start()
	left := func() []string {
		t.Helper()
		threads, err := empties.store.Threads(ctx, "主人", true)
		must(err)
		var ids []string
		for _, thread := range threads {
			ids = append(ids, thread.ID)
		}
		slices.Sort(ids)
		return ids
	}
	began := now
	for _, id := range []string{"empty", "mailed", "noted"} {
		_, err := empties.store.CreateThread(ctx, "主人", id, false, began.Add(-26*time.Hour))
		must(err)
	}
	const unsent = "0123456789abcdef0123456789abcdef"
	must(images.Write(unsent, []byte("jpeg")))
	must(empties.store.AddAttachment(ctx, conversationstore.Attachment{ID: unsent, Person: "主人", Thread: "empty", Name: "合同.pdf", CreatedAt: began.Add(-26 * time.Hour)}))
	_, err = mails.Draft(ctx, "主人", outgoingmail.Request{Thread: "mailed", To: []outgoingmail.Address{{Address: "a@example.com"}}, Subject: "你好", Body: "明天见。"})
	must(err)
	_, err = keeper.Remember(ctx, "主人", memory.Input{Content: "养猫", Source: notes.SourceOwner, SaidIn: "noted", SaidAt: began})
	must(err)
	for day := range 3 {
		now = began.Add(time.Duration(day) * 24 * time.Hour)
		if day == 1 {
			stop()
			stop = start()
		}
		log.Reset()
		next, err := empties.round(ctx)
		must(err)
		if line := log.String(); next != 24*time.Hour || !strings.Contains(line, "threads=3") || strings.Contains(line, "合同") {
			t.Errorf("第 %d 天只数：%v 以后再来，%s", day+1, next, line)
		}
		if got := left(); len(got) != 3 {
			t.Fatalf("第 %d 天就清了：%v", day+1, got)
		}
	}
	now = began.Add(72 * time.Hour)
	_, err = empties.store.CreateThread(ctx, "主人", "today", false, now.Add(-23*time.Hour))
	must(err)
	log.Reset()
	next, err := empties.round(ctx)
	must(err)
	if got, want := left(), []string{"mailed", "noted", "today"}; next != emptyClearedEvery || !slices.Equal(got, want) || !strings.Contains(log.String(), "threads=1") {
		t.Errorf("第四天该剩 %v：%v，%v 以后再来，%s", want, got, next, log.String())
	}
	if _, err := images.Read(unsent); err == nil {
		t.Error("没发出去的文件该跟着没")
	}
	now = now.Add(time.Hour)
	log.Reset()
	if _, err := empties.round(ctx); err != nil || len(left()) != 2 || !strings.Contains(log.String(), "threads=1") {
		t.Errorf("满一天的，一小时以内清掉：%v %v", left(), err)
	}
	log.Reset()
	if _, err := empties.round(ctx); err != nil || log.Len() != 0 {
		t.Errorf("没有要清的，不写日志：%v %s", err, log.String())
	}
	stop()
}
