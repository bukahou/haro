package brain

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// forgetModel 照 answer 交回改好的摘要，记下看到的；err 不为 nil 时连不上；asked 不为 nil 时每次回答之前调用。
type forgetModel struct {
	mu     sync.Mutex
	answer func(material string) string
	err    error
	seen   []string
	asked  func()
}

func (m *forgetModel) StreamReply(_ context.Context, request ChatRequest) iter.Seq2[ReplyDelta, error] {
	material := request.Messages[1].Text
	m.mu.Lock()
	m.seen = append(m.seen, material)
	asked, err, answer := m.asked, m.err, m.answer
	m.mu.Unlock()
	return func(yield func(ReplyDelta, error) bool) {
		if asked != nil {
			asked()
		}
		if err != nil {
			yield(ReplyDelta{}, err)
			return
		}
		yield(ReplyDelta{ToolCalls: []ToolCall{{ID: "1", Name: forgetTool, Arguments: map[string]any{"summary": answer(material)}}}, Stop: StopCompleted}, nil)
	}
}

func (m *forgetModel) materials() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.seen)
}

const oldSummary = "主人家的猫叫豆豆。主人在考虑辞职。车停在 B2。"

// withoutQuitting 是假模型的答法：测试由它指定去掉哪一句。
func withoutQuitting(string) string { return "主人家的猫叫豆豆。车停在 B2。" }

// forgetful 是一条压过的对话：旧摘要里有第 1 轮说的辞职（早就不在窗口里了），窗口里还有两轮。
type forgetful struct {
	t          *testing.T
	book       *ConversationBook
	store      *memoryStore
	marks      *marks
	forgetter  *forgetModel
	summarizer *summaryModel
	at         time.Time
}

func newForgetful(t *testing.T) *forgetful {
	f := &forgetful{t: t, marks: &marks{at: map[int64]bool{}}, forgetter: &forgetModel{answer: withoutQuitting}, summarizer: &summaryModel{reply: "新的摘要。"},
		at: time.Unix(1_790_000_000, 0), store: &memoryStore{records: map[string]ConversationRecord{}}}
	f.store.records["主人\x00"] = ConversationRecord{Person: "主人", TurnCount: 5, Summary: oldSummary, UpdatedAt: f.at, History: []ConversationTurn{f.turn(4, "窗口里的第四句"), f.turn(5, "窗口里的第五句")}}
	f.restart()
	return f
}

// restart 是服务端重启：对话从库里重新读。
func (f *forgetful) restart() {
	f.book = NewConversationBook(f.store, Options{MaxHistoryTurn: 2, IdleCompactAfter: time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.book.SummarizeWith(Agent{Name: "摘要", Model: f.summarizer, Instructions: "写摘要。"})
	f.book.SkipUnremembered(f.marks)
	f.book.ForgetFromSummaryWith(Agent{Name: "从摘要里去掉", Model: f.forgetter, Instructions: "去掉。"})
}

func (f *forgetful) turn(seq int, text string) ConversationTurn {
	return ConversationTurn{Seq: seq, At: f.at.Add(time.Duration(seq) * time.Minute), Messages: []ChatMessage{{Role: RoleUser, Text: text}, {Role: RoleAssistant, Text: "好，" + text}}}
}

// mark 是主人说了这几轮别记。
func (f *forgetful) mark(turns ...ConversationTurn) {
	f.marks.mu.Lock()
	for _, turn := range turns {
		f.marks.at[turn.At.Unix()] = true
	}
	f.marks.said = append(f.marks.said, turns...)
	f.marks.mu.Unlock()
}

func (f *forgetful) drop() {
	f.book.DropFromSummary("主人", VoiceThread)
	f.book.summaries.Wait()
}

func (f *forgetful) summary() string { return f.book.Conversation("主人").currentSummary() }

func (f *forgetful) left(turn ConversationTurn) bool {
	f.marks.mu.Lock()
	defer f.marks.mu.Unlock()
	return f.marks.left[turn.At.Unix()]
}

// 说了别记、早就压进旧摘要的：照原话去掉、存好、记下没有了；只问一次。还带着的几轮不问；全去掉了的摘要就是空的；没有摘要的不用问。
func TestForgottenTurnsLeaveTheOldSummary(t *testing.T) {
	f := newForgetful(t)
	quitting, carried := f.turn(1, "我在考虑辞职"), f.turn(5, "窗口里的第五句")
	f.mark(quitting, carried)
	f.drop()
	if got := f.summary(); got != withoutQuitting("") {
		t.Errorf("旧摘要里还有：%q", got)
	}
	if record := f.store.records["主人\x00"]; record.Summary != withoutQuitting("") || len(record.History) != 2 {
		t.Errorf("存好的：%+v", record)
	}
	seen := f.forgetter.materials()
	if len(seen) != 1 || !strings.Contains(seen[0], oldSummary) || !strings.Contains(seen[0], "主人：我在考虑辞职\n助手：好，我在考虑辞职") || strings.Contains(seen[0], "第五句") {
		t.Errorf("给它看的是旧摘要和那几轮的原话（还带着的不给）：%q", seen)
	}
	if !f.left(quitting) || f.left(carried) {
		t.Errorf("记下的：%v", f.marks.left)
	}
	f.drop()
	f.restart()
	f.book.Conversation("主人")
	f.book.CompactIdleForTest(f.at)
	f.book.summaries.Wait()
	if len(f.forgetter.materials()) != 1 {
		t.Error("去掉过的不再问")
	}
	f.forgetter.answer = func(string) string { return "" }
	f.mark(f.turn(2, "猫叫豆豆，车停在 B2"))
	if f.drop(); f.summary() != "" || !f.left(f.turn(2, "")) {
		t.Errorf("什么都不剩的摘要是空的：%q", f.summary())
	}
	f.mark(f.turn(3, "又一句"))
	if f.drop(); len(f.forgetter.materials()) != 2 || !f.left(f.turn(3, "")) {
		t.Error("没有摘要，不用问")
	}
}

// 没做成（连不上、交回的反而长了）：照旧用着旧摘要、记号留着，隔一阵才再试，重启以后也接着来；存不进库的不记成去掉了。
func TestForgettingTriesAgain(t *testing.T) {
	f := newForgetful(t)
	quitting := f.turn(1, "我在考虑辞职")
	f.mark(quitting)
	f.forgetter.err = errors.New("连不上")
	f.drop()
	conversation := f.book.Conversation("主人")
	if f.summary() != oldSummary || f.left(quitting) {
		t.Errorf("没做成：%q", f.summary())
	}
	f.forgetter.err = nil
	f.book.CompactIdleForTest(time.Now().Add(forgetAgain / 2))
	f.book.summaries.Wait()
	if len(f.forgetter.materials()) != 1 {
		t.Error("没到时候，不一直试")
	}
	f.forgetter.answer = func(string) string { return oldSummary + "多出来的一句。" } // 换了句子接得长一点可以，多一整句不行
	conversation.mu.Lock()
	conversation.forgetAt = time.Now()
	conversation.mu.Unlock()
	f.book.CompactIdleForTest(time.Now())
	f.book.summaries.Wait()
	if len(f.forgetter.materials()) != 2 || f.summary() != oldSummary || f.left(quitting) {
		t.Errorf("比原来长的不用：%q，问了 %d 次", f.summary(), len(f.forgetter.materials()))
	}
	conversation.mu.Lock()
	if wait := time.Until(conversation.forgetAt); wait < forgetAgain || wait > 2*forgetAgain {
		t.Errorf("又没成，隔得更久：%v", wait)
	}
	conversation.mu.Unlock()
	f.forgetter.answer = withoutQuitting
	f.restart()
	f.book.Conversation("主人").saveFailed.Store(true)
	refusing := &refusingStore{memoryStore: f.store}
	f.book.store = refusing
	f.book.CompactIdleForTest(time.Now())
	f.book.summaries.Wait()
	if f.summary() != withoutQuitting("") || f.left(quitting) {
		t.Errorf("没存进库的，内存里先用着、不记：%q %v", f.summary(), f.left(quitting))
	}
	f.restart()
	f.book.Conversation("主人")
	f.book.CompactIdleForTest(time.Now())
	f.book.summaries.Wait()
	if f.summary() != withoutQuitting("") || !f.left(quitting) || f.store.records["主人\x00"].Summary != withoutQuitting("") {
		t.Errorf("重启以后接着来：%q", f.summary())
	}
}

// refusingStore 存不进。
type refusingStore struct{ *memoryStore }

func (refusingStore) SaveConversation(ConversationRecord) error { return errors.New("盘满了") }

// 正好攒够一批：先从旧摘要里去掉，再压新的；压的时候跳过的记成没有了，以后不用问。去掉没做成的，新的照样压。
func TestForgettingWhileCompacting(t *testing.T) {
	for name, broken := range map[string]bool{"都做成": false, "去掉没做成": true} {
		t.Run(name, func(t *testing.T) {
			f := newForgetful(t)
			quitting := f.turn(1, "我在考虑辞职")
			f.mark(quitting, f.turn(4, "窗口里的第四句"))
			if broken {
				f.forgetter.err = errors.New("连不上")
			}
			conversation := f.book.Conversation("主人")
			conversation.mu.Lock()
			conversation.forgetSettled = true // 这会儿先别管，等攒够一批一起
			conversation.mu.Unlock()
			for i := range 3 {
				if i == 2 {
					conversation.mu.Lock()
					conversation.forgetSettled = false
					conversation.mu.Unlock()
				}
				conversation.appendTurn(noOpenTurn, f.turn(6+i, "新的一句"), 0, false)
			}
			f.book.summaries.Wait()
			before := withoutQuitting("")
			if broken {
				before = oldSummary
			}
			if len(f.summarizer.requests) != 1 || !strings.Contains(f.summarizer.requests[0], "旧摘要：\n"+before+"\n") || strings.Contains(f.summarizer.requests[0], "第四句") {
				t.Fatalf("压的时候看到的：%q", f.summarizer.requests)
			}
			if f.summary() != "新的摘要。" || f.left(quitting) == broken || !f.left(f.turn(4, "")) {
				t.Errorf("摘要 %q，记下 %v", f.summary(), f.marks.left)
			}
		})
	}
}

// 正在写的时候又说了别记的：写好以后马上再来一次。带着别人写的内容来说的那一轮从来不进摘要，不交给模型。
func TestForgettingNoticesWhatComesMeanwhile(t *testing.T) {
	f := newForgetful(t)
	f.mark(f.turn(1, "我在考虑辞职"))
	var once sync.Once
	f.forgetter.asked = func() {
		once.Do(func() {
			f.mark(f.turn(2, "车停在 B2"))
			f.book.DropFromSummary("主人", VoiceThread)
		})
	}
	f.drop()
	if seen := f.forgetter.materials(); len(seen) != 2 || !strings.Contains(seen[1], "车停在 B2") || !f.left(f.turn(2, "")) {
		t.Errorf("后说的那轮：%q", seen)
	}
	f.forgetter.asked = nil
	told := ConversationTurn{Seq: 3, At: f.turn(3, "").At, OutsideSeen: OutsideWasSeen, Messages: []ChatMessage{{Role: RoleAssistant, Text: "网页变了"}}}
	f.mark(told)
	if f.drop(); len(f.forgetter.materials()) != 2 || !f.left(told) {
		t.Error("带着别人写的内容来说的不用问")
	}
}

// 没有代理（没开摘要）、没有说过别记的：什么都不做，也不影响压缩。
func TestForgettingWithoutAnythingToDo(t *testing.T) {
	f := newForgetful(t)
	f.drop()
	if len(f.forgetter.materials()) != 0 || f.summary() != oldSummary {
		t.Error("没有说过别记的，不问")
	}
	f.book.forgetAgent = nil
	f.mark(f.turn(1, "我在考虑辞职"))
	if f.drop(); f.left(f.turn(1, "")) || f.summary() != oldSummary {
		t.Error("没有代理：留着记号")
	}
}

// 去掉的那一步等太久：到它自己的时限就算没成，压缩照样有自己的时间，不受它拖累。
func TestForgettingHasItsOwnTimeLimit(t *testing.T) {
	f := newForgetful(t)
	f.book.SummarizeWith(Agent{Name: "摘要", Model: f.summarizer, Instructions: "写摘要。", Timeout: 5 * time.Second})
	f.book.ForgetFromSummaryWith(Agent{Name: "从摘要里去掉", Model: hangingModel{}, Instructions: "去掉。", Timeout: 50 * time.Millisecond})
	quitting := f.turn(1, "我在考虑辞职")
	f.mark(quitting)
	conversation := f.book.Conversation("主人")
	conversation.mu.Lock()
	conversation.unsummarized = []ConversationTurn{f.turn(2, "二"), f.turn(3, "三"), f.turn(4, "四")}
	conversation.mu.Unlock()
	started := time.Now()
	f.drop()
	if took := time.Since(started); took > 3*time.Second || f.summary() != "新的摘要。" || f.left(quitting) {
		t.Errorf("用了 %v，摘要 %q，记成去掉了 %v", took, f.summary(), f.left(quitting))
	}
}

// hangingModel 一直不回话，直到不等了。
type hangingModel struct{}

func (hangingModel) StreamReply(ctx context.Context, _ ChatRequest) iter.Seq2[ReplyDelta, error] {
	return func(yield func(ReplyDelta, error) bool) {
		<-ctx.Done()
		yield(ReplyDelta{}, ctx.Err())
	}
}

// 模型没把整份摘要抄回来（空的、「其余不变」、只剩一小段、换了说法重写一遍）：不用，旧摘要留着、记号留着，过一阵再试。真的去掉了那几轮说的才收。
func TestForgettingKeepsTheRestOfTheSummary(t *testing.T) {
	long := strings.Repeat("主人对花生过敏，住在三楼，周三健身。", 30)
	for name, c := range map[string]struct {
		summary, answer string
		taken           bool
	}{
		"空的":        {long + "主人在考虑辞职。", "", false},
		"其余不变":      {long + "主人在考虑辞职。", "（去掉了那一件，其余不变）", false},
		"短摘要也写其余不变": {"主人在考虑辞职。主人家的猫叫豆豆，车停在 B2。", "（去掉了那一件，其余不变）", false},
		"只剩一小段":     {long + "主人在考虑辞职。", strings.Repeat("主人对花生过敏，住在三楼，周三健身。", 5), false},
		"换了说法重写":    {"主人在考虑辞职。主人家的猫叫豆豆，车停在 B2。", "家里养着一只名为豆子的宠物，汽车位于地下二层。", false},
		"去掉了":       {long + "主人在考虑辞职。", long, true},
		"去掉以后接顺":    {"主人在考虑辞职，还说猫叫豆豆，车停在 B2。", "主人说猫叫豆豆，车停在 B2。", true},
		"摘要里只有它":    {"主人在考虑辞职。", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newForgetful(t)
			record := f.store.records["主人\x00"]
			record.Summary = c.summary
			f.store.records["主人\x00"] = record
			f.restart()
			f.forgetter.answer = func(string) string { return c.answer }
			quitting := f.turn(1, "我在考虑辞职")
			f.mark(quitting)
			f.drop()
			want := c.summary
			if c.taken {
				want = c.answer
			}
			if got := f.summary(); got != want || f.left(quitting) != c.taken || f.store.records["主人\x00"].Summary != want {
				t.Errorf("摘要 %d 字，应是 %d 字；记成去掉了 %v", len([]rune(got)), len([]rune(want)), f.left(quitting))
			}
		})
	}
}
