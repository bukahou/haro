package brain

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"testing"
	"time"
)

func outreachMessage(id, text string) OutreachMessage {
	return OutreachMessage{Outreach: Outreach{ID: id, Kind: "reminder"}, Note: "到点提醒 #1：只响了一声", Text: text}
}

// texts 是主对话里按顺序的话（不算附注）。
func texts(c *Conversation) []string {
	var said []string
	for _, message := range c.messages() {
		if !message.Synthetic {
			said = append(said, message.Text)
		}
	}
	return said
}

// 正在答的时候要插一轮：等它答完，排在后面；答的那一轮取到的历史前后没有变，插进来以后也只在末尾变长。
func TestOutreachWaitsForTheAnswerInProgress(t *testing.T) {
	book := NewConversationBook(nil, Options{}, slog.New(slog.DiscardHandler))
	conversation := book.Conversation("主人")
	conversation.appendTurn(noOpenTurn, ConversationTurn{At: time.Now(), Messages: []ChatMessage{{Role: RoleUser, Text: "早"}, {Role: RoleAssistant, Text: "早上好"}}}, 0, false)
	conversation.answering.Add(1)
	before := conversation.messages()
	placed := make(chan error, 1)
	go func() {
		placed <- book.PutOutreach(t.Context(), "主人", outreachMessage("reminder-1", "[温柔]该吃药了。"))
	}()
	select {
	case err := <-placed:
		t.Fatalf("正在答着就插进来了：%v", err)
	case <-time.After(3 * outreachWaitPoll):
	}
	if now := conversation.messages(); len(now) != len(before) {
		t.Fatalf("答着的时候历史变了：%v", now)
	}
	conversation.appendTurn(noOpenTurn, ConversationTurn{At: time.Now(), Messages: []ChatMessage{{Role: RoleUser, Text: "几点了"}, {Role: RoleAssistant, Text: "八点"}}}, 0, false)
	answered := conversation.messages()
	conversation.answering.Add(-1)
	if err := <-placed; err != nil {
		t.Fatal(err)
	}
	after := conversation.messages()
	if got := texts(conversation); len(got) != 5 || got[4] != "该吃药了。" {
		t.Errorf("应排在那一轮后面：%q", got)
	}
	for i := range answered {
		if after[i].Text != answered[i].Text {
			t.Errorf("前面的历史变了：%q → %q", answered[i].Text, after[i].Text)
		}
	}
	if last := conversation.lastTurnAt(); !last.Equal(conversation.history[1].At) {
		t.Errorf("没出声的不算上一次说话：%v", last)
	}

	ctx, cancel := context.WithCancel(t.Context())
	conversation.answering.Add(1)
	cancel()
	if err := book.PutOutreach(ctx, "主人", outreachMessage("reminder-2", "关了")); !errors.Is(err, context.Canceled) {
		t.Errorf("等着的时候服务端在关：%v", err)
	}
	conversation.answering.Add(-1)
}

// 同一条再放一次改的还是那一轮；已经压进摘要、不在历史里的，改完整的记录。压缩正在进行时插进来的留在后面，不会被一起压掉。
func TestOutreachIsPlacedOnce(t *testing.T) {
	book := NewConversationBook(nil, Options{MaxHistoryTurn: 2}, slog.New(slog.DiscardHandler))
	kept := &outreachRows{seqs: map[string]int{}, rewritten: map[int]string{}}
	book.FindOutreachIn(kept)
	conversation := book.Conversation("主人")
	for range 2 {
		if err := book.PutOutreach(t.Context(), "主人", outreachMessage("todo-1", "今天要办一件事。")); err != nil {
			t.Fatal(err)
		}
	}
	if got := texts(conversation); len(got) != 1 {
		t.Fatalf("应只有一轮：%q", got)
	}
	kept.seqs["todo-1"] = conversation.history[0].Seq
	for _, text := range []string{"一", "二"} {
		conversation.appendTurn(noOpenTurn, ConversationTurn{Messages: []ChatMessage{{Role: RoleUser, Text: text}}}, 0, false)
	}
	if err := book.PutOutreach(t.Context(), "主人", outreachMessage("todo-1", "还有一件没办。")); err != nil {
		t.Fatal(err)
	}
	if got := texts(conversation); len(got) != 2 || kept.rewritten[kept.seqs["todo-1"]] != "还有一件没办。" {
		t.Errorf("不在历史里了：历史 %q，记录里改成 %v", got, kept.rewritten)
	}

	release, summarizing := make(chan struct{}), NewConversationBook(nil, Options{MaxHistoryTurn: 1}, slog.New(slog.DiscardHandler))
	summarizing.SummarizeWith(Agent{Name: "摘要", Model: heldSummary{summaryModel: &summaryModel{reply: "聊过几句。"}, release: release}})
	conversation = summarizing.Conversation("主人")
	for _, text := range []string{"一", "二", "三", "四"} {
		conversation.appendTurn(noOpenTurn, ConversationTurn{Messages: []ChatMessage{{Role: RoleUser, Text: text}}}, 0, false)
	}
	if err := summarizing.PutOutreach(t.Context(), "主人", outreachMessage("todo-2", "插进来的")); err != nil {
		t.Fatal(err)
	}
	close(release)
	for deadline := time.Now().Add(5 * time.Second); conversation.currentSummary() == ""; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("摘要一直没写成")
		}
	}
	if got := texts(conversation); len(got) != 2 || got[0] != "四" || got[1] != "插进来的" {
		t.Errorf("压缩以后留着的：%q", got)
	}
}

// heldSummary 等 release 关掉才写摘要。
type heldSummary struct {
	*summaryModel
	release chan struct{}
}

func (h heldSummary) StreamReply(ctx context.Context, request ChatRequest) iter.Seq2[ReplyDelta, error] {
	<-h.release
	return h.summaryModel.StreamReply(ctx, request)
}

// outreachRows 是对话库里的记录。
type outreachRows struct {
	seqs      map[string]int
	rewritten map[int]string
}

func (r *outreachRows) OutreachSeq(_, id string) (int, bool, error) {
	seq, ok := r.seqs[id]
	return seq, ok, nil
}

func (r *outreachRows) RewriteTurn(_ string, seq int, turn ConversationTurn) error {
	r.rewritten[seq] = turn.Messages[len(turn.Messages)-1].Text
	return nil
}
