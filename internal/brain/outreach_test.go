package brain

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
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

// holdingSynth 说出第一段以后停住，直到这次开口被取消。
type holdingSynth struct{ textSynth }

func (h holdingSynth) Synthesize(ctx context.Context, utterance Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		for audio, err := range h.textSynth.Synthesize(ctx, utterance) {
			if !yield(audio, err) {
				return
			}
		}
		<-ctx.Done()
		yield(realtimeproto.PCMAudio{}, ctx.Err())
	}
}

// 「haro 找你」没放完就断了：那句话留整句，附注里写明主人听到了哪些（一个字没听到的也写明），标成没说完；合成的时候、播的时候被打断
// 都一样。不是「找你」的照旧只留听到的。
func TestCutOutreachKeepsTheWholeSentence(t *testing.T) {
	send := func(s *Session, events ...realtimeproto.ClientEvent) {
		t.Helper()
		for _, event := range events {
			if err := s.Send(t.Context(), event); err != nil {
				t.Fatal(err)
			}
		}
	}
	untilDone := func(s *Session) {
		for {
			if _, done := nextEvent(t, s).(realtimeproto.ResponseDone); done {
				return
			}
		}
	}
	for name, c := range map[string]struct {
		synth SpeechSynthesizer
		plain bool   // 不是「找你」
		aloud string // 念的和记下的不一样
		cut   func(s *Session)
		text  string
		note  string // 附注的最后
	}{
		"播着被打断": {synth: textSynth{}, text: "该吃药了。", note: "主人最多听到：「该吃药了。」。", cut: func(s *Session) {
			untilDone(s)
			send(s, realtimeproto.HaroPlaybackStarted{}, realtimeproto.ConversationItemTruncate{AudioEndMs: 1})
		}},
		"念的是短的一份": {synth: textSynth{}, aloud: "别人写的标题。", text: "该吃药了。", note: "没有念完就断了，主人只听到前面一点。", cut: func(s *Session) {
			untilDone(s)
			send(s, realtimeproto.HaroPlaybackStarted{}, realtimeproto.ConversationItemTruncate{AudioEndMs: 1})
		}},
		"短的一份还在合成就被打断": {synth: holdingSynth{}, aloud: "别人写的标题。", text: "该吃药了。", note: "没有念完就断了，主人只听到前面一点。", cut: func(s *Session) {
			for {
				if _, audio := nextEvent(t, s).(realtimeproto.ResponseOutputAudioDelta); audio {
					break
				}
			}
			send(s, realtimeproto.ConversationItemTruncate{AudioEndMs: 1}, realtimeproto.ResponseCancel{})
			untilDone(s)
		}},
		"一个字没听到": {synth: textSynth{}, text: "该吃药了。", note: "主人一个字都没听到。", cut: func(s *Session) {
			untilDone(s)
			send(s, realtimeproto.HaroPlaybackStarted{}, realtimeproto.ConversationItemTruncate{AudioEndMs: 0})
		}},
		"还在合成就被打断": {synth: holdingSynth{}, text: "该吃药了。", note: "主人最多听到：「该吃药了。」。", cut: func(s *Session) {
			for {
				if _, audio := nextEvent(t, s).(realtimeproto.ResponseOutputAudioDelta); audio {
					break
				}
			}
			send(s, realtimeproto.ConversationItemTruncate{AudioEndMs: 1}, realtimeproto.ResponseCancel{})
			untilDone(s)
		}},
		"不是找你的": {synth: textSynth{}, plain: true, text: interruptedBeforeSpeaking, note: "到点提醒 #1", cut: func(s *Session) {
			untilDone(s)
			send(s, realtimeproto.HaroPlaybackStarted{}, realtimeproto.ConversationItemTruncate{AudioEndMs: 0})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			hub := NewNoticeHub()
			s := newAnnounceSession(t, hub, c.synth)
			results := make(outcomes, 1)
			announcement := Announcement{Person: "主人", Text: "[温柔]该吃药了。", Aloud: c.aloud, Note: "到点提醒 #1", Done: results.done}
			if !c.plain {
				announcement.Outreach = &Outreach{ID: "reminder-1", Kind: "reminder"}
			}
			hub.Announce(announcement)
			c.cut(s)
			if outcome := results.wait(t); outcome != AnnouncementSpoken {
				t.Errorf("结果：%s", outcomeLabel(outcome))
			}
			turns := s.parts.Conversations.Conversation("主人").history
			if len(turns) != 1 || turns[0].Ending != EndingStopped || turns[0].Messages[1].Text != c.text || !strings.HasSuffix(turns[0].Messages[0].Text, c.note+"\n</situation>") {
				t.Errorf("记成：%+v", turns)
			}
		})
	}
}

// 同一条再说一遍、原来那一轮已经说完整了的：念的是加了「再说一次」的那句，对话里还是原来那一轮、一个字没变，这一遍被打断也不变。
func TestSayingAgainLeavesTheTurnAlone(t *testing.T) {
	hub := NewNoticeHub()
	s := newAnnounceSession(t, hub, textSynth{})
	message, results := &Outreach{ID: "reminder-1", Kind: "reminder"}, make(outcomes, 1)
	untilDone := func() (said string) {
		for {
			switch event := nextEvent(t, s).(type) {
			case realtimeproto.ResponseOutputAudioTranscriptDelta:
				said += event.Delta
			case realtimeproto.ResponseDone:
				return said
			}
		}
	}
	hub.Announce(Announcement{Person: "主人", Text: "该吃药了。", Note: "到点提醒 #1", Outreach: message, Done: results.done})
	untilDone()
	reportPlayed(t, s)
	results.wait(t)
	conversation := s.parts.Conversations.Conversation("主人")
	before := slices.Clone(conversation.messages())
	hub.Announce(Announcement{Person: "主人", Again: true, Outreach: message, Note: "又说了一遍", Done: results.done,
		Latest: func() (AnnouncementLine, error) {
			return AnnouncementLine{Text: "该吃药了。", Aloud: "再说一次：该吃药了。"}, nil
		}})
	said := untilDone()
	for _, event := range []realtimeproto.ClientEvent{realtimeproto.HaroPlaybackStarted{}, realtimeproto.ConversationItemTruncate{AudioEndMs: 0}} {
		if err := s.Send(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	results.wait(t)
	if after := conversation.messages(); said != "再说一次：该吃药了。" || len(after) != len(before) || after[0].Text != before[0].Text || after[1].Text != before[1].Text ||
		conversation.history[0].Ending != EndingCompleted {
		t.Errorf("念了 %q，对话 %+v", said, after)
	}
}
