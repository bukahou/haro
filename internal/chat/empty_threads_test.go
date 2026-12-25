package chat

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// remaining 是这个人还剩哪几条对话。
func remaining(t *testing.T, store *conversationstore.SQLiteStore) []string {
	t.Helper()
	threads, err := store.Threads(t.Context(), "主人", true)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, thread := range threads {
		ids = append(ids, thread.ID)
	}
	slices.Sort(ids)
	return ids
}

// 库里看着是空的，也不清：正在答第一句的、内存里说过话还没存进库的、别的库里有东西挂着的。问不出来的留着，不耽误别的。空的连图一起没，内存里的也忘掉。
func TestClearEmptyLeavesWhatIsInUse(t *testing.T) {
	service, store, opened := newService(t)
	images := &stubbornImages{memoryImages: memoryImages{"没发": []byte("jpeg")}, stuck: "没发"}
	service.images = images
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	service.open = book
	unknown := errors.New("读不出来")
	service.references = []func(context.Context, string, string) (bool, error){
		func(_ context.Context, person, thread string) (bool, error) {
			return person == "主人" && thread == "起草了邮件", nil
		},
		func(_ context.Context, _, thread string) (bool, error) {
			if thread == "问不出来" {
				return false, unknown
			}
			return false, nil
		},
	}
	now := time.Now()
	for _, id := range []string{"空的", "正在答", "没存进库", "正用着", "起草了邮件", "问不出来"} {
		if _, err := store.CreateThread(t.Context(), "主人", id, false, now.Add(-25*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AddAttachment(t.Context(), conversationstore.Attachment{ID: "没发", Person: "主人", Thread: "空的", CreatedAt: now.Add(-25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Send(t.Context(), Speaker{Owner: "主人"}, "正在答", Message{Text: "你好"}, "zh"); err != nil {
		t.Fatal(err)
	}
	book.ConversationIn("主人", "空的") // 打开过、一句没说
	service.open = spokenIn{ConversationBook: book, threads: []string{"没存进库", "正用着"}}
	cleared, err := service.ClearEmpty(t.Context(), now.Add(-EmptyKept))
	if !errors.Is(err, unknown) || cleared != 1 {
		t.Errorf("清了 %d 条：%v", cleared, err)
	}
	want := []string{"没存进库", "起草了邮件", "问不出来", "正在答", "正用着"}
	slices.Sort(want)
	if left := remaining(t, store); !slices.Equal(left, want) {
		t.Errorf("剩下 %v，应是 %v", left, want)
	}
	if _, err := service.Send(t.Context(), Speaker{Owner: "主人"}, "空的", Message{Text: "你好"}, "zh"); !errors.Is(err, ErrNotFound) {
		t.Errorf("清掉了的不能说：%v", err)
	}
	if images.memoryImages["没发"] == nil {
		t.Fatal("这次应没删成")
	}
	images.stuck = ""
	if _, _ = service.ClearEmpty(t.Context(), now.Add(-EmptyKept)); images.memoryImages["没发"] != nil {
		t.Error("上次没删成的文件，下次接着删")
	}
	_ = (<-opened).Send(t.Context(), realtimeproto.ResponseCancel{})
	service.work.Wait()
}

// spokenIn：这几条在内存里说过话。
type spokenIn struct {
	*brain.ConversationBook
	threads []string
}

func (s spokenIn) Spoken(person, thread string) bool {
	return slices.Contains(s.threads, thread) || s.ConversationBook.Spoken(person, thread)
}

// 一边清、一边正好说第一句（传第一份）：要么说上了、对话还在，要么说对话没有了；没有说上了、对话却没了的。
func TestClearEmptyRacesWithTheFirstSentence(t *testing.T) {
	service, store, opened := newService(t)
	service.images = &lockedImages{memoryImages: memoryImages{}}
	go func() {
		for session := range opened {
			_ = session.Send(context.Background(), realtimeproto.ResponseCancel{})
		}
	}()
	old := time.Now().Add(-25 * time.Hour)
	said, gone := 0, 0
	for i := range 60 {
		if _, err := store.CreateThread(t.Context(), "主人", "t1", false, old); err != nil {
			t.Fatal(err)
		}
		var both sync.WaitGroup
		var sendErr error
		both.Go(func() {
			var turn *Turn
			if turn, sendErr = service.Send(t.Context(), Speaker{Owner: "主人"}, "t1", Message{Text: "你好"}, "zh"); sendErr == nil {
				if _, err := store.ThreadOf(t.Context(), "主人", "t1"); err != nil {
					t.Errorf("说上了，对话却没了：%v", err)
				}
				turn.Detach()
			}
		})
		both.Go(func() {
			time.Sleep(time.Duration(i) * 10 * time.Microsecond) // 有早有晚
			if _, err := service.ClearEmpty(t.Context(), time.Now().Add(-EmptyKept)); err != nil {
				t.Error(err)
			}
		})
		both.Wait()
		switch {
		case sendErr == nil:
			said++
		case errors.Is(sendErr, ErrNotFound):
			gone++
		default:
			t.Fatal(sendErr)
		}
		service.work.Wait()
		if _, err := service.ClearEmpty(t.Context(), time.Now()); err != nil { // 假的会话什么都不存：收拾好再来
			t.Fatal(err)
		}
	}
	t.Logf("说上了 %d 次，先清掉了 %d 次", said, gone)
}

// clearedWhileChecking：说第一句时刚核对完对话还在，它就被清掉了。
type clearedWhileChecking struct {
	Store
	clear func()
	once  sync.Once
}

func (c *clearedWhileChecking) ThreadOf(ctx context.Context, person, id string) (conversationstore.Thread, error) {
	thread, err := c.Store.ThreadOf(ctx, person, id)
	c.once.Do(c.clear)
	return thread, err
}

// 刚核对完就被清掉的：不开始答，不然答完的那一轮哪里都看不到。
func TestTheFirstSentenceNoticesTheThreadIsGone(t *testing.T) {
	service, store, opened := newService(t)
	if _, err := store.CreateThread(t.Context(), "主人", "t1", false, time.Now().Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	service.store = &clearedWhileChecking{Store: store, clear: func() {
		if gone, err := store.DeleteEmptyThread(t.Context(), "主人", "t1", time.Now().Add(-EmptyKept)); err != nil || !gone {
			t.Errorf("这时应清得掉：%v %v", gone, err)
		}
	}}
	if _, err := service.Send(t.Context(), Speaker{Owner: "主人"}, "t1", Message{Text: "你好"}, "zh"); !errors.Is(err, ErrNotFound) || len(opened) != 0 {
		t.Errorf("应说没有这条对话：%v", err)
	}
	if service.Answering("主人", "t1") {
		t.Error("没开始答，不该占着")
	}
}

// 传的这会儿对话没了：不记，文件也不留。
func TestUploadIntoAClearedThread(t *testing.T) {
	service, store, _ := newService(t)
	images := memoryImages{"图": []byte("jpeg")}
	service.images = images
	if err := service.recordAttachment(t.Context(), conversationstore.Attachment{ID: "图", Person: "主人", Thread: "没了", CreatedAt: time.Now()}); !errors.Is(err, ErrNotFound) {
		t.Errorf("应说没有这条对话：%v", err)
	}
	if ids, err := store.AttachmentIDs(t.Context()); err != nil || len(ids) != 0 || len(images) != 0 {
		t.Errorf("不该留下：%v %v %v", ids, images, err)
	}
}

// lockedImages 是几处同时用的假图片目录。
type lockedImages struct {
	mu sync.Mutex
	memoryImages
}

func (l *lockedImages) Remove(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.memoryImages.Remove(id)
}
