package brain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

var silent = slog.New(slog.NewTextHandler(io.Discard, nil))

// recordingSummarizer 记下交给它压缩的材料。
type recordingSummarizer struct {
	mu   sync.Mutex
	seen string
	done chan struct{}
}

func (m *recordingSummarizer) StreamReply(_ context.Context, request ChatRequest) iter.Seq2[ReplyDelta, error] {
	return func(yield func(ReplyDelta, error) bool) {
		m.mu.Lock()
		m.seen += request.Messages[len(request.Messages)-1].Text
		m.mu.Unlock()
		yield(ReplyDelta{Text: "摘要。", Stop: StopCompleted}, nil)
		m.done <- struct{}{}
	}
}

func fillTurns(c *Conversation, turns int, last time.Time, contextTokens func(i int) int) {
	for i := range turns {
		c.appendTurn(noOpenTurn, ConversationTurn{At: last.Add(time.Duration(i-turns+1) * time.Minute), Messages: []ChatMessage{
			{Role: RoleUser, Text: fmt.Sprintf("〈第%d句〉", i+1)}, {Role: RoleAssistant, Text: "好。"}}}, contextTokens(i), false)
	}
}

func missingTurns(c *Conversation, summarized string, turns int) []int {
	kept := summarized
	for _, m := range c.messages() {
		kept += m.Text
	}
	var missing []int
	for i := range turns {
		if !strings.Contains(kept, fmt.Sprintf("〈第%d句〉", i+1)) {
			missing = append(missing, i+1)
		}
	}
	return missing
}

// 默认配置（不按轮数截、闲 1 小时压缩、开摘要；摘要一直写得成）：聊 30 轮后闲下来 / 上下文到了门槛，
// 每一轮要么还在带给模型的历史里，要么交给了摘要。
func TestCompactionHandsEveryTurnToTheSummary(t *testing.T) {
	now := time.Now()
	for name, run := range map[string]func(*ConversationBook, *Conversation){
		"闲置压缩": func(b *ConversationBook, c *Conversation) {
			fillTurns(c, 30, now.Add(-2*time.Hour), func(int) int { return 1000 })
			b.compactIdle(now)
		},
		"上下文到门槛": func(b *ConversationBook, c *Conversation) {
			fillTurns(c, 30, now, func(i int) int { return map[bool]int{true: 80000, false: 1000}[i == 29] })
		},
	} {
		model := &recordingSummarizer{done: make(chan struct{}, 9)}
		book := NewConversationBook(nil, Options{MaxHistoryTurn: 0, CompactContextTokens: 80000, IdleCompactAfter: time.Hour}, silent)
		book.SummarizeWith(Agent{Name: "摘要", Model: model})
		c := book.Conversation("主人")
		run(book, c)
		<-model.done
		time.Sleep(20 * time.Millisecond)
		model.mu.Lock()
		missing := missingTurns(c, model.seen, 30)
		model.mu.Unlock()
		if len(missing) > 0 {
			t.Errorf("%s：既没交给摘要、也不再带给模型的：第 %v 句", name, missing)
		}
	}
}

// flakySeqStore 第一次读编号时出错（存储一时读不出）。
type flakySeqStore struct {
	memoryStore
	fail bool
}

func (s *flakySeqStore) LastSeq(person string) (int, error) {
	if s.fail {
		s.fail = false
		return 0, errors.New("database is locked")
	}
	return 500, nil
}

// 新对话的第一轮赶上「读用过的编号」出错一次：存储好了以后重读，不和已有的轮次撞号。
func TestTurnNumbersAreRereadAfterAnError(t *testing.T) {
	store := &flakySeqStore{memoryStore: memoryStore{records: map[string]ConversationRecord{}}, fail: true}
	book := NewConversationBook(store, Options{}, silent)
	c := book.ConversationIn("主人", "新对话")
	var seqs []int
	for range 3 {
		c.appendTurn(noOpenTurn, ConversationTurn{At: time.Now(), Messages: []ChatMessage{{Role: RoleUser, Text: "问"}}}, 0, false)
		seqs = append(seqs, c.turnCount)
	}
	if seqs[1] <= 500 {
		t.Error("存储恢复之后仍从小的编号接着发，和已有的轮次撞号")
	}
}

// 摘要一直写不成时，攒着的有上限（丢最早的）；写成一次以后又不丢。
func TestUnsummarizedTurnsAreBoundedOnlyWhileFailing(t *testing.T) {
	c := NewConversationBook(nil, Options{}, silent).Conversation("主人")
	waiting := func(failures int) int {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.history, c.unsummarized, c.summaryFailed = make([]ConversationTurn, 30), nil, failures
		c.trimLocked(compactKeepTurns, true)
		return len(c.unsummarized)
	}
	if got := waiting(summaryFailuresTolerated - 1); got != 30-compactKeepTurns {
		t.Errorf("还没连着失败到 %d 次：应都留着，留了 %d 轮", summaryFailuresTolerated, got)
	}
	if got := waiting(summaryFailuresTolerated); got != maxUnsummarizedTurns {
		t.Errorf("连着失败：应只留 %d 轮，留了 %d 轮", maxUnsummarizedTurns, got)
	}
}
