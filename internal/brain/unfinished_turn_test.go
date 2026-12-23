package brain_test

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/speech"
)

// 没答完的一轮也留在对话里：主人说的话，和已经显示、已经说出来的。

// shownUntil 收事件直到显示出来的文字里有 text，返回显示过的全部。
func shownUntil(t *testing.T, session *brain.Session, text string) string {
	t.Helper()
	shown := ""
	for !strings.Contains(shown, text) {
		if e, ok := braintest.Next(t, session).(realtimeproto.ResponseOutputAudioTranscriptDelta); ok {
			shown += e.Delta
		}
	}
	return shown
}

// 打字时按停止：主人的话和已经显示的回答都存下；一个字没显示就停也存。答到一半服务端没了：主人的话已经存着。
func TestStoppedTextTurnIsKept(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	model := braintest.NewModel(t, braintest.Reply{Chunks: []string{"先说结论：可以退税。", "需要准备三样材料：第一"}, Hang: true},
		braintest.Call("save_note", map[string]any{"text": "x"}), braintest.Reply{Chunks: []string{"记好了。另外你上次说的那件事，"}, Hang: true},
		braintest.Reply{Hang: true})
	ask := func(text, wait string) {
		t.Helper()
		app := newTextSession(t, book, model, "t1", &slowTools{}, nil)
		if err := app.SubmitText(brain.TextInput{Text: text, Person: "主人", Language: "zh"}); err != nil {
			t.Fatal(err)
		}
		if wait == "" {
			braintest.Expect[realtimeproto.ResponseCreated](t, app)
			for len(model.Requests()) < 4 {
				time.Sleep(time.Millisecond)
			}
		} else {
			shownUntil(t, app, wait)
		}
		record, _, _ := store.LoadConversation("主人", "t1")
		if !strings.Contains(historyText(record)+openText(record), text) {
			t.Errorf("还在答的时候，主人的话应已经存着：%q", text)
		}
		if err := app.Send(context.Background(), realtimeproto.ResponseCancel{}); err != nil {
			t.Fatal(err)
		}
		braintest.CollectUntilDone(t, app)
		_ = app.Close()
	}
	ask("我这个情况能退税吗", "三样材料")
	ask("记一下", "那件事")
	ask("还有呢", "")
	turns, err := store.ThreadTurns(t.Context(), "主人", "t1", 0, 10)
	if err != nil || len(turns) != 3 {
		t.Fatalf("应存下 3 轮：%d %v", len(turns), err)
	}
	answers := map[string]string{}
	for _, turn := range turns {
		answers[turn.Messages[0].Text] = turn.Messages[len(turn.Messages)-1].Text
	}
	if !strings.Contains(answers["我这个情况能退税吗"], "三样材料") || !strings.Contains(answers["记一下"], "那件事") ||
		answers["还有呢"] == "" || strings.Contains(answers["还有呢"], "打断") {
		t.Errorf("存下的回答：%q", answers)
	}
}

func openText(record brain.ConversationRecord) string {
	var b strings.Builder
	for _, turn := range record.OpenTurns {
		for _, message := range turn.Messages {
			b.WriteString(message.Text)
		}
	}
	return b.String()
}

// 打字时模型出错、连不上、到了月度上限：主人的话和显示的那句都存下。
func TestFailedTextTurnIsKept(t *testing.T) {
	for name, c := range map[string]struct {
		reply braintest.Reply
		said  bool // 有没有显示一句固定的话
	}{
		"出错":  {braintest.Reply{Err: errors.New("overloaded_error")}, false},
		"连不上": {braintest.Reply{Err: brain.ErrModelUnavailable}, true},
		"到额度": {braintest.Reply{Err: capReached{}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			store := openTestConversations(t)
			app := newTextSession(t, brain.NewConversationBook(store, brain.Options{}, quiet), braintest.NewModel(t, c.reply), "t1", nil, nil)
			shown := ""
			for _, event := range textTurn(t, app, "很长的一段话", "主人") {
				if e, ok := event.(realtimeproto.ResponseOutputAudioTranscriptDelta); ok {
					shown += e.Delta
				}
			}
			turns, _ := store.ThreadTurns(t.Context(), "主人", "t1", 0, 10)
			if len(turns) != 1 || turns[0].Messages[0].Text != "很长的一段话" {
				t.Fatalf("主人打的话没存下：%+v", turns)
			}
			if answer := turns[0].Messages[len(turns[0].Messages)-1].Text; c.said && (shown == "" || answer != shown) {
				t.Errorf("显示的是 %q，存下的是 %q", shown, answer)
			}
		})
	}
}

// 语音答到一半服务端关停、终端断线（没有报播到哪）：主人的话和按时间最多放到的那几句记下来；合成得快、刚发出去还没轮到放的
// 不算听到。
func TestVoiceTurnCutByShutdownIsKept(t *testing.T) {
	store := openTestConversations(t)
	model := braintest.NewModel(t, braintest.Reply{Chunks: []string{"从前有座山。", "山里有座庙。", "庙里"}, Hang: true})
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: oneSecondSynth{},
		Conversations: brain.NewConversationBook(store, brain.Options{}, quiet),
		NewSegmenter:  func() brain.TextSegmenter { return speech.NewSentenceSegmenter(0, 40) }}, brain.Options{})
	braintest.Speak(t, k.session, k.stream, braintest.Utterance{Text: "我明天请假了"})
	braintest.Expect[realtimeproto.ResponseCreated](t, k.session)
	braintest.Recognized(t, k.stream, braintest.Utterance{Text: "我明天请假了", Speaker: "主人", SpeakerChecked: true})
	for sent := 0; sent < 2; {
		if _, ok := braintest.Next(t, k.session).(realtimeproto.ResponseOutputAudioDelta); ok {
			sent++
		}
	}
	_ = k.session.Close()
	turns, _ := store.ThreadTurns(t.Context(), "主人", "", 0, 10)
	if len(turns) != 1 || turns[0].Messages[len(turns[0].Messages)-1].Text != "从前有座山。" {
		t.Errorf("存下的：%+v", turns)
	}
}

// 答完了、声音全发出去了，终端还在放的时候断线：历史只留按时间最多放到的那几句，和答到一半断线一样；重新读出来也是。
// 终端报了播完、或者时间早就够放完的，整段都算听到了。
func TestVoiceTurnCutWhileStillPlayingIsKept(t *testing.T) {
	const story = "从前有座山。山里有座庙。庙里有个和尚。"
	for name, c := range map[string]struct {
		sentence time.Duration // 一句放多久
		events   []realtimeproto.ClientEvent
		wait     time.Duration // 断线前等多久
		want     string
	}{
		"刚开始放":  {time.Minute, []realtimeproto.ClientEvent{realtimeproto.HaroPlaybackStarted{}}, 0, "从前有座山。"},
		"放到第二句": {200 * time.Millisecond, []realtimeproto.ClientEvent{realtimeproto.HaroPlaybackStarted{}}, 250 * time.Millisecond, "从前有座山。山里有座庙。"},
		"还没开始放": {time.Minute, nil, 0, "从前有座山。"},
		"报了播完":  {time.Minute, []realtimeproto.ClientEvent{realtimeproto.HaroPlaybackStarted{}, realtimeproto.HaroPlaybackStopped{}}, 0, story},
		"早该放完了": {time.Millisecond, []realtimeproto.ClientEvent{realtimeproto.HaroPlaybackStarted{}}, 20 * time.Millisecond, story},
	} {
		t.Run(name, func(t *testing.T) {
			store := openTestConversations(t)
			k := newTalker(t, brain.Components{Front: brain.Agent{Model: braintest.NewModel(t, braintest.Say(story))}, Synthesizer: evenSynth(c.sentence),
				Conversations: brain.NewConversationBook(store, brain.Options{}, quiet),
				NewSegmenter:  func() brain.TextSegmenter { return speech.NewSentenceSegmenter(0, 40) }}, brain.Options{})
			k.owner("讲个故事")
			for _, event := range c.events {
				k.send(event)
			}
			time.Sleep(c.wait)
			_ = k.session.Close()
			turns, err := store.ThreadTurns(t.Context(), "主人", "", 0, 10)
			if err != nil || len(turns) != 1 {
				t.Fatalf("应记下一轮：%+v %v", turns, err)
			}
			if got := turns[0].Messages[len(turns[0].Messages)-1].Text; got != c.want {
				t.Errorf("历史里记的是 %q，应为 %q", got, c.want)
			}
		})
	}
}

// evenSynth 每句的声音一样长，一下子就合成完。
type evenSynth time.Duration

func (e evenSynth) Synthesize(context.Context, brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	format := realtimeproto.AudioFormat{SampleRate: 1000, Channels: 1}
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		yield(realtimeproto.PCMAudio{Format: format, Data: make([]byte, 2*time.Duration(e).Milliseconds())}, nil)
	}
}

// slowSender 是已经做完了、回答却没在期限内回来的外部服务。
type slowSender struct{ sent atomic.Int32 }

func (s *slowSender) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "send_mail", Parameters: []byte(`{}`), RequiresConfirmation: true}}
}

func (s *slowSender) Call(ctx context.Context, _ brain.ToolCall) (string, error) {
	s.sent.Add(1)
	<-ctx.Done()
	return "", ctx.Err()
}

// 主人确认过的操作没等到结果：说不确定，不说没做成、不提示再来一次。
func TestConfirmedActionWithoutResultIsUnknown(t *testing.T) {
	model := braintest.NewModel(t, braintest.Call("send_mail", nil), braintest.Say("要发吗？"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("好。"))
	tool := &slowSender{}
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Tools: tool},
		brain.Options{ToolTimeout: 50 * time.Millisecond})
	k.owner("发给他")
	k.owner("好")
	if result := toolResultOf(t, model.Requests()[3]); tool.sent.Load() != 1 || result["status"] != "unknown" {
		t.Errorf("发了 %d 次；交给模型：%v", tool.sent.Load(), result)
	}
}

// 模型一个字都没说就结束（思考把输出上限用完了，或给了空的回答）：念一句固定的话，不让主人干等。
func TestSilentAnswerIsExplained(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	model := braintest.NewModel(t, braintest.Reply{Truncated: true}, braintest.Reply{},
		braintest.Call("search_notes", map[string]any{}), braintest.Reply{},
		braintest.Reply{Chunks: []string{"我看看。"}, ToolCalls: braintest.Call("search_notes", map[string]any{}).ToolCalls}, braintest.Reply{})
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Tools: &fakeToolbox{}},
		brain.Options{Phrases: phrases})
	for _, c := range []struct{ name, phrase string }{{"用完输出上限", brain.PhraseNoAnswerTooLong}, {"空的回答", brain.PhraseNoAnswer},
		{"调过工具", brain.PhraseNoAnswerDone}, {"调工具前说过话", ""}} {
		spoken := braintest.Spoken(k.ask("帮我想一道难题"))
		want := phrases.Say("zh", c.phrase, nil)
		if c.phrase == "" {
			want = "我看看。"
		}
		if spoken != want {
			t.Errorf("%s：念的是 %q，应为 %q", c.name, spoken, want)
		}
	}
}

// 打字只发标点、表情：照样回答、存下（听到的只有标点才当没听清）。
func TestTypedPunctuationIsAnswered(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	for i, text := range []string{"？", "👍", "……"} {
		thread := string(rune('a' + i))
		app := newTextSession(t, book, braintest.NewModel(t, braintest.Say("在。")), thread, nil, nil)
		if done := braintest.Done(t, textTurn(t, app, text, "主人")); done.Status != realtimeproto.StatusCompleted {
			t.Errorf("%q：%+v", text, done)
		}
		if turns, _ := store.ThreadTurns(t.Context(), "主人", thread, 0, 10); len(turns) != 1 || turns[0].Messages[0].Text != text {
			t.Errorf("%q 存下的：%+v", text, turns)
		}
	}
}
