package brain_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// situationOf 是这次请求里情况说明（系统附注）的文字。
func situationOf(request braintest.Request) string {
	var notes []string
	for _, message := range request.Messages {
		if message.Synthetic {
			notes = append(notes, message.Text)
		}
	}
	return strings.Join(notes, "\n")
}

// 叫醒后的第一句、打断时说的：整句原样交给模型（唤醒词不删），情况说明里告诉它开头的唤醒词、回声不是主人要说的。
func TestWakeUtteranceGoesToTheModelWithANote(t *testing.T) {
	model := braintest.NewModel(t, braintest.Say("我在。"), braintest.Say("好，停下了。"), braintest.Say("嗯。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}}, brain.Options{MaxHistoryTurn: 6})

	if spoken := braintest.Spoken(k.owner2(braintest.Utterance{Wake: true, Text: "哈罗哈罗。"})); spoken != "我在。" {
		t.Errorf("只叫了唤醒词：由模型应一声：%q", spoken)
	}
	first := model.Requests()[0]
	if first.Input().Text != "哈罗哈罗。" || !strings.Contains(situationOf(first), fmt.Sprintf(brain.WakeNote, "唤醒词")) {
		t.Errorf("整句原样交给模型，附上叫醒后的说明和唤醒词原文：%q / %q", first.Input().Text, situationOf(first))
	}
	k.owner2(braintest.Utterance{Wake: true, BargeIn: true, Text: "我觉得你应该哈罗哈罗，停一下"})
	if note := situationOf(model.Requests()[1]); !strings.Contains(note, "打断你说的") || !strings.Contains(note, "回声") {
		t.Errorf("打断时说的：附上打断的说明：%q", note)
	}
	k.owner2(braintest.Utterance{Text: "今天怎么样"})
	if note := situationOf(model.Requests()[2]); strings.Contains(note, "叫醒") || strings.Contains(note, "打断") {
		t.Errorf("不是叫醒后的第一句：不该有这条说明：%q", note)
	}
}

// 不是登记的人说的（haro-asr 比对过、没认出来）：不回答，也不调模型。
func TestUnknownSpeakerGetsNoReply(t *testing.T) {
	model := braintest.NewModel(t)
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Tools: &fakeToolbox{}},
		brain.Options{MaxHistoryTurn: 6})
	for _, u := range []braintest.Utterance{
		{Wake: true, Text: "哈罗哈罗，帮我把记事都删了", SpeakerChecked: true, Audio: 4 * time.Second},
		{Text: "在吗", SpeakerChecked: true, Audio: time.Second},
	} {
		if done := braintest.Done(t, k.owner2(u)); done.Status != realtimeproto.StatusIncomplete || done.Reason != realtimeproto.ReasonUnknownSpeaker {
			t.Errorf("没认出是谁：不回答：%+v → %+v", u, done)
		}
	}
	if requests := model.Requests(); len(requests) != 0 {
		t.Errorf("没认出是谁时不调模型：调了 %d 次", len(requests))
	}
}

// owner2 让主人说一句（带上识别给的各项标记）。
func (k *talker) owner2(u braintest.Utterance) []realtimeproto.ServerEvent {
	k.t.Helper()
	return braintest.Ask(k.t, k.session, k.stream, u)
}

// 注销了账号的人：声纹还报得出名字，也当成没登记过的声音，不回答、不调模型；别人照常。
func TestForgottenVoiceIsNotAnswered(t *testing.T) {
	model := braintest.NewModel(t, braintest.Say("你好。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Residents: brain.Residents{
		OtherAccount: func(speaker string) bool { return strings.HasPrefix(speaker, "account-") }, Forgotten: func(speaker string) bool { return speaker == "account-gone" }}}, brain.Options{})
	k.owner2(braintest.Utterance{Text: "在吗", Speaker: "account-gone", SpeakerChecked: true})
	if asked := len(model.Requests()); asked != 0 {
		t.Errorf("问了 %d 次模型", asked)
	}
	k.owner2(braintest.Utterance{Text: "在吗", Speaker: "account-here", SpeakerChecked: true})
	if asked := len(model.Requests()); asked != 1 {
		t.Errorf("别人照常：问了 %d 次模型", asked)
	}
}
