package brain_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

const threshold = 80_000

// 同样的几轮：打字的对话不因为闲着压缩；语音那条照旧，闲了一小时就只留最近两轮（对照）。
func TestTypedChatsAreNotCompactedWhenIdle(t *testing.T) {
	for thread, want := range map[string]int{"t1": 6, brain.VoiceThread: 2} {
		c := newTypedChat(t, brain.Options{CompactContextTokens: threshold, IdleCompactAfter: time.Hour})
		summarizer := braintest.NewModel(t)
		c.book.SummarizeWith(brain.Agent{Name: "摘要", Model: summarizer})
		if thread == brain.VoiceThread {
			summarizer.Then(braintest.Say("聊过几句。"))
		}
		c.thread = thread
		for i := range 6 {
			c.model.Then(sayWithContext("好。", 9000))
			c.say(fmt.Sprintf("第 %d 句", i+1))
		}
		c.book.CompactIdleForTest(time.Now().Add(48 * time.Hour))
		c.book.WaitSummariesForTest()
		record, _, _ := c.store.LoadConversation("主人", thread)
		if len(record.History) != want || (record.Summary != "") != (thread == brain.VoiceThread) {
			t.Errorf("线程「%s」：留了 %d 轮（应 %d），摘要「%s」", thread, len(record.History), want, record.Summary)
		}
	}
}

// 放不下时：打字的对话留最近大约三万 token 的原文，更早的写成一份长一些的摘要；语音那条照旧只留两轮、短摘要（对照）。
func TestTypedChatsKeepRecentTextWhenFull(t *testing.T) {
	turn := strings.Repeat("字", 2000) // 估三千 token 一轮：三万大约九轮
	for thread, want := range map[string]struct {
		turns, summary int
	}{"t1": {turns: 9, summary: brain.TypedSummaryChars}, brain.VoiceThread: {turns: 2, summary: brain.SummaryChars}} {
		c := newTypedChat(t, brain.Options{CompactContextTokens: threshold})
		voice, typed := braintest.NewModel(t), braintest.NewModel(t)
		c.book.SummarizeWith(brain.Agent{Name: "摘要", Model: voice})
		c.book.SummarizeTypedWith(brain.Agent{Name: "打字对话的摘要", Model: typed})
		written := strings.Repeat("要", want.summary)
		map[bool]*braintest.Model{true: voice, false: typed}[thread == brain.VoiceThread].Then(braintest.Say(written))
		c.thread = thread
		for i := range 20 {
			tokens := 9000
			if i == 19 {
				tokens = threshold
			}
			c.model.Then(sayWithContext("好。", tokens))
			c.say(fmt.Sprintf("第 %d 句%s", i+1, turn))
		}
		c.book.WaitSummariesForTest()
		record, _, _ := c.store.LoadConversation("主人", thread)
		if len(record.History) != want.turns || record.Summary != written || len(record.Unsummarized) != 0 {
			t.Errorf("线程「%s」：留了 %d 轮（应 %d），摘要 %d 字，还没压的 %d 轮", thread, len(record.History), want.turns, len([]rune(record.Summary)), len(record.Unsummarized))
		}
		if turns := c.turns(); len(turns) != 20 {
			t.Errorf("完整的记录都在：%d", len(turns))
		}
		c.model.Then(sayWithContext("好。", 9000))
		c.say("接着聊")
		if request := c.model.LastRequest(); !strings.Contains(request.System(), written) || len(userTexts(request)) != want.turns+1 {
			t.Errorf("线程「%s」：下一句带着摘要和留下的原文：%d 句", thread, len(userTexts(request)))
		}
	}
}

// 一轮就很大（三万字）也留着最后一轮；没到门槛的不压。
func TestTypedChatsAlwaysKeepTheLastTurn(t *testing.T) {
	c := newTypedChat(t, brain.Options{CompactContextTokens: threshold}, sayWithContext("一。", 9000), sayWithContext("二。", threshold-1), sayWithContext("三。", threshold))
	for i := range 3 {
		c.say(fmt.Sprint(i+1) + strings.Repeat("字", 30_000))
		record, _, _ := c.store.LoadConversation("主人", "t1")
		if want := []int{1, 2, 1}[i]; len(record.History) != want {
			t.Errorf("第 %d 句以后留了 %d 轮，应 %d", i+1, len(record.History), want)
		}
	}
	if estimated := brain.EstimateTokens(strings.Repeat("字", 30_000)); estimated != 45_000 {
		t.Errorf("三万字估 %d token", estimated)
	}
}

// 正在后台压缩时照样能重新回答最后一轮，两边互不影响。
func TestRegenerateWhileSummarizing(t *testing.T) {
	c := newTypedChat(t, brain.Options{CompactContextTokens: threshold}, sayWithContext("一。", 9000), sayWithContext("旧的。", threshold), sayWithContext("新的。", 9000))
	summarizer := braintest.NewModel(t, braintest.Reply{Chunks: []string{"摘要。"}, Delay: 300 * time.Millisecond})
	c.book.SummarizeWith(brain.Agent{Name: "摘要", Model: summarizer})
	long := strings.Repeat("字", 21_000)
	c.say("第一句" + long)
	c.say("第二句")
	if _, _, outcome := c.revise(brain.Regenerate, 2); !outcome.Changed {
		t.Fatalf("%+v", outcome)
	}
	if record, _, _ := c.store.LoadConversation("主人", "t1"); record.Summary != "" || len(record.Unsummarized) != 1 {
		t.Errorf("对照：重新回答完了，压缩还没完：%d 轮等着", len(record.Unsummarized))
	}
	c.book.WaitSummariesForTest()
	record, _, _ := c.store.LoadConversation("主人", "t1")
	if record.Summary != "摘要。" || len(record.Unsummarized) != 0 || len(record.History) != 1 || lastText(record.History[0].Messages) != "新的。" || len(c.versions(2)) != 1 {
		t.Errorf("%+v", record)
	}
}

// 以前压过的话题（短摘要、只剩两轮）照旧能接着聊，再压时旧摘要并进去。
func TestChatsCompactedBeforeStillWork(t *testing.T) {
	c := newTypedChat(t, brain.Options{CompactContextTokens: threshold}, sayWithContext("好。", threshold), sayWithContext("好。", 9000))
	old := func(seq int, text string) brain.ConversationTurn {
		return brain.ConversationTurn{Seq: seq, At: time.Now().Add(-240 * time.Hour), Via: brain.ViaApp, Ending: brain.EndingCompleted,
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: text}, {Role: brain.RoleAssistant, Text: "嗯。"}}}
	}
	long := strings.Repeat("字", 20_000)
	if err := c.store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: "t1", Summary: "以前的摘要。", TurnCount: 8,
		History: []brain.ConversationTurn{old(7, "旧的一句"+long), old(8, "旧的又一句"+long)}}); err != nil {
		t.Fatal(err)
	}
	typed := braintest.NewModel(t, braintest.Say("新的摘要。"))
	c.book.SummarizeWith(brain.Agent{Name: "摘要", Model: braintest.NewModel(t)})
	c.book.SummarizeTypedWith(brain.Agent{Name: "打字对话的摘要", Model: typed})
	c.say("接着说")
	if request := c.model.LastRequest(); !strings.Contains(request.System(), "以前的摘要。") || len(userTexts(request)) != 3 {
		t.Errorf("带着以前的摘要和两轮：%v", request.System())
	}
	c.book.WaitSummariesForTest()
	if input := typed.LastRequest().Input().Text; !strings.Contains(input, "以前的摘要。") || !strings.Contains(input, "旧的一句") {
		t.Errorf("旧摘要和移出去的并在一起：%.80s", input)
	}
	c.say("再说")
	if request := c.model.LastRequest(); !strings.Contains(request.System(), "新的摘要。") || !slices.Contains(userTexts(request), "接着说") {
		t.Errorf("%v", request.System())
	}
}

// 闲了很久的打字对话从内存里拿掉，再说话时读回来，接得上；正在答的、语音那条、没存进库的不拿掉。
func TestIdleChatsLeaveMemory(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Say("一。"), braintest.Say("二。"), braintest.Reply{Chunks: []string{"三"}, Hang: true})
	c.thread = brain.VoiceThread
	c.say("语音那条")
	c.thread = "t1"
	c.say("第一句")
	c.book.EvictIdleForTest(time.Now().Add(brain.TypedIdleInMemory - time.Minute))
	if n := c.book.InMemoryForTest(); n != 4 { // 语音那条、t1，各有「认出是谁之前」的一份
		t.Fatalf("还没闲够：内存里 %d 条", n)
	}
	c.book.EvictIdleForTest(time.Now().Add(brain.TypedIdleInMemory + time.Minute))
	if n := c.book.InMemoryForTest(); n != 2 {
		t.Fatalf("只剩语音那条：内存里 %d 条", n)
	}
	session := c.session()
	if err := session.SubmitText(brain.TextInput{Text: "第二句", Person: "主人", Language: "zh"}); err != nil {
		t.Fatal(err)
	}
	for len(c.model.Requests()) < 3 {
		time.Sleep(time.Millisecond)
	}
	if got := userTexts(c.model.LastRequest()); !slices.Equal(got, []string{"第一句", "第二句"}) {
		t.Errorf("读回来接着聊：%v", got)
	}
	c.book.EvictIdleForTest(time.Now().Add(48 * time.Hour))
	if n := c.book.InMemoryForTest(); n != 3 {
		t.Errorf("正在答的不拿掉：内存里 %d 条", n)
	}
	_ = session.Close()
	execOn(t, c.path, `CREATE TRIGGER refuse_turns BEFORE INSERT ON turns BEGIN SELECT RAISE(ABORT, '写不进'); END`)
	c.model.Then(braintest.Say("四。"))
	c.say("第三句")
	execOn(t, c.path, `DROP TRIGGER refuse_turns`)
	later := time.Now().Add(48 * time.Hour)
	c.book.EvictIdleForTest(later) // 没存进库：先补存
	if n := c.book.InMemoryForTest(); n != 3 {
		t.Errorf("没存进去的先不拿掉：内存里 %d 条", n)
	}
	if turns := c.turns(); len(turns) != 3 {
		t.Errorf("补存了：%d 轮", len(turns))
	}
	if c.book.EvictIdleForTest(later); c.book.InMemoryForTest() != 2 {
		t.Errorf("存进去以后才拿掉：内存里 %d 条", c.book.InMemoryForTest())
	}
}

// 清空的对话之前先问内存：正在答的、说过话还没存进库的都算说过；没打开过的、打开了一句没说的不算。
func TestSpokenSeesWhatTheStoreDoesNot(t *testing.T) {
	c := newTypedChat(t, brain.Options{}, braintest.Reply{Chunks: []string{"一"}, Hang: true}, braintest.Say("二。"))
	c.thread = "t1"
	if c.book.Spoken("主人", "t1") {
		t.Error("没打开过的不算")
	}
	c.book.ConversationIn("主人", "t1")
	if c.book.Spoken("主人", "t1") {
		t.Error("打开了一句没说的不算")
	}
	session := c.session()
	if err := session.SubmitText(brain.TextInput{Text: "第一句", Person: "主人", Language: "zh"}); err != nil {
		t.Fatal(err)
	}
	for len(c.model.Requests()) < 1 {
		time.Sleep(time.Millisecond)
	}
	if !c.book.Spoken("主人", "t1") {
		t.Error("正在答的算")
	}
	execOn(t, c.path, `CREATE TRIGGER refuse_all BEFORE INSERT ON conversations BEGIN SELECT RAISE(ABORT, '写不进'); END`)
	_ = session.Close()
	if turns := c.turns(); len(turns) != 0 {
		t.Fatalf("这次应没存进去：%d 轮", len(turns))
	}
	if !c.book.Spoken("主人", "t1") {
		t.Error("说过话、没存进库的算")
	}
}
