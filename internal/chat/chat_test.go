package chat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeSession 收到一句就发出 deltas，等 release 关了（或被停止）再结束。
type fakeSession struct {
	events  chan realtimeproto.ServerEvent
	release chan struct{}
	once    sync.Once
	closed  atomic.Bool
	said    string
	input   brain.TextInput
}

func newFakeSession() *fakeSession {
	return &fakeSession{events: make(chan realtimeproto.ServerEvent, 8), release: make(chan struct{})}
}

func (f *fakeSession) ProposeAgain(context.Context, string, string, string) (brain.ConfirmationRecord, error) {
	return brain.ConfirmationRecord{}, brain.ErrNoSuchAction
}

func (f *fakeSession) SubmitText(input brain.TextInput) error {
	f.said, f.input = input.Text, input
	go func() {
		f.events <- realtimeproto.ResponseCreated{}
		f.events <- realtimeproto.ResponseOutputAudioTranscriptDelta{Delta: "好的"}
		<-f.release
		f.events <- realtimeproto.ResponseDone{Status: realtimeproto.StatusCompleted}
	}()
	return nil
}
func (f *fakeSession) Events() <-chan realtimeproto.ServerEvent { return f.events }
func (f *fakeSession) Send(_ context.Context, event realtimeproto.ClientEvent) error {
	if _, ok := event.(realtimeproto.ResponseCancel); ok {
		f.once.Do(func() { close(f.release) })
	}
	return nil
}
func (f *fakeSession) Close() error { f.closed.Store(true); return nil }

func newService(t *testing.T) (*Service, *conversationstore.SQLiteStore, chan *fakeSession) {
	t.Helper()
	store, err := conversationstore.OpenSQLite(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	opened := make(chan *fakeSession, 4)
	service := NewService(context.Background(), Options{Store: store, Sessions: func(Speaker, conversationstore.Thread, brain.ActivityObserver) TextSession {
		session := newFakeSession()
		opened <- session
		return session
	}, Logger: quiet})
	return service, store, opened
}

// 说一句：依次 started、text、done；同一条对话上一句还在答时不收；App 断开（Detach）后这一轮照样答完、会话关掉；
// 停止只认这一轮的编号。
func TestSendDetachStop(t *testing.T) {
	service, _, opened := newService(t)
	ctx := context.Background()
	speaker := Speaker{Owner: "主人", Admin: true}
	turn, err := service.Send(ctx, speaker, brain.VoiceThread, Message{Text: "你好"}, "zh")
	if err != nil {
		t.Fatal(err)
	}
	session := <-opened
	if first := <-turn.Events(); first.Type != EventStarted || first.TurnID != turn.ID {
		t.Fatalf("先是 started：%+v", first)
	}
	if text := <-turn.Events(); text.Type != EventText || text.Text != "好的" {
		t.Fatalf("文字：%+v", text)
	}
	if _, err := service.Send(ctx, speaker, brain.VoiceThread, Message{Text: "再说"}, "zh"); !errors.Is(err, ErrBusy) {
		t.Errorf("上一句还在答：%v", err)
	}
	if err := service.Stop(ctx, "主人", brain.VoiceThread, "别的"); !errors.Is(err, ErrTurnNotFound) {
		t.Errorf("编号不对：%v", err)
	}
	turn.Detach()
	if err := service.Stop(ctx, "主人", brain.VoiceThread, turn.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for !session.closed.Load() {
		select {
		case <-deadline:
			t.Fatal("App 断开后这一轮应照样做完、关掉会话")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := service.Send(ctx, speaker, brain.VoiceThread, Message{Text: "接着说"}, "zh"); err != nil {
		t.Errorf("答完了应能接着说：%v", err)
	}
}

// 关停：正在答的停下来、等它收尾（会话关掉）再返回；之后不接新的。
func TestCloseWaitsForRunningTurns(t *testing.T) {
	service, _, opened := newService(t)
	speaker := Speaker{Owner: "主人", Admin: true}
	if _, err := service.Send(t.Context(), speaker, brain.VoiceThread, Message{Text: "你好"}, "zh"); err != nil {
		t.Fatal(err)
	}
	session := <-opened
	if err := service.Close(); err != nil || !session.closed.Load() {
		t.Errorf("关停返回时这一轮应已收尾：%v %v", session.closed.Load(), err)
	}
	if _, err := service.Send(t.Context(), speaker, brain.VoiceThread, Message{Text: "还在吗"}, "zh"); !errors.Is(err, errClosing) {
		t.Errorf("关停后不接新的：%v", err)
	}
}

// 对话：建、删（语音那条不能删）、删了的不能说、恢复；不是这个人的找不到。
func TestThreadRules(t *testing.T) {
	service, _, _ := newService(t)
	ctx := context.Background()
	thread, err := service.Create(ctx, "主人", true, "")
	if err != nil || !thread.Incognito {
		t.Fatalf("建：%+v %v", thread, err)
	}
	if err := service.Delete(ctx, "主人", brain.VoiceThread); !errors.Is(err, ErrVoiceThread) {
		t.Errorf("语音那条不能删：%v", err)
	}
	if err := service.Delete(ctx, "别人", thread.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的：%v", err)
	}
	if err := service.Delete(ctx, "主人", thread.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Send(ctx, Speaker{Owner: "主人"}, thread.ID, Message{Text: "还在吗"}, "zh"); !errors.Is(err, ErrNotFound) {
		t.Errorf("删了的不能说：%v", err)
	}
	if restored, err := service.Restore(ctx, "主人", thread.ID); err != nil || restored.DeletedAt != nil {
		t.Errorf("恢复：%+v %v", restored, err)
	}
}

// fakeRecall 按意思「找到」固定的几轮。
type fakeRecall struct{ seqs []int64 }

func (f fakeRecall) RecallTurns(context.Context, string, string) ([]int64, error) { return f.seqs, nil }

// 搜：按文字找到的和按意思找到的合在一起、去重、新的在前。
func TestSearchMergesTextAndMeaning(t *testing.T) {
	store, err := conversationstore.OpenSQLite(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	record := brain.ConversationRecord{Person: "主人", TurnCount: 3, UpdatedAt: time.Now()}
	for seq, pair := range map[int][2]string{1: {"猫粮买哪家", "A 店"}, 2: {"给猫买吃的", "B 店"}, 3: {"今天天气", "晴"}} {
		record.History = append(record.History, brain.ConversationTurn{Seq: seq, At: time.Unix(int64(1_700_000_000+seq), 0),
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: pair[0]}, {Role: brain.RoleAssistant, Text: pair[1]}}})
	}
	slices.SortFunc(record.History, func(a, b brain.ConversationTurn) int { return a.Seq - b.Seq })
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	service := NewService(context.Background(), Options{Store: store, Recall: fakeRecall{seqs: []int64{2, 1}}, Logger: quiet})
	found, err := service.Search(context.Background(), "主人", "猫粮")
	if err != nil || len(found) != 2 || found[0].Seq != 2 || found[1].Seq != 1 {
		t.Errorf("合在一起、新的在前：%+v %v", found, err)
	}
}

// 「再来一次」：没有这条对话、没有这次操作都是没有；会话用完就关。能重新提出来的情况在 brain 里测。
func TestRetryNotFound(t *testing.T) {
	service, _, opened := newService(t)
	speaker := Speaker{Owner: "主人", Admin: true}
	if _, err := service.Retry(t.Context(), speaker, "nope", "act_1", "zh"); !errors.Is(err, ErrNotFound) {
		t.Errorf("没有这条对话：%v", err)
	}
	if _, err := service.Retry(t.Context(), speaker, brain.VoiceThread, "act_9", "zh"); !errors.Is(err, ErrNotFound) {
		t.Errorf("没有这次操作：%v", err)
	}
	if session := <-opened; !session.closed.Load() {
		t.Error("会话没关")
	}
}

// 带着图的一句没有收下（上一句还在答、有一张的文件没了），图还算没发出去：满一天照样删；文件没删成的，记录留着，下次再删。
func TestPicturesOfARejectedMessage(t *testing.T) {
	service, store, opened := newService(t)
	images := &stubbornImages{memoryImages: memoryImages{}}
	service.images = images
	now := time.Now()
	if _, err := store.CreateThread(t.Context(), "主人", "t1", false, now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"上一句", "没收下", "陪着", "文件没了"} {
		images.memoryImages[id] = []byte(id)
		if err := store.AddAttachment(t.Context(), conversationstore.Attachment{ID: id, Person: "主人", Thread: "t1", CreatedAt: now.Add(-25 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	delete(images.memoryImages, "文件没了")
	send := func(ids ...string) error {
		_, err := service.Send(t.Context(), Speaker{Owner: "主人"}, "t1", Message{Text: "看看", Attachments: ids}, "zh")
		return err
	}
	if err := send("上一句"); err != nil {
		t.Fatal(err)
	}
	if err := send("上一句", "没收下"); !errors.Is(err, ErrBusy) {
		t.Fatalf("上一句还在答：%v", err)
	}
	if err := send("陪着", "文件没了"); !errors.Is(err, ErrAttachmentGone) {
		t.Fatalf("文件没了：%v", err)
	}
	recorded := func() []string {
		ids, err := store.AttachmentIDs(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		return ids
	}
	images.stuck = "没收下"
	if err := service.CleanUnsent(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if got := recorded(); !slices.Equal(got, []string{"上一句", "没收下"}) || images.memoryImages["没收下"] == nil {
		t.Errorf("正在答的那句带着的、文件没删成的留着：%v", got)
	}
	images.stuck = ""
	if err := service.CleanUnsent(t.Context(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, files := recorded(), slices.Collect(maps.Keys(images.memoryImages)); !slices.Equal(got, []string{"上一句"}) || !slices.Equal(files, got) {
		t.Errorf("下次删掉了：记录 %v，文件 %v", got, files)
	}
	_ = (<-opened).Send(t.Context(), realtimeproto.ResponseCancel{})
	service.work.Wait()
}

// stubbornImages 有一张的文件删不掉（stuck）。
type stubbornImages struct {
	memoryImages
	stuck string
}

func (s *stubbornImages) Remove(id string) error {
	if id == s.stuck {
		return fs.ErrPermission
	}
	return s.memoryImages.Remove(id)
}

// memoryImages 是只在内存里的图片。
type memoryImages map[string][]byte

func (m memoryImages) Write(id string, data []byte) error { m[id] = data; return nil }
func (m memoryImages) Remove(id string) error             { delete(m, id); return nil }
func (m memoryImages) Read(id string) ([]byte, error) {
	if data, ok := m[id]; ok {
		return data, nil
	}
	return nil, fs.ErrNotExist
}

// 传了满一天没有哪一句用上的图，记录和文件一起删；用上了的、没满一天的、刚被一句占住的都留着。清掉以后再带上它说话，整句不发，说得出是第几张。
func TestUnsentPicturesAreCleaned(t *testing.T) {
	service, store, opened := newService(t)
	images := memoryImages{}
	service.images = images
	if _, err := store.CreateThread(t.Context(), "主人", "t1", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for id, age := range map[string]time.Duration{"没发": 25 * time.Hour, "占住": 25 * time.Hour, "用上": 50 * time.Hour, "刚传": 23 * time.Hour} {
		images[id] = []byte(id)
		if err := store.AddAttachment(t.Context(), conversationstore.Attachment{ID: id, Person: "主人", Thread: "t1", CreatedAt: now.Add(-age)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: "t1", TurnCount: 1, History: []brain.ConversationTurn{{Seq: 1, At: now,
		Via: brain.ViaApp, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "这是什么", Attachment: "用上"}, {Role: brain.RoleAssistant, Text: "杯"}}}}}); err != nil {
		t.Fatal(err)
	}
	send := func(ids ...string) error {
		turn, err := service.Send(t.Context(), Speaker{Owner: "主人"}, "t1", Message{Text: "看看", Attachments: ids}, "zh")
		if err != nil {
			return err
		}
		turn.Detach()
		_ = service.Stop(t.Context(), "主人", "t1", turn.ID)
		for service.Answering("主人", "t1") {
			time.Sleep(time.Millisecond)
		}
		service.work.Wait()
		return nil
	}
	if err := send("占住"); err != nil {
		t.Fatal(err)
	}
	<-opened
	if err := service.CleanUnsent(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if left := slices.Sorted(maps.Keys(images)); !slices.Equal(left, []string{"刚传", "占住", "用上"}) {
		t.Errorf("留下的文件：%v", left)
	}
	if recorded, err := store.AttachmentIDs(t.Context()); err != nil || len(recorded) != 3 {
		t.Errorf("留下的记录：%v %v", recorded, err)
	}
	if err := send("用上"); err != nil { // 记过的再带一次照样行
		t.Fatal(err)
	}
	<-opened
	var gone *AttachmentError
	if err := send("刚传", "没发"); !errors.As(err, &gone) || gone.Index != 1 || !errors.Is(err, ErrAttachmentNotFound) || len(opened) != 0 {
		t.Errorf("清掉了再带上：%v", err)
	}
}

// 重新回答一句带图片的：图片照样交给模型；图片没有了就说清楚、不开始；接着写不用图片。不是这个人的、没有这一轮的当成没有。
func TestReviseATurnWithAnImage(t *testing.T) {
	service, store, opened := newService(t)
	images := memoryImages{"图": []byte("jpeg")}
	service.images = images
	if _, err := store.CreateThread(t.Context(), "主人", "t1", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAttachment(t.Context(), conversationstore.Attachment{ID: "图", Person: "主人", Thread: "t1", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: "t1", TurnCount: 1, History: []brain.ConversationTurn{{Seq: 1, At: time.Now(),
		Via: brain.ViaApp, Ending: brain.EndingIncomplete, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "这是什么", Attachment: "图"}, {Role: brain.RoleAssistant, Text: "杯"}}}}}); err != nil {
		t.Fatal(err)
	}
	revise := func(person string, kind brain.RevisionKind, seq int) error {
		turn, err := service.Revise(t.Context(), Speaker{Owner: person}, "t1", brain.RevisionRequest{Kind: kind, Seq: seq}, "", "zh")
		if err == nil {
			turn.Detach()
			if err := service.Stop(t.Context(), person, "t1", turn.ID); err != nil {
				t.Fatal(err)
			}
			for service.Answering(person, "t1") {
				time.Sleep(time.Millisecond)
			}
			service.work.Wait()
		}
		return err
	}
	if err := revise("主人", brain.Regenerate, 1); err != nil {
		t.Fatal(err)
	}
	if session := <-opened; len(session.input.Pictures) != 1 || string(session.input.Pictures[0].JPEG) != "jpeg" || session.input.Revision == nil || session.input.Text != "" {
		t.Errorf("%+v", session.input)
	}
	delete(images, "图")
	var blocked *brain.RevisionError
	if err := revise("主人", brain.Regenerate, 1); !errors.As(err, &blocked) || blocked.Block != brain.BlockImageGone || len(opened) != 0 {
		t.Errorf("图片没有了：%v", err)
	}
	if err := revise("主人", brain.ContinueAnswer, 1); err != nil {
		t.Errorf("接着写不用图片：%v", err)
	}
	for _, missing := range []error{revise("主人", brain.Regenerate, 2), revise("别人", brain.Regenerate, 1)} {
		if !errors.Is(missing, ErrNotFound) {
			t.Errorf("%v", missing)
		}
	}
}

// talkingSession 说一句、出一张卡片，再说一句、用一个工具，来回几次。
type talkingSession struct {
	*fakeSession
	shows brain.ActivityObserver
}

func (s *talkingSession) SubmitText(brain.TextInput) error {
	go func() {
		for i := range 5 {
			s.events <- realtimeproto.ResponseOutputAudioTranscriptDelta{Delta: fmt.Sprint("说", i)}
			s.events <- realtimeproto.ResponseOutputAudioTranscriptDelta{Delta: "。"}
			s.shows.ToolStarted(fmt.Sprint("c", i), "记日程")
			s.shows.CardShown(brain.Card{Kind: brain.CardChange})
			s.shows.ToolFinished(fmt.Sprint("c", i))
		}
		s.events <- realtimeproto.ResponseDone{Status: realtimeproto.StatusCompleted}
		s.shows.ToolFinished("晚到的") // 这一轮结束了：不拖住谁
		close(s.release)
	}()
	return nil
}

// 工具、卡片排在之前说的字后面：不能先看到卡片、后看到前面那句话。
func TestCardsFollowTheWordsBeforeThem(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var last *talkingSession
	service := NewService(t.Context(), Options{Store: store, Logger: quiet, Sessions: func(_ Speaker, _ conversationstore.Thread, shows brain.ActivityObserver) TextSession {
		last = &talkingSession{fakeSession: newFakeSession(), shows: shows}
		return last
	}})
	want := "started"
	for i := range 5 {
		want += fmt.Sprintf(" 说%d 。 tool_started card tool_finished", i)
	}
	want += " done"
	for range 200 {
		turn, err := service.Send(t.Context(), Speaker{Owner: "主人", Admin: true}, brain.VoiceThread, Message{Text: "记几条"}, "zh")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for event := range turn.Events() {
			got = append(got, cmp.Or(event.Text, string(event.Type)))
		}
		if order := strings.Join(got, " "); order != want {
			t.Fatalf("先后乱了：\n%s\n应是：\n%s", order, want)
		}
		<-last.release
	}
}
