package brain_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// activityRecorder 记下打字会话报告的事（工具开始、做完、卡片）。
type activityRecorder struct {
	mu        sync.Mutex
	events    []string
	cards     []brain.Card
	revisions []brain.RevisionOutcome
	sources   []brain.TurnSources
	failures  []brain.AnswerFailure
	thinking  []bool // 开始想 = true，不想了 = false（连着一样的只记一次）
}

func (a *activityRecorder) Thinking(since time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last := len(a.thinking) - 1; (last < 0 && !since.IsZero()) || (last >= 0 && a.thinking[last] == since.IsZero()) {
		a.thinking = append(a.thinking, !since.IsZero())
	}
}

func (a *activityRecorder) AnswerFailed(failure brain.AnswerFailure) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failures = append(a.failures, failure)
}

func (a *activityRecorder) ToolStarted(callID, label string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, "start "+callID+" "+label)
}

func (a *activityRecorder) ToolFinished(callID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, "finish "+callID)
}

func (a *activityRecorder) SourcesCited(sources brain.TurnSources) {
	a.sources = append(a.sources, sources)
}

func (a *activityRecorder) RevisionSettled(outcome brain.RevisionOutcome) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revisions = append(a.revisions, outcome)
}

func (a *activityRecorder) CardShown(card brain.Card) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cards = append(a.cards, card)
}

func (a *activityRecorder) snapshot() ([]string, []brain.Card) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.events), slices.Clone(a.cards)
}

// actionOpen 判断那次操作还在等确认。
func actionOpen(t *testing.T, book *brain.ConversationBook, person, thread, actionID string) bool {
	t.Helper()
	action, ok, err := book.Confirmation(person, thread, actionID)
	if err != nil {
		t.Fatal(err)
	}
	return ok && action.StateAt(time.Now()) == brain.ConfirmationOpen
}

// textInput 在打字会话里交一句（可以是点卡片的决定），收事件直到这一轮结束。
func textInput(t *testing.T, session *brain.Session, input brain.TextInput) []realtimeproto.ServerEvent {
	t.Helper()
	if err := session.SubmitText(input); err != nil {
		t.Fatal(err)
	}
	var events []realtimeproto.ServerEvent
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event := <-session.Events():
			events = append(events, event)
			if _, done := event.(realtimeproto.ResponseDone); done {
				return events
			}
		case <-timeout:
			t.Fatalf("这一轮没结束：%v", events)
		}
	}
}

// 打字会话：每个工具开始、做完都告诉 App（带给人看的说明）；语音会话不设 Activity，不受影响。
func TestTextSessionReportsToolActivity(t *testing.T) {
	model := braintest.NewModel(t, searchCarSpot, braintest.Say("车停在C3的7号位。"))
	activity := &activityRecorder{}
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &fakeToolbox{}, Thread: "t1",
		TextOnly: true, Activity: activity}, brain.Options{MaxHistoryTurn: 6}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	textInput(t, session, brain.TextInput{Text: "车停在哪", Person: "主人", Language: "zh"})
	events, cards := activity.snapshot()
	if len(events) != 2 || !strings.HasPrefix(events[0], "start ") || !strings.HasSuffix(events[0], " 用工具") ||
		events[1] != "finish "+strings.Fields(events[0])[1] || len(cards) != 0 {
		t.Errorf("工具开始（没配说明的用通用的一句）、做完：%v %v", events, cards)
	}
}

// 打字会话里的确认：会破坏的调用存下、出一张确认卡片；模型不能代为确认（不给它 confirm_action，调用了也拒绝），
// 主人在卡片上点了确认才按存下的参数执行；卡片记在历史里那次结果上。
func TestTextSessionConfirmsOnlyFromCard(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	book := brain.NewConversationBook(store, brain.Options{MaxHistoryTurn: 6}, quiet)
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("要删掉第 3 条吗？点卡片确认。"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("要在卡片上点确认才行。"),
		braintest.Say("删好了。"))
	toolbox := &fakeToolbox{}
	turn := func(input brain.TextInput) *activityRecorder { // 每一句开一个打字会话（和 App 一样），对话簿共用
		activity := &activityRecorder{}
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: toolbox, Thread: "t1",
			TextOnly: true, Activity: activity, Conversations: book}, brain.Options{MaxHistoryTurn: 6}, quiet)
		t.Cleanup(func() { _ = session.Close() })
		textInput(t, session, input)
		return activity
	}

	asked := turn(brain.TextInput{Text: "把第 3 条删了", Person: "主人", Language: "zh"})
	_, cards := asked.snapshot()
	if len(cards) != 1 || cards[0].Kind != brain.CardConfirmation || cards[0].ActionID != "act_1" || cards[0].Tool != "delete_note" ||
		cards[0].ExpiresAt.IsZero() {
		t.Fatalf("应出一张确认卡片：%+v", cards)
	}
	if names := model.Requests()[0].ToolNames(); slices.Contains(names, "confirm_action") || !slices.Contains(names, "cancel_action") {
		t.Errorf("打字会话不给模型确认、照样给取消：%v", names)
	}
	if note := toolResultOf(t, model.Requests()[1])["note"].(string); !strings.Contains(note, "卡片") {
		t.Errorf("要告诉模型请主人点卡片：%q", note)
	}
	if !actionOpen(t, book, "主人", "t1", "act_1") {
		t.Error("问完之后那次操作应还在等确认")
	}

	turn(brain.TextInput{Text: "嗯，删吧", Person: "主人", Language: "zh"})
	if len(toolbox.called()) != 0 {
		t.Fatal("打字说同意不算：模型调用 confirm_action 应被拒绝")
	}
	if refused := toolResultOf(t, model.Requests()[3]); refused["status"] != "refused" {
		t.Errorf("模型代为确认应被拒绝：%v", refused)
	}

	turn(brain.TextInput{Person: "主人", Language: "zh", Decision: &brain.Decision{ActionID: "act_1", Confirm: true}})
	if got := toolbox.called(); !slices.Equal(got, []string{"delete_note"}) {
		t.Fatalf("点了卡片上的确认应执行：%v", got)
	}
	if done := toolResultOf(t, model.Requests()[4]); done["status"] != "done" {
		t.Errorf("执行结果应交给模型去说：%v", done)
	}
	if actionOpen(t, book, "主人", "t1", "act_1") {
		t.Error("确认过的卡片不该还能点")
	}
	record, ok, _ := store.LoadConversation("主人", "t1")
	if !ok || len(record.History) != 3 {
		t.Fatalf("三轮都应记进历史：%+v", record)
	}
	var carded *brain.Card
	for _, message := range record.History[0].Messages {
		if message.Card != nil {
			carded = message.Card
		}
	}
	if carded == nil || carded.ActionID != "act_1" {
		t.Errorf("确认卡片应记在那次结果上：%+v", record.History[0].Messages)
	}
	if said := record.History[2].Messages[0]; said.Role != brain.RoleUser || said.Text != "确认" {
		t.Errorf("点了确认记成主人说的「确认」：%+v", said)
	}
}

// 点卡片上的取消：作废那次操作，不执行。
func TestTextSessionCancelFromCard(t *testing.T) {
	book := brain.NewConversationBook(nil, brain.Options{MaxHistoryTurn: 6}, quiet)
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("要删掉吗？"), braintest.Say("好，不删了。"))
	toolbox := &fakeToolbox{}
	for _, input := range []brain.TextInput{
		{Text: "删掉第 3 条", Person: "主人", Language: "zh"},
		{Person: "主人", Language: "zh", Decision: &brain.Decision{ActionID: "act_1"}},
	} {
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: toolbox, Thread: "t1",
			TextOnly: true, Activity: &activityRecorder{}, Conversations: book}, brain.Options{MaxHistoryTurn: 6}, quiet)
		t.Cleanup(func() { _ = session.Close() })
		textInput(t, session, input)
	}
	if len(toolbox.called()) != 0 || actionOpen(t, book, "主人", "t1", "act_1") {
		t.Errorf("取消了就不执行、卡片也不能再点：%v", toolbox.called())
	}
	if cancelled := toolResultOf(t, model.Requests()[2]); cancelled["status"] != "cancelled" {
		t.Errorf("作废的结果应交给模型去说：%v", cancelled)
	}
}

// 工具给人看的说明：配了的按语言填上参数（没给的参数连同冒号去掉）；没配的用工具声明的标题，再没有就是通用的一句。
func TestToolLabel(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		language string
		call     brain.ToolCall
		title    string
		want     string
	}{
		{"zh", brain.ToolCall{Name: "web_search", Arguments: map[string]any{"query": "横滨 天气"}}, "", "搜索：横滨 天气"},
		{"zh", brain.ToolCall{Name: "get_weather"}, "", "查天气"},
		{"ja", brain.ToolCall{Name: "web_search", Arguments: map[string]any{"query": "横浜"}}, "", "検索：横浜"},
		{"ko", brain.ToolCall{Name: "list_calendar"}, "", "查日程"}, // 没有这种语言：用默认语言
		{"zh", brain.ToolCall{Name: "read_web_pages", Arguments: map[string]any{"focus": "营业时间",
			"urls": []any{"https://a.example.com/x?q=1", "https://a.example.com/y", "https://b.example.com/"}}}, "", "读网页：a.example.com、b.example.com：营业时间"},
		{"zh", brain.ToolCall{Name: "read_web_pages", Arguments: map[string]any{"urls": []any{"不是网址"}}}, "", "读网页"},
		{"zh", brain.ToolCall{Name: "cluster_status"}, "集群状态", "集群状态"},
		{"en", brain.ToolCall{Name: "cluster_status"}, "", "Using a tool"},
	}
	for _, c := range cases {
		if got := phrases.ToolLabel(c.language, c.call, c.title); got != c.want {
			t.Errorf("%s %s：%q，应为 %q", c.language, c.call.Name, got, c.want)
		}
	}
}

// researchToolbox 的 start_research 像派调查的工具一样报告一张卡片，记下主人看不看得到。
type researchToolbox struct{ sawCards bool }

func (r *researchToolbox) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "start_research", Parameters: json.RawMessage(`{}`)}}
}

func (r *researchToolbox) Call(ctx context.Context, _ brain.ToolCall) (string, error) {
	r.sawCards = brain.OwnerSeesCards(ctx)
	brain.ShowCard(ctx, brain.Card{Kind: brain.CardResearch, TaskID: 7, Question: "A 和 B 哪个好"})
	return `{"id":7}`, nil
}

// 工具执行时报告的卡片：发给 App，也记进历史里那次结果上（重新打开对话还在）。语音会话里照样记进历史（App 里打开看得到），但工具知道
// 主人这时看不到，不跟他说卡片。
func TestToolReportedCard(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	book := brain.NewConversationBook(store, brain.Options{MaxHistoryTurn: 6}, quiet)
	model := braintest.NewModel(t, braintest.Call("start_research", map[string]any{"question": "A 和 B 哪个好"}), braintest.Say("开始查了。"))
	toolbox, activity := &researchToolbox{}, &activityRecorder{}
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: toolbox, Thread: "t1",
		TextOnly: true, Activity: activity, Conversations: book}, brain.Options{MaxHistoryTurn: 6}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	textInput(t, session, brain.TextInput{Text: "帮我查查 A 和 B 哪个好", Person: "主人", Language: "zh"})
	events, cards := activity.snapshot()
	if !toolbox.sawCards || len(cards) != 1 || cards[0].TaskID != 7 || !strings.HasSuffix(events[0], "派后台调查：A 和 B 哪个好") {
		t.Fatalf("卡片和工具说明：%v %+v", events, cards)
	}
	record, _, _ := store.LoadConversation("主人", "t1")
	found := false
	for _, message := range record.History[0].Messages {
		found = found || message.Card != nil && message.Card.TaskID == 7
	}
	if !found {
		t.Errorf("卡片应记进历史：%+v", record.History[0].Messages)
	}

	voice := &researchToolbox{}
	k, _ := homeTalker(t, book, voice, braintest.Call("start_research", map[string]any{}), braintest.Say("好。"))
	k.owner("帮我查查")
	home, _, _ := store.LoadConversation("主人", brain.VoiceThread)
	if cards := cardsIn(home); voice.sawCards || len(cards) != 1 || cards[0].TaskID != 7 {
		t.Errorf("家里说的：主人看得到 %v，记下的卡片 %+v", voice.sawCards, cards)
	}
}

// cardsIn 是一份对话里记下的调查、确认卡片。
func cardsIn(record brain.ConversationRecord) []brain.Card {
	var cards []brain.Card
	for _, turn := range record.History {
		for _, message := range turn.Messages {
			if message.Card != nil {
				cards = append(cards, *message.Card)
			}
		}
	}
	return cards
}

// changingToolbox 的 tidy 做两次改动、各报一张卡片，look 只读，broken 做不成，lost 没等到结果，delete 每次都要确认。
type changingToolbox struct{}

func (changingToolbox) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "tidy"}, {Name: "look", ReadOnly: true}, {Name: "broken"}, {Name: "lost"}, {Name: "delete", RequiresConfirmation: true}}
}

func (changingToolbox) Call(ctx context.Context, call brain.ToolCall) (string, error) {
	change := func(id string) {
		brain.ShowCard(ctx, brain.Card{Kind: brain.CardChange, Change: brain.ChangeRef{ID: id, Kind: "memory", Action: "deleted"}})
	}
	switch call.Name {
	case "tidy":
		change("c1")
		change("c2")
	case "broken":
		return "", errors.New("没做成")
	case "lost":
		return "", fmt.Errorf("没等到：%w", brain.ErrOutcomeUnknown)
	case "delete":
		change("c3")
	}
	return `{}`, nil
}

// 一次调用做的几次改动各出一张卡片，历史里只记编号；改过东西的调用另外标出来（没等到结果的也算，只读的、没做成的不算）。
// 点了确认才做的，改动记在确认那次调用上。
func TestChangesAreKeptWithTheCall(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	model := braintest.NewModel(t, braintest.Reply{ToolCalls: []brain.ToolCall{{Name: "tidy"}, {Name: "look"}, {Name: "broken"}, {Name: "lost"}}}, braintest.Say("好了。"),
		braintest.Call("delete", nil), braintest.Say("点一下确认。"), braintest.Say("删了。"))
	turn := func(input brain.TextInput) []brain.Card {
		activity := &activityRecorder{}
		session := newTextSession(t, book, model, "t1", changingToolbox{}, activity)
		input.Person, input.Language = "主人", "zh"
		textInput(t, session, input)
		_, cards := activity.snapshot()
		return cards
	}
	if cards := turn(brain.TextInput{Text: "收拾一下"}); len(cards) != 2 || cards[0].Change.ID != "c1" || cards[1].Change.ID != "c2" {
		t.Errorf("一次调用两次改动，两张卡片：%+v", cards)
	}
	turn(brain.TextInput{Text: "删了吧"})
	if cards := turn(brain.TextInput{Decision: &brain.Decision{ActionID: "act_1", Confirm: true}}); len(cards) != 1 || cards[0].Change.ID != "c3" {
		t.Errorf("确认以后做的改动：%+v", cards)
	}
	record, _, _ := store.LoadConversation("主人", "t1")
	got := map[string]string{}
	for _, turn := range record.History {
		for _, message := range turn.Messages {
			if message.Role == brain.RoleTool {
				got[message.ToolName] = fmt.Sprintf("%v %v", message.Changed, message.Changes)
			}
		}
	}
	want := map[string]string{"tidy": "true [{c1 memory deleted} {c2 memory deleted}]", "look": "false []", "broken": "false []", "lost": "true []",
		"delete": "false []", "confirm_action": "true [{c3 memory deleted}]"}
	if !maps.Equal(got, want) {
		t.Errorf("历史里记的：%v\n应为 %v", got, want)
	}
}

// 每一轮记下怎么结束的；没有回答时系统补的说明标出来（不是 haro 说的）。没收尾就重启的算出错。
func TestTurnsRecordHowTheyEnded(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	model := braintest.NewModel(t, braintest.Say("晴。"), braintest.Reply{Chunks: []string{"很长很长"}, Truncated: true}, braintest.Reply{Err: errors.New("坏了")},
		braintest.Reply{Hang: true})
	for _, text := range []string{"天气", "讲个长的", "坏的"} {
		textInput(t, newTextSession(t, book, model, "t1", &fakeToolbox{}, nil), brain.TextInput{Text: text, Person: "主人", Language: "zh"})
	}
	stopped := newTextSession(t, book, model, "t1", &fakeToolbox{}, nil)
	if err := stopped.SubmitText(brain.TextInput{Text: "停", Person: "主人", Language: "zh"}); err != nil {
		t.Fatal(err)
	}
	for len(model.Requests()) < 4 {
		time.Sleep(time.Millisecond)
	}
	if !book.Answering("主人", "t1") || book.Answering("主人", brain.VoiceThread) {
		t.Error("正在答的是 t1 这条")
	}
	if record, _, _ := store.LoadConversation("主人", "t1"); len(record.OpenTurns) != 1 || record.OpenTurns[0].Ending != brain.EndingFailed {
		t.Errorf("还没收尾的先按中途重启存着：%+v", record.OpenTurns)
	}
	if err := stopped.Send(t.Context(), realtimeproto.ResponseCancel{}); err != nil {
		t.Fatal(err)
	}
	braintest.CollectUntilDone(t, stopped)
	if book.Answering("主人", "t1") {
		t.Error("答完了")
	}
	turns, err := store.ThreadTurns(t.Context(), "主人", "t1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, turn := range turns {
		got = append(got, fmt.Sprint(turn.Ending, " ", turn.Messages[len(turn.Messages)-1].StandIn))
	}
	if want := []string{"completed false", "incomplete false", "failed true", "stopped true"}; !slices.Equal(got, want) {
		t.Errorf("得到 %v，应为 %v", got, want)
	}
}
