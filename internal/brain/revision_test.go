package brain_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/speech"
)

// typedChat 是 App 里的一条打字对话：真的对话库（文件），每说一句开一个打字会话，和 internal/chat 一样。
type typedChat struct {
	t        *testing.T
	path     string
	store    *conversationstore.SQLiteStore
	book     *brain.ConversationBook
	model    *braintest.Model
	tools    *typedTools
	activity *activityRecorder
	opts     brain.Options
	thread   string
	// adjust 改会话的部件（例如加上难题那一档）；可以为 nil
	adjust func(*brain.Components)
}

// typedTools：look 只读、带回别人写的内容；save 会改东西；risky 每次都要先问主人。
type typedTools struct{ fakeToolbox }

func (*typedTools) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{
		{Name: "look", Parameters: json.RawMessage(`{}`), ReadOnly: true, Outside: brain.OutsideAlways},
		{Name: "save", Parameters: json.RawMessage(`{}`)},
		{Name: "risky", Parameters: json.RawMessage(`{}`), RequiresConfirmation: true},
	}
}

// pricedModel 每次请求花 0.001 美元（真的记账在 spending，那里另有测试）。
type pricedModel struct{ *braintest.Model }

func (m pricedModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	brain.SpendOnTurn(ctx, money.Amount{Micros: 1000, Currency: money.USD})
	return m.Model.StreamReply(ctx, request)
}

func newTypedChat(t *testing.T, opts brain.Options, replies ...braintest.Reply) *typedChat {
	t.Helper()
	c := &typedChat{t: t, path: filepath.Join(t.TempDir(), "conversations.db"), model: braintest.NewModel(t, replies...), tools: &typedTools{},
		activity: &activityRecorder{}, opts: opts, thread: "t1"}
	c.open()
	return c
}

// open 打开（重启以后重新打开）对话库和对话簿。
func (c *typedChat) open() {
	c.t.Helper()
	store, err := conversationstore.OpenSQLite(c.t.Context(), c.path)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = store.Close() })
	c.store, c.book = store, brain.NewConversationBook(store, c.opts, quiet)
	if err := c.book.KeepConfirmationsIn(store); err != nil {
		c.t.Fatal(err)
	}
}

func (c *typedChat) session() *brain.Session {
	parts := brain.Components{Front: withTestSteps(brain.Agent{Model: pricedModel{c.model}}), Conversations: c.book, Thread: c.thread,
		TextOnly: true, Tools: c.tools, Activity: c.activity,
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }}
	if c.adjust != nil {
		c.adjust(&parts)
	}
	session := brain.NewSession(parts, c.opts, quiet)
	c.t.Cleanup(func() { _ = session.Close() })
	return session
}

// finish 收事件直到这一轮结束，返回文字和结束的事件。
func finish(t *testing.T, session *brain.Session) (string, realtimeproto.ResponseDone) {
	t.Helper()
	events := braintest.CollectUntilDone(t, session)
	return braintest.Transcript(events), braintest.Done(t, events)
}

func (c *typedChat) say(text string) {
	c.t.Helper()
	session := c.session()
	if err := session.SubmitText(brain.TextInput{Text: text, Person: "主人", Language: "zh"}); err != nil {
		c.t.Fatal(err)
	}
	finish(c.t, session)
	_ = session.Close()
}

func (c *typedChat) begin(kind brain.RevisionKind, seq int) (*brain.Session, error) {
	session := c.session()
	return session, session.SubmitText(brain.TextInput{Person: "主人", Language: "zh", Revision: &brain.RevisionRequest{Kind: kind, Seq: seq}})
}

// revise 换一轮，返回文字、结束的事件和给 App 的结果。
func (c *typedChat) revise(kind brain.RevisionKind, seq int) (string, realtimeproto.ResponseDone, brain.RevisionOutcome) {
	c.t.Helper()
	session, err := c.begin(kind, seq)
	if err != nil {
		c.t.Fatal(err)
	}
	text, done := finish(c.t, session)
	_ = session.Close()
	return text, done, c.outcome()
}

func (c *typedChat) outcome() brain.RevisionOutcome {
	c.activity.mu.Lock()
	defer c.activity.mu.Unlock()
	return c.activity.revisions[len(c.activity.revisions)-1]
}

func (c *typedChat) turns() []conversationstore.RecordedTurn {
	c.t.Helper()
	turns, err := c.store.ThreadTurns(c.t.Context(), "主人", c.thread, 0, 100)
	if err != nil {
		c.t.Fatal(err)
	}
	return turns
}

func (c *typedChat) versions(seq int64) []conversationstore.TurnVersion {
	c.t.Helper()
	versions, _, err := c.store.TurnVersions(c.t.Context(), "主人", c.thread, seq)
	if err != nil {
		c.t.Fatal(err)
	}
	return versions
}

// everything 是库里的这条对话：带给模型的、完整的记录、旧版本。用来核对「一个字都没动」。
func (c *typedChat) everything() string {
	c.t.Helper()
	record, _, err := c.store.LoadConversation("主人", c.thread)
	if err != nil {
		c.t.Fatal(err)
	}
	record.UpdatedAt, record.ToolCallCount, record.ActionCount = time.Time{}, 0, 0 // 用过的调用编号不回收
	turns := c.turns()
	all := []any{record, turns}
	for _, turn := range turns {
		all = append(all, c.versions(turn.Seq))
	}
	data, _ := json.Marshal(all)
	return string(data)
}

func lastText(messages []brain.ChatMessage) string { return messages[len(messages)-1].Text }

func blockOf(err error) brain.RevisionBlock {
	var blocked *brain.RevisionError
	if errors.As(err, &blocked) {
		return blocked.Block
	}
	return ""
}

// 重新回答：同一轮换成新的，编号、说话的时间不变；旧的存成旧版本（文字、工具、时间、花费），不带给模型、搜不到；
// 新的那次看过别人写的内容照样记；之前的历史照带，被换掉的回答不带。
func TestRegenerateReplacesTheLastAnswer(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Say("一。"), braintest.Call("look", nil), braintest.Say("旧的回答：苹果。"),
		braintest.Call("look", nil), braintest.Say("新的回答：橘子。"), braintest.Say("三。"))
	c.say("第一句")
	c.say("第二句")
	before := c.turns()[1]
	if _, err := c.store.SaveTurnVector(t.Context(), "主人", 2, "m", "旧", []float32{1}); err != nil {
		t.Fatal(err)
	}
	merged, err := c.store.TurnsToMerge(t.Context(), "主人", 0, 10)
	if err != nil || len(merged) != 2 {
		t.Fatal(merged, err)
	}
	if err := c.store.ReplaceGenerated(t.Context(), "主人", nil, merged, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	text, done, outcome := c.revise(brain.Regenerate, 2)
	if text != "新的回答：橘子。" || done.Status != realtimeproto.StatusCompleted || outcome != (brain.RevisionOutcome{Changed: true}) {
		t.Fatalf("%q %+v %+v", text, done, outcome)
	}
	asked := c.model.Requests()[3] // 重新回答的第一次请求
	if texts := userTexts(asked); !slices.Equal(texts, []string{"第一句", "第二句"}) {
		t.Errorf("用当时那句话和当时之前的历史：%v", texts)
	}
	data, _ := json.Marshal(asked.Messages)
	if strings.Contains(string(data), "苹果") || !strings.Contains(string(data), "重新回答") {
		t.Errorf("换掉的回答不带给模型，要写明是重新回答：%s", data)
	}
	turns := c.turns()
	if len(turns) != 2 || turns[1].Seq != 2 || !turns[1].At.Equal(before.At) || lastText(turns[1].Messages) != "新的回答：橘子。" ||
		turns[1].AnsweredAt.IsZero() || turns[1].Versions != 1 {
		t.Fatalf("还是同一轮：%+v", turns)
	}
	versions := c.versions(2)
	if len(versions) != 1 || versions[0].Version != 1 || lastText(versions[0].Messages) != "旧的回答：苹果。" || len(versions[0].Messages) != 4 ||
		versions[0].Ending != brain.EndingCompleted || !versions[0].At.Truncate(time.Second).Equal(before.At) || versions[0].Cost == nil || versions[0].Cost.Micros != 2000 {
		t.Errorf("旧版本：%+v", versions)
	}
	record, _, _ := c.store.LoadConversation("主人", "t1")
	if !record.History[1].SawOutsideContent() || record.History[1].Cost == nil || record.History[1].Cost.Micros != 2000 || record.TurnCount != 2 {
		t.Errorf("新的那次看过别人写的内容、花了多少都要记：%+v", record.History[1])
	}
	for word, want := range map[string]int{"苹果": 0, "橘子": 1} {
		if found, _ := c.store.SearchTurns(t.Context(), "主人", word, 10); len(found) != want {
			t.Errorf("搜「%s」：%d 轮，应 %d", word, len(found), want)
		}
	}
	if vectors, _ := c.store.TurnVectors(t.Context(), "m"); len(vectors) != 0 {
		t.Errorf("旧的向量要重算：%v", vectors)
	}
	remerged := func() []conversationstore.FoundTurn {
		t.Helper()
		pool, _ := c.store.BackstoryOf(t.Context(), "主人")
		again, err := c.store.TurnsToMerge(t.Context(), "主人", pool.MergedSeq, 10)
		if err != nil || pool.MergedSeq != 2 {
			t.Fatal(pool, err)
		}
		return again
	}
	if again := remerged(); len(again) != 1 || again[0].Seq != 2 || lastText(again[0].Messages) != "新的回答：橘子。" {
		t.Errorf("已经并进背景记录的，只把这一轮照新的再并：%+v", again)
	}
	if err := c.store.ReplaceGenerated(t.Context(), "主人", nil, merged, nil, time.Now()); err != nil { // 换之前读的那几轮，这时才写回
		t.Fatal(err)
	}
	again := remerged()
	if len(again) != 1 || again[0].Seq != 2 {
		t.Fatalf("并进去的是换掉的那份，不算并过：%+v", again)
	}
	if err := c.store.ReplaceGenerated(t.Context(), "主人", nil, again, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if again := remerged(); len(again) != 0 {
		t.Errorf("照新的并过了，不再并：%+v", again)
	}
	c.say("第三句")
	if texts := userTexts(c.model.LastRequest()); !slices.Equal(texts, []string{"第一句", "第二句", "第三句"}) {
		t.Errorf("接着聊：%v", texts)
	}
	if data, _ := json.Marshal(c.model.LastRequest().Messages); strings.Contains(string(data), "苹果") || !strings.Contains(string(data), "橘子") {
		t.Errorf("以后带的是新的回答：%s", data)
	}
}

// 没答成（出错、额度到了、连不上、没说话、停下、存不进库）：原来的回答一个字都不动，内存里、库里都是；还能再试。
func TestRegenerateKeepsTheOldAnswerWhenItFails(t *testing.T) {
	cases := map[string]struct {
		replies []braintest.Reply
		stop    bool // 说到一半停下
		lock    bool // 写库失败
		status  realtimeproto.ResponseStatus
		block   brain.RevisionBlock
		said    bool // 有要告诉主人的话
	}{
		"说到一半出错":   {replies: []braintest.Reply{{Chunks: []string{"说了一半"}, Err: errors.New("断了")}}, status: realtimeproto.StatusFailed},
		"查过东西以后出错": {replies: []braintest.Reply{braintest.Call("look", nil), {Err: errors.New("断了")}}, status: realtimeproto.StatusFailed},
		"连不上":      {replies: []braintest.Reply{{Err: brain.ErrModelUnavailable}}, status: realtimeproto.StatusFailed, said: true},
		"没说话":      {replies: []braintest.Reply{{}}, status: realtimeproto.StatusFailed, said: true},
		"停下":       {replies: []braintest.Reply{{Chunks: []string{"新的说了一半"}, Hang: true}}, stop: true, status: realtimeproto.StatusCancelled},
		"存不进库":     {replies: []braintest.Reply{braintest.Say("新的。")}, lock: true, status: realtimeproto.StatusFailed, block: brain.BlockNotSaved},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			c := newTypedChat(t, brain.Options{}, append([]braintest.Reply{braintest.Say("原来的回答。")}, test.replies...)...)
			c.say("第一句")
			before := c.everything()
			if test.lock { // 旧版本存不进去：整个事务撤回
				c.refuseVersions(true)
			}
			session, err := c.begin(brain.Regenerate, 1)
			if err != nil {
				t.Fatal(err)
			}
			if test.stop {
				for {
					if delta, ok := braintest.Next(t, session).(realtimeproto.ResponseOutputAudioTranscriptDelta); ok && delta.Delta != "" {
						break
					}
				}
				if err := session.Send(t.Context(), realtimeproto.ResponseCancel{}); err != nil {
					t.Fatal(err)
				}
			}
			_, done := finish(t, session)
			_ = session.Close()
			outcome := c.outcome()
			if done.Status != test.status || outcome.Changed || outcome.Block != test.block || (outcome.Said != "") != test.said {
				t.Errorf("%+v %+v", done, outcome)
			}
			if test.lock {
				c.refuseVersions(false)
			}
			if after := c.everything(); after != before {
				t.Errorf("库里变了：\n%s\n%s", before, after)
			}
			c.model.Then(braintest.Say("这回好了。"))
			if text, _, outcome := c.revise(brain.Regenerate, 1); text != "这回好了。" || !outcome.Changed {
				t.Errorf("还能再试：%q %+v", text, outcome)
			}
			if versions := c.versions(1); len(versions) != 1 || lastText(versions[0].Messages) != "原来的回答。" {
				t.Errorf("换掉的是原来的那份，没答成的不留：%+v", versions)
			}
		})
	}
}

// refuseVersions 让存旧版本失败（故意弄坏写库），或者恢复。
func (c *typedChat) refuseVersions(refuse bool) {
	c.t.Helper()
	statement := `CREATE TRIGGER refuse_versions BEFORE INSERT ON turn_versions BEGIN SELECT RAISE(ABORT, '写不进'); END`
	if !refuse {
		statement = `DROP TRIGGER refuse_versions`
	}
	execOn(c.t, c.path, statement)
}

// 新的那次已经改了东西才没答成（停下、出错）：做过的事要留在历史里，换上它；原来的在旧版本里。之后不能再重新回答。
func TestRegenerateThatActedReplacesEvenWhenItFails(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Say("原来的。"), braintest.Call("save", nil), braintest.Reply{Err: errors.New("断了")})
	c.say("记一下")
	_, done, outcome := c.revise(brain.Regenerate, 1)
	turns := c.turns()
	if done.Status != realtimeproto.StatusFailed || !outcome.Changed || len(turns) != 1 || turns[0].Ending != brain.EndingFailed || !turns[0].Messages[2].Changed {
		t.Fatalf("%+v %+v %+v", done, outcome, turns)
	}
	if versions := c.versions(1); len(versions) != 1 || lastText(versions[0].Messages) != "原来的。" {
		t.Errorf("原来的在旧版本里：%+v", versions)
	}
	if _, err := c.begin(brain.Regenerate, 1); blockOf(err) != brain.BlockActed {
		t.Errorf("办过事了：%v", err)
	}
}

// 重新回答的中途服务端被强制结束：什么都没做的，原来的还在；已经改了东西的，重启以后换上它，原来的在旧版本里。
func TestRegenerateSurvivesAKill(t *testing.T) {
	for name, acted := range map[string]bool{"只查过东西": false, "改了东西": true} {
		t.Run(name, func(t *testing.T) {
			tool := "look"
			if acted {
				tool = "save"
			}
			c := newTypedChat(t, brain.Options{}, braintest.Say("原来的。"), braintest.Call(tool, nil), braintest.Reply{Hang: true})
			c.say("第一句")
			before := c.everything()
			if _, err := c.begin(brain.Regenerate, 1); err != nil {
				t.Fatal(err)
			}
			for len(c.model.Requests()) < 3 { // 工具做完、又去问模型了
				time.Sleep(time.Millisecond)
			}
			killed := copyDatabase(t, c.path) // 这一刻的库就是强制结束以后剩下的
			c.path = killed
			c.model = braintest.NewModel(t, braintest.Say("好。"))
			c.open()
			if !acted && c.everything() != before {
				t.Errorf("什么都没做：库里应一个字都没动")
			}
			c.say("第二句")
			turns := c.turns()
			if len(turns) != 2 || turns[0].Seq != 1 || turns[1].Seq != 2 {
				t.Fatalf("还是两轮：%+v", turns)
			}
			versions := c.versions(1)
			switch {
			case !acted && (lastText(turns[0].Messages) != "原来的。" || len(versions) != 0):
				t.Errorf("原来的还在：%+v %+v", turns[0], versions)
			case acted && (!turns[0].Messages[2].Changed || turns[0].Ending != brain.EndingFailed || len(versions) != 1 || lastText(versions[0].Messages) != "原来的。"):
				t.Errorf("换上做过事的那份，原来的在旧版本里：%+v %+v", turns[0], versions)
			}
		})
	}
}

// 只动最后一轮、没办过事、没有等着确认的、不是正在答的。
func TestRevisionBlocks(t *testing.T) {
	tool := func(message brain.ChatMessage) []brain.ChatMessage {
		message.Role = brain.RoleTool
		return []brain.ChatMessage{{Role: brain.RoleUser, Text: "话"}, message, {Role: brain.RoleAssistant, Text: "答"}}
	}
	card := brain.Card{Kind: brain.CardConfirmation, ActionID: "act_1"}
	completed, cut := brain.EndingCompleted, brain.EndingIncomplete
	tail := []brain.ChatMessage{{Role: brain.RoleUser, Text: "话"}, {Role: brain.RoleAssistant, Text: "答说明", SystemTail: len("说明")}}
	for name, test := range map[string]struct {
		kind     brain.RevisionKind
		thread   string
		turn     brain.ConversationTurn
		awaiting bool
		want     brain.RevisionBlock
	}{
		"平常的":          {turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{ToolName: "look"}), Ending: completed}},
		"家里说的":         {thread: brain.VoiceThread, turn: brain.ConversationTurn{Via: brain.ViaTerminal, Ending: completed}, want: brain.BlockSpoken},
		"语音那条里不知道从哪来的": {thread: brain.VoiceThread, turn: brain.ConversationTurn{}, want: brain.BlockSpoken},
		"语音那条里打的":      {thread: brain.VoiceThread, turn: brain.ConversationTurn{Via: brain.ViaApp, Ending: completed}},
		"改过东西":         {turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{Changed: true}), Ending: completed}, want: brain.BlockActed},
		"派了调查":         {turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{Card: &brain.Card{Kind: brain.CardResearch}}), Ending: completed}, want: brain.BlockActed},
		"点了确认卡片":       {turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{ToolName: "confirm_action"}), Ending: completed}, want: brain.BlockActed},
		"等着确认":         {turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{Card: &card}), Ending: completed}, awaiting: true, want: brain.BlockAwaiting},
		"确认过期了":        {turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{Card: &card}), Ending: completed}},
		"以前的，用过工具":     {turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{ToolName: "look"})}, want: brain.BlockUnknown},
		"以前的，没用工具":     {turn: brain.ConversationTurn{Messages: tail}},
		"接着写：说完了的":     {kind: brain.ContinueAnswer, turn: brain.ConversationTurn{Messages: tail, Ending: completed}, want: brain.BlockNotCutOff},
		"接着写：断开的":      {kind: brain.ContinueAnswer, turn: brain.ConversationTurn{Messages: tail, Ending: cut}},
		"接着写：不知道断在哪":   {kind: brain.ContinueAnswer, turn: brain.ConversationTurn{Messages: tool(brain.ChatMessage{}), Ending: cut}, want: brain.BlockUnknown},
		"接着写：接太多次":     {kind: brain.ContinueAnswer, turn: brain.ConversationTurn{Messages: tail, Ending: cut, Continued: brain.MaxContinuations}, want: brain.BlockTooManyMore},
	} {
		kind, thread := test.kind, "t1"
		if kind == "" {
			kind = brain.Regenerate
		}
		if strings.Contains(name, "语音那条") || name == "家里说的" {
			thread = test.thread
		}
		if got := brain.RevisionBlockOf(kind, thread, test.turn, func(string) bool { return test.awaiting }); got != test.want {
			t.Errorf("%s：%q，应 %q", name, got, test.want)
		}
	}
	c := newTypedChat(t, brain.Options{}, braintest.Say("一。"), braintest.Say("二。"), braintest.Reply{Chunks: []string{"三"}, Hang: true})
	if _, err := c.begin(brain.Regenerate, 1); blockOf(err) != brain.BlockOutOfReach {
		t.Errorf("一轮都没有：%v", err)
	}
	c.say("第一句")
	c.say("第二句")
	if _, err := c.begin(brain.Regenerate, 1); blockOf(err) != brain.BlockNotLast {
		t.Errorf("不是最后一轮：%v", err)
	}
	if _, err := c.begin(brain.Regenerate, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.begin(brain.Regenerate, 2); blockOf(err) != brain.BlockAnswering { // 另一台设备同时点
		t.Errorf("正在重新回答：%v", err)
	}
}

// 语音那条对话里打的一句在重新回答，这时家里又说了一句（不挡着家里）：先完成的算数，重新回答的不换上，原来的还在。
func TestSpeakingAtHomeWinsOverRegenerate(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Say("原来的。"), braintest.Reply{Chunks: []string{"新", "的", "。"}, Delay: 150 * time.Millisecond})
	c.thread = brain.VoiceThread
	c.say("打的一句")
	session, err := c.begin(brain.Regenerate, 1)
	if err != nil {
		t.Fatal(err)
	}
	home := braintest.NewModel(t, braintest.Say("家里的回答。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: home}, Synthesizer: fakeSynthesizer{}, Conversations: c.book,
		Residents: brain.Residents{}}, c.opts)
	spoken := braintest.Utterance{Text: "家里说的一句", Speaker: "主人", SpeakerChecked: true}
	if text := braintest.Transcript(braintest.Ask(t, k.session, k.stream, spoken)); text != "家里的回答。" {
		t.Fatalf("家里照样答：%q", text)
	}
	_, done := finish(t, session)
	if outcome := c.outcome(); done.Status != realtimeproto.StatusFailed || outcome.Changed || outcome.Block != brain.BlockNotLast {
		t.Errorf("%+v %+v", done, outcome)
	}
	turns := c.turns()
	if len(turns) != 2 || lastText(turns[0].Messages) != "原来的。" || lastText(turns[1].Messages) != "家里的回答。" || len(c.versions(1)) != 0 {
		t.Errorf("原来的还在，家里的接在后面：%+v", turns)
	}
	if _, err := c.begin(brain.Regenerate, 2); blockOf(err) != brain.BlockSpoken {
		t.Errorf("家里说的不能重新回答：%v", err)
	}
}

// 新的那次已经办了事却没换上（旧版本存不进去、整个库都写不进去）：办过的事另记成单独的一轮，原来的还在；告诉主人不用再点，
// 再点也不会再办一遍。库写不进去的留在内存里，下次保存时补上。
func TestActedRegenerateNotSavedIsKeptApart(t *testing.T) {
	for name, table := range map[string]string{"旧版本存不进去": "turn_versions", "整个写不进去": "conversations"} {
		t.Run(name, func(t *testing.T) {
			c := newTypedChat(t, brain.Options{}, braintest.Say("原来的。"), braintest.Call("save", nil), braintest.Say("记好了。"), braintest.Say("嗯。"))
			c.say("记一下")
			broken := table != "turn_versions"
			if broken {
				execOn(t, c.path, `CREATE TRIGGER broken BEFORE UPDATE ON conversations BEGIN SELECT RAISE(ABORT, '写不进'); END`)
			} else {
				c.refuseVersions(true)
			}
			_, done, outcome := c.revise(brain.Regenerate, 1)
			if done.Status != realtimeproto.StatusFailed || outcome.Changed || outcome.Block != brain.BlockActedApart {
				t.Errorf("%+v %+v", done, outcome)
			}
			if _, err := c.begin(brain.Regenerate, 1); blockOf(err) != brain.BlockNotLast {
				t.Errorf("不能再办一遍：%v", err)
			}
			if broken {
				if turns := c.turns(); len(turns) != 1 {
					t.Fatalf("对照：库写不进去，%+v", turns)
				}
				execOn(t, c.path, `DROP TRIGGER broken`)
			} else {
				c.refuseVersions(false)
			}
			c.say("第二句")
			turns := c.turns()
			if len(turns) != 3 || lastText(turns[0].Messages) != "原来的。" || !turns[1].Messages[2].Changed || lastText(turns[1].Messages) != "记好了。" ||
				turns[1].Messages[0].Text != "记一下" || turns[1].Via != brain.ViaApp || !turns[1].At.After(turns[0].At.Add(-time.Second)) || len(c.versions(1)) != 0 {
				t.Fatalf("原来的、办过事的、之后的各一轮：%+v", turns)
			}
			if data, _ := json.Marshal(c.model.LastRequest().Messages); !strings.Contains(string(data), "记好了。") || !strings.Contains(string(data), `"save"`) {
				t.Errorf("模型知道自己办过：%s", data)
			}
		})
	}
}

// 语音那条里打的一句在重新回答、已经办了事，这时家里又说了一句：换不上，办过的事接在家里那轮后面。
func TestActedRegenerateLosesToHomeIsKeptApart(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Say("原来的。"), braintest.Call("save", nil),
		braintest.Reply{Chunks: []string{"记", "好", "了。"}, Delay: 150 * time.Millisecond})
	c.thread = brain.VoiceThread
	c.say("打的一句")
	session, err := c.begin(brain.Regenerate, 1)
	if err != nil {
		t.Fatal(err)
	}
	for len(c.model.Requests()) < 3 { // 办完了，正在说
		time.Sleep(time.Millisecond)
	}
	home := braintest.NewModel(t, braintest.Say("家里的回答。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: home}, Synthesizer: fakeSynthesizer{}, Conversations: c.book,
		Residents: brain.Residents{}}, c.opts)
	braintest.Ask(t, k.session, k.stream, braintest.Utterance{Text: "家里说的一句", Speaker: "主人", SpeakerChecked: true})
	_, done := finish(t, session)
	if outcome := c.outcome(); done.Status != realtimeproto.StatusFailed || outcome.Changed || outcome.Block != brain.BlockActedApart {
		t.Errorf("%+v %+v", done, outcome)
	}
	var texts []string
	for _, turn := range c.turns() {
		texts = append(texts, lastText(turn.Messages))
	}
	if !slices.Equal(texts, []string{"原来的。", "家里的回答。", "记好了。"}) || !c.turns()[2].Messages[2].Changed {
		t.Errorf("%v", texts)
	}
}

// 新的那次提出了要确认的操作，却没换上：没办事的作废（卡片哪里都没有，不能还等着）；办了事、另记成一轮的，卡片在那一轮里，照样等着。
func TestProposalOfAnUnsavedRegenerate(t *testing.T) {
	for name, acted := range map[string]bool{"只提出了确认": false, "还办了别的事": true} {
		t.Run(name, func(t *testing.T) {
			replies := []braintest.Reply{braintest.Say("原来的。")}
			if acted {
				replies = append(replies, braintest.Call("save", nil))
			}
			c := newTypedChat(t, brain.Options{}, append(replies, braintest.Call("risky", nil), braintest.Say("请点确认。"))...)
			c.say("删一下")
			c.refuseVersions(true)
			_, _, outcome := c.revise(brain.Regenerate, 1)
			open, err := c.store.AllOpenConfirmations("主人", time.Now())
			if err != nil || outcome.Changed {
				t.Fatal(outcome, err)
			}
			var cards []string
			for _, turn := range c.turns() {
				for _, message := range turn.Messages {
					if message.Card != nil && message.Card.Kind == brain.CardConfirmation {
						cards = append(cards, message.Card.ActionID)
					}
				}
			}
			if want := map[bool]int{false: 0, true: 1}[acted]; len(open) != want || len(cards) != want || (acted && open[0].ActionID != cards[0]) {
				t.Errorf("还等着 %d 件，卡片 %v", len(open), cards)
			}
		})
	}
}

// 旧版本最多留 MaxAnswerVersions 份，编号不重来。
func TestVersionsAreCapped(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Say("0"))
	c.say("第一句")
	for range brain.MaxAnswerVersions + 2 {
		c.model.Then(braintest.Say("又一份"))
		c.revise(brain.Regenerate, 1)
	}
	versions := c.versions(1)
	if len(versions) != brain.MaxAnswerVersions || versions[0].Version != 3 || versions[len(versions)-1].Version != brain.MaxAnswerVersions+2 {
		t.Errorf("留了 %d 份，从第 %d 份起", len(versions), versions[0].Version)
	}
	if _, err := c.store.ErasePerson(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	if left := c.versions(1); len(left) != 0 {
		t.Errorf("彻底删账号时一起删：%v", left)
	}
}

// 退回旧版以后彻底删账号：旧版不认识旧版本这张表，删完整记录的行时跟着删掉。
func TestVersionsGoWithTheTranscript(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Say("旧的"), braintest.Say("新的"))
	c.say("第一句")
	c.revise(brain.Regenerate, 1)
	if len(c.versions(1)) != 1 {
		t.Fatal("对照：换过一次")
	}
	execOn(t, c.path, `DELETE FROM transcript WHERE person = '主人'`)
	db, err := sql.Open("sqlite", "file:"+c.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM turn_versions`).Scan(&left); err != nil || left != 0 {
		t.Errorf("还剩 %d 份 %v", left, err)
	}
}

func cutReply(text string) braintest.Reply {
	return braintest.Reply{Chunks: []string{text}, Truncated: true}
}

const cutNote = "（回答到了输出上限，后面的没有说出来）"

// 接着写：接在同一轮的同一条回答后面，历史、搜索、花费都算同一轮；不调用工具；再到上限可以再接；停下、出错时写出来的留着，还能再接；
// 一个字都没写出来就和原来一样。
func TestContinueAnswer(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, cutReply("第一段"), cutReply("\n第二段"), braintest.Reply{Chunks: []string{"\n第三段"}, Err: errors.New("断了")},
		braintest.Reply{Err: errors.New("断了")}, braintest.Say("\n第四段。"), braintest.Say("好。"))
	c.say("写长一点")
	if text := lastText(c.turns()[0].Messages); text != "第一段"+cutNote {
		t.Fatalf("到了上限：%q", text)
	}
	steps := []struct {
		text    string
		ending  brain.TurnEnding
		changed bool
		micros  int64
	}{{"第一段\n第二段" + cutNote, brain.EndingIncomplete, true, 2000}, {"第一段\n第二段\n第三段" + cutNote, brain.EndingIncomplete, true, 3000},
		{"第一段\n第二段\n第三段" + cutNote, brain.EndingIncomplete, false, 3000}, {"第一段\n第二段\n第三段\n第四段。", brain.EndingCompleted, true, 4000}}
	for i, step := range steps {
		_, _, outcome := c.revise(brain.ContinueAnswer, 1)
		turns := c.turns()
		record, _, _ := c.store.LoadConversation("主人", "t1")
		if len(turns) != 1 || lastText(turns[0].Messages) != step.text || turns[0].Ending != step.ending || outcome.Changed != step.changed ||
			!reflect.DeepEqual(record.History[0].Messages, turns[0].Messages) || record.History[0].Cost.Micros != step.micros {
			t.Fatalf("第 %d 次：%+v %+v %+v", i+1, turns, outcome, record.History)
		}
	}
	asked := c.model.Requests()[1]
	if last := asked.Messages[len(asked.Messages)-2]; !asked.ForbidToolCalls || len(asked.Tools) == 0 || last.Role != brain.RoleAssistant || last.Text != "第一段" {
		t.Errorf("从断开的地方接（不带系统补的那句）、工具定义照给但不许调用：%+v", asked)
	}
	if len(c.versions(1)) != 0 || c.turns()[0].Continued != 3 {
		t.Errorf("接着写不留旧版本；写出来的才算一次：%+v", c.turns()[0])
	}
	if _, err := c.begin(brain.ContinueAnswer, 1); blockOf(err) != brain.BlockNotCutOff {
		t.Errorf("写完了：%v", err)
	}
	if found, _ := c.store.SearchTurns(t.Context(), "主人", "第四段", 5); len(found) != 1 {
		t.Errorf("接上的搜得到：%v", found)
	}
	c.say("谢谢")
}

// 接着写的时候，带着工具结果的请求被拒收、去掉以后才收：这一轮记着不再带工具结果，下一句不用先被拒一次。
func TestContinueKeepsWithheldResults(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Call("look", nil), cutReply("写到一半"),
		braintest.Reply{Err: brain.ErrRequestRejected}, braintest.Say("写完了。"))
	c.say("第一句")
	if _, done, outcome := c.revise(brain.ContinueAnswer, 1); done.Status != realtimeproto.StatusCompleted || !outcome.Changed {
		t.Fatalf("%+v %+v", done, outcome)
	}
	record, _, _ := c.store.LoadConversation("主人", c.thread)
	if turn := record.History[0]; !turn.ResultsWithheld || lastText(turn.Messages) != "写到一半写完了。" {
		t.Errorf("%+v", turn)
	}
}

// 接着写有次数上限。
func TestContinueLimit(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, cutReply("0"))
	c.say("写长一点")
	for range brain.MaxContinuations {
		c.model.Then(cutReply("又一段"))
		if _, _, outcome := c.revise(brain.ContinueAnswer, 1); !outcome.Changed {
			t.Fatal("还没到上限")
		}
	}
	if _, err := c.begin(brain.ContinueAnswer, 1); blockOf(err) != brain.BlockTooManyMore {
		t.Errorf("接太多次了：%v", err)
	}
	c.model.Then(braintest.Say("短的。"))
	if _, _, outcome := c.revise(brain.Regenerate, 1); !outcome.Changed || c.turns()[0].Continued != 0 {
		t.Errorf("还可以重新回答，次数从头算：%+v", c.turns()[0])
	}
}
