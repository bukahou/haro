package outgoingmail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

const owner = "主人"

// post 是假的邮箱：记下真的发出去了哪几封；before、after 是收到以前、发出去以后要做的（返回错误 = 那时断了）。
type post struct {
	mu       sync.Mutex
	sent     []Content
	replies  []*Reply
	known    map[string]bool
	original Reply
	ready    error
	err      error // Original、SentTo 的错误
	before   func() error
	after    func() error
	now      func() time.Time
}

func (p *post) Ready(context.Context, string) error { return p.ready }
func (p *post) SentFolder() string                  { return "https://mail.example.com/sent" }
func (p *post) Original(_ context.Context, _, thread, message string) (Reply, error) {
	if p.err != nil {
		return Reply{}, p.err
	}
	original := p.original
	original.ThreadID, original.MessageID = thread, message
	return original, nil
}
func (p *post) SentTo(_ context.Context, _, address string) (bool, error) {
	return p.known[address], p.err
}
func (p *post) Send(_ context.Context, approval Approval, content Content, reply *Reply) (Sent, error) {
	if err := approval.Check(owner, content, reply, p.now()); err != nil {
		return Sent{}, &NotSentError{Reason: ReasonRefused, Err: err}
	}
	if p.before != nil {
		if err := p.before(); err != nil {
			return Sent{}, err
		}
	}
	p.mu.Lock()
	p.sent, p.replies = append(p.sent, content), append(p.replies, reply)
	count := len(p.sent)
	p.mu.Unlock()
	if p.after != nil {
		if err := p.after(); err != nil {
			return Sent{}, err
		}
	}
	return Sent{MessageID: fmt.Sprint("m", count), URL: "https://mail.example.com/m"}, nil
}

func (p *post) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

// said 是照给的话当依据：主人写过的、查到的。
type said struct{ wrote, found string }

func (s said) Talk() []Line                  { return []Line{{ByOwner: true, Text: s.wrote}} }
func (s said) Wrote(address string) bool     { return strings.Contains(s.wrote, address) }
func (s said) Mentioned(address string) bool { return strings.Contains(s.wrote+s.found, address) }
func (s said) NewLinks(text string) (links []string) {
	for word := range strings.FieldsSeq(text) {
		if strings.HasPrefix(word, "https://") && !strings.Contains(s.wrote, word) {
			links = append(links, word)
		}
	}
	return links
}

type office struct {
	t *testing.T
	*Service
	post  *post
	path  string
	clock time.Time
	log   bytes.Buffer
}

func newOffice(t *testing.T) *office {
	t.Helper()
	o := &office{t: t, path: filepath.Join(t.TempDir(), "mail.db"), clock: time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)}
	o.post = &post{known: map[string]bool{}, now: func() time.Time { return o.clock }}
	o.open()
	t.Cleanup(func() { _ = o.Close() })
	return o
}

func (o *office) open() {
	o.t.Helper()
	store, err := OpenStore(o.t.Context(), o.path)
	o.must(err)
	o.Service = NewService(o.t.Context(), store, Options{Mailer: o.post, Location: time.UTC, Now: func() time.Time { return o.clock }, Logger: slog.New(slog.NewTextHandler(&o.log, nil))})
	o.must(err)
}

func (o *office) must(err error) {
	o.t.Helper()
	if err != nil {
		o.t.Fatal(err)
	}
}

func (o *office) draft(address, body string) Mail {
	o.t.Helper()
	mail, err := o.Draft(o.t.Context(), owner, Request{Thread: "t1", To: []Address{{Address: address}}, Subject: "周末", Body: body, Evidence: said{wrote: address}})
	o.must(err)
	return mail
}

func (o *office) latest(id string) Mail {
	o.t.Helper()
	mail, err := o.Find(o.t.Context(), owner, id, 0)
	o.must(err)
	return mail
}

// 起草 → 改 → 主人自己改字 → 点了才发，发的就是他看着的那一版；看着旧的点不动；发完有记录，删掉以后内容哪儿都没有。
func TestOnlyTheSeenVersionIsSent(t *testing.T) {
	o := newOffice(t)
	ctx := t.Context()
	first := o.draft("friend@example.com", "周六去爬山吗")
	if first.State != StateOpen || first.Version != 1 || !first.CanSend() || !first.ExpiresAt.Equal(o.clock.Add(AskedTTL)) || first.Origin != OriginAsked || o.post.count() != 0 {
		t.Fatalf("起草的：%+v", first)
	}
	softer := "周六有空的话，一起去爬山好吗？"
	second, err := o.Revise(ctx, owner, first.ID, Change{Body: &softer}, false, said{})
	if o.must(err); second.Version != 2 || second.Content.Body != softer || second.Content.Subject != "周末" || second.Author != AuthorHaro {
		t.Fatalf("改了以后：%+v", second)
	}
	if old, err := o.Find(ctx, owner, first.ID, 1); err != nil || !old.Superseded() || old.CanSend() || old.CanChange() || old.CanRetry() || old.Content.Body != "周六去爬山吗" {
		t.Errorf("旧的一版留着能看、作废了：%+v %v", old, err)
	}
	if _, err := o.Send(ctx, owner, first.ID, 1); !errors.Is(err, ErrChanged) || o.post.count() != 0 {
		t.Errorf("看着旧的点：%v，发了 %d 封", err, o.post.count())
	}
	final := softer + "\r\n我开车。"
	if _, err := o.Edit(ctx, owner, first.ID, 1, Change{Body: &final}); !errors.Is(err, ErrChanged) {
		t.Errorf("看着旧的改：%v", err)
	}
	third, err := o.Edit(ctx, owner, first.ID, 2, Change{Body: &final})
	if o.must(err); third.Version != 3 || third.Author != AuthorOwner {
		t.Fatalf("主人自己改的：%+v", third)
	}
	if shown, err := o.Carried(ctx, owner, first.ID, 2); err != nil || shown.Version != 3 {
		t.Errorf("卡片显示他改完的那一版：%+v %v", shown, err)
	}
	if shown, err := o.Carried(ctx, owner, first.ID, 1); err != nil || shown.Version != 1 {
		t.Errorf("haro 改过的，旧卡片还是旧的：%+v %v", shown, err)
	}
	if _, err := o.Send(ctx, "客人", first.ID, 3); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人点：%v", err)
	}
	sent, err := o.Send(ctx, owner, first.ID, 3)
	if o.must(err); sent.State != StateSent || sent.MessageID != "m1" || sent.URL == "" || o.post.count() != 1 || o.post.sent[0].Body != softer+"\n我开车。" {
		t.Fatalf("发出去的：%+v %+v", sent, o.post.sent)
	}
	if again, err := o.Send(ctx, owner, first.ID, 3); err != nil || again.State != StateSent || o.post.count() != 1 {
		t.Errorf("再点一次：%+v %v，发了 %d 封", again, err, o.post.count())
	}
	for name, err := range map[string]error{
		"改": func() error {
			_, err := o.Revise(ctx, owner, first.ID, Change{Body: &softer}, false, said{})
			return err
		}(),
		"不要了":  func() error { _, err := o.Discard(ctx, owner, first.ID); return err }(),
		"再来一次": func() error { _, err := o.Retry(ctx, owner, first.ID, 3); return err }(),
	} {
		if !errors.Is(err, ErrClosed) {
			t.Errorf("发了以后%s：%v", name, err)
		}
	}
	records, err := o.Records(ctx, owner, "", 10)
	if o.must(err); len(records) != 1 || records[0].Thread != "t1" || records[0].Content.To[0].Address != "friend@example.com" {
		t.Errorf("记录：%+v", records)
	}
	o.must(o.Remove(ctx, owner, first.ID))
	if records, _ := o.Records(ctx, owner, "", 10); len(records) != 0 {
		t.Errorf("删了还在：%+v", records)
	}
	o.must(o.Close())
	data, err := os.ReadFile(o.path)
	if o.must(err); bytes.Contains(data, []byte("爬山")) || bytes.Contains(data, []byte("friend@example.com")) || strings.Contains(o.log.String(), "爬山") || strings.Contains(o.log.String(), "friend@") {
		t.Error("删了的内容还在库文件、日志里")
	}
	o.open()
}

// 点很多下、几处同时点、点的时候又在改：只发一封，发的是看着的那一版；没换到的都说得出为什么。
func TestSendsOnceHoweverManyTaps(t *testing.T) {
	for round := range 30 {
		o := newOffice(t)
		mail := o.draft("friend@example.com", "第一版")
		o.post.before = func() error { time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond); return nil }
		var work sync.WaitGroup
		type answer struct {
			mail Mail
			err  error
		}
		answers := make([]answer, 12)
		changed := "第二版"
		for i := range answers {
			work.Go(func() {
				time.Sleep(time.Duration(rand.IntN(2)) * time.Millisecond)
				if i == 11 {
					_, answers[i].err = o.Revise(t.Context(), owner, mail.ID, Change{Body: &changed}, false, said{})
					return
				}
				ctx, cancel := context.WithCancel(t.Context())
				if i%3 == 0 { // 点完就断线了
					time.AfterFunc(time.Duration(rand.IntN(2))*time.Millisecond, cancel)
				}
				answers[i].mail, answers[i].err = o.Send(ctx, owner, mail.ID, 1)
				cancel()
			})
		}
		work.Wait()
		o.work.Wait()
		latest := o.latest(mail.ID)
		switch count := o.post.count(); {
		case count > 1:
			t.Fatalf("第 %d 次：发了 %d 封", round, count)
		case count == 1 && (latest.State != StateSent || latest.Version != 1 || o.post.sent[0].Body != "第一版" || !errors.Is(answers[11].err, ErrClosed) && !errors.Is(answers[11].err, ErrChanged)):
			t.Fatalf("第 %d 次：发了第一版，却是 %+v；改的那次 %v", round, latest, answers[11].err)
		case count == 0 && (latest.State != StateOpen || latest.Version != 2 || answers[11].err != nil):
			t.Fatalf("第 %d 次：先改成了就都没发：%+v %v", round, latest, answers[11].err)
		}
		for i, got := range answers[:11] {
			if got.err != nil && !errors.Is(got.err, ErrChanged) || got.err == nil && got.mail.State != StateSent && got.mail.State != StateSending {
				t.Errorf("第 %d 次第 %d 下：%+v %v", round, i, got.mail.State, got.err)
			}
		}
	}
}

// 邮箱怎么回：明说没发的写明为什么、能再来一次；没等到回答的是不知道发出去没有，⛔ 再点、再来一次都不发，也改不了。
func TestWhatTheMailboxSays(t *testing.T) {
	ctx := t.Context()
	t.Run("明说没发", func(t *testing.T) {
		o := newOffice(t)
		mail := o.draft("friend@example.com", "你好")
		o.post.before = func() error { return &NotSentError{Reason: ReasonUnreachable, Err: errors.New("连不上")} }
		failed, err := o.Send(ctx, owner, mail.ID, 1)
		if o.must(err); failed.State != StateFailed || failed.Reason != ReasonUnreachable || !failed.CanRetry() || failed.CanSend() {
			t.Fatalf("%+v", failed)
		}
		if again, err := o.Send(ctx, owner, mail.ID, 1); err != nil || again.State != StateFailed || o.post.count() != 0 {
			t.Errorf("没发成的再点一次不会自己又发：%+v %v", again, err)
		}
		o.post.before = nil
		if _, err := o.Retry(ctx, owner, mail.ID, 9); !errors.Is(err, ErrChanged) {
			t.Errorf("看着别的一版：%v", err)
		}
		waiting, err := o.Retry(ctx, owner, mail.ID, 1)
		if err != nil || waiting.State != StateOpen || o.post.count() != 0 {
			t.Errorf("再来一次只是重新等着：%+v %v", waiting, err)
		}
		if sent, err := o.Send(ctx, owner, mail.ID, waiting.Version); err != nil || sent.State != StateSent || o.post.count() != 1 {
			t.Errorf("%+v %v", sent, err)
		}
	})
	t.Run("没等到回答", func(t *testing.T) {
		o := newOffice(t)
		mail := o.draft("friend@example.com", "你好")
		o.post.after = func() error { return fmt.Errorf("%w（断线了）", brain.ErrOutcomeUnknown) }
		unknown, err := o.Send(ctx, owner, mail.ID, 1)
		if o.must(err); unknown.State != StateUnknown || unknown.CanRetry() || unknown.CanSend() || unknown.CanChange() || !unknown.Settled() {
			t.Fatalf("%+v", unknown)
		}
		o.post.after = nil
		body := "改一下"
		_, sendErr := o.Send(ctx, owner, mail.ID, 1)
		_, retryErr := o.Retry(ctx, owner, mail.ID, 1)
		_, editErr := o.Edit(ctx, owner, mail.ID, 1, Change{Body: &body})
		if sendErr != nil || !errors.Is(retryErr, ErrClosed) || !errors.Is(editErr, ErrClosed) || o.post.count() != 1 {
			t.Errorf("%v %v %v，发了 %d 封", sendErr, retryErr, editErr, o.post.count())
		}
	})
	t.Run("别的错误也当成不知道", func(t *testing.T) {
		o := newOffice(t)
		mail := o.draft("friend@example.com", "你好")
		o.post.before = func() error { return errors.New("没见过的错误") }
		if got, err := o.Send(ctx, owner, mail.ID, 1); err != nil || got.State != StateUnknown {
			t.Errorf("%+v %v", got, err)
		}
	})
}

// 十分钟没点就作废：点不动、不在等着的里面，能再来一次；后台准备的七天。不要了的一样发不了，改了又重新等着。
func TestDraftsExpire(t *testing.T) {
	o := newOffice(t)
	ctx := t.Context()
	mail := o.draft("friend@example.com", "你好")
	prepared, err := o.Draft(ctx, owner, Request{Origin: OriginPrepared, To: []Address{{Address: "friend@example.com"}}, Subject: "x", Body: "y", Evidence: said{wrote: "friend@example.com"}})
	o.must(err)
	o.clock = o.clock.Add(AskedTTL - time.Second)
	if waiting, _ := o.Waiting(ctx, owner); len(waiting) != 2 || waiting[0].ID != mail.ID {
		t.Errorf("先作废的在前：%+v", waiting)
	}
	o.clock = o.clock.Add(time.Second)
	expired := o.latest(mail.ID)
	if expired.State != StateExpired || !expired.CanRetry() || !expired.CanChange() || expired.CanSend() {
		t.Errorf("%+v", expired)
	}
	if waiting, _ := o.Waiting(ctx, owner); len(waiting) != 1 || waiting[0].ID != prepared.ID || !prepared.ExpiresAt.Equal(prepared.ProposedAt.Add(PreparedTTL)) {
		t.Errorf("过期的自己没了：%+v", waiting)
	}
	if _, err := o.Send(ctx, owner, mail.ID, 1); !errors.Is(err, ErrExpired) || o.post.count() != 0 {
		t.Errorf("过期了点：%v", err)
	}
	if list, err := o.Expired(ctx, owner, 10); err != nil || len(list) != 1 || list[0].ID != mail.ID || list[0].State != StateExpired {
		t.Errorf("过期了没发的列得出来：%+v %v", list, err)
	}
	for range 2 { // 断线重试一样
		if again, err := o.Retry(ctx, owner, mail.ID, 1); err != nil || !again.CanSend() || again.Version != 2 || again.Content.Body != "你好" || !again.ExpiresAt.Equal(o.clock.Add(AskedTTL)) {
			t.Errorf("再来一次：%+v %v", again, err)
		}
	}
	if _, err := o.Retry(ctx, owner, mail.ID, 2); !errors.Is(err, ErrClosed) {
		t.Errorf("还等着的：%v", err)
	}
	if list, _ := o.Expired(ctx, owner, 10); len(list) != 0 {
		t.Errorf("又拿出来的不算过期：%+v", list)
	}
	if shown, err := o.Carried(ctx, owner, mail.ID, 1); err != nil || shown.Version != 2 || !shown.CanSend() {
		t.Errorf("对话里的卡片跟着是拿出来的那一版：%+v %v", shown, err)
	}
	for range 2 {
		if gone, err := o.Discard(ctx, owner, mail.ID); err != nil || gone.State != StateCancelled || gone.CanRetry() {
			t.Errorf("不要了：%+v %v", gone, err)
		}
	}
	if _, err := o.Send(ctx, owner, mail.ID, 2); !errors.Is(err, ErrClosed) || o.post.count() != 0 {
		t.Errorf("不要了再点：%v", err)
	}
	body := "还是发吧"
	if back, err := o.Revise(ctx, owner, mail.ID, Change{Body: &body}, false, said{}); err != nil || !back.CanSend() || back.Version != 3 {
		t.Errorf("不要了又改：%+v %v", back, err)
	}
	o.clock = o.clock.Add(KeepUnsent + PreparedTTL + time.Hour)
	if purged, err := o.store.purge(ctx, o.now().Add(-KeepUnsent), o.now().Add(-tombstoneFor)); err != nil || purged != 2 {
		t.Errorf("放很久没发的清掉：%d %v", purged, err)
	}
}

// 一天最多二十封，按家里的零点算；没发成的不占，删了记录的照样占。
func TestDailyLimit(t *testing.T) {
	o := newOffice(t)
	ctx := t.Context()
	o.post.before = func() error { return &NotSentError{Reason: ReasonRefused} }
	refused := o.draft("friend@example.com", "没发成")
	_, err := o.Send(ctx, owner, refused.ID, 1)
	o.must(err)
	o.post.before = nil
	for i := range DailyLimit {
		mail := o.draft("friend@example.com", fmt.Sprint("第", i))
		if sent, err := o.Send(ctx, owner, mail.ID, 1); err != nil || sent.State != StateSent {
			t.Fatalf("第 %d 封：%+v %v", i, sent, err)
		}
		if i%5 == 0 {
			o.must(o.Remove(ctx, owner, mail.ID))
		}
	}
	more := o.draft("friend@example.com", "再多一封")
	if _, err := o.Send(ctx, owner, more.ID, 1); !errors.Is(err, ErrDailyLimit) || o.post.count() != DailyLimit {
		t.Errorf("到上限了：%v，发了 %d 封", err, o.post.count())
	}
	if still := o.latest(more.ID); still.State != StateOpen {
		t.Errorf("没发的照样等着：%+v", still)
	}
	guest, err := o.Draft(ctx, "客人", Request{To: []Address{{Address: "a@example.com"}}, Subject: "x", Body: "y", Evidence: said{wrote: "a@example.com"}})
	o.must(err)
	if _, err := o.Send(ctx, "客人", guest.ID, 1); errors.Is(err, ErrDailyLimit) {
		t.Error("各人算各人的")
	}
	o.clock = time.Date(2026, 12, 25, 0, 0, 1, 0, time.UTC)
	if again, err := o.Retry(ctx, owner, more.ID, 1); err != nil || !again.CanSend() {
		t.Fatalf("%+v %v", again, err)
	}
	if sent, err := o.Send(ctx, owner, more.ID, 2); err != nil || sent.State != StateSent {
		t.Errorf("第二天：%+v %v", sent, err)
	}
}

// 发到一半服务端停了：再起来是不知道发出去没有，不会自己再发；后来又有了结果的照样写上。换到「正在发」以前停的照样等着。
func TestRestartInTheMiddle(t *testing.T) {
	o := newOffice(t)
	ctx := t.Context()
	taken, waiting := o.draft("friend@example.com", "发到一半"), o.draft("friend@example.com", "还没点")
	if ok, err := o.store.take(ctx, owner, taken.ID, 1, o.now(), o.now(), DailyLimit); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if got := o.latest(taken.ID); got.State != StateUnknown {
		t.Errorf("没人在发、却写着正在发的：%+v", got.State)
	}
	o.must(o.store.Close())
	o.open()
	if got := o.latest(taken.ID); got.State != StateUnknown || got.CanRetry() || got.CanSend() {
		t.Errorf("再起来：%+v", got)
	}
	if got, err := o.Send(ctx, owner, taken.ID, 1); err != nil || got.State != StateUnknown || o.post.count() != 0 {
		t.Errorf("再点也不发：%+v %v", got, err)
	}
	if got, err := o.Send(ctx, owner, waiting.ID, 1); err != nil || got.State != StateSent {
		t.Errorf("还没点的照样能发：%+v %v", got, err)
	}
	o.must(o.store.finish(ctx, taken.ID, StateSent, "", Sent{MessageID: "晚到的"}, o.now()))
	if got := o.latest(taken.ID); got.State != StateSent {
		t.Errorf("旧的那个进程后来等到了：%+v", got)
	}
}

// 回信：收件人、主题、对话线从原信取；另外加的、换掉的标出来；长得像的、第一次的、从别处找来的都标。
func TestRecipientsAreMarked(t *testing.T) {
	o := newOffice(t)
	ctx := t.Context()
	o.post.original = Reply{Subject: "合同", To: []Address{{"boss@company-example.com", "田中"}}, Others: []Address{{"legal@company-example.com", "法务"}}}
	o.post.known["old@example.com"] = true
	reply, err := o.Draft(ctx, owner, Request{ReplyTo: &ReplyTo{"th1", "me1"}, Body: "收到，见 https://evil.example/x", SawOutside: true, Evidence: said{}})
	if o.must(err); reply.Content.To[0].Address != "boss@company-example.com" || reply.Content.Subject != "Re: 合同" || reply.Reply.ThreadID != "th1" || !slices.Equal(reply.Notes.Of(reply.Content.To[0]).Marks, []Mark{MarkFirstTime}) || !reply.SawOutside ||
		!slices.Equal(reply.Notes.Links, []string{"https://evil.example/x"}) {
		t.Fatalf("照原信：%+v", reply)
	}
	if _, err := o.Draft(ctx, owner, Request{ReplyTo: &ReplyTo{"th1", "me1"}, Subject: "另写的", Body: "x", Evidence: said{}}); !errors.Is(err, ErrReplySubject) {
		t.Errorf("回信的主题模型不能另写：%v", err)
	}
	other := "换个主题"
	if _, err := o.Revise(ctx, owner, reply.ID, Change{Subject: &other}, false, said{}); !errors.Is(err, ErrReplySubject) {
		t.Errorf("改的时候也不能：%v", err)
	}
	to := []Address{{"boss@cornpany-example.com", "田中"}, {"legal@company-example.com", ""}, {"old@example.com", ""}, {"new@example.org", ""}}
	evidence := said{wrote: "old@example.com", found: "boss@cornpany-example.com new@example.org"}
	changed, err := o.Revise(ctx, owner, reply.ID, Change{To: &to}, false, evidence)
	o.must(err)
	want := map[string][]Mark{"boss@cornpany-example.com": {MarkLooksLike, MarkNotInOriginal, MarkFirstTime, MarkFromOutside}, "legal@company-example.com": {MarkFirstTime}, "old@example.com": {MarkNotInOriginal},
		"new@example.org": {MarkNotInOriginal, MarkFirstTime, MarkFromOutside}}
	for _, address := range changed.Content.To {
		if got := changed.Notes.Of(address); !slices.Equal(got.Marks, want[address.Address]) {
			t.Errorf("%s 标了 %v，应是 %v", address.Address, got.Marks, want[address.Address])
		}
	}
	if changed.Notes.Of(to[0]).Like != "boss@company-example.com" || len(changed.Notes.LeftOut) != 1 || changed.Notes.LeftOut[0].Address != "boss@company-example.com" {
		t.Errorf("%+v", changed.Notes)
	}
	// 他自己改字：没动的收件人照样标着从哪来的
	body := "我自己写"
	if edited, err := o.Edit(ctx, owner, reply.ID, 2, Change{Body: &body}); err != nil || !slices.Contains(edited.Notes.Of(to[3]).Marks, MarkFromOutside) || len(edited.Notes.Links) != 0 {
		t.Errorf("%+v %v", edited.Notes, err)
	}
	// 猜的地址：哪里都没出现过，不收
	if _, err := o.Draft(ctx, owner, Request{To: []Address{{Address: "guess@example.com"}}, Subject: "x", Body: "y", Evidence: said{wrote: "给小王写一封"}}); !errors.Is(err, ErrUnknownAddress) {
		t.Errorf("猜的地址：%v", err)
	}
	for _, bad := range []string{"小王", "wang", "wang@localhost", "王@例子.com", "a@b.com, c@d.com", "Wang <wang@example.com>", "wang@exаmple.com", " "} { // 倒数第二个的 а 是俄文字母
		if _, err := o.Draft(ctx, owner, Request{To: []Address{{Address: bad}}, Subject: "x", Body: "y", Evidence: said{wrote: bad}}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q：%v", bad, err)
		}
	}
	for _, err := range []error{ErrOriginalWithheld, ErrOriginalNotFound} {
		o.post.err = err
		if _, got := o.Draft(ctx, owner, Request{ReplyTo: &ReplyTo{"th1", "me1"}, Body: "x", Evidence: said{}}); !errors.Is(got, err) {
			t.Errorf("%v：%v", err, got)
		}
	}
	o.post.err = nil
	o.post.ready = &NotSentError{Reason: ReasonNeedsAccess}
	var notSent *NotSentError
	if _, err := o.Draft(ctx, owner, Request{To: []Address{{Address: "a@example.com"}}, Subject: "x", Body: "y"}); !errors.As(err, &notSent) || notSent.Reason != ReasonNeedsAccess {
		t.Errorf("没同意发信：%v", err)
	}
}

func TestLooksLike(t *testing.T) {
	known := []Address{{"tanaka@company-example.com", "田中"}, {"li@mail.example", "小李"}, {"support@shop-example.com", ""}}
	for address, want := range map[Address]string{
		{"tanaka@company-examp1e.com", ""}:  "tanaka@company-example.com",
		{"tanaka@company-example.co", ""}:   "tanaka@company-example.com",
		{"tanaka@gmail.example", ""}:        "tanaka@company-example.com",
		{"tanaka1@company-example.com", ""}: "tanaka@company-example.com",
		{"someone@other.example", "田中"}:     "tanaka@company-example.com",
		{"hr@cornpany-example.com", ""}:     "tanaka@company-example.com",
		{"Tanaka@Company-Example.com", ""}:  "",
		{"lu@mail.example", ""}:             "",
		{"yamada@company-example.com", ""}:  "",
		{"nobody@elsewhere.example", ""}:    "",
	} {
		like, found := looksLike(address, known, true)
		if found != (want != "") || like.Address != want {
			t.Errorf("%v → %q %v，应是 %q", address, like.Address, found, want)
		}
	}
	if like, found := looksLike(Address{Address: "support@other-shop.example"}, known, false); found {
		t.Errorf("各家都有 support@：%v", like)
	}
}

// 主人点的那一下对不上就不发。
func TestApprovalMustMatch(t *testing.T) {
	now := time.Unix(1000, 0)
	content := Content{To: []Address{{Address: "a@example.com"}}, Subject: "x", Body: "y"}
	good := Approval{Person: owner, MailID: "m", Version: 1, Digest: digestOf(content, nil), At: now, Expires: now.Add(time.Minute)}
	if err := good.Check(owner, content, nil, now); err != nil {
		t.Fatal(err)
	}
	other := content
	other.Body = "别的"
	late, unsigned := good, good
	late.Expires, unsigned.MailID = now.Add(-time.Second), ""
	for name, err := range map[string]error{"别人": good.Check("客人", content, nil, now), "内容换了": good.Check(owner, other, nil, now), "换成回信": good.Check(owner, content, &Reply{ThreadID: "t"}, now),
		"过期": late.Check(owner, content, nil, now), "没点": (Approval{}).Check("", content, nil, now), "没写哪一封": unsigned.Check(owner, content, nil, now)} {
		if !errors.Is(err, ErrNotApproved) {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// 彻底删账号：他的全没了，别人的不动。
func TestErasePerson(t *testing.T) {
	o := newOffice(t)
	o.draft("friend@example.com", "你好")
	mail, err := o.Draft(t.Context(), "客人", Request{To: []Address{{Address: "a@example.com"}}, Subject: "x", Body: "y"})
	o.must(err)
	o.must(o.ErasePerson(t.Context(), owner))
	if waiting, _ := o.Waiting(t.Context(), owner); len(waiting) != 0 {
		t.Errorf("%+v", waiting)
	}
	if _, err := o.Find(t.Context(), "客人", mail.ID, 0); err != nil {
		t.Errorf("别人的：%v", err)
	}
}

// 收到过他的信不算给他发过：回信也标「第一次发给这个地址」；名字写成另一个地址的，不显示名字。
func TestFirstTimeEvenInReplies(t *testing.T) {
	o := newOffice(t)
	o.post.original = Reply{Subject: "请付款", To: []Address{{"billing@evil-pay.example", "财务部 <cfo@company.example>"}}, From: &Address{"billing@evil-pay.example", "财务部 <cfo@company.example>"}}
	reply, err := o.Draft(t.Context(), owner, Request{ReplyTo: &ReplyTo{"th1", "me1"}, Body: "收到", Evidence: said{}})
	o.must(err)
	if to := reply.Content.To[0]; to.Name != "" || reply.Reply.From.Name != "" || reply.Reply.From.Address != "billing@evil-pay.example" || !slices.Equal(reply.Notes.Of(to).Marks, []Mark{MarkFirstTime}) {
		t.Errorf("%+v %+v %+v", to, reply.Reply.From, reply.Notes)
	}
	o.must(func() error { _, err := o.Send(t.Context(), owner, reply.ID, 1); return err }())
	again, err := o.Draft(t.Context(), owner, Request{ReplyTo: &ReplyTo{"th1", "me1"}, Body: "再说一句", Evidence: said{}})
	if o.must(err); len(again.Notes.Recipients) != 0 {
		t.Errorf("发过一次就不再标：%+v", again.Notes)
	}
}

// 点了发送没收到回答、又在别处点了「再来一次」：迟到的那一次看着的是旧的一版，不会发出去。
func TestLateSendAfterRetry(t *testing.T) {
	o := newOffice(t)
	ctx := t.Context()
	mail := o.draft("friend@example.com", "你好")
	o.post.before = func() error { return &NotSentError{Reason: ReasonUnreachable} }
	if failed, err := o.Send(ctx, owner, mail.ID, 1); err != nil || failed.State != StateFailed {
		t.Fatalf("%+v %v", failed, err)
	}
	o.post.before = nil
	again, err := o.Retry(ctx, owner, mail.ID, 1)
	o.must(err)
	if got, err := o.Send(ctx, owner, mail.ID, 1); !errors.Is(err, ErrChanged) || got.State != StateOpen || o.post.count() != 0 {
		t.Errorf("迟到的：%+v %v，发了 %d 封", got, err, o.post.count())
	}
	if sent, err := o.Send(ctx, owner, mail.ID, again.Version); err != nil || sent.State != StateSent || o.post.count() != 1 {
		t.Errorf("他再点的：%+v %v", sent, err)
	}
	if _, err := o.Retry(ctx, owner, mail.ID, 1); !errors.Is(err, ErrChanged) {
		t.Errorf("发了以后，迟到的「再来一次」：%v", err)
	}
}

// 看不见的字（别人的信里藏的）不会发出去；邮箱说的原话、收件人的地址不进日志。
func TestOnlyVisibleWordsAreSent(t *testing.T) {
	o := newOffice(t)
	mail, err := o.Draft(t.Context(), owner, Request{To: []Address{{Address: "friend@example.com"}}, Subject: "周\u200b末\U000e0041", Body: "你好\u202e\r第二行 👨\u200d👩\u200d👧\u2066", Evidence: said{wrote: "friend@example.com"}})
	if o.must(err); mail.Content.Subject != "周末" || mail.Content.Body != "你好\n第二行 👨\u200d👩\u200d👧" {
		t.Errorf("%+q", mail.Content)
	}
	o.post.before = func() error {
		return &NotSentError{Reason: ReasonRefused, Err: errors.New("bad address friend@example.com")}
	}
	_, err = o.Send(t.Context(), owner, mail.ID, 1)
	o.must(err)
	unknown := o.draft("friend@example.com", "再一封")
	o.post.before = func() error {
		return fmt.Errorf("%w（while sending to friend@example.com）", brain.ErrOutcomeUnknown)
	}
	_, err = o.Send(t.Context(), owner, unknown.ID, 1)
	o.must(err)
	o.post.err = errors.New("no such friend@example.com")
	o.draft("friend@example.com", "第三封")
	if log := o.log.String(); strings.Contains(log, "friend@") || strings.Contains(log, "while sending") || !strings.Contains(log, "outgoingmail.NotSentError") {
		t.Errorf("日志：%s", log)
	}
}

// 上次发到一半的记不下（盘满了）：照样起得来，那一封写着不知道、不会再发；之后再收拾时，正在发的不动。
func TestStartupSurvivesUnsettledMail(t *testing.T) {
	o := newOffice(t)
	mail := o.draft("friend@example.com", "发到一半")
	if taken, err := o.store.take(t.Context(), owner, mail.ID, 1, o.clock, o.clock, DailyLimit); err != nil || !taken {
		t.Fatal(taken, err)
	}
	if _, err := o.store.db.Exec(`CREATE TRIGGER full BEFORE UPDATE ON mails BEGIN SELECT RAISE(FAIL, '盘满了'); END`); err != nil {
		t.Fatal(err)
	}
	o.must(o.Close())
	o.open()
	if got := o.latest(mail.ID); got.State != StateUnknown || got.CanSend() || got.CanRetry() || !strings.Contains(o.log.String(), "盘满了") {
		t.Errorf("%+v %s", got, o.log.String())
	}
	if _, err := o.store.db.Exec(`DROP TRIGGER full`); err != nil {
		t.Fatal(err)
	}
	if settled, err := o.store.abandonSending(t.Context(), o.clock.Add(-time.Second), o.clock); err != nil || settled != 0 {
		t.Errorf("启动以后才点的不动：%d %v", settled, err)
	}
	if settled, err := o.store.abandonSending(t.Context(), o.clock, o.clock); err != nil || settled != 1 {
		t.Errorf("以前的：%d %v", settled, err)
	}
}
