package brain_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
)

var (
	pageA = brain.Source{Kind: brain.SourceWeb, URL: "https://a.example/1", Title: "甲"}
	pageB = brain.Source{Kind: brain.SourceWeb, URL: "https://b.example/2", Title: "乙"}
)

// citing 是模型说一句、第二个片段引用了 sources。
func citing(first, second string, sources ...brain.Source) braintest.Reply {
	return braintest.Reply{Chunks: []string{first, second}, Cited: map[int][]brain.Source{1: sources}}
}

// citedTexts 是一轮里各处引用的文字。
func citedTexts(messages []brain.ChatMessage) []string {
	var texts []string
	for _, message := range messages {
		if message.Citations == nil {
			continue
		}
		for _, passage := range message.Citations.Passages {
			texts = append(texts, message.Text[passage.Start:passage.End])
		}
	}
	return texts
}

// 打字的一轮：调用工具前说的、最后的回答里引用了的都存进那一轮，重启后还在；App 收到合成的一张清单；不带给模型。
func TestCitedSourcesAreKeptWithTheTurn(t *testing.T) {
	look := citing("我查一下。", "先前的资料说 28 度。", pageA)
	look.ToolCalls = braintest.Call("look", nil).ToolCalls
	c := newTypedChat(t, brain.Options{}, look, citing("\n查到了。", "明天 30 度。", pageB, pageA), braintest.Say("不客气。"))
	c.say("天气")
	c.open() // 重启
	turn := c.turns()[0]
	if got := citedTexts(turn.Messages); !reflect.DeepEqual(got, []string{"先前的资料说 28 度。", "明天 30 度。"}) {
		t.Errorf("引用的文字 = %q", got)
	}
	want := []brain.Source{pageA, pageB}
	if sources := brain.CitedSources(turn.Messages); !reflect.DeepEqual(sources, want) {
		t.Errorf("存下的出处 = %+v", sources)
	}
	if !reflect.DeepEqual(c.activity.sources, []brain.TurnSources{{List: want, Cited: true}}) {
		t.Errorf("告诉 App 的 = %+v，应只有一次", c.activity.sources)
	}
	c.say("谢谢")
	if len(c.activity.sources) != 1 {
		t.Error("没引用资料的一轮不该告诉 App 出处")
	}
}

// 重新回答：旧的那份连同它的出处存成旧版本，新的是新的出处。接着写：新写的出处接在后面，原来的还在。
func TestCitedSourcesWithRevisions(t *testing.T) {
	cut := citing("第一段。", "甲说的。", pageA)
	cut.Truncated = true
	c := newTypedChat(t, brain.Options{}, citing("旧的。", "乙说的。", pageB), cut, citing("\n第二段。", "乙也说。", pageB), braintest.Say("好。"))
	c.say("问")
	if _, done, outcome := c.revise(brain.Regenerate, 1); !outcome.Changed || done.Status != realtimeproto.StatusIncomplete {
		t.Fatalf("重新回答：%+v %+v", done, outcome)
	}
	if versions := c.versions(1); len(versions) != 1 || !reflect.DeepEqual(citedTexts(versions[0].Messages), []string{"乙说的。"}) {
		t.Errorf("旧版本的出处：%+v", versions)
	}
	if got := citedTexts(c.turns()[0].Messages); !reflect.DeepEqual(got, []string{"甲说的。"}) {
		t.Errorf("新回答引用的文字 = %q", got)
	}
	if _, _, outcome := c.revise(brain.ContinueAnswer, 1); !outcome.Changed {
		t.Fatalf("接着写：%+v", outcome)
	}
	turn := c.turns()[0]
	if got := citedTexts(turn.Messages); !reflect.DeepEqual(got, []string{"甲说的。", "乙也说。"}) {
		t.Errorf("接着写以后引用的文字 = %q（全文 %q）", got, turn.Messages[len(turn.Messages)-1].Text)
	}
	if last := c.activity.sources[len(c.activity.sources)-1]; !reflect.DeepEqual(last, brain.TurnSources{List: []brain.Source{pageA, pageB}, Cited: true}) {
		t.Errorf("接着写以后告诉 App 的应是整份回答的：%+v", last)
	}
}

// 停下、出错：说出去的那部分的出处留着。带着工具结果被拒收、去掉再问：这一轮没有出处，也不算错。
func TestCitedSourcesWhenTheTurnBreaks(t *testing.T) {
	broken := citing("开头。", "甲说的。", pageA)
	broken.Err = errors.New("断了")
	c := newTypedChat(t, brain.Options{}, broken, braintest.Call("look", nil), braintest.Reply{Err: brain.ErrRequestRejected},
		braintest.Say("没带上结果。"))
	c.say("问")
	if got := citedTexts(c.turns()[0].Messages); !reflect.DeepEqual(got, []string{"甲说的。"}) {
		t.Errorf("出错的一轮：%q（%+v）", got, c.turns()[0].Messages)
	}
	c.say("再问")
	if turn := c.turns()[1]; len(citedTexts(turn.Messages)) != 0 || !strings.Contains(turn.Messages[len(turn.Messages)-1].Text, "没带上结果") {
		t.Errorf("去掉工具结果再问的一轮：%+v", turn.Messages)
	}
}

// 语音：念出来的和没有出处时一样；存下的那一轮在 App 里照样看得到出处，情绪标记不影响位置。
func TestCitationsAreNotSpoken(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "conversations.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: braintest.NewModel(t, citing("[笑]查到了。", "明天 30 度。", pageA))},
		Synthesizer: fakeSynthesizer{}, Conversations: book}, brain.Options{})
	if spoken := k.say("天气"); spoken != "查到了。明天 30 度。" {
		t.Errorf("念出来的 = %q", spoken)
	}
	record, _, err := store.LoadConversation(brain.SharedPerson, brain.VoiceThread)
	if err != nil || len(record.History) != 1 {
		t.Fatalf("%+v %v", record, err)
	}
	last := record.History[0].Messages[len(record.History[0].Messages)-1]
	sources := brain.CitedSources(record.History[0].Messages)
	passages := brain.PassagesOf(last, brain.WithoutEmotionTags(last.Text), sources)
	if len(sources) != 1 || len(passages) != 2 || passages[1].Text != "明天 30 度。" || passages[0].Text != "查到了。" {
		t.Errorf("出处 %+v，分段 %+v", sources, passages)
	}
}

// 前台查到一半交给强模型接手：两边引用到的都记在这一轮里，用一套编号。
func TestCitedSourcesAcrossHandoff(t *testing.T) {
	front := citing("我查过。", "甲说便宜。", pageA)
	front.ToolCalls = askStronger.ToolCalls
	store, err := conversationstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "conversations.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: braintest.NewModel(t, front)}, Synthesizer: fakeSynthesizer{}, Tools: &fakeToolbox{},
		Conversations: brain.NewConversationBook(store, brain.Options{}, quiet),
		Handoff:       brain.Handoff{Agent: strongAgent(braintest.NewModel(t, citing("再想想，", "乙更便宜。", pageB, pageA)), 4), OnCorrection: true}}, brain.Options{})
	k.say("不对")
	record, _, err := store.LoadConversation(brain.SharedPerson, brain.VoiceThread)
	if err != nil {
		t.Fatal(err)
	}
	messages := record.History[0].Messages
	if got := citedTexts(messages); !reflect.DeepEqual(got, []string{"甲说便宜。", "乙更便宜。"}) || !reflect.DeepEqual(brain.CitedSources(messages), []brain.Source{pageA, pageB}) {
		t.Errorf("引用的文字 %q，出处 %+v", got, brain.CitedSources(messages))
	}
}
