package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/briefing"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
)

// reachedOut 往两个人的主对话里各放几条「haro 找你」：主人的是提醒、催（只有一件）、调查，夹着平常的一轮。
func reachedOut(t *testing.T, f fixture, member string) {
	t.Helper()
	todo := outreach.TodoMessage(time.Unix(1_800_000_000, 0))
	todo.Target.ID = "5"
	turn := func(seq int, message *brain.Outreach, text string) brain.ConversationTurn {
		return brain.ConversationTurn{Seq: seq, At: time.Unix(1_800_000_000+int64(seq), 0), Outreach: message, Ending: brain.EndingCompleted,
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "附注", Synthetic: true}, {Role: brain.RoleAssistant, Text: "[温柔]" + text}}}
	}
	talk := brain.ConversationTurn{Seq: 3, At: time.Unix(1_800_000_003, 0), Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "早"}, {Role: brain.RoleAssistant, Text: "早"}}}
	for person, turns := range map[string][]brain.ConversationTurn{
		"主人": {turn(1, outreach.ReminderMessage("ev1", 0, time.Unix(1_800_000_000, 0)), "该吃药了。"), turn(2, todo, "今天要办一件事：交电费。"), talk,
			turn(4, outreach.ResearchMessage(7), "调查查完了。")},
		member: {turn(1, outreach.ResearchMessage(8), "别人的。")},
	} {
		if err := f.conversations.SaveConversation(brain.ConversationRecord{Person: person, History: turns, TurnCount: len(turns), UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
}

// 主对话里的块要写明认得才给，不写的和以前一样只有文字；清单新的在前、能翻、能只要没看过的；看过以后个数跟着变；别人的看不到、标不了。
func TestOutreachMessages(t *testing.T) {
	f := newChatFixture(t)
	other := f.member(t, "客人")
	people, err := f.store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	member := people[len(people)-1].OwnerPerson
	if member == "主人" {
		member = people[0].OwnerPerson
	}
	reachedOut(t, f, member)
	get := func(token, path string) map[string]any {
		t.Helper()
		status, body := f.call(t, "GET", path, token, "", "Accept-Language", "zh")
		if status != 200 {
			t.Fatalf("%s：%d %v", path, status, body)
		}
		return body
	}
	owner := f.adminKey.AccessToken
	blocks := func(path string) string {
		var out []string
		for _, turn := range get(owner, path)["turns"].([]any) {
			for _, block := range turn.(map[string]any)["reply"].([]any) {
				block := block.(map[string]any)
				line := fmt.Sprint(block["type"])
				if shown, ok := block["outreach"].(map[string]any); ok {
					target := shown["target"].(map[string]any)
					line += fmt.Sprintf("(%v %v %v %v %v)", shown["kind_label"], target["event_id"], target["todo_id"], target["research_task_id"], shown["seen"])
				}
				out = append(out, line)
			}
		}
		return strings.Join(out, " ")
	}
	if got := blocks("/api/v1/conversations/voice/turns"); got != "text text text text" {
		t.Errorf("没写明认得的：%s", got)
	}
	if got := blocks("/api/v1/conversations/voice/turns?blocks=outreach"); got != "outreach(提醒 ev1 <nil> <nil> false) text outreach(要办的 <nil> 5 <nil> false) text text outreach(调查查完了 <nil> <nil> 7 false) text" {
		t.Errorf("写明认得的：%s", got)
	}
	ids := func(body map[string]any) string {
		var out []string
		for _, item := range body["items"].([]any) {
			item := item.(map[string]any)
			out = append(out, fmt.Sprintf("%v:%v", item["seq"], item["text"]))
		}
		return strings.Join(out, " ")
	}
	if got := ids(get(owner, "/api/v1/outreach")); got != "4:调查查完了。 2:今天要办一件事：交电费。 1:该吃药了。" {
		t.Errorf("清单：%s", got)
	}
	if got := ids(get(owner, "/api/v1/outreach?before=4")); got != "2:今天要办一件事：交电费。 1:该吃药了。" {
		t.Errorf("往前翻：%s", got)
	}
	if status, body := f.call(t, "POST", "/api/v1/outreach/seen", owner, `{"outreach_ids":["research-7","research-8","没有的"]}`); status != 200 || body["unseen"] != 2.0 {
		t.Errorf("看过：%d %v", status, body)
	}
	if got := ids(get(owner, "/api/v1/outreach?unseen=true")); got != "2:今天要办一件事：交电费。 1:该吃药了。" {
		t.Errorf("没看过的：%s", got)
	}
	if unseen := get(owner, "/api/v1/me/overview")["outreach"].(map[string]any)["unseen"]; unseen != 2.0 {
		t.Errorf("概览：%v", unseen)
	}
	if got, unseen := ids(get(other, "/api/v1/outreach")), get(other, "/api/v1/me/overview")["outreach"].(map[string]any)["unseen"]; got != "1:别人的。" || unseen != 1.0 {
		t.Errorf("别人的不受影响：%s %v", got, unseen)
	}
	if status, _ := f.call(t, "POST", "/api/v1/outreach/seen", owner, `{"outreach_ids":[]}`); status != 400 {
		t.Errorf("空的：%d", status)
	}
}

// 主对话、清单里的简报：只有今天的写明是哪一份，以前某一天的是 null（打不开），screen 照旧。
func TestOldBriefingsDoNotOpen(t *testing.T) {
	f := newChatFixture(t)
	now := time.Now()
	turn := func(seq int, at time.Time, edition outreach.Edition) brain.ConversationTurn {
		return brain.ConversationTurn{Seq: seq, At: at, Outreach: outreach.BriefingMessage(at, edition), Ending: brain.EndingCompleted,
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "附注", Synthetic: true}, {Role: brain.RoleAssistant, Text: "简报"}}}
	}
	turns := []brain.ConversationTurn{turn(1, now.AddDate(0, 0, -1), outreach.EditionMorning), turn(2, now.AddDate(0, 0, -1), outreach.EditionEvening), turn(3, now, outreach.EditionMorning)}
	if err := f.conversations.SaveConversation(brain.ConversationRecord{Person: "主人", History: turns, TurnCount: len(turns), UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	const want = "1 briefing <nil>|2 briefing <nil>|3 briefing morning"
	get := func(path string) map[string]any {
		_, body := f.call(t, "GET", path, f.adminKey.AccessToken, "")
		return body
	}
	opens := func(seq any, shown any) string {
		target := shown.(map[string]any)["target"].(map[string]any)
		return fmt.Sprintf("%v %v %v", seq, target["screen"], target["briefing_edition"])
	}
	var inChat, listed []string
	for _, turn := range get("/api/v1/conversations/voice/turns?blocks=outreach")["turns"].([]any) {
		turn := turn.(map[string]any)
		inChat = append(inChat, opens(turn["seq"], turn["reply"].([]any)[0].(map[string]any)["outreach"]))
	}
	for _, item := range get("/api/v1/outreach")["items"].([]any) {
		item := item.(map[string]any)
		listed = append([]string{opens(item["seq"], item["outreach"])}, listed...)
	}
	if got := strings.Join(inChat, "|"); got != want {
		t.Errorf("主对话：%s", got)
	}
	if got := strings.Join(listed, "|"); got != want {
		t.Errorf("清单：%s", got)
	}
}

// 怎么找他：名字、可选项、默认都由服务端给；只改交来的几项；写错的指到那一项；两个账号互不影响；要办的几点催跟着安静时段变，
// client-config 里的照旧是服务端的默认。
func TestOutreachSettings(t *testing.T) {
	f := newChangesFixture(t, false)
	owner, member := f.adminKey.AccessToken, f.member(t, "客人")
	const path = "/api/v1/me/outreach-settings"
	brief := func(body map[string]any) string {
		quiet := body["quiet_hours"].(map[string]any)
		kinds := body["kinds"].([]any)
		if later := kinds[len(kinds)-3].(map[string]any); later["kind"] != "briefing" || later["route"] != "app" {
			t.Errorf("简报默认只放 App：%v", later)
		}
		if last := kinds[len(kinds)-2].(map[string]any); last["kind"] != "watch" || last["route"] != "chime" || last["label"] != "盯着的有变化" {
			t.Errorf("盯着的默认响一声：%v", last)
		}
		if ledger := kinds[len(kinds)-1].(map[string]any); ledger["kind"] != "ledger" || ledger["route"] != "app" || ledger["label"] != "记账的提醒" {
			t.Errorf("记账的提醒默认只放 App：%v", ledger)
		}
		out := []string{fmt.Sprintf("%v %v %v", quiet["enabled"], quiet["label"], quiet["is_default"])}
		for _, kind := range kinds[:len(kinds)-3] {
			kind := kind.(map[string]any)
			if len(kind["options"].([]any)) != 3 || kind["note"] == "" {
				t.Errorf("可选项、说明：%v", kind)
			}
			out = append(out, fmt.Sprintf("%v=%v/%v", kind["label"], kind["route"], kind["is_default"]))
		}
		return strings.Join(out, " ")
	}
	call := func(token, method, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, path, token, body, "Accept-Language", "zh")
	}
	const untouched = "true 23:00–07:00 true 提醒=speak/true 要办的=speak/true 调查查完了=chime/true"
	if status, body := call(owner, "GET", ""); status != 200 || brief(body) != untouched {
		t.Fatalf("没定过：%d %v", status, brief(body))
	}
	if status, body := call(owner, "PATCH", `{"quiet_hours":{"end":"10:00"},"kinds":[{"kind":"research","route":"speak"}]}`); status != 200 ||
		brief(body) != "true 23:00–10:00 false 提醒=speak/true 要办的=speak/true 调查查完了=speak/false" || !strings.Contains(fmt.Sprint(body["todo_nag_note"]), "10:00、20:00") {
		t.Errorf("改了以后：%d %v %v", status, brief(body), body["todo_nag_note"])
	}
	if _, body := call(member, "GET", ""); brief(body) != untouched || !strings.Contains(fmt.Sprint(body["todo_nag_note"]), "09:00、20:00") {
		t.Errorf("别的账号：%v %v", brief(body), body["todo_nag_note"])
	}
	if _, config := f.call(t, "GET", "/api/v1/client-config", owner, ""); fmt.Sprint(config["todos"].(map[string]any)["nag_times"]) != "[09:00 20:00]" {
		t.Errorf("client-config 说的是服务端的默认：%v", config["todos"])
	}
	if _, body := call(owner, "PATCH", `{"quiet_hours":{"enabled":false}}`); !strings.HasPrefix(brief(body), "false 没有安静时段 false") || body["quiet_hours"].(map[string]any)["end"] != "10:00" {
		t.Errorf("关掉：%v", body["quiet_hours"])
	}
	if _, body := call(owner, "PATCH", `{"quiet_hours":{"use_default":true},"kinds":[{"kind":"research","use_default":true}]}`); brief(body) != untouched {
		t.Errorf("回到默认：%v", brief(body))
	}
	for body, pointer := range map[string]string{
		`{"quiet_hours":{"start":"8:00"}}`:                                     "#/quiet_hours/start",
		`{"quiet_hours":{"start":"08:00","end":"08:00"}}`:                      "#/quiet_hours/end",
		`{"quiet_hours":{"use_default":true,"enabled":true}}`:                  "#/quiet_hours/use_default",
		`{"kinds":[{"kind":"todo","route":"app"},{"kind":"x","route":"app"}]}`: "#/kinds/1/kind",
		`{"kinds":[{"kind":"todo","route":"shout"}]}`:                          "#/kinds/0/route",
		`{"kinds":[{"kind":"todo"}]}`:                                          "#/kinds/0/route",
	} {
		status, problem := call(owner, "PATCH", body)
		if data, _ := json.Marshal(problem["errors"]); status != 400 || !strings.Contains(string(data), `"`+pointer+`"`) {
			t.Errorf("%s：%d %s", body, status, data)
		}
	}
	if _, body := call(owner, "GET", ""); brief(body) != untouched {
		t.Errorf("写错的一项都不生效：%v", brief(body))
	}
}

// 会发出去的几类、几条路、去哪都在契约的清单里，每种语言都写好了名字。
func TestOutreachValuesMatchTheContract(t *testing.T) {
	spec, err := appapi.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	texts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	screens := spec.Components.Schemas["OutreachTarget"].Value.Properties["screen"].Value
	sections := spec.Components.Schemas["BriefingSection"].Value.Properties["kind"].Value
	for name, c := range map[string][2]string{
		"answer":  {mustJSON(spec.Components.Schemas["OutreachAnswer"].Value.Extensions["x-extensible-enum"]), mustJSON(outreachAnswers)},
		"kind":    {mustJSON(spec.Components.Schemas["OutreachKind"].Value.Extensions["x-extensible-enum"]), mustJSON(append(outreach.Kinds(), outreach.KindExport))}, // 导出总是只放 App，设置里没有
		"route":   {mustJSON(spec.Components.Schemas["OutreachRoute"].Value.Extensions["x-extensible-enum"]), mustJSON(outreach.Routes)},
		"section": {mustJSON(sections.Extensions["x-extensible-enum"]), mustJSON(briefing.SectionKinds)},
		"screen":  {mustJSON(screens.Extensions["x-extensible-enum"]), mustJSON(outreach.Screens)},
	} {
		if c[0] != c[1] {
			t.Errorf("%s：契约 %s，服务端 %s", name, c[0], c[1])
		}
	}
	for language, said := range texts.Languages {
		for _, kind := range outreach.Kinds() {
			for _, key := range []string{"outreach.kind." + string(kind), "outreach.note." + string(kind)} {
				if said[key] == "" {
					t.Errorf("%s 缺 %s", language, key)
				}
			}
		}
		for _, edition := range outreach.Editions() {
			if said["briefing.note."+string(edition)] == "" {
				t.Errorf("%s 缺 %s", language, edition)
			}
		}
		for _, route := range outreach.Routes {
			if said["outreach.route."+string(route)] == "" {
				t.Errorf("%s 缺 %s", language, route)
			}
		}
	}
}

// pendingReminders 是到了点、家里还没说完的几次提醒的编号。
type pendingReminders map[string]bool

func (p pendingReminders) Pending(_ context.Context, _, id string) (bool, error) { return p[id], nil }

// outreachAnswersOf 和线上一样：看过、应过了告诉决定怎么找他的那一处。
func outreachAnswersOf(t *testing.T, conversations *conversationstore.SQLiteStore) *outreach.Service {
	reach := outreach.NewService(outreach.Options{Logger: quietLogger})
	reach.UseReminders(nil, pendingReminders{"reminder-还没说的": true})
	reach.Connect(nil, conversations)
	t.Cleanup(func() { _ = reach.Close() })
	return reach
}

// 只要没确认的（unconfirmed=true）：看过的、那时没说成的都在，条数和概览的 unconfirmed 一样，一页放不下能往前翻；应了就不在了。
func TestListUnconfirmedOutreach(t *testing.T) {
	f := newChatFixture(t)
	due, ctx, key := time.Unix(1_800_000_000, 0).UTC(), t.Context(), f.adminKey.AccessToken
	var turns []brain.ConversationTurn
	for i := range 2*pageSize + 4 { // 隔一条一条没确认的，一共 pageSize+2 条
		message := outreach.ReminderMessage("ev", 0, due.Add(time.Duration(i)*time.Hour))
		message.Important = i%2 == 0
		turns = append(turns, brain.ConversationTurn{Seq: i + 1, At: due, Outreach: message, Ending: brain.EndingCompleted,
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "附注", Synthetic: true}, {Role: brain.RoleAssistant, Text: "该吃药了。"}}})
	}
	if err := f.conversations.SaveConversation(brain.ConversationRecord{Person: "主人", History: turns, TurnCount: len(turns), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for i, turn := range turns {
		if err := f.conversations.GiveUpOutreachAnswer(ctx, "主人", turn.Outreach.ID, []string{"missed", "", ""}[i%3], due); err != nil {
			t.Fatal(err)
		}
	}
	if status, _ := f.call(t, "POST", "/api/v1/outreach/seen", key, fmt.Sprintf(`{"outreach_ids":[%q,%q]}`, turns[0].Outreach.ID, turns[2].Outreach.ID)); status != 200 {
		t.Fatal(status)
	}
	list := func(query string) (ids []string, next any) {
		t.Helper()
		_, body := f.call(t, "GET", "/api/v1/outreach?"+query, key, "")
		for _, item := range body["items"].([]any) {
			shown := item.(map[string]any)["outreach"].(map[string]any)
			if ids = append(ids, shown["outreach_id"].(string)); shown["answer"] != "unconfirmed" {
				t.Errorf("%s 里有不是没确认的：%v", query, shown)
			}
		}
		return ids, body["next_before"]
	}
	counted := func() float64 {
		_, body := f.call(t, "GET", "/api/v1/me/overview", key, "")
		return body["outreach"].(map[string]any)["unconfirmed"].(float64)
	}
	first, next := list("unconfirmed=true")
	if len(first) != pageSize || next == nil {
		t.Fatalf("第一页：%d 条，next_before %v", len(first), next)
	}
	rest, end := list(fmt.Sprintf("unconfirmed=true&before=%.0f", next))
	if all := len(first) + len(rest); all != pageSize+2 || counted() != float64(all) || end != nil || rest[1] != turns[0].Outreach.ID {
		t.Errorf("一共列出 %d 条，概览数的是 %v；最后一页 %v %v", all, counted(), rest, end)
	}
	if unseen, _ := list(fmt.Sprintf("unconfirmed=true&unseen=true&before=%.0f", next)); len(unseen) != 0 {
		t.Errorf("没看过又没确认的：%v", unseen)
	}
	if status, body := f.call(t, "POST", "/api/v1/outreach/"+url.PathEscape(turns[0].Outreach.ID)+"/acknowledge", key, ""); status != 200 || body["unconfirmed"] != float64(pageSize+1) {
		t.Errorf("应了一条：%d %v", status, body)
	}
	if rest, _ = list(fmt.Sprintf("unconfirmed=true&before=%.0f", next)); len(rest) != 1 {
		t.Errorf("应了还在：%v", rest)
	}
}

// 要紧的提醒：块、清单里写着有没有人应、能不能点「知道了」、第二遍是什么时候、说的是哪一次；点了以后应过、看过，个数跟着变，再点不出错；
// 家里还没说的也收下（主对话里还没有这一条）；没有的、别人的 404。
func TestAcknowledgeOutreach(t *testing.T) {
	f := newChatFixture(t)
	f.member(t, "客人")
	due := time.Unix(1_800_000_000, 0).UTC()
	turn := func(seq int, lead time.Duration, important bool) (brain.ConversationTurn, string) {
		message := outreach.ReminderMessage("ev1", lead, due.Add(-lead))
		message.Important, message.Target.OccurrenceStart = important, due
		return brain.ConversationTurn{Seq: seq, At: due.Add(time.Duration(seq) * time.Second), Outreach: message, Ending: brain.EndingCompleted,
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "附注", Synthetic: true}, {Role: brain.RoleAssistant, Text: "该吃药了。"}}}, message.ID
	}
	waiting, waitingID := turn(1, time.Hour, true)
	unconfirmed, unconfirmedID := turn(2, 0, true)
	plain, plainID := turn(3, time.Minute, false)
	if err := f.conversations.SaveConversation(brain.ConversationRecord{Person: "主人", History: []brain.ConversationTurn{waiting, unconfirmed, plain}, TurnCount: 3, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, err := range []error{f.conversations.AwaitOutreachAnswer(ctx, "主人", waitingID, "speak", due, due.Add(time.Hour)),
		f.conversations.AwaitOutreachAnswer(ctx, "主人", unconfirmedID, "speak", due, due.Add(time.Hour)),
		f.conversations.OutreachSaidAgain(ctx, "主人", unconfirmedID, due.Add(5*time.Minute), due), f.conversations.GiveUpOutreachAnswer(ctx, "主人", unconfirmedID, "", due)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	key := f.adminKey.AccessToken
	look := func() (lines []string) {
		t.Helper()
		_, body := f.call(t, "GET", "/api/v1/outreach", key, "", "Accept-Language", "zh")
		for _, item := range body["items"].([]any) {
			shown := item.(map[string]any)["outreach"].(map[string]any)
			lines = append(lines, strings.TrimSpace(fmt.Sprintln(shown["important"], shown["answer"], shown["answer_label"], shown["can_acknowledge"], shown["said_again_at"], shown["seen"],
				shown["target"].(map[string]any)["occurrence_start"])))
		}
		return lines
	}
	start := due.Format(time.RFC3339)
	again := due.Add(5 * time.Minute).Format(time.RFC3339)
	want := []string{"false <nil> <nil> false <nil> false " + start, "true unconfirmed 没确认 true " + again + " false " + start, "true waiting 等你应 true <nil> false " + start}
	if got := look(); !slices.Equal(got, want) {
		t.Errorf("清单：%q\n应是 %q", got, want)
	}
	_, turns := f.call(t, "GET", "/api/v1/conversations/voice/turns?blocks=outreach", key, "")
	block := turns["turns"].([]any)[1].(map[string]any)["reply"].([]any)[0].(map[string]any)["outreach"].(map[string]any)
	if block["answer"] != "unconfirmed" || block["can_acknowledge"] != true {
		t.Errorf("主对话里的块：%v", block)
	}
	overview := func() string {
		_, body := f.call(t, "GET", "/api/v1/me/overview", key, "")
		return mustJSON(body["outreach"])
	}
	if got := overview(); got != `{"unconfirmed":1,"unseen":3}` {
		t.Errorf("概览：%s", got)
	}
	acknowledge := func(id string) (int, map[string]any) {
		return f.call(t, "POST", "/api/v1/outreach/"+url.PathEscape(id)+"/acknowledge", key, "", "Accept-Language", "zh")
	}
	for range 2 {
		status, body := acknowledge(unconfirmedID)
		shown, _ := body["outreach"].(map[string]any)
		if status != 200 || body["unseen"] != 2.0 || body["unconfirmed"] != 0.0 || shown["answer"] != "acknowledged" || shown["can_acknowledge"] != false || shown["seen"] != true {
			t.Errorf("知道了：%d %v", status, body)
		}
	}
	if status, body := acknowledge("reminder-还没说的"); status != 200 || body["outreach"] != nil {
		t.Errorf("家里还没说的：%d %v", status, body)
	}
	if status, _ := acknowledge(plainID); status != 200 {
		t.Errorf("不要紧的点了也不出错：%d", status)
	}
	if status, body := acknowledge("reminder-没有的"); status != 404 || body["code"] != "not_found" {
		t.Errorf("没有的：%d %v", status, body)
	}
	if status, body := f.call(t, "POST", "/api/v1/outreach/seen", key, fmt.Sprintf(`{"outreach_ids":[%q]}`, waitingID)); status != 200 || body["unconfirmed"] != 0.0 || body["unseen"] != 0.0 {
		t.Errorf("看过不算应：%d %v", status, body)
	}
	if got := look()[2]; got != "true waiting 等你应 true <nil> true "+start {
		t.Errorf("看过不算应：%s", got)
	}
}

// scriptedBriefings 是照本子给的简报。
type scriptedBriefings struct {
	shown briefing.Shown
	asked []string
}

func (s *scriptedBriefings) Current(_ context.Context, person string, edition outreach.Edition, language string) (briefing.Shown, error) {
	if !slices.Contains(outreach.Editions(), edition) {
		return briefing.Shown{}, briefing.ErrUnknownEdition
	}
	s.asked = append(s.asked, person+" "+string(edition)+" "+language)
	s.shown.Edition = edition
	return s.shown, nil
}

func (s *scriptedBriefings) MoreNote(_ string, section briefing.Section) string {
	if section.More == 0 {
		return ""
	}
	return fmt.Sprintf("还有 %d 件", section.More)
}

// 临时安静、简报的设置：都由服务端给（写好的一句、几个可选的时间、能定的范围）；写错的指到那一项；没开简报的服务端没有那两份。
func TestQuietForAWhileAndBriefingSettings(t *testing.T) {
	f := newChatFixtureWith(t, echoModel{}, nil, func(options *Options) { options.Briefings = &scriptedBriefings{} })
	owner := f.adminKey.AccessToken
	call := func(method, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/me/outreach-settings", owner, body, "Accept-Language", "zh")
	}
	status, body := call("GET", "")
	options := body["quiet_until_options"].([]any)
	if status != 200 || body["quiet_until"] != nil || body["quiet_until_label"] != nil || len(options) != 4 || len(body["briefings"].([]any)) != 2 {
		t.Fatalf("没定过：%d %v", status, body)
	}
	for _, option := range options {
		option := option.(map[string]any)
		until, err := time.Parse(time.RFC3339, option["quiet_until"].(string))
		if ahead := time.Until(until); err != nil || ahead <= 0 || ahead > outreach.MaxSilence || !strings.Contains(option["label"].(string), until.Local().Format("15:04")) {
			t.Errorf("可选的时间：%v", option)
		}
	}
	morning := body["briefings"].([]any)[0].(map[string]any)
	if morning["edition"] != "morning" || morning["label"] != "早上的简报" || morning["note"] == "" || morning["enabled"] != true || morning["time"] != "07:00" ||
		morning["default_time"] != "07:00" || morning["earliest"] != "04:00" || morning["latest"] != "11:30" || morning["is_default"] != true {
		t.Errorf("早上那份：%v", morning)
	}
	alertsOf := func(body map[string]any) string {
		var out []any
		for _, briefing := range body["briefings"].([]any) {
			out = append(out, briefing.(map[string]any)["phone_alert"])
		}
		return mustJSON(out)
	}
	alerts := map[string]string{} // 手机弹的那一条：早上那份才有，每种语言各有各的字
	for _, language := range []string{"zh", "ja", "en"} {
		_, body := f.call(t, "GET", "/api/v1/me/outreach-settings", owner, "", "Accept-Language", language)
		alerts[alertsOf(body)] = language
		if alert, ok := body["briefings"].([]any)[0].(map[string]any)["phone_alert"].(map[string]any); !ok || alert["title"] == "" || alert["body"] == "" {
			t.Errorf("%s 手机弹的那一条：%v", language, alert)
		}
	}
	if len(alerts) != 3 || !strings.HasSuffix(alertsOf(body), `},null]`) {
		t.Errorf("手机弹的那一条：%v", alerts)
	}
	until := time.Now().Add(90 * time.Minute).UTC().Truncate(time.Second)
	status, body = call("PATCH", `{"quiet_until":"`+until.Format(time.RFC3339)+`","briefings":[{"edition":"morning","time":"06:30"},{"edition":"evening","enabled":false}]}`)
	briefings := body["briefings"].([]any)
	if status != 200 || body["quiet_until"] != until.Format(time.RFC3339) || !strings.Contains(body["quiet_until_label"].(string), "提醒照响") || briefings[0].(map[string]any)["time"] != "06:30" ||
		briefings[1].(map[string]any)["enabled"] != false || briefings[1].(map[string]any)["time"] != "21:00" || body["quiet_hours"].(map[string]any)["is_default"] != true {
		t.Errorf("改了以后：%d %v", status, body)
	}
	_, body = call("PATCH", `{"kinds":[{"kind":"briefing","route":"speak"}]}`) // 走哪条路只管家里
	if shown := alertsOf(body); shown == "[null,null]" {
		t.Errorf("改了走哪条路，手机照弹：%s", shown)
	}
	if _, body = call("PATCH", `{"briefings":[{"edition":"morning","enabled":false}]}`); alertsOf(body) != "[null,null]" {
		t.Errorf("关掉早上那份，手机不弹：%s", alertsOf(body))
	}
	if status, body = call("PATCH", `{"end_quiet":true,"briefings":[{"edition":"evening","use_default":true}]}`); status != 200 || body["quiet_until"] != nil ||
		body["briefings"].([]any)[1].(map[string]any)["is_default"] != true {
		t.Errorf("提前结束、回到默认：%d %v", status, body)
	}
	later := time.Now().Add(25 * time.Hour).UTC().Format(time.RFC3339)
	for body, pointer := range map[string]string{
		`{"quiet_until":"2020-01-01T00:00:00Z"}`:                                                    "#/quiet_until",
		`{"quiet_until":"` + later + `"}`:                                                           "#/quiet_until",
		`{"quiet_until":"` + until.Format(time.RFC3339) + `","end_quiet":true}`:                     "#/end_quiet",
		`{"briefings":[{"edition":"noon","enabled":true}]}`:                                         "#/briefings/0/edition",
		`{"briefings":[{"edition":"morning"}]}`:                                                     "#/briefings/0/enabled",
		`{"briefings":[{"edition":"morning","time":"07:00","use_default":true}]}`:                   "#/briefings/0/use_default",
		`{"briefings":[{"edition":"evening","enabled":true},{"edition":"morning","time":"13:00"}]}`: "#/briefings/1/time",
		`{"briefings":[{"edition":"morning","enabled":true},{"edition":"morning","time":"08:00"}]}`: "#/briefings/1/edition",
	} {
		status, problem := call("PATCH", body)
		if data, _ := json.Marshal(problem["errors"]); status != 400 || !strings.Contains(string(data), `"`+pointer+`"`) {
			t.Errorf("%s：%d %s", body, status, data)
		}
	}
	without := newChatFixture(t)
	if _, body := without.call(t, "GET", "/api/v1/me/outreach-settings", without.adminKey.AccessToken, ""); len(body["briefings"].([]any)) != 0 {
		t.Errorf("没开简报：%v", body["briefings"])
	}
	if status, _ := without.call(t, "GET", "/api/v1/briefings/morning", without.adminKey.AccessToken, ""); status != 501 {
		t.Errorf("没开简报：%d", status)
	}
}

// 取简报：几节、每行去哪、还有几件、哪天的、主对话里的哪一条；都没有时有一句；没有的一份 404；取的是自己的。
func TestGetBriefing(t *testing.T) {
	briefings := &scriptedBriefings{}
	f := newChatFixtureWith(t, echoModel{}, nil, func(options *Options) { options.Briefings = briefings })
	start := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	briefings.shown = briefing.Shown{Day: time.Date(2026, 12, 23, 0, 0, 0, 0, time.Local), Title: "早上的简报", OutreachID: "briefing-2026-12-23-morning", Current: true, Sections: []briefing.Section{
		{Kind: briefing.SectionSchedule, Label: "今天的安排", More: 2, Lines: []briefing.Line{{Text: "10:00 看牙医", Target: brain.OutreachTarget{Screen: outreach.ScreenCalendarEvent, ID: "ev1", OccurrenceStart: start}}}},
		{Kind: briefing.SectionWeather, Label: "天气", Lines: []briefing.Line{{Text: "要带伞，降水概率 70%"}}},
	}}
	get := func(edition string) (int, map[string]any) {
		t.Helper()
		return f.call(t, "GET", "/api/v1/briefings/"+edition, f.adminKey.AccessToken, "", "Accept-Language", "zh")
	}
	status, body := get("morning")
	const want = `{"current":true,"date":"2026-12-23","edition":"morning","empty_note":null,"outreach_id":"briefing-2026-12-23-morning","refresh_after_seconds":null,"sections":[` +
		`{"kind":"schedule","label":"今天的安排","lines":[{"target":{"briefing_edition":null,"event_id":"ev1","expense_category":null,"expense_month":null,"occurrence_start":"2026-12-23T01:00:00Z","research_task_id":null,"screen":"calendar_event","service_alert_id":null,"todo_id":null,"watch_id":null},"text":"10:00 看牙医"}],"more_note":"还有 2 件"},` +
		`{"kind":"weather","label":"天气","lines":[{"target":null,"text":"要带伞，降水概率 70%"}],"more_note":null}],"state_note":null,"title":"早上的简报"}`
	if got := mustJSON(body); status != 200 || got != want {
		t.Errorf("%d\n%s\n应是\n%s", status, got, want)
	}
	if !slices.Equal(briefings.asked, []string{"主人 morning zh"}) {
		t.Errorf("取的是 %q", briefings.asked)
	}
	briefings.shown = briefing.Shown{Day: time.Date(2026, 12, 23, 0, 0, 0, 0, time.Local), Title: "晚上的简报", EmptyNote: "明天没有要特别说的", StateNote: "21:00 出"}
	if status, body := get("evening"); status != 200 || body["outreach_id"] != nil || body["empty_note"] != "明天没有要特别说的" || body["current"] != false || body["state_note"] != "21:00 出" || len(body["sections"].([]any)) != 0 {
		t.Errorf("都没有：%d %v", status, body)
	}
	briefings.shown.Issuing = true
	if _, body := get("morning"); body["refresh_after_seconds"] != 3.0 || body["outreach_id"] != nil {
		t.Errorf("正在出：%v", body)
	}
	if status, _ := get("noon"); status != 404 {
		t.Errorf("没有的一份：%d", status)
	}
	if status, _ := f.call(t, "GET", "/api/v1/briefings/morning", "", ""); status != 401 {
		t.Errorf("没登录：%d", status)
	}
}

// 临时安静给他选的「到早上」：安静时段今天的结束还没到就是今天，过了的是明天；怎么都有这一项，都不超过一天。
func TestQuietUntilMorning(t *testing.T) {
	server := &Server{opts: Options{Phrases: phrasesOf(t)}, texts: textsOf(t)}
	view := outreach.View{Quiet: outreach.QuietView{Start: 23 * time.Hour, End: 7*time.Hour + 30*time.Minute}}
	for now, want := range map[string]string{"23 00:00": "23 07:30", "23 01:20": "23 07:30", "23 07:29": "23 07:30", "23 07:30": "24 07:30", "23 12:00": "24 07:30", "23 23:59": "24 07:30"} {
		at, err := time.ParseInLocation("2006-01-02 15:04", "2026-12-"+now, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		options := server.quietOptions("zh", view, at)
		last := options[len(options)-1]
		if got := last.QuietUntil.Local().Format("02 15:04"); len(options) != 4 || got != want || !strings.HasPrefix(last.Label, "到早上（") {
			t.Errorf("%s：%d 项，到早上是 %s，应是 %s（%s）", now, len(options), got, want, last.Label)
		}
	}
}
