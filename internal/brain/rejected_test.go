package brain_test

import (
	"context"
	"fmt"
	"iter"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/speech"
)

// limitedModel 是有上下文上限的模型：带的字数超过 limit 就像 API 那样整个拒绝（400）。
type limitedModel struct {
	*braintest.Model
	limit    int
	rejected int
}

func (m *limitedModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	total := 0
	for _, message := range request.Messages {
		total += utf8.RuneCountInString(message.Text)
	}
	if total > m.limit {
		m.rejected++
		return func(yield func(brain.ReplyDelta, error) bool) {
			yield(brain.ReplyDelta{}, fmt.Errorf("%w: prompt is too long", brain.ErrRequestRejected))
		}
	}
	return m.Model.StreamReply(ctx, request)
}

type hugeResult struct{ fakeToolbox }

func (*hugeResult) Call(context.Context, brain.ToolCall) (string, error) {
	return strings.Repeat("长", 5000), nil
}

// 一次工具结果让模型服务拒收：只有那一轮失败，之后（和重启以后）照样能说话；以前存下的历史带着这样的结果，也只再失败一次。
func TestRejectedResultDoesNotPoisonTheConversation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	options := brain.Options{MaxHistoryTurn: 0, CompactContextTokens: 80000, IdleCompactAfter: 20 * time.Millisecond}
	model := &limitedModel{limit: 4000, Model: braintest.NewModel(t, braintest.Call("search_notes", map[string]any{}), braintest.Say("在。"), braintest.Say("在。"), braintest.Say("在。"), braintest.Say("在。"))}
	var failed []string
	run := func(name string, ask ...string) {
		store, err := conversationstore.OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		book := brain.NewConversationBook(store, options, quiet)
		book.SummarizeWith(brain.Agent{Name: "摘要", Model: braintest.NewModel(t, braintest.Say("聊过日程。"), braintest.Say("聊过日程。"), braintest.Say("聊过日程。"),
			braintest.Say("聊过日程。"), braintest.Say("聊过日程。"), braintest.Say("聊过日程。"))})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go book.RunIdleCompaction(ctx)
		for _, text := range ask {
			session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &hugeResult{}, Conversations: book,
				Thread: "t1", TextOnly: true, NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }}, options, quiet)
			events := textTurn(t, session, text, "主人")
			_ = session.Close()
			done := events[len(events)-1].(realtimeproto.ResponseDone)
			if done.Status == realtimeproto.StatusFailed {
				failed = append(failed, name+"："+text)
			}
			time.Sleep(80 * time.Millisecond) // 闲置压缩跑过几次
		}
	}
	run("第一次", "这两个月有什么安排", "你好", "在吗")
	run("重启后", "你好", "在吗")
	if len(failed) != 1 || failed[0] != "第一次：这两个月有什么安排" {
		t.Errorf("失败的：%v", failed)
	}
}

// 交给模型的工具结果：空的写明没有内容，太长的截断并说明，一轮合计也有上限。
func TestToolResultsAreBounded(t *testing.T) {
	model := braintest.NewModel(t, braintest.Call("search_notes", map[string]any{"a": 1}), braintest.Call("search_notes", map[string]any{"a": 2}),
		braintest.Call("search_notes", map[string]any{"a": 3}), braintest.Call("search_notes", map[string]any{"a": 4}), braintest.Say("好。"))
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &longResult{}, TextOnly: true}, brain.Options{}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	textTurn(t, session, "查一下", "主人")
	total, results := 0, 0
	requests := model.Requests()
	for _, message := range requests[len(requests)-1].Messages {
		if message.Role == brain.RoleTool {
			total += utf8.RuneCountInString(message.Text)
			results++
		}
	}
	if results != 4 || total > 61_000 || total < 59_000 {
		t.Errorf("%d 次结果一共交了 %d 字，应不超过 6 万出头", results, total)
	}
}

type longResult struct{ fakeToolbox }

func (*longResult) Call(context.Context, brain.ToolCall) (string, error) {
	return strings.Repeat("长", 50_000), nil
}
