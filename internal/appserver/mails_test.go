package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/dataexport"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/tools"
)

// postbox 是假的邮箱：记下真的发出去了哪几封。
type postbox struct {
	mu    sync.Mutex
	sent  []outgoingmail.Content
	fail  error
	ready error
}

func (p *postbox) Ready(context.Context, string) error { return p.ready }
func (p *postbox) SentFolder() string                  { return "https://mail.example.com/sent" }
func (p *postbox) Original(_ context.Context, _, thread, message string) (outgoingmail.Reply, error) {
	return outgoingmail.Reply{ThreadID: thread, MessageID: message, Subject: "合同", To: []outgoingmail.Address{{Address: "boss@example.com", Name: "田中"}}, URL: "https://mail.example.com/o",
		From: &outgoingmail.Address{Address: "boss@example.com", Name: "田中"}, At: time.Date(2026, 12, 20, 0, 30, 0, 0, time.UTC)}, nil
}
func (p *postbox) SentTo(context.Context, string, string) (bool, error) { return false, nil }
func (p *postbox) Send(_ context.Context, approval outgoingmail.Approval, content outgoingmail.Content, reply *outgoingmail.Reply) (outgoingmail.Sent, error) {
	if err := approval.Check("主人", content, reply, time.Now()); err != nil {
		return outgoingmail.Sent{}, &outgoingmail.NotSentError{Reason: outgoingmail.ReasonRefused, Err: err}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return outgoingmail.Sent{}, p.fail
	}
	p.sent = append(p.sent, content)
	return outgoingmail.Sent{MessageID: "m1", URL: "https://mail.example.com/m1"}, nil
}

type mailFixture struct {
	fixture
	post  *postbox
	mail  *outgoingmail.Service
	proof *mailProof
}

// mailProof 是假的核对：照给的交回。
type mailProof struct {
	found outgoingmail.Findings
	err   error
}

func (p *mailProof) Proofread(context.Context, outgoingmail.Proof) (outgoingmail.Findings, error) {
	return p.found, p.err
}

func (f mailFixture) owner(t *testing.T, method, path, body string, want int) map[string]any {
	t.Helper()
	status, answer := f.call(t, method, path, f.adminKey.AccessToken, body, "Accept-Language", "zh")
	if status != want {
		t.Fatalf("%s %s：%d %v", method, path, status, answer)
	}
	return answer
}

func newMailFixture(t *testing.T, replies ...braintest.Reply) mailFixture {
	t.Helper()
	return newMailFixtureExpiring(t, 0, replies...)
}

// newMailFixtureExpiring 的草稿 ttl 没点就过期（0 = 平常的十分钟）。
func newMailFixtureExpiring(t *testing.T, ttl time.Duration, replies ...braintest.Reply) mailFixture {
	t.Helper()
	post := &postbox{}
	box, service := mailToolbox(t, post, ttl)
	proof := &mailProof{}
	service.ProofreadWith(proof)
	return mailFixture{newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t, replies...)}, box, func(options *Options) { options.Mail = service }), post, service, proof}
}

// mailToolbox 是主人能用的写邮件的工具，和它们背后的那一边。
func mailToolbox(t *testing.T, post *postbox, ttl time.Duration) (*tools.Toolbox, *outgoingmail.Service) {
	t.Helper()
	store, err := outgoingmail.OpenStore(t.Context(), filepath.Join(t.TempDir(), "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	service := outgoingmail.NewService(t.Context(), store, outgoingmail.Options{Mailer: post, AskedTTL: ttl, Logger: quietLogger})
	t.Cleanup(func() { _ = service.Close() })
	box, err := tools.NewToolbox(t.Context(), quietLogger, tools.MailTools(service, time.Local, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	for _, tool := range tools.MailToolNames {
		if err := box.OfferOnlyTo(tool, func(person string) bool { return person == "主人" }); err != nil {
			t.Fatal(err)
		}
	}
	return box, service
}

// 从对话里起草到发出去：卡片（要写 blocks=mail 才给）、等你处理、改字、点了发、记录、删；别的账号看不到。
func TestMailOverHTTP(t *testing.T) {
	f := newMailFixture(t, braintest.Call(tools.DraftMailTool, map[string]any{"to": []map[string]any{{"address": "friend@example.com", "name": "小王"}}, "subject": "周末", "body": "周六去爬山吗"}), braintest.Say("写好了，看一眼再点发送。"))
	sent := f.owner(t, "GET", "/api/v1/client-config", "", 200)
	if sent["features"].(map[string]any)["mail"] != true || sent["limits"].(map[string]any)["mail_daily_max"] != 20.0 {
		t.Errorf("%v %v", sent["features"], sent["limits"])
	}
	conversation := f.owner(t, "POST", "/api/v1/conversations", `{}`, 201)["conversation_id"].(string)
	_, stream := f.events(t, "/api/v1/conversations/"+conversation+"/messages?blocks=mail", f.adminKey.AccessToken, `{"text":"给 friend@example.com 写封信，问他周六去不去爬山"}`)
	var card map[string]any
	for _, event := range stream {
		if event["type"] == "mail" {
			card = event["mail"].(map[string]any)
		}
	}
	if card == nil || card["state"] != "waiting" || card["state_label"] != "等你点发送" || card["subject"] != "周末" || card["body"] != "周六去爬山吗" || card["can_send"] != true || card["origin_label"] != "你刚才说的" ||
		card["conversation_id"] != conversation || !strings.Contains(fmt.Sprint(card["expires_note"]), "前没点就作废") || !strings.HasPrefix(fmt.Sprint(card["written_label"]), "haro 写的，") {
		t.Fatalf("卡片：%v", card)
	}
	to := card["to"].([]any)[0].(map[string]any)
	if to["address"] != "friend@example.com" || to["name"] != "小王" || fmt.Sprint(to["marks"]) != "[map[kind:first_time label:第一次发给这个地址]]" {
		t.Errorf("收件人：%v", to)
	}
	turns := func(blocks string) string {
		data, _ := json.Marshal(f.owner(t, "GET", "/api/v1/conversations/"+conversation+"/turns"+blocks, "", 200)["turns"])
		return string(data)
	}
	if !strings.Contains(turns("?blocks=mail"), `"type":"mail"`) || strings.Contains(turns(""), `"type":"mail"`) {
		t.Error("重新打开对话：写了 blocks=mail 的才有卡片")
	}
	pending := f.owner(t, "GET", "/api/v1/pending", "", 200)
	item := pending["items"].([]any)[0].(map[string]any)
	if pending["total"] != 1.0 || item["kind"] != "mail" || item["title"] != "邮件等你点发送" || item["detail"] != "小王 <friend@example.com>，周末" || item["target"].(map[string]any)["mail_id"] != card["mail_id"] {
		t.Errorf("等你处理：%v", item)
	}

	path := "/api/v1/mails/" + card["mail_id"].(string)
	f.owner(t, "PATCH", path, `{"version":9,"body":"x"}`, 409)
	bad := f.owner(t, "PATCH", path, `{"version":1,"to":[{"address":"小王"}]}`, 400)
	if fmt.Sprint(bad["errors"]) == "<nil>" || !strings.Contains(fmt.Sprint(bad["errors"]), "/to/0/address") || !strings.Contains(fmt.Sprint(bad["errors"]), "完整的邮箱地址") {
		t.Errorf("地址不完整：%v", bad)
	}
	edited := f.owner(t, "PATCH", path, `{"version":1,"body":"周六一起去爬山吧？"}`, 200)
	for deadline := time.Now().Add(5 * time.Second); f.owner(t, "GET", path, "", 200)["conversation_title"] == nil; time.Sleep(5 * time.Millisecond) { // 标题在后台起
		if time.Now().After(deadline) {
			t.Fatal("没有带上那条对话的标题")
		}
	}
	if edited["version"] != 2.0 || !strings.HasPrefix(fmt.Sprint(edited["written_label"]), "你改的，") {
		t.Errorf("改了：%v", edited)
	}
	if old := f.owner(t, "GET", path+"?version=1", "", 200); old["state"] != "superseded" || old["can_send"] != false || old["body"] != "周六去爬山吗" {
		t.Errorf("旧的一版：%v", old)
	}
	if !strings.Contains(turns("?blocks=mail"), "周六一起去爬山吧") {
		t.Error("他自己改完，卡片是改完的")
	}
	if problem := f.owner(t, "POST", path+"/send", `{"version":1}`, 409); !strings.Contains(fmt.Sprint(problem["detail"]), "没有发") || len(f.post.sent) != 0 {
		t.Errorf("看着旧的点：%v", problem)
	}
	done := f.owner(t, "POST", path+"/send", `{"version":2}`, 200)
	if done["state"] != "sent" || done["sent_at"] == nil || done["mail_url"] != "https://mail.example.com/m1" || done["can_delete"] != true || done["can_edit"] != false || len(f.post.sent) != 1 || f.post.sent[0].Body != "周六一起去爬山吧？" {
		t.Errorf("发了：%v %+v", done, f.post.sent)
	}
	if again := f.owner(t, "POST", path+"/send", `{"version":2}`, 200); again["state"] != "sent" || len(f.post.sent) != 1 {
		t.Errorf("再点一次：%v", again)
	}
	f.owner(t, "POST", path+"/discard", "", 409)
	f.owner(t, "POST", path+"/retry", `{"version":2}`, 409)
	if pending := f.owner(t, "GET", "/api/v1/pending", "", 200); pending["total"] != 0.0 {
		t.Errorf("处理完自己没了：%v", pending)
	}
	if list := f.owner(t, "GET", "/api/v1/mails", "", 200); len(list["records"].([]any)) != 1 || len(list["waiting"].([]any)) != 0 || list["next_before"] != nil {
		t.Errorf("记录：%v", list)
	}
	f.owner(t, "DELETE", path, "", 204)
	f.owner(t, "GET", path, "", 404)
	if strings.Contains(turns("?blocks=mail"), `"type":"mail"`) {
		t.Error("记录删了，卡片也没有了")
	}
}

// 没发成、不知道发出去没有、看过别人写的内容、换了收件人：都写得出来；没发成的能再来一次，不知道的给「已发送」看。
func TestMailNotices(t *testing.T) {
	f := newMailFixture(t)
	draft := func() string {
		mail, err := f.mail.Draft(t.Context(), "主人", outgoingmail.Request{Thread: "没有了的对话", ReplyTo: &outgoingmail.ReplyTo{ThreadID: "t", MessageID: "m"}, Body: "见 https://x.example/a", SawOutside: true,
			To: []outgoingmail.Address{{Address: "boss@exarnple.com", Name: "田中"}}, Evidence: seesEverything{}})
		if err != nil {
			t.Fatal(err)
		}
		return "/api/v1/mails/" + mail.ID
	}
	path := draft()
	view := f.owner(t, "GET", path, "", 200)
	notices := fmt.Sprint(view["notices"])
	marks := fmt.Sprint(view["to"].([]any)[0].(map[string]any)["marks"])
	if !strings.Contains(notices, "看过别人写的内容") || !strings.Contains(notices, "没有发给原来写信的 boss@example.com") || !strings.Contains(notices, "https://x.example/a") || view["conversation_id"] != nil ||
		view["reply_to"].(map[string]any)["subject"] != "合同" || view["subject"] != "Re: 合同" || !strings.Contains(marks, "看起来像 boss@example.com，地址不一样") || !strings.Contains(marks, "原信里没有这个人") {
		t.Errorf("%v\n%v\n%v", view, notices, marks)
	}
	if original := view["reply_to"].(map[string]any); fmt.Sprint(original["from"]) != "map[address:boss@example.com name:田中]" || original["sent_at"] != "2026-12-20T00:30:00Z" || original["url"] != "https://mail.example.com/o" {
		t.Errorf("回的是谁、什么时候写的：%v", original)
	}
	f.post.fail = &outgoingmail.NotSentError{Reason: outgoingmail.ReasonReconnect}
	if failed := f.owner(t, "POST", path+"/send", `{"version":1}`, 200); failed["state"] != "failed" || failed["can_retry"] != true || failed["retry_label"] != "再拿出来看看" || !strings.Contains(fmt.Sprint(failed["state_note"]), "重新接入") {
		t.Errorf("%v", failed)
	}
	if again := f.owner(t, "POST", path+"/retry", `{"version":1}`, 200); again["state"] != "waiting" || again["state_note"] != nil || again["version"] != 2.0 || again["retry_label"] != nil {
		t.Errorf("%v", again)
	}
	f.owner(t, "POST", path+"/send", `{"version":1}`, 409) // 先前那一次迟到了
	f.post.fail = brain.ErrOutcomeUnknown
	if unknown := f.owner(t, "POST", path+"/send", `{"version":2}`, 200); unknown["state"] != "unknown" || unknown["can_retry"] != false || unknown["mail_url"] != "https://mail.example.com/sent" ||
		!strings.Contains(fmt.Sprint(unknown["state_note"]), "可能发出去了，也可能没有") {
		t.Errorf("%v", unknown)
	}
	path = draft()
	if gone := f.owner(t, "POST", path+"/discard", "", 200); gone["state"] != "discarded" || gone["can_send"] != false {
		t.Errorf("%v", gone)
	}
	f.owner(t, "GET", "/api/v1/mails/没有的", "", 404)
}

// 核对出来的写在卡片上（引用原话、星期几由代码算）；留着空的不能发、写明为什么，能不要、能改；没核对成的写明；过期了的在清单里另有一栏。
func TestMailProofOnTheCard(t *testing.T) {
	f := newMailFixture(t)
	day, written := soon()
	wrong := day.AddDate(0, 0, 6)
	f.proof.found = outgoingmail.Findings{Unsaid: []string{"今天会把工作交接好", "尽快回复"}, Blanks: []string{"[电话]"}, Clashes: []outgoingmail.Clash{{One: "三点开始", Other: "两点结束"}},
		Weekdays: []outgoingmail.WeekdayClaim{{Quote: written + "（错的）", Date: day, Written: wrong.Weekday()}}}
	mail, err := f.mail.Draft(t.Context(), "主人", outgoingmail.Request{To: []outgoingmail.Address{{Address: "friend@example.com"}}, Subject: "请假", Body: "今天会把工作交接好，尽快回复。" + written + "（错的）三点开始，两点结束。电话 [电话]", Evidence: seesEverything{}})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/mails/" + mail.ID
	view := f.owner(t, "GET", path, "", 200)
	notices := fmt.Sprint(view["notices"])
	for _, want := range []string{"这几处你没说过，看一眼：「今天会把工作交接好」「尽快回复」", "「" + written + "（错的）」：", "前后对不上：「三点开始」「两点结束」", written + "是星期" + weekdayIn(day) + "，信里写的是星期" + weekdayIn(wrong)} {
		if !strings.Contains(notices, want) {
			t.Errorf("没有「%s」：%s", want, notices)
		}
	}
	if view["state"] != "waiting" || view["can_send"] != false || view["can_discard"] != true || view["can_edit"] != true || view["state_note"] != "还有要你填的空：「[电话]」。改好了才能发。" || strings.Contains(notices, "没有核对过") {
		t.Errorf("%v", view)
	}
	if problem := f.owner(t, "POST", path+"/send", `{"version":1}`, 409); !strings.Contains(fmt.Sprint(problem["detail"]), "要你填的空") || len(f.post.sent) != 0 {
		t.Errorf("%v", problem)
	}
	f.proof.err = errors.New("连不上")
	if edited := f.owner(t, "PATCH", path, `{"version":1,"body":"今天会把工作交接好。"}`, 200); edited["can_send"] != true || !strings.Contains(fmt.Sprint(edited["notices"]), "没有核对过") || !strings.Contains(fmt.Sprint(edited["notices"]), "「今天会把工作交接好」") {
		t.Errorf("没核对成的照样能发：%v", edited)
	}
	if list := f.owner(t, "GET", "/api/v1/mails", "", 200); len(list["waiting"].([]any)) != 1 || len(list["expired"].([]any)) != 0 {
		t.Errorf("%v", list)
	}
	late := newMailFixtureExpiring(t, time.Nanosecond)
	if _, err := late.mail.Draft(t.Context(), "主人", outgoingmail.Request{To: []outgoingmail.Address{{Address: "friend@example.com"}}, Subject: "过期的", Body: "x", Evidence: seesEverything{}}); err != nil {
		t.Fatal(err)
	}
	list := late.owner(t, "GET", "/api/v1/mails", "", 200)
	if expired := list["expired"].([]any); len(list["waiting"].([]any)) != 0 || len(expired) != 1 || expired[0].(map[string]any)["retry_label"] != "再拿出来看看" || expired[0].(map[string]any)["can_delete"] != true {
		t.Errorf("过期了没发的：%v", list)
	}
	if older := late.owner(t, "GET", "/api/v1/mails?before=x", "", 200); len(older["expired"].([]any)) != 0 {
		t.Errorf("只在第一页：%v", older)
	}
}

// soon 是二十天以后的那一天；written 是信里的写法。
func soon() (day time.Time, written string) {
	day = time.Now().AddDate(0, 0, 20)
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	return day, fmt.Sprintf("%d月%d日", day.Month(), day.Day())
}

func weekdayIn(day time.Time) string {
	return []string{"日", "一", "二", "三", "四", "五", "六"}[day.Weekday()]
}

type seesEverything struct{}

func (seesEverything) Talk() []outgoingmail.Line { return nil }

func (seesEverything) Wrote(string) bool             { return true }
func (seesEverything) Mentioned(string) bool         { return true }
func (seesEverything) NewLinks(text string) []string { return []string{"https://x.example/a"} }

// 没开发邮件：开关是 false，接口回 501；每种状态、标记、原因三种语言都有字，和契约里的清单一样。
func TestMailTexts(t *testing.T) {
	f := mailFixture{fixture: newFixture(t)}
	if config := f.owner(t, "GET", "/api/v1/client-config", "", 200); config["features"].(map[string]any)["mail"] != false {
		t.Errorf("%v", config["features"])
	}
	f.owner(t, "GET", "/api/v1/mails", "", http.StatusNotImplemented)
	spec, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	listed := func(schema *openapi3.Schema) (values []string) {
		data, _ := json.Marshal(schema.Extensions["x-extensible-enum"])
		_ = json.Unmarshal(data, &values)
		slices.Sort(values)
		return values
	}
	states := []string{mailSuperseded}
	for _, state := range mailStates {
		states = append(states, state)
	}
	marks := []string{string(outgoingmail.MarkFirstTime), string(outgoingmail.MarkLooksLike), string(outgoingmail.MarkNotInOriginal), string(outgoingmail.MarkFromOutside)}
	slices.Sort(states)
	slices.Sort(marks)
	if got := listed(spec.Components.Schemas["MailState"].Value); !slices.Equal(got, states) {
		t.Errorf("状态：契约 %v，会发 %v", got, states)
	}
	if got := listed(spec.Components.Schemas["MailMark"].Value.Properties["kind"].Value); !slices.Equal(got, marks) {
		t.Errorf("标记：契约 %v，会发 %v", got, marks)
	}
	texts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"unknown.note", "origin.asked", "origin.prepared", "written.haro", "written.owner", "conflict.changed", "conflict.expired", "conflict.closed", "conflict.daily_limit", "conflict.blanks", "blanks",
		"quote", "retry", "notice.unsaid", "notice.weekday", "notice.clash", "notice.unchecked"}
	for _, state := range states {
		keys = append(keys, "state."+state)
	}
	for _, mark := range marks {
		keys = append(keys, "mark."+mark)
	}
	for _, reason := range []outgoingmail.Reason{outgoingmail.ReasonRefused, outgoingmail.ReasonUnreachable, outgoingmail.ReasonReconnect, outgoingmail.ReasonNeedsAccess, outgoingmail.ReasonNotAttached} {
		keys = append(keys, "failed."+string(reason))
	}
	for language, words := range texts.Languages {
		for _, key := range keys {
			if words["mail."+key] == "" {
				t.Errorf("%s 缺 mail.%s", language, key)
			}
		}
	}
}

// 连接器那一页写的谷歌邮箱能做什么：没开发邮件的写只读，开了的写点了才发。
func TestPresetDescriptionSaysItSends(t *testing.T) {
	gmail, _ := connectors.PresetOf(connectors.PresetGmail)
	texts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	for language, words := range texts.Languages {
		readOnly := (&Server{texts: texts}).presetDescription(language, gmail)
		sending := (&Server{opts: Options{Mail: &outgoingmail.Service{}}, texts: texts}).presetDescription(language, gmail)
		if readOnly != words["connector.gmail.description"] || sending == readOnly || sending != words["connector.gmail.description_sending"] || sending == "" {
			t.Errorf("%s：%q / %q", language, readOnly, sending)
		}
	}
}

// 没发出去的草稿（等着点发送的、过期了的）App 里看得到：导出里也有，标明没有发；发过的不混在一起。
func TestUnsentMailsAreExported(t *testing.T) {
	told := make(chan accounts.DataExport, 1)
	draft := func(body string) braintest.Reply {
		return braintest.Call(tools.DraftMailTool, map[string]any{"to": []map[string]any{{"address": "friend@example.com"}}, "subject": "周末", "body": body})
	}
	box, service := mailToolbox(t, &postbox{}, 0)
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t, draft("发了的那封"), braintest.Say("好。"), draft("没发的那封"), braintest.Say("好。"))}, box, func(options *Options) {
		exports := dataexport.Open(t.Context(), dataexport.Options{Dir: filepath.Join(t.TempDir(), "exports"), Records: options.Accounts.(*accounts.Store), Logger: quietLogger,
			Tell: func(export accounts.DataExport) { told <- export }})
		t.Cleanup(func() { _ = exports.Close() })
		options.Mail, options.Exports = service, exports
	})
	_, created := f.call(t, "POST", "/api/v1/conversations", f.adminKey.AccessToken, `{}`)
	for i, said := range []string{"给 friend@example.com 写封信", "再给 friend@example.com 写一封"} {
		f.stream(t, created["conversation_id"].(string), f.adminKey.AccessToken, fmt.Sprintf(`{"text":%q}`, said))
		if i == 0 {
			waiting, err := service.Waiting(t.Context(), "主人")
			if err != nil || len(waiting) != 1 {
				t.Fatal(waiting, err)
			}
			if sent, err := service.Send(t.Context(), "主人", waiting[0].ID, 1); err != nil || sent.State != outgoingmail.StateSent {
				t.Fatal(sent, err)
			}
		}
	}
	var out struct {
		Mails  []appapi.Mail `json:"mails"`
		Unsent struct {
			Note    string        `json:"note"`
			Waiting []appapi.Mail `json:"waiting"`
			Expired []appapi.Mail `json:"expired"`
		} `json:"unsent"`
	}
	contents := f.exported(t, told)
	if err := json.Unmarshal([]byte(contents["mails.json"]), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Mails) != 1 || out.Mails[0].Body != "发了的那封" || len(out.Unsent.Waiting) != 1 || out.Unsent.Waiting[0].Body != "没发的那封" || !strings.Contains(out.Unsent.Note, "没有发") {
		t.Errorf("%s", contents["mails.json"])
	}
	if !strings.Contains(contents["index.html"], "没发出去的") {
		t.Errorf("目录里要写：%s", contents["index.html"])
	}
}
