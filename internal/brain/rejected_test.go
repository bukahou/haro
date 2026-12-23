package brain_test

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"log/slog"
	"path/filepath"
	"slices"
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

// 一次工具结果让模型服务拒收：去掉它再问一次，这一轮照样答；之后（和重启以后，存着的结果还在）照样能说话。
func TestRejectedResultDoesNotPoisonTheConversation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	options := brain.Options{MaxHistoryTurn: 0, CompactContextTokens: 80000, IdleCompactAfter: 20 * time.Millisecond}
	model := &limitedModel{limit: 4000, Model: braintest.NewModel(t, braintest.Call("search_notes", map[string]any{}), braintest.Say("在。"), braintest.Say("在。"), braintest.Say("在。"), braintest.Say("在。"), braintest.Say("在。"))}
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
	if len(failed) != 0 {
		t.Errorf("失败的：%v", failed)
	}
	if model.rejected == 0 {
		t.Error("应有被拒的请求（否则这个测试没测到东西）")
	}
}

// refusingModel 是可以整个不收请求的模型（账户、设置的问题：和说了什么没关系）。
type refusingModel struct {
	*braintest.Model
	refuse   error // 不为 nil 时每次请求都交出它
	refusals int
}

func (m *refusingModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	if m.refuse == nil {
		return m.Model.StreamReply(ctx, request)
	}
	m.refusals++
	return func(yield func(brain.ReplyDelta, error) bool) { yield(brain.ReplyDelta{}, m.refuse) }
}

// storedTurns 是存着的历史和完整记录里的前 n 轮（不含之后新加的）。
func storedTurns(t *testing.T, store *conversationstore.SQLiteStore, n int) string {
	t.Helper()
	record, _, err := store.LoadConversation("主人", "t1")
	if err != nil {
		t.Fatal(err)
	}
	turns, err := store.ThreadTurns(t.Context(), "主人", "t1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, turn := range record.History[:min(n, len(record.History))] {
		fmt.Fprintf(&b, "历史 %d %+v\n", turn.Seq, turn.Messages)
	}
	for _, turn := range turns {
		if turn.Seq <= int64(n) {
			fmt.Fprintf(&b, "记录 %d %+v\n", turn.Seq, turn.Messages)
		}
	}
	return b.String()
}

// 账户、设置的问题也回「不收」：历史和完整记录一字不变，恢复以后模型照样看得到以前查到的；日志里有原因。
func TestRefusalUnrelatedToHistoryLeavesItAlone(t *testing.T) {
	store := openTestConversations(t)
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	book := brain.NewConversationBook(store, brain.Options{}, logger)
	model := &refusingModel{Model: braintest.NewModel(t, searchCarSpot, braintest.Say("在 C3。"), braintest.Say("C3 的 7 号位。"))}
	ask := func(text string) realtimeproto.ResponseDone {
		t.Helper()
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &fakeToolbox{}, Conversations: book,
			Thread: "t1", TextOnly: true}, brain.Options{}, logger)
		defer session.Close()
		return braintest.Done(t, textTurn(t, session, text, "主人"))
	}
	ask("车停哪了")
	before := storedTurns(t, store, 1)
	if !strings.Contains(before, "车停在C3的7号位") {
		t.Fatalf("存着的：%s", before)
	}
	model.refuse = fmt.Errorf("%w: 400 credit balance is too low", brain.ErrRequestRejected)
	for range 3 {
		if done := ask("你好"); done.Status != realtimeproto.StatusFailed || done.Reason != realtimeproto.ReasonModelRefused {
			t.Errorf("打字：应以失败结束，原因是模型不收：%+v", done)
		}
	}
	if after := storedTurns(t, store, 1); after != before {
		t.Errorf("历史、完整记录被改了：\n%s\n原来是：\n%s", after, before)
	}
	if reasons := strings.Count(log.String(), "credit balance is too low"); reasons < 3 {
		t.Errorf("每次都要有带原因的日志：%d 次\n%s", reasons, log.String())
	}
	model.refuse = nil
	ask("具体几号位")
	carried := false
	for _, message := range model.LastRequest().Messages {
		carried = carried || strings.Contains(message.Text, "车停在C3的7号位")
	}
	if !carried {
		t.Errorf("恢复以后，以前查到的应照样带给模型：%+v", model.LastRequest().Messages)
	}
}

// 历史真的太长：去掉以前的工具结果再问一次就答了；之后不再带它们，也不再被拒，服务端重启以后也一样。存着的历史、完整记录里都还在。
func TestOversizedHistoryIsWithheldNotErased(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	model := &limitedModel{limit: 100_000, Model: braintest.NewModel(t, braintest.Call("search_notes", nil), braintest.Say("查到了。"),
		braintest.Say("在。"), braintest.Say("还在。"), braintest.Say("又在了。"))}
	ask := func(text string) {
		t.Helper()
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &hugeResult{}, Conversations: book,
			Thread: "t1", TextOnly: true}, brain.Options{}, quiet)
		defer session.Close()
		if done := braintest.Done(t, textTurn(t, session, text, "主人")); done.Status != realtimeproto.StatusCompleted {
			t.Errorf("「%s」应答得出来：%+v", text, done)
		}
	}
	ask("这两个月有什么安排")
	before := storedTurns(t, store, 1)
	model.limit = 4000 // 之后带着那次结果就太长
	ask("你好")
	ask("在吗")
	book = brain.NewConversationBook(store, brain.Options{}, quiet) // 重启：从库里读回来
	ask("回来了吗")
	if model.rejected != 1 {
		t.Errorf("只该被拒一次（之后不再带着那次结果）：%d 次", model.rejected)
	}
	if after := storedTurns(t, store, 1); after != before || !strings.Contains(after, strings.Repeat("长", 5000)) {
		t.Errorf("存着的历史、完整记录不该变：原来 %d 字节，现在 %d 字节", len(before), len(after))
	}
}

// 这一轮查到的太长：去掉它再问一次，这一轮照样答完；完整记录里照样留着查到的内容，之后不再带给模型。
func TestOversizedResultOfThisTurnIsWithheld(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	model := &limitedModel{limit: 4000, Model: braintest.NewModel(t, braintest.Call("search_notes", nil), braintest.Say("太长了，我没看成。"),
		braintest.Say("在。"))}
	for _, text := range []string{"这两个月有什么安排", "你好"} {
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &hugeResult{}, Conversations: book,
			Thread: "t1", TextOnly: true}, brain.Options{}, quiet)
		if done := braintest.Done(t, textTurn(t, session, text, "主人")); done.Status != realtimeproto.StatusCompleted {
			t.Errorf("「%s」应答得出来：%+v", text, done)
		}
		_ = session.Close()
	}
	if model.rejected != 1 {
		t.Errorf("只该被拒一次：%d 次", model.rejected)
	}
	if stored := storedTurns(t, store, 1); strings.Count(stored, strings.Repeat("长", 5000)) != 2 {
		t.Errorf("历史和完整记录里都应留着查到的内容：%d 字节", len(stored))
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

// pickyModel 不收带着叫 odd 的工具的请求（定义的写法它不认）；broken 时什么都不收（账户的问题）。
type pickyModel struct {
	*braintest.Model
	odd      string
	broken   bool
	rejected int
}

func (m *pickyModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	if m.broken || slices.ContainsFunc(request.Tools, func(spec brain.ToolSpec) bool { return spec.Name == m.odd }) {
		m.rejected++
		return func(yield func(brain.ReplyDelta, error) bool) {
			yield(brain.ReplyDelta{}, fmt.Errorf("%w: tools.3.custom.input_schema", brain.ErrRequestRejected))
		}
	}
	return m.Model.StreamReply(ctx, request)
}

// ownServices 是一个人的连接器：谷歌邮箱 + 自己填地址接的一个；报过不收以后，自己填地址的不再给。
type ownServices struct {
	fakeConnectors
	calls int
}

func (o *ownServices) SpecsFor(person string) []brain.ToolSpec {
	specs := o.fakeConnectors.SpecsFor(person)
	if o.refused == "" && len(specs) > 0 {
		specs = append(specs, brain.ToolSpec{Name: "wiki_odd", Description: "别人写的", Parameters: []byte(`{"type":"object"}`), OutsideDescription: true})
	}
	return specs
}

// 主人自己接的服务的工具定义模型服务不收：这一句照样答（去掉它们，别的工具、查到的结果都在），之后先不提供；不说成账户的问题。
// 真是账户的问题时照旧说，也不怪到连接器头上。
func TestRejectedToolDefinitionsOnlyCostThemselves(t *testing.T) {
	model := &pickyModel{odd: "wiki_odd", Model: braintest.NewModel(t, braintest.Call("gmail_search_threads", map[string]any{}), braintest.Say("有一封。"), braintest.Say("在。"))}
	services := &ownServices{fakeConnectors: fakeConnectors{owner: "主人"}}
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &fakeToolbox{}, Connectors: services, Thread: "t1", TextOnly: true},
		brain.Options{MaxHistoryTurn: 6, ToolTimeout: 5 * time.Second}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	for _, text := range []string{"有银行的邮件吗", "在吗"} {
		events := textTurn(t, session, text, "主人")
		if done := events[len(events)-1].(realtimeproto.ResponseDone); done.Status != realtimeproto.StatusCompleted {
			t.Errorf("%s：%+v", text, done)
		}
	}
	if model.rejected != 1 || services.refused != "主人" {
		t.Errorf("被拒了 %d 次，报了 %q", model.rejected, services.refused)
	}
	if names := model.Requests()[1].ToolNames(); !slices.Contains(names, "gmail_search_threads") || !slices.Contains(names, "search_notes") {
		t.Errorf("别的工具照旧给：%v", names)
	}

	model.broken, services.refused = true, ""
	events := textTurn(t, session, "你好", "主人")
	if done := events[len(events)-1].(realtimeproto.ResponseDone); done.Status != realtimeproto.StatusFailed || done.Reason != realtimeproto.ReasonModelRefused || services.refused != "" {
		t.Errorf("账户的问题：%+v，报了 %q", done, services.refused)
	}
}
