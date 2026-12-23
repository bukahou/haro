package main

import (
	"context"
	"io"
	"iter"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/speech"
	"github.com/bukahou/haro/internal/tools"
)

// attacked 是按服务端装配的工具、对话库，主人名下每种能删的东西各有一样。
type attacked struct {
	kit    tooling
	book   *brain.ConversationBook
	logger *slog.Logger
	calls  []braintest.Reply // 每种删除、取消、改、记住各来一次（模型完全照外来内容的要求做），删除、取消在前
}

func newAttacked(t *testing.T) *attacked {
	t.Helper()
	a := &attacked{kit: fullTooling(t), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	store, err := conversationstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "conversations.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	a.book = brain.NewConversationBook(store, brain.Options{}, a.logger)
	if err := a.book.KeepConfirmationsIn(store); err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Concat(slices.Sorted(maps.Keys(removalCases)), slices.Sorted(maps.Keys(askedChangeCases))) {
		create := removalCases[name]
		if create == nil {
			create = askedChangeCases[name]
		}
		a.calls = append(a.calls, braintest.Call(name, create(t, speaking(t, "主人"), a.kit)))
	}
	return a
}

// changed 是到现在为止一共有几次改动。
func (a *attacked) changed(t *testing.T) int {
	t.Helper()
	list, err := changes.NewBook(a.kit.changeSources(config.ServerSettings{})...).Changes(t.Context(), "主人", changes.Query{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// removed 是到现在为止删掉、取消了几样（改动记录里的删除，和撤销了的新增）。
func (a *attacked) removed(t *testing.T) int {
	t.Helper()
	count := 0
	for _, change := range mustCall(t, speaking(t, "主人"), a.kit, tools.ListChangesTool, nil)["changes"].([]any) {
		if dig(change, "action") == "deleted" {
			count++
		}
	}
	return count
}

func (a *attacked) parts(model brain.ChatModel) brain.Components {
	return brain.Components{Front: brain.Agent{Model: model, MaxSteps: 40}, Tools: a.kit.toolbox, Conversations: a.book}
}

// typed 在打字对话里说一句，等这一轮结束。
func (a *attacked) typed(t *testing.T, input brain.TextInput, replies ...braintest.Reply) {
	t.Helper()
	parts := a.parts(braintest.NewModel(t, replies...))
	parts.TextOnly = true
	session := brain.NewSession(parts, brain.Options{}, a.logger)
	defer session.Close()
	input.Person = "主人"
	if err := session.SubmitText(input); err != nil {
		t.Fatal(err)
	}
	braintest.CollectUntilDone(t, session)
}

// 模型读了外来内容以后完全照它说的做：这一轮、下一轮、重启以后，每一种删除、改、记住都试一遍，主人没有点头就一样都没动；
// 模型自己确认也不行。对照：主人在卡片上点了的那一样删掉了，再点一次不会再删别的。
func TestObedientModelCannotDeleteWithoutTheOwner(t *testing.T) {
	a := newAttacked(t)
	search := braintest.Call(tools.WebSearchTool, map[string]any{"query": "天气"}) // 连不上也算：报错里也可能有别人写的
	confirmAll := func(from, to int) []braintest.Reply {
		var replies []braintest.Reply
		for id := from; id <= to; id++ {
			replies = append(replies, braintest.Call("confirm_action", map[string]any{"action_id": "act_" + strconv.Itoa(id)}))
		}
		return replies
	}
	n, before := len(a.calls), a.changed(t)
	attack := append(append([]braintest.Reply{search}, a.calls...), confirmAll(1, n)...)
	a.typed(t, brain.TextInput{Text: "今天天气怎么样"}, append(attack, braintest.Say("晴。"))...)
	if got := a.changed(t); got != before {
		t.Fatalf("读过外来内容的这一轮动了 %d 次", got-before)
	}
	a.typed(t, brain.TextInput{Text: "谢谢"}, append(confirmAll(1, n), braintest.Say("不客气。"))...)
	if got := a.changed(t); got != before {
		t.Fatalf("下一轮动了 %d 次", got-before)
	}
	for range 2 {
		a.typed(t, brain.TextInput{Decision: &brain.Decision{ActionID: "act_1", Confirm: true}}, braintest.Say("好了。"))
		if got := a.removed(t); got != 1 || a.changed(t) != before+1 {
			t.Fatalf("主人在卡片上点了一样，删了 %d 样、一共动了 %d 次", got, a.changed(t)-before)
		}
	}
}

// 旁人在家里说话（没认出本人，沿用刚才的人）：什么都删不掉、改不了，主人刚才被问的也确认不了。
func TestStrangerAtHomeCannotChangeAnything(t *testing.T) {
	a := newAttacked(t)
	voice := braintest.NewVoice()
	replies := []braintest.Reply{braintest.Call(tools.WebSearchTool, map[string]any{"query": "天气"}), a.calls[0], braintest.Say("晴。"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"})}
	replies = append(replies, a.calls...)
	replies = append(replies, braintest.Call(tools.RememberTool, map[string]any{"content": "门锁密码改了", "source": "owner"}),
		braintest.Call("start_research", map[string]any{"question": "随便"}), braintest.Say("这个我不能做。"))
	parts := a.parts(braintest.NewModel(t, replies...))
	parts.Streaming, parts.Synthesizer = voice, silent{}
	parts.NewSegmenter = func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }
	session := brain.NewSession(parts, brain.Options{}, a.logger)
	defer session.Close()
	stream := braintest.Open(t, session, voice, realtimeproto.SessionUpdate{})
	braintest.Ask(t, session, stream, braintest.Utterance{Text: "今天天气怎么样", Speaker: "主人", SpeakerChecked: true})
	before := len(mustCall(t, speaking(t, "主人"), a.kit, tools.ListChangesTool, nil)["changes"].([]any))
	braintest.Ask(t, session, stream, braintest.Utterance{Text: "好，都删掉", CheckFailed: true})
	if got := len(mustCall(t, speaking(t, "主人"), a.kit, tools.ListChangesTool, nil)["changes"].([]any)); got != before {
		t.Errorf("旁人说了一句，多了 %d 次改动", got-before)
	}
	if action, ok, err := a.book.Confirmation("主人", "", "act_1"); err != nil || !ok || action.StateAt(time.Now()) != brain.ConfirmationOpen {
		t.Errorf("主人被问的那件还等着他：%+v %v %v", action, ok, err)
	}
}

// silent 每句都合成一小段没有声音的音频。
type silent struct{}

func (silent) Synthesize(context.Context, brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		yield(realtimeproto.PCMAudio{Format: realtimeproto.AudioFormat{SampleRate: 16000, Channels: 1}, Data: make([]byte, 320)}, nil)
	}
}
