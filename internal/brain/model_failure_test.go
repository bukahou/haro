package brain_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// 语音里模型出了错、合成是好的：念一句固定的话说明出了什么事（不经模型），不能一声不出；已经切好的话先念完。
func TestModelFailureIsSpoken(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	failed, refused := phrases.Say("zh", brain.PhraseAnswerFailed, nil), phrases.Say("zh", brain.PhraseModelRefused, nil)
	done := phrases.Say("zh", brain.PhraseNoAnswerDone, nil)
	broken := errors.New("流里来了看不懂的东西")
	for name, c := range map[string]struct {
		replies []braintest.Reply
		want    string
	}{
		"出错":        {[]braintest.Reply{{Err: broken}}, failed},
		"没说为什么停":    {[]braintest.Reply{{NoStop: true}}, failed},
		"不收请求":      {[]braintest.Reply{{Err: brain.ErrRequestRejected}}, refused},
		"账户用不了":     {[]braintest.Reply{{Err: fmt.Errorf("%w: 402", brain.ErrModelRefused)}}, refused},
		"说了一半":      {[]braintest.Reply{{Chunks: []string{"从前有座山。山里有座庙。", "庙里"}, Err: broken}}, "从前有座山。山里有座庙。" + failed},
		"说了一半断了":    {[]braintest.Reply{{Chunks: []string{"从前有座山。", "山里"}, Err: brain.ErrModelUnavailable}}, "从前有座山。" + failed},
		"查完再问时出错":   {[]braintest.Reply{searchCarSpot, {Err: broken}}, done},
		"查完再问时连不上":  {[]braintest.Reply{searchCarSpot, {Err: brain.ErrModelUnavailable}}, done},
		"查完再问时到额度":  {[]braintest.Reply{searchCarSpot, {Err: capReached{}}}, spokenPhrase(t, phrases, capReached{})},
		"说我查一下再出错":  {[]braintest.Reply{{Chunks: []string{"我查一下。"}, ToolCalls: searchCarSpot.ToolCalls}, {Err: broken}}, "我查一下。" + done},
		"查完再问时不收请求": {[]braintest.Reply{searchCarSpot, {Err: brain.ErrRequestRejected}, {Err: brain.ErrRequestRejected}}, refused},
	} {
		t.Run(name, func(t *testing.T) {
			store := openTestConversations(t)
			model := braintest.NewModel(t, c.replies...)
			k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Tools: &fakeToolbox{},
				Conversations: brain.NewConversationBook(store, brain.Options{}, quiet)}, brain.Options{})
			events := k.ask("我的车停在哪了？")
			if spoken := braintest.Spoken(events); spoken != c.want {
				t.Errorf("念的是 %q，应为 %q", spoken, c.want)
			}
			if done := braintest.Done(t, events); done.Status != realtimeproto.StatusCompleted { // 说明已经念出来了：终端不用再响一声
				t.Errorf("念出来了应正常结束：%+v", done)
			}
			record, _, _ := store.LoadConversation(brain.SharedPerson, "")
			if len(record.History) != 1 {
				t.Fatalf("这一轮应记进历史：%+v", record.History)
			}
			messages := record.History[0].Messages
			if answer := messages[len(messages)-1].Text; !strings.HasSuffix(c.want, answer) || answer == "" {
				t.Errorf("历史里记的是 %q，说出来的是 %q", answer, c.want)
			}
			model.Then(braintest.Say("好的。"))
			if spoken := k.say("知道了"); spoken != "好的。" {
				t.Errorf("下一轮应照常回答：%q", spoken)
			}
		})
	}
}

// spokenPhrase 是这个错误该念的那句话。
func spokenPhrase(t *testing.T, phrases brain.Phrases, err brain.SpokenError) string {
	t.Helper()
	key, values := err.Phrase()
	return phrases.Say("zh", key, values)
}

// 打字：查完再问时到了额度，照样把那句说给主人（只说「出错了」的话，再说一次还是不行）；别的出错交给 App 显示原因。
func TestTextTurnTellsSpeakableFailures(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		err    error
		text   string
		status realtimeproto.ResponseStatus
		reason realtimeproto.ResponseReason
	}{
		"到额度": {capReached{}, spokenPhrase(t, phrases, capReached{}), realtimeproto.StatusCompleted, ""},
		"出错":  {errors.New("坏了"), "", realtimeproto.StatusFailed, realtimeproto.ReasonGenerationFailed},
		"账户":  {brain.ErrModelRefused, "", realtimeproto.StatusFailed, realtimeproto.ReasonModelRefused},
	} {
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: braintest.NewModel(t, searchCarSpot, braintest.Reply{Err: c.err})}),
			Tools: &fakeToolbox{}, TextOnly: true}, brain.Options{}, quiet)
		events := textTurn(t, session, "车停哪了", "主人")
		if done := braintest.Done(t, events); done.Status != c.status || done.Reason != c.reason || braintest.Transcript(events) != c.text {
			t.Errorf("%s：%+v %q", name, done, braintest.Transcript(events))
		}
		_ = session.Close()
	}
}

// 合成坏了（连同念说明的那句）：以「合成出错」结束，由终端响一声；模型出的错和合成出的错分得开。
func TestSynthesisFailureReason(t *testing.T) {
	for name, reply := range map[string]braintest.Reply{"模型是好的": braintest.Say("好的。"), "模型也出错": {Err: errors.New("503")},
		"连不上模型": {Err: brain.ErrModelUnavailable}} {
		k := newTestTalker(t, braintest.NewModel(t, reply), brokenSynth{})
		events := k.ask("你好")
		if done := braintest.Done(t, events); done.Status != realtimeproto.StatusFailed || done.Reason != realtimeproto.ReasonSynthesisFailed {
			t.Errorf("%s：%+v", name, done)
		}
	}
}

// 主人打断：不算出错，不念说明。
func TestInterruptedAnswerSaysNothing(t *testing.T) {
	k := newTestTalker(t, braintest.NewModel(t, braintest.Reply{Chunks: []string{"从前有座山。"}, Hang: true}), fakeSynthesizer{})
	braintest.Speak(t, k.session, k.stream, braintest.Utterance{Text: "讲个故事"})
	braintest.Expect[realtimeproto.ResponseCreated](t, k.session)
	braintest.Recognized(t, k.stream, braintest.Utterance{Text: "讲个故事"})
	shownUntil(t, k.session, "从前有座山。")
	k.send(realtimeproto.ResponseCancel{})
	events := braintest.CollectUntilDone(t, k.session)
	if done := braintest.Done(t, events); done.Status != realtimeproto.StatusCancelled || braintest.Transcript(events) != "" {
		t.Errorf("打断以后不该再说话：%+v %q", done, braintest.Transcript(events))
	}
}

// brokenSynth 是坏掉的语音合成。
type brokenSynth struct{}

func (brokenSynth) Synthesize(context.Context, brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		yield(realtimeproto.PCMAudio{}, errors.New("connection refused"))
	}
}

// pausedSynth 是刚才坏了、还没到再试的时候的合成。
type pausedSynth struct{ brokenSynth }

func (pausedSynth) Unavailable() error { return errors.New("刚才用不了") }

// 知道合成现在用不了：不去问模型（回答没人听得到，还照样花钱），马上以「合成出错」结束；没有音箱的终端只要文字，照常回答。
func TestPausedSynthesisSkipsTheModel(t *testing.T) {
	model := braintest.NewModel(t)
	k := newTestTalker(t, model, pausedSynth{})
	if done := braintest.Done(t, k.ask("你好")); done.Status != realtimeproto.StatusFailed || done.Reason != realtimeproto.ReasonSynthesisFailed {
		t.Errorf("应以合成出错结束：%+v", done)
	}
	if n := len(model.Requests()); n != 0 {
		t.Errorf("不该请求模型：%d 次", n)
	}
	model.Then(braintest.Say("在。"))
	k.send(realtimeproto.HaroTerminalDevices{Microphone: "麦克风"})
	if done := braintest.Done(t, k.ask("你好")); done.Status != realtimeproto.StatusCompleted {
		t.Errorf("没有音箱时照常回答（只要文字）：%+v", done)
	}
}
