package outgoingmail

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// proofs 是假的核对：记下每次要核对的，照给的交回。
type proofs struct {
	asked  []Proof
	person string
	found  Findings
	err    error
}

func (p *proofs) Proofread(ctx context.Context, proof Proof) (Findings, error) {
	p.asked, p.person = append(p.asked, proof), brain.BillingPersonFrom(ctx)
	return p.found, p.err
}

func (p *proofs) last() Proof { return p.asked[len(p.asked)-1] }

// 起草、每改一版都核对：只留原话真的在信里、那天真的写错了的；留着空的发不了，填上就能发；没核对成照样能发、写明没核对过。
func TestProofreading(t *testing.T) {
	o := newOffice(t)
	ctx := t.Context()
	p := &proofs{}
	o.ProofreadWith(p)
	sunday := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	p.found = Findings{
		Unsaid: []string{"今天会把\n工作交接好", "信里没有的话", "今天会把工作交接好", "电话是 [电话]", " ", strings.Repeat("长", 200)},
		Blanks: []string{"[电话]", "[信里没有的空]"},
		Weekdays: []WeekdayClaim{{"1月10日（六）", sunday, time.Saturday}, {"1月9日（六）", sunday.AddDate(0, 0, -1), time.Saturday}, {"没写的（六）", sunday, time.Saturday},
			{"1月10日（六）", sunday.AddDate(-1, 0, 0), time.Friday}},
		Clashes: []Clash{{"三点开始", "两点结束"}, {"三点开始", "没有的"}},
	}
	body := "今天会把工作交接好。1月10日（六）和 1月9日（六）都行，三点开始，两点结束。\n有事打我，电话是 [电话]。" + strings.Repeat("长", 200)
	mail, err := o.Draft(ctx, owner, Request{Thread: "t1", To: []Address{{Address: "friend@example.com"}}, Subject: "请假", Body: body, Evidence: said{wrote: "friend@example.com 帮我请个假"}})
	o.must(err)
	want := Review{Done: true, Unsaid: []string{"今天会把工作交接好", strings.Repeat("长", maxQuoteRunes) + cutMark}, Blanks: []string{"[电话]"}, Weekdays: []WrongWeekday{{"1月10日（六）", sunday, time.Saturday}}, Clashes: []Clash{{"三点开始", "两点结束"}}}
	got := mail.Notes.Review
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v\n应是 %+v", got, want)
	}
	if asked := p.last(); asked.ByOwner || asked.Previous != "" || len(asked.Talk) != 1 || !asked.Talk[0].ByOwner || p.person != owner || asked.Now.IsZero() {
		t.Errorf("要核对的：%+v 算在 %q 账上", asked, p.person)
	}
	if mail.CanSend() || !mail.Waiting() || !mail.CanChange() {
		t.Errorf("留着空的不能发、能改")
	}
	if _, err := o.Send(ctx, owner, mail.ID, 1); !errors.Is(err, ErrBlanks) || o.post.count() != 0 {
		t.Errorf("留着空点发送：%v，发了 %d 封", err, o.post.count())
	}

	// 主人自己填上：只核对空格子和日期，他没动过的那几处照样标着
	filled := "今天会把工作交接好。1月10日（日）三点开始。\n有事打我，电话是 090-0000-0000。"
	p.found = Findings{Unsaid: []string{"电话是 090-0000-0000"}}
	edited, err := o.Edit(ctx, owner, mail.ID, 1, Change{Body: &filled})
	if o.must(err); !p.last().ByOwner || p.last().Talk != nil || !edited.CanSend() || !slices.Equal(edited.Notes.Review.Unsaid, []string{"今天会把工作交接好"}) || !edited.Notes.Review.Done {
		t.Errorf("他自己改的：%+v %+v", edited.Notes.Review, p.last())
	}
	// 只动收件人：不用再核对
	count, to := len(p.asked), []Address{{Address: "other@example.com"}}
	if moved, err := o.Edit(ctx, owner, mail.ID, 2, Change{To: &to}); err != nil || len(p.asked) != count || !reflect.DeepEqual(moved.Notes.Review, edited.Notes.Review) {
		t.Errorf("只动收件人：%+v %v，问了 %d 次", moved.Notes.Review, err, len(p.asked)-count)
	}
	// haro 接着改：上一版他看过、改过，里面的事当他说过的，标过的那几处除外
	softer := "您好，今天会把工作交接好。"
	p.found = Findings{}
	revised, err := o.Revise(ctx, owner, mail.ID, Change{Body: &softer}, false, said{wrote: "客气点"})
	if o.must(err); p.last().Previous != filled || !slices.Equal(p.last().PreviousUnsaid, []string{"今天会把工作交接好"}) || len(revised.Notes.Review.Unsaid) != 0 || !revised.Notes.Review.Done {
		t.Errorf("接着改：%+v %+v", p.last(), revised.Notes.Review)
	}
	// 没核对成：照样能发，写明没核对过
	p.err = errors.New("模型连不上：friend@example.com")
	broken := "又改了一版"
	unchecked, err := o.Revise(ctx, owner, mail.ID, Change{Body: &broken}, false, said{})
	if o.must(err); unchecked.Notes.Review.Done || !unchecked.CanSend() || strings.Contains(o.log.String(), "模型连不上") {
		t.Errorf("没核对成：%+v", unchecked.Notes.Review)
	}
	// 没核对过的上一版不算他看过的
	p.err = nil
	another := "再改"
	_, err = o.Revise(ctx, owner, mail.ID, Change{Body: &another}, false, said{})
	if o.must(err); p.last().Previous != "" {
		t.Errorf("%+v", p.last())
	}
	o.must(o.Close())
	o.open()
	if again, err := o.Find(ctx, owner, mail.ID, 1); err != nil || !reflect.DeepEqual(again.Notes.Review, got) {
		t.Errorf("重新打开还在：%+v %v", again.Notes.Review, err)
	}
}

// 过期了再拿出来：核对的结果跟着那一版，留着空的还是不能发。
func TestReopenedKeepsTheProof(t *testing.T) {
	o := newOffice(t)
	o.ProofreadWith(&proofs{found: Findings{Blanks: []string{"○○"}}})
	mail := o.draft("friend@example.com", "○○ 先生：你好")
	o.clock = o.clock.Add(AskedTTL)
	again, err := o.Retry(t.Context(), owner, mail.ID, 1)
	if o.must(err); again.CanSend() || !slices.Equal(again.Notes.Review.Blanks, []string{"○○"}) {
		t.Errorf("%+v", again)
	}
	if _, err := o.Send(t.Context(), owner, mail.ID, 2); !errors.Is(err, ErrBlanks) || o.post.count() != 0 {
		t.Errorf("%v", err)
	}
}
