package brain_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/reminders"
)

// accountOf 是测试里的分账号：account: 开头的各是一个账号，其余是管理员家的。
func accountOf(person string) string {
	if id, ok := strings.CutPrefix(person, "account:"); ok {
		id, _, _ = strings.Cut(id, "/")
		return id
	}
	return ""
}

// 别的账号的人（只用 App）建一条日程，到点不在管理员家的终端说；管理员自己的照说（对照）。接真的日历、提醒调度、提示中转。
func TestRemindersStayInTheirAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	hub := brain.NewNoticeHub()
	hub.UseAccounts(accountOf)
	store, err := reminders.OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	scheduler := reminders.NewScheduler(store, hub, reminders.SchedulerOptions{Now: clock}, quiet)
	events, err := calendar.OpenStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	phrases, _ := brain.LoadPhrases("")
	service := calendar.NewService(events, calendar.Options{Scheduler: scheduler, Phrases: phrases.Say,
		Location: time.Local, Logger: quiet, Now: clock})
	scheduler.UseEvents(service)

	book := brain.NewConversationBook(nil, brain.Options{}, quiet)
	admin := newTalker(t, brain.Components{Front: brain.Agent{Model: braintest.NewModel(t, braintest.Say("在。"))}, Synthesizer: fakeSynthesizer{},
		Notices: hub, Conversations: book}, brain.Options{}) // 管理员家里的终端：Residents 是零值
	admin.owner("在吗") // 管理员自己刚在这台说过话
	admin.hasSpeaker()

	if _, err := service.Create(t.Context(), "account:b", calendar.Input{Title: "B 的私事：下午三点去复查", Start: now.Add(time.Hour), End: now.Add(2 * time.Hour),
		Alerts: []time.Duration{0}, AlertTerminal: true, AlertPhone: true, Language: "zh"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(time.Hour + time.Second)
	mu.Unlock()
	if _, err := service.Create(t.Context(), "主人", calendar.Input{Title: "该吃药了", Start: now.Add(time.Second), End: now.Add(time.Minute),
		Alerts: []time.Duration{0}, AlertTerminal: true, Language: "zh"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	go scheduler.Run(t.Context())
	braintest.Expect[realtimeproto.ResponseCreated](t, admin.session)
	if spoken := braintest.Spoken(braintest.CollectUntilDone(t, admin.session)); spoken != "该吃药了" { // 先到点的是别的账号那条
		t.Errorf("管理员家的终端说的是 %q", spoken)
	}
}

// 反过来：谁都还没说过话时，管理员的提醒只找管理员家的终端；一台都没有就交不出去（之后补说），不去别人家。
func TestAnnouncementWaitsForAnOwnTerminal(t *testing.T) {
	hub := brain.NewNoticeHub()
	hub.UseAccounts(accountOf)
	parts := brain.Components{Front: brain.Agent{Model: braintest.NewModel(t)}, Synthesizer: fakeSynthesizer{}, Notices: hub}
	home := newTalker(t, parts, brain.Options{})
	home.hasSpeaker()
	time.Sleep(2 * time.Millisecond)
	parts.Residents = brain.Residents{Owner: "account:b", Guest: "account:b/guest"}
	newTalker(t, parts, brain.Options{}).hasSpeaker() // 别的账号的终端后连上
	reminder := brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "主人", Text: "该去医院复查了"}
	if !hub.Announce(reminder) {
		t.Fatal("管理员家的终端在线，应交得出去")
	}
	braintest.Expect[realtimeproto.ResponseCreated](t, home.session)
	if spoken := braintest.Spoken(braintest.CollectUntilDone(t, home.session)); spoken != "该去医院复查了" {
		t.Errorf("管理员家的终端说的是 %q", spoken)
	}
	_ = home.session.Close()
	if hub.Announce(reminder) || hub.Notify("主人", realtimeproto.HaroNotice{Kind: realtimeproto.NoticeResearchDone}) != 0 {
		t.Error("管理员家没有终端在线时，提醒、提示音交到了别的账号的终端")
	}
	if !hub.Announce(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: "account:b", Text: "你的"}) {
		t.Error("别的账号自己的提醒应能在他自己的终端说")
	}
}

// 两户人家同时叫唤醒词：各算各的，都叫得醒，也不用等对方。
func TestWakeArbitrationIsPerAccount(t *testing.T) {
	arbiter := brain.NewWakeArbiter(200 * time.Millisecond)
	open := func(residents brain.Residents) *talker {
		voice := braintest.NewVoice()
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: braintest.NewModel(t)}), Synthesizer: fakeSynthesizer{},
			Streaming: voice, WakeArbiter: arbiter, Residents: residents}, brain.Options{}, quiet)
		t.Cleanup(func() { _ = session.Close() })
		return &talker{t: t, session: session, stream: braintest.Open(t, session, voice, realtimeproto.SessionUpdate{WakeWord: true})}
	}
	a, b := open(brain.Residents{}), open(brain.Residents{Owner: "account:b", Guest: "account:b/guest"})
	a.stream.Emit(realtimeproto.HaroWakeWordDetected{Keyword: "哈罗", Score: 0.9})
	b.stream.Emit(realtimeproto.HaroWakeWordDetected{Keyword: "哈罗", Score: 0.6})
	time.Sleep(400 * time.Millisecond)
	woke := map[string]bool{}
	for name, k := range map[string]*talker{"管理员家": a, "B 家": b} {
		select {
		case event := <-k.session.Events():
			_, woke[name] = event.(realtimeproto.HaroWakeWordDetected)
		default:
		}
	}
	if !woke["管理员家"] || !woke["B 家"] {
		t.Error("两户人家同时叫，只有一家叫醒")
	}
}

// householdProfile 是这家人的资料。
type householdProfile struct{}

func (householdProfile) Profile(string) string { return "家里的门牌：3-1-1" }

// 别的账号的本人（登记过声纹）到管理员家说话：算访客 —— 能聊天，不能确认危险的操作、提高上限，看不到这家人的资料；
// 说的话哪里都不存。
func TestOtherAccountIsAVisitorAtHome(t *testing.T) {
	voice := accounts.VoiceprintNameOf("account:b")
	limit := &fakeCap{}
	model := braintest.NewModel(t, braintest.Call("raise_monthly_cap", nil), braintest.Say("这个要家里人来。"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("不行。"))
	store := openTestConversations(t)
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, MonthlyCap: limit, Profiles: householdProfile{},
		Residents: brain.Residents{OtherAccount: accounts.IsAccountVoiceprint}, Conversations: brain.NewConversationBook(store, brain.Options{}, quiet)},
		brain.Options{MonthlyRaise: money.Of(500, "JPY")})
	for _, text := range []string{"把上限提高一点", "好"} {
		braintest.Ask(t, k.session, k.stream, braintest.Utterance{Text: text, Speaker: voice, SpeakerChecked: true})
	}
	if limit.count() != 0 {
		t.Error("提高了管理员的上限")
	}
	if prompt := model.Requests()[0].Messages[0].Text; strings.Contains(prompt, "3-1-1") {
		t.Error("提示词里带着这家人的资料")
	}
	for _, person := range []string{brain.VisitorPerson, voice, "account:b", brain.SharedPerson} {
		if _, found, err := store.LoadConversation(person, ""); err != nil || found {
			t.Errorf("%q 名下存下了访客的话（%v）", person, err)
		}
	}
}

// 访客说的话只留到这次醒着说完：同一位接着说时记得；换了一位、睡过一次之后就不知道了。只给不碰这家人数据的工具。
func TestVisitorsDoNotHearEachOther(t *testing.T) {
	const secret = "我下周要去做手术，先别告诉别人"
	model := braintest.NewModel(t, braintest.Say("好。"), braintest.Say("你刚说过。"), braintest.Say("不知道。"), braintest.Say("好。"), braintest.Say("不知道。"))
	tools := &namedTools{names: []string{"get_weather", "search_notes", "delete_note"}}
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Tools: tools, VisitorTools: []string{"get_weather"},
		Residents: brain.Residents{OtherAccount: accounts.IsAccountVoiceprint}, Conversations: brain.NewConversationBook(nil, brain.Options{}, quiet)},
		brain.Options{})
	ask := func(text, account string) string { // 返回交给模型的全部内容
		t.Helper()
		braintest.Ask(t, k.session, k.stream, braintest.Utterance{Text: text, Speaker: accounts.VoiceprintNameOf(account), SpeakerChecked: true})
		requests := model.Requests()
		last := requests[len(requests)-1]
		for _, spec := range last.Tools {
			if spec.Name != "get_weather" {
				t.Errorf("给访客的工具里有 %s", spec.Name)
			}
		}
		var all strings.Builder
		for _, message := range last.Messages {
			all.WriteString(message.Text)
		}
		return all.String()
	}
	ask(secret, "account:b")
	if !strings.Contains(ask("我刚才说什么来着", "account:b"), secret) {
		t.Error("同一位接着说，应记得")
	}
	if strings.Contains(ask("刚才那个人说了什么", "account:c"), secret) {
		t.Error("换了一位访客，却带着前一位说的")
	}
	ask(secret, "account:b")
	k.stream.Emit(realtimeproto.HaroWakeWordState{Awake: false})
	braintest.Expect[realtimeproto.HaroWakeWordState](t, k.session)
	if strings.Contains(ask("我刚才说什么来着", "account:b"), secret) {
		t.Error("睡过一次之后还记得")
	}
}

// namedTools 是只有名字的工具箱。
type namedTools struct{ names []string }

func (n *namedTools) Specs() []brain.ToolSpec {
	var specs []brain.ToolSpec
	for _, name := range n.names {
		specs = append(specs, brain.ToolSpec{Name: name, Parameters: []byte(`{}`)})
	}
	return specs
}
func (*namedTools) Call(context.Context, brain.ToolCall) (string, error) { return "", nil }

// hasSpeaker 是终端报了设备、有音箱：主动开口只交给放得出声的终端。
func (k *talker) hasSpeaker() {
	k.send(realtimeproto.HaroTerminalDevices{Microphone: "麦克风", Speaker: "音箱"})
}

// 有人在终端上说了话、听到了字、认出是谁以后告诉登记的那一处（要紧的提醒据此算应了）；只听到标点的（一声响动）不算，声纹算不出也一样；
// 不是登记的人、打字的不算。
func TestHubTellsWhoSaidWords(t *testing.T) {
	var spoke []string
	hub := brain.NewNoticeHub()
	hub.OnSpoke(func(person string) { spoke = append(spoke, person) })
	parts := brain.Components{Notices: hub, Synthesizer: fakeSynthesizer{}, Front: brain.Agent{Model: &fakeModel{tokens: []string{"好。"}}}}
	home := newTalker(t, parts, brain.Options{})
	for _, c := range []struct {
		what string
		said braintest.Utterance
		want []string
	}{
		{"本人说了话", braintest.Utterance{Text: "几点了", Speaker: "主人", SpeakerChecked: true}, []string{"主人"}},
		{"一声响动，声纹算不出", braintest.Utterance{Text: "。", CheckFailed: true}, nil},
		{"一声响动，算出是本人", braintest.Utterance{Text: "…？", Speaker: "主人", SpeakerChecked: true}, nil},
		{"接着说的一句太短，声纹算不出", braintest.Utterance{Text: "好", CheckFailed: true}, []string{"主人"}},
		{"不是登记的人", braintest.Utterance{Text: "你好", SpeakerChecked: true}, nil},
	} {
		spoke = nil
		braintest.Done(t, braintest.Ask(t, home.session, home.stream, c.said))
		if !slices.Equal(spoke, c.want) {
			t.Errorf("%s：%q，应是 %q", c.what, spoke, c.want)
		}
	}
}
