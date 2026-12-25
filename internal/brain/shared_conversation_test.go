package brain_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/speech"
)

func openTestConversations(t *testing.T) *conversationstore.SQLiteStore {
	t.Helper()
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func newTextSession(t *testing.T, book *brain.ConversationBook, model brain.ChatModel, thread string, tools brain.Toolbox, activity brain.ActivityObserver) *brain.Session {
	t.Helper()
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Conversations: book, Thread: thread,
		TextOnly: true, Tools: tools, Activity: activity}, brain.Options{}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func historyText(record brain.ConversationRecord) string {
	var b strings.Builder
	for _, turn := range record.History {
		fmt.Fprintf(&b, "  #%d", turn.Seq)
		for _, m := range turn.Messages {
			if m.Text != "" {
				fmt.Fprintf(&b, " [%s] %s", m.Role, m.Text)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// 语音答完、还在家里播，App 在同一条主对话里又说了一句并答完，这时在家里打断：只改语音那一轮，App 那一轮不动。
func TestPlaybackCutChangesOnlyItsOwnTurn(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	voiceModel := braintest.NewModel(t, braintest.Reply{Chunks: []string{"从前有座山。", "山里有座庙。", "庙里有个老和尚。"}})
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: voiceModel}, Synthesizer: oneSecondSynth{}, Conversations: book,
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(0, 40) }}, brain.Options{})
	k.owner("讲个故事")
	app := newTextSession(t, book, braintest.NewModel(t, braintest.Say("明天下午三点的飞机，航站楼是 T3。")), brain.VoiceThread, nil, nil)
	textTurn(t, app, "明天几点的飞机", "主人")
	k.send(realtimeproto.ConversationItemTruncate{AudioEndMs: 500}) // 家里只听到半秒就打断
	time.Sleep(100 * time.Millisecond)
	record, _, _ := store.LoadConversation("主人", brain.VoiceThread)
	if got := record.History[1].Messages[1].Text; got != "明天下午三点的飞机，航站楼是 T3。" {
		t.Errorf("App 那一轮的回答被改成了语音那轮听到的部分：%q", got)
	}
	if got := record.History[0].Messages[1].Text; got != "从前有座山。" {
		t.Errorf("语音那一轮应只记听到的部分：%q", got)
	}
}

type slowTools struct {
	mu    sync.Mutex
	calls []string
	delay time.Duration
}

func (r *slowTools) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "delete_note", Parameters: []byte(`{}`), RequiresConfirmation: true},
		{Name: "delete_calendar_event", Parameters: []byte(`{}`), RequiresConfirmation: true},
		{Name: "save_note", Parameters: []byte(`{}`)}}
}
func (r *slowTools) Call(_ context.Context, call brain.ToolCall) (string, error) {
	time.Sleep(r.delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprint(call.Name, call.Arguments))
	return "ok", nil
}
func (r *slowTools) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// 服务端重启后操作编号接着数：历史里旧卡片的编号不会对上新的待确认操作，点它不会执行别的事。
func TestActionIDsAreNotReusedAfterRestart(t *testing.T) {
	store := openTestConversations(t)
	tools := &slowTools{}
	first := brain.NewConversationBook(store, brain.Options{}, quiet)
	activity := &activityRecorder{}
	textTurn(t, newTextSession(t, first, braintest.NewModel(t, braintest.Call("delete_note", map[string]any{"ids": []any{3}}), braintest.Say("点卡片。")), "", tools, activity),
		"删掉第 3 条记事", "主人")
	_, cards := activity.snapshot()
	old := cards[0]
	second := brain.NewConversationBook(store, brain.Options{}, quiet) // 发版重启
	if actionOpen(t, second, "主人", "", old.ActionID) {
		t.Fatal("刚重启时旧卡片应已失效")
	}
	textTurn(t, newTextSession(t, second, braintest.NewModel(t, braintest.Call("delete_calendar_event", map[string]any{"id": 88}), braintest.Say("点卡片。")), "", tools, activity),
		"把周五的体检删了", "主人")
	open := actionOpen(t, second, "主人", "", old.ActionID)
	textInput(t, newTextSession(t, second, braintest.NewModel(t, braintest.Say("好了。")), "", tools, activity),
		brain.TextInput{Person: "主人", Language: "zh", Decision: &brain.Decision{ActionID: old.ActionID, Confirm: true}})
	if got := tools.snapshot(); open || len(got) > 0 {
		t.Errorf("点的是「删记事」的旧卡片，执行的是：%v", got)
	}
}

// 同一次操作在两处同时确认：只执行一遍。
func TestConcurrentConfirmationsRunOnce(t *testing.T) {
	doubled := 0
	for range 100 {
		book := brain.NewConversationBook(nil, brain.Options{}, quiet)
		tools := &slowTools{}
		textTurn(t, newTextSession(t, book, braintest.NewModel(t, braintest.Call("delete_note", nil), braintest.Say("点卡片。")), "", tools, &activityRecorder{}), "删了", "主人")
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 2 {
			session := newTextSession(t, book, braintest.NewModel(t, braintest.Say("好。")), "", tools, nil)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = session.SubmitText(brain.TextInput{Person: "主人", Decision: &brain.Decision{ActionID: "act_1", Confirm: true}})
				for event := range session.Events() {
					if _, done := event.(realtimeproto.ResponseDone); done {
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		if len(tools.snapshot()) > 1 {
			doubled++
		}
	}
	if doubled > 0 {
		t.Error("一次确认执行了两遍")
	}
}

// 两个会话同时在答同一条对话：先收尾的只清自己那份「没收尾」的记录，另一边做过的工具在重启后照样接得上。
func TestEachSessionKeepsItsOwnOpenTurn(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	tools := &slowTools{}
	// 家里：记了一条、正在等模型说话
	voiceModel := braintest.NewModel(t, braintest.Call("save_note", map[string]any{"text": "车停在 C3"}), braintest.Reply{Hang: true})
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: voiceModel}, Synthesizer: oneSecondSynth{}, Conversations: book, Tools: tools}, brain.Options{})
	braintest.Speak(t, k.session, k.stream, braintest.Utterance{})
	braintest.Recognized(t, k.stream, braintest.Utterance{Text: "记一下车停在 C3", Speaker: "主人", SpeakerChecked: true})
	for {
		if record, ok, _ := store.LoadConversation("主人", ""); ok && len(record.OpenTurns) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// App 里在同一条对话说一句、答完
	textTurn(t, newTextSession(t, book, braintest.NewModel(t, braintest.Say("好。")), "", nil, nil), "在吗", "主人")
	// 这时服务端重启（不经收尾）：重新读
	record, _, _ := store.LoadConversation("主人", "")
	if len(record.OpenTurns) == 0 {
		t.Error("家里那一轮（已经记了一条）的记录被 App 那一轮的收尾清掉了")
	}
}

// 点卡片确认、操作执行完，模型还没说结果：这一轮已经先存了一份，这时重启也不会忘了做过。
func TestDecisionIsSavedBeforeTheReply(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	tools := &slowTools{}
	textTurn(t, newTextSession(t, book, braintest.NewModel(t, braintest.Call("delete_note", nil), braintest.Say("点卡片。")), "", tools, &activityRecorder{}), "删了", "主人")
	model := braintest.NewModel(t, braintest.Reply{Hang: true})
	app := newTextSession(t, book, model, "", tools, nil)
	_ = app.SubmitText(brain.TextInput{Person: "主人", Decision: &brain.Decision{ActionID: "act_1", Confirm: true}})
	for len(model.Requests()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	record, _, _ := store.LoadConversation("主人", "")
	if len(record.OpenTurns) == 0 {
		t.Error("操作已经执行，这时服务端重启的话历史里没有它")
	}
}

// App 里提出的待确认操作，在家里说同意不执行、说取消不作废；家里提出的，家里能确认。
func TestVoiceOnlyDecidesWhatWasAskedByVoice(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	tools := &slowTools{}
	activity := &activityRecorder{}
	textTurn(t, newTextSession(t, book, braintest.NewModel(t, braintest.Call("delete_note", nil), braintest.Say("点卡片。")), "", tools, activity), "删了", "主人")
	_, cards := activity.snapshot()
	asked := cards[0].ActionID
	home := newTalker(t, brain.Components{Front: brain.Agent{Model: braintest.NewModel(t,
		braintest.Call("confirm_action", map[string]any{"action_id": asked}), braintest.Say("要在 App 里点。"),
		braintest.Call("cancel_action", map[string]any{"action_id": asked}), braintest.Say("好，不做。"),
		braintest.Call("delete_calendar_event", map[string]any{"id": 1}), braintest.Say("要删吗？"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_2"}), braintest.Say("删好了。"))},
		Synthesizer: oneSecondSynth{}, Conversations: book, Tools: tools}, brain.Options{})
	home.owner("好")
	home.owner("算了")
	if got := tools.snapshot(); len(got) != 0 || !actionOpen(t, book, "主人", "", asked) {
		t.Fatalf("家里说的动了 App 里等着的操作：执行了 %v，还在等 = %v", got, actionOpen(t, book, "主人", "", asked))
	}
	home.owner("把那个日程删了")
	home.owner("对")
	if got := tools.snapshot(); len(got) != 1 {
		t.Errorf("家里提出的，家里应能确认：%v", got)
	}
}

// 每一轮记下从哪来：家里的记终端编号，App 里打的没有。
func TestTurnsRecordWhereTheyCameFrom(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	home := newTalker(t, brain.Components{Front: brain.Agent{Model: braintest.NewModel(t, braintest.Say("在。"))}, Synthesizer: oneSecondSynth{},
		Conversations: book, TerminalID: "t1"}, brain.Options{})
	home.owner("在吗")
	textTurn(t, newTextSession(t, book, braintest.NewModel(t, braintest.Say("在。")), "", nil, nil), "在吗", "主人")
	turns, err := store.ThreadTurns(t.Context(), "主人", "", 0, 10)
	if err != nil || len(turns) != 2 {
		t.Fatalf("%v %v", turns, err)
	}
	if turns[0].Via != brain.ViaTerminal || turns[0].TerminalID != "t1" || turns[1].Via != brain.ViaApp || turns[1].TerminalID != "" {
		t.Errorf("家里：%s %q；App：%s %q", turns[0].Via, turns[0].TerminalID, turns[1].Via, turns[1].TerminalID)
	}
}

// ownerOnlyToolbox 有一个只给本人的工具、一个平常的。
type ownerOnlyToolbox struct{}

func (ownerOnlyToolbox) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "list_alerts", Parameters: []byte(`{}`), ReadOnly: true, OwnerOnly: true}, {Name: "list_events", Parameters: []byte(`{}`), ReadOnly: true}}
}

func (ownerOnlyToolbox) Call(ctx context.Context, call brain.ToolCall) (string, error) {
	if call.Name == "list_events" && call.Arguments["mail"] == true { // 平常谁都看得到，这一次带着信的内容
		brain.NoteOwnerOnly(ctx)
	}
	return "结果：" + call.Name, nil
}

// 照着只给本人的结果说的话（边查边说的、最后的回答）：本人之后几轮照样看得到，没认出是本人的那句看不到；没用过这种工具的那一轮照常。
// 不进家里那条对话的摘要；App 里打字的对话只有本人看得到，摘要照写。按意思找也找不到。
func TestAnswersFromOwnerOnlyResultsAreHiddenFromOthers(t *testing.T) {
	store := openTestConversations(t)
	model := braintest.NewModel(t, braintest.Reply{Chunks: []string{"我看看。"}, ToolCalls: []brain.ToolCall{{ID: "1", Name: "list_events", Arguments: map[string]any{"mail": true}}}},
		braintest.Reply{Chunks: []string{"房东来过信，再看看日程。"}, ToolCalls: []brain.ToolCall{{ID: "2", Name: "list_events", Arguments: map[string]any{}}}}, braintest.Say("房东说下个月涨到九万。"),
		braintest.Call("list_events", nil), braintest.Say("明天看牙医。"), braintest.Say("好。"), braintest.Say("好。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model, MaxSteps: 4, RepeatLimit: 3, RepeatWindow: 4}, Tools: ownerOnlyToolbox{}, Synthesizer: oneSecondSynth{}, Conversations: brain.NewConversationBook(store, brain.Options{}, quiet),
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(0, 40) }}, brain.Options{})
	seen := func(i int) string {
		var all strings.Builder
		for _, message := range model.Requests()[i].Messages {
			all.WriteString(message.Text + "\n")
		}
		return all.String()
	}
	k.owner("有信吗")
	k.owner("明天呢")
	k.owner("接着说")
	k.owner2(braintest.Utterance{Text: "房东说什么", CheckFailed: true})
	if own := seen(5); !strings.Contains(own, "涨到九万") || !strings.Contains(own, "房东来过信") {
		t.Errorf("本人：%s", own)
	}
	other := seen(6)
	for _, private := range []string{"涨到九万", "房东来过信"} {
		if strings.Contains(other, private) {
			t.Errorf("没认出是本人的看到了「%s」：%s", private, other)
		}
	}
	if !strings.Contains(other, "明天看牙医") || !strings.Contains(other, "有信吗") {
		t.Errorf("别的照常：%s", other)
	}
	if err := braintest.CheckToolPairs(model.Requests()[6].Messages); err != nil {
		t.Error(err)
	}
	turns, err := store.TranscriptTurns(t.Context(), "主人", []int64{1, 2})
	if err != nil || len(turns) != 2 || strings.Contains(turns[0].Answered, "九万") || turns[0].Said != "有信吗" || turns[1].Answered != "明天看牙医。" {
		t.Errorf("按意思找到的：%+v %v", turns, err)
	}
}

// 只给本人的工具交回的结果：本人之后几轮照样看得到；没认出是本人的那句，调用还在、内容换成一句说明。重启以后（从库里读）也一样。
func TestResultsOfOwnerOnlyToolsAreHiddenFromOthers(t *testing.T) {
	store := openTestConversations(t)
	model := braintest.NewModel(t, braintest.Call("list_alerts", nil), braintest.Call("list_events", nil), braintest.Say("看过了。"), braintest.Say("好。"), braintest.Say("好。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model, MaxSteps: 4, RepeatLimit: 3, RepeatWindow: 4}, Tools: ownerOnlyToolbox{}, Synthesizer: oneSecondSynth{}, Conversations: brain.NewConversationBook(store, brain.Options{}, quiet),
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(0, 40) }}, brain.Options{})
	seen := func(i int) string {
		var all strings.Builder
		for _, message := range model.Requests()[i].Messages {
			all.WriteString(message.Text + "\n")
		}
		return all.String()
	}
	k.owner("怎么回事")
	k.owner("接着说")
	k.owner2(braintest.Utterance{Text: "刚才说的什么", CheckFailed: true})
	if own := seen(3); !strings.Contains(own, "结果：list_alerts") || !strings.Contains(own, "结果：list_events") {
		t.Errorf("本人：%s", own)
	}
	if other := seen(4); strings.Contains(other, "结果：list_alerts") || !strings.Contains(other, "只给主人本人看") || !strings.Contains(other, "结果：list_events") {
		t.Errorf("没认出是本人的：%s", other)
	}
	if err := braintest.CheckToolPairs(model.Requests()[4].Messages); err != nil {
		t.Error(err)
	}
}

// 只能跟本人说的「找你」：认出是本人的那一轮模型看得到；接着他的对话、声纹却没算出来的那句看不到是什么事。重启以后也一样。
func TestOwnerOnlyTurnsAreHiddenFromOthers(t *testing.T) {
	store := openTestConversations(t)
	secret := brain.OutreachMessage{Outreach: brain.Outreach{ID: "watch-3-9", Kind: "watch"}, Note: "盯着的 #3 来了新的信", Text: "「房东」来了 1 封新的信。", OwnerOnly: true}
	if err := brain.NewConversationBook(store, brain.Options{}, quiet).PutOutreach(t.Context(), "主人", secret); err != nil {
		t.Fatal(err)
	}
	if err := brain.NewConversationBook(store, brain.Options{}, quiet).PutOutreach(t.Context(), "主人",
		brain.OutreachMessage{Outreach: brain.Outreach{ID: "todo-1", Kind: "todo"}, Note: "要办的", Text: "该交电费了。"}); err != nil {
		t.Fatal(err)
	}
	model := braintest.NewModel(t, braintest.Say("好。"), braintest.Say("好。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: oneSecondSynth{}, Conversations: brain.NewConversationBook(store, brain.Options{}, quiet),
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(0, 40) }}, brain.Options{})
	seen := func(i int) string {
		var all strings.Builder
		for _, message := range model.Requests()[i].Messages {
			all.WriteString(message.Text + "\n")
		}
		return all.String()
	}
	k.owner("刚才响什么")
	k.owner2(braintest.Utterance{Text: "刚才响什么", CheckFailed: true})
	if first := seen(0); !strings.Contains(first, "「房东」来了 1 封") || !strings.Contains(first, "盯着的 #3") {
		t.Errorf("本人看得到：%s", first)
	}
	if second := seen(1); strings.Contains(second, "房东") || strings.Contains(second, "盯着的 #3") || !strings.Contains(second, "只能跟他本人说") || !strings.Contains(second, "该交电费了") {
		t.Errorf("没认出是本人的：%s", second)
	}
}
