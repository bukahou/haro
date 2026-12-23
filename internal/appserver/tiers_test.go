package appserver

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/spending"
)

// hardStub 是难题那一档的替身：别的账号不给用；refusal 不为 nil 时管理员也不给用。
type hardStub struct{ refusal error }

func (h *hardStub) AllowedToChoose(person string) error {
	if accounts.BillingAccountOf(person) != "" {
		return &brain.TierError{Block: brain.TierAdminOnly}
	}
	return nil
}

func (h *hardStub) AllowHard(_ context.Context, person string) error {
	if err := h.AllowedToChoose(person); err != nil {
		return err
	}
	return h.refusal
}

func (h *hardStub) SwitchCost(_ context.Context, _, thread string) (money.Amount, error) {
	if thread == "" {
		return money.Of(4, "JPY"), nil
	}
	return money.Of(60, "JPY"), nil
}

type tierFixture struct {
	fixture
	stub        *hardStub
	front, hard *braintest.Model
}

func newTierFixture(t *testing.T, front []braintest.Reply, hard ...braintest.Reply) tierFixture {
	t.Helper()
	f := tierFixture{stub: &hardStub{}, front: braintest.NewModel(t, front...), hard: braintest.NewModel(t, hard...)}
	f.fixture = newChatFixtureTiered(t, f.front, nil, func(parts *brain.Components) {
		parts.Hard, parts.HardGate = &brain.Agent{Name: "难题", Model: f.hard, MaxSteps: 4}, f.stub
	}, f.stub, func(options *Options) { options.Hard = f.stub })
	return f
}

// member 是另一个账号（不是管理员）的令牌。
func (f tierFixture) member(t *testing.T) string {
	t.Helper()
	_, code, err := f.store.CreateInvite(t.Context(), f.admin.ID, "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	account, err := f.store.ResolveLogin(t.Context(), "sub-member", "访客", code)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := f.store.IssueTokens(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	return pair.AccessToken
}

func (f tierFixture) newConversation(t *testing.T, body string) string {
	t.Helper()
	status, created := f.call(t, "POST", "/api/v1/conversations", f.adminKey.AccessToken, body)
	if status != http.StatusCreated {
		t.Fatalf("建对话：%d %v", status, created)
	}
	return created["conversation_id"].(string)
}

// 每条对话记着用哪一档：新的从日常开始，能改；单独一句能临时换；哪一档答的写在那一轮上，难题的带着要标的字。
func TestConversationTierOverHTTP(t *testing.T) {
	f := newTierFixture(t, []braintest.Reply{braintest.Say("日常一"), braintest.Say("日常二")}, braintest.Say("难题一"), braintest.Say("难题二"))
	key := f.adminKey.AccessToken
	id := f.newConversation(t, `{}`)
	path := "/api/v1/conversations/" + id
	f.stream(t, id, key, `{"text":"一"}`)
	f.stream(t, id, key, `{"text":"二","tier":"hard"}`) // 只这一句
	status, changed := f.call(t, "PATCH", path, key, `{"tier":"hard"}`)
	if status != 200 || changed["tier"] != "hard" {
		t.Fatalf("改用难题：%d %v", status, changed)
	}
	f.stream(t, id, key, `{"text":"三"}`)
	f.stream(t, id, key, `{"text":"四","tier":"daily"}`)
	_, page := f.call(t, "GET", path+"/turns", key, "")
	var got []string
	for _, turn := range page["turns"].([]any) {
		turn := turn.(map[string]any)
		text := turn["reply"].([]any)[0].(map[string]any)["text"].(string)
		label, _ := turn["tier_label"].(string)
		got = append(got, text+"/"+turn["tier"].(string)+"/"+label)
	}
	if want := "日常一/daily/ 难题一/hard/难题 难题二/hard/难题 日常二/daily/"; strings.Join(got, " ") != want {
		t.Errorf("各轮 = %q", strings.Join(got, " "))
	}
	if status, body := f.call(t, "PATCH", path, key, `{"tier":"最强"}`); status != 400 || problemErrors(body)["#/tier"] == "" {
		t.Errorf("不认得的一档要拒绝：%d %v", status, body)
	}
	if status, _ := f.stream(t, id, key, `{"text":"五","tier":"最强"}`); status != 400 {
		t.Errorf("说一句时写了不认得的一档：%d", status)
	}
	if status, body := f.call(t, "PATCH", "/api/v1/conversations/voice", key, `{"tier":"hard"}`); status != 409 || body["code"] != "conflict" {
		t.Errorf("语音那条固定日常：%d %v", status, body)
	}
	if hard := f.newConversation(t, `{"tier":"hard"}`); hard == "" {
		t.Error("新对话一开始就能选难题")
	}
}

// 选开关要的：每一档的名字、说明、能不能用、换过去大约多少钱。
func TestListAnswerTiers(t *testing.T) {
	f := newTierFixture(t, nil)
	key, id := f.adminKey.AccessToken, f.newConversation(t, `{}`)
	choices := func(query string) (map[string]any, []any) {
		status, body := f.call(t, "GET", "/api/v1/answer-tiers"+query, key, "", "Accept-Language", "zh")
		if status != 200 {
			t.Fatalf("%d %v", status, body)
		}
		return body, body["choices"].([]any)
	}
	body, list := choices("")
	hard := list[1].(map[string]any)
	if body["current"] != "daily" || len(list) != 2 || hard["label"] != "难题" || hard["available"] != true ||
		!strings.Contains(hard["switch_note"].(string), "第一句大约 4 日元") || list[0].(map[string]any)["switch_note"] != nil {
		t.Errorf("新对话：%v", body)
	}
	if _, list = choices("?conversation_id=" + id); !strings.Contains(list[1].(map[string]any)["switch_note"].(string), "60 日元") {
		t.Errorf("已有的对话按它有多长估：%v", list[1])
	}
	if body, _ = choices("?conversation_id=voice"); body["current"] != "daily" || body["can_change"] != false {
		t.Errorf("语音那条不能换：%v", body)
	}
	f.stub.refusal = &brain.TierError{Block: brain.TierBudgetReached, Values: map[string]string{"spent": "12000", "limit": "12000", "currency": "JPY"}}
	_, list = choices("?conversation_id=" + id)
	if hard = list[1].(map[string]any); hard["available"] != false || !strings.Contains(hard["reason"].(string), "12,000 日元") || hard["switch_note"] != nil {
		t.Errorf("到上限了：%v", hard)
	}
	if status, _ := f.call(t, "GET", "/api/v1/answer-tiers?conversation_id=nope", key, ""); status != 404 {
		t.Errorf("没有这条对话：%d", status)
	}
}

// 难题不给用时：还没开始答，错误码各不相同、写着说明，什么都没记，也没问任何模型。
func TestRefusedHardMessages(t *testing.T) {
	ledger, err := spending.OpenLedger(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	guard := spending.NewGuard(ledger, spending.Limits{Currency: "JPY", Monthly: money.Of(1, "JPY"), MonthlyRaise: money.Of(500, "JPY")}, money.SameCurrencyOnly{}, quietLogger)
	if err := ledger.Record(t.Context(), spending.Charge{Purpose: spending.PurposeChat, Cost: money.Of(1, "JPY")}); err != nil {
		t.Fatal(err)
	}
	overMonthly := guard.AllowPaidLLM(t.Context())
	f := newTierFixture(t, nil)
	key, id := f.adminKey.AccessToken, f.newConversation(t, `{"tier":"hard"}`)
	for _, test := range []struct {
		refusal error
		status  int
		code    string
		says    string
	}{
		{&brain.TierError{Block: brain.TierAdminOnly}, 403, "forbidden", "只有管理员能用"},
		{&brain.TierError{Block: brain.TierClosed}, 409, "hard_unavailable", "现在用不了"},
		{&brain.TierError{Block: brain.TierBudgetReached, Values: map[string]string{"spent": "1", "limit": "1", "currency": "JPY"}}, 409, "hard_budget_reached", "难题这个月已经花了"},
		{overMonthly, 409, "monthly_budget_reached", "换成日常跟我说一声"},
	} {
		f.stub.refusal = test.refusal
		status, body := f.call(t, "POST", "/api/v1/conversations/"+id+"/messages", key, `{"text":"难"}`, "Accept-Language", "zh")
		if detail, _ := body["detail"].(string); status != test.status || body["code"] != test.code || !strings.Contains(detail, test.says) {
			t.Errorf("%s：%d %v", test.code, status, body)
		}
	}
	if _, page := f.call(t, "GET", "/api/v1/conversations/"+id+"/turns", key, ""); len(page["turns"].([]any)) != 0 {
		t.Errorf("被拒的不该记进对话：%v", page)
	}
	if len(f.front.Requests())+len(f.hard.Requests()) != 0 {
		t.Error("被拒的不该问模型")
	}
}

// 别的账号：只看得到日常（App 不显示开关），选难题、单独一句用难题都是 403，不落成日常悄悄答。
func TestMembersCannotUseHard(t *testing.T) {
	f := newTierFixture(t, nil)
	key := f.member(t)
	if _, body := f.call(t, "GET", "/api/v1/answer-tiers", key, ""); len(body["choices"].([]any)) != 1 {
		t.Errorf("只该有日常：%v", body)
	}
	if status, body := f.call(t, "POST", "/api/v1/conversations", key, `{"tier":"hard"}`); status != 403 || body["code"] != "forbidden" {
		t.Errorf("建对话：%d %v", status, body)
	}
	_, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	path := "/api/v1/conversations/" + created["conversation_id"].(string)
	for method, at := range map[string]string{"PATCH": path, "POST": path + "/messages"} {
		if status, body := f.call(t, method, at, key, `{"text":"难","tier":"hard"}`); status != 403 || body["code"] != "forbidden" {
			t.Errorf("%s %s：%d %v", method, at, status, body)
		}
	}
	if len(f.front.Requests())+len(f.hard.Requests()) != 0 {
		t.Error("不该问模型")
	}
}

// 正在想：写明认得的客户端隔一会儿收到一次；没写明的收不到这个事件。
func TestThinkingEvents(t *testing.T) {
	think := braintest.Reply{Thinks: true, Chunks: []string{"答"}, Delay: 50 * time.Millisecond}
	f := newTierFixture(t, nil, think, think)
	id := f.newConversation(t, `{"tier":"hard"}`)
	kinds := func(path string) string {
		_, events := f.events(t, path, f.adminKey.AccessToken, `{"text":"难"}`)
		var types []string
		for _, event := range events {
			types = append(types, event["type"].(string))
			if event["type"] == "thinking" && (event["label"] == "" || event["elapsed_seconds"] != 0.0) {
				t.Errorf("正在想：%v", event)
			}
		}
		return strings.Join(types, " ")
	}
	if got := kinds("/api/v1/conversations/" + id + "/messages?blocks=thinking"); got != "started thinking text done" {
		t.Errorf("写明认得：%s", got)
	}
	if got := kinds("/api/v1/conversations/" + id + "/messages"); got != "started text done" {
		t.Errorf("没写明的：%s", got)
	}
}

// 想了很久、客户端不认得 thinking：改发注释行（中间的代理不当成断了），不发事件。
func TestLongThinkingKeepsOldStreamsAlive(t *testing.T) {
	server := &Server{texts: textsOf(t), logger: quietLogger}
	events := make(chan chat.Event, 3)
	for _, elapsed := range []time.Duration{time.Second, quietStreamAfter} {
		events <- chat.Event{Type: chat.EventThinking, Elapsed: elapsed}
	}
	close(events)
	recorder := httptest.NewRecorder()
	server.streamEvents(recorder, t.Context(), events, eventWriter{server: server})
	scanner, lines := bufio.NewScanner(strings.NewReader(recorder.Body.String())), []string{}
	for scanner.Scan() {
		if scanner.Text() != "" {
			lines = append(lines, scanner.Text())
		}
	}
	if len(lines) != 1 || lines[0] != ":" {
		t.Errorf("写出的行 = %q", lines)
	}
}

// 看过的网页和引用到的是同一种块，用 sources_kind 分开、标题写好；看过的没有 passages。
func TestConsultedSourcesBlock(t *testing.T) {
	f := newTierFixture(t, nil)
	writer := (&Server{texts: textsOf(t), logger: quietLogger}).turnWriter(t.Context(), f.admin, &[]string{blockSources})
	page := brain.Source{Kind: brain.SourceWeb, URL: "https://a.example/1", Title: "甲"}
	cited := &brain.Citations{Sources: []brain.Source{page}, Passages: []brain.CitedPassage{{Start: 0, End: 3, Sources: []int{0}}}}
	for kind, message := range map[string]brain.ChatMessage{sourcesConsulted: {Role: brain.RoleAssistant, Text: "答", Consulted: []brain.Source{page}},
		sourcesCited: {Role: brain.RoleAssistant, Text: "答", Citations: cited}} {
		turn := writer.turn(t.Context(), "t", conversationstore.RecordedTurn{Seq: 1, Messages: []brain.ChatMessage{message}})
		if len(turn.Reply) != 2 {
			t.Fatalf("%s：%+v", kind, turn.Reply)
		}
		block := turn.Reply[1]
		if deref(block.SourcesKind) != kind || deref(block.SourcesLabel) == "" || (*block.Sources)[0].Title != "甲" || (turn.Reply[0].Passages != nil) != (kind == sourcesCited) {
			t.Errorf("%s：%+v", kind, turn.Reply)
		}
	}
}
