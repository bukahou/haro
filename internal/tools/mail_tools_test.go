package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outgoingmail"
)

// mailDesk 记下收到的，照给的交回。
type mailDesk struct {
	request outgoingmail.Request
	change  outgoingmail.Change
	id      string
	err     error
}

func (d *mailDesk) mail(content outgoingmail.Content) outgoingmail.Mail {
	return outgoingmail.Mail{ID: "m1", Version: 1, Latest: 1, State: outgoingmail.StateOpen, Content: content}
}
func (d *mailDesk) Draft(_ context.Context, _ string, request outgoingmail.Request) (outgoingmail.Mail, error) {
	d.request = request
	mail := d.mail(outgoingmail.Content{To: request.To, Subject: request.Subject, Body: request.Body})
	mail.Notes = outgoingmail.Notes{Recipients: []outgoingmail.RecipientNote{{Address: "a@example.com", Marks: []outgoingmail.Mark{outgoingmail.MarkFirstTime}}},
		Review: outgoingmail.Review{Done: true, Blanks: []string{"[电话]"}, Unsaid: []string{"今天会交接好"}, Weekdays: []outgoingmail.WrongWeekday{{Quote: "1月10日（土）", Date: time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC), Written: time.Saturday}},
			Clashes: []outgoingmail.Clash{{One: "三点开始", Other: "两点结束"}}}}
	return mail, d.err
}
func (d *mailDesk) Revise(_ context.Context, _, id string, change outgoingmail.Change, _ bool, _ outgoingmail.Evidence) (outgoingmail.Mail, error) {
	d.id, d.change = id, change
	return d.mail(outgoingmail.Content{}), d.err
}
func (d *mailDesk) Discard(_ context.Context, _, id string) (outgoingmail.Mail, error) {
	d.id = id
	return outgoingmail.Mail{ID: id, State: outgoingmail.StateCancelled}, d.err
}
func (d *mailDesk) Waiting(context.Context, string) ([]outgoingmail.Mail, error) {
	return []outgoingmail.Mail{d.mail(outgoingmail.Content{Body: strings.Repeat("长", 900)})}, nil
}
func (d *mailDesk) Records(context.Context, string, string, int) ([]outgoingmail.Mail, error) {
	return []outgoingmail.Mail{{ID: "m0", State: outgoingmail.StateUnknown, Content: outgoingmail.Content{Body: strings.Repeat("长", 900)}, SendingAt: time.Unix(1000, 0)}}, nil
}

// 起草、改、不要了、列出来：没有发送的工具；只给接了邮箱的本人，别人看不到也调不动；出卡片、写明只能在 App 里点。
func TestMailTools(t *testing.T) {
	desk := &mailDesk{}
	box, err := NewToolbox(t.Context(), quietLogger, MailTools(desk, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	var names []string
	for _, spec := range box.AllSpecs() {
		names = append(names, spec.Name)
		if spec.RequiresConfirmation || strings.Contains(spec.Name, "send") {
			t.Errorf("不该有能发、要确认的：%+v", spec)
		}
	}
	if slices.Sort(names); !slices.Equal(names, slices.Sorted(slices.Values(MailToolNames))) {
		t.Errorf("%v", names)
	}
	for _, tool := range MailToolNames {
		if err := box.OfferOnlyTo(tool, func(person string) bool { return person == "主人" }); err != nil {
			t.Fatal(err)
		}
	}
	if err := box.OfferOnlyTo("没有的", nil); err == nil {
		t.Error("没有这个工具应报错")
	}
	if len(box.Specs()) != 0 || len(box.SpecsFor("客人")) != 0 || len(box.SpecsFor("主人")) != len(MailToolNames) {
		t.Errorf("给谁：%d %d %d", len(box.Specs()), len(box.SpecsFor("客人")), len(box.SpecsFor("主人")))
	}
	draft := map[string]any{"to": []any{map[string]any{"address": "a@example.com"}}, "subject": "周末", "body": "你好"}
	for name, ctx := range map[string]context.Context{"别人": brain.WithVoiceVerified(brain.WithSpeaker(t.Context(), "客人"), true), "没认出本人": brain.WithSpeaker(t.Context(), "主人")} {
		if _, err := box.Call(ctx, brain.ToolCall{Name: ListMailsTool}); !errors.Is(err, brain.ErrOwnerOnly) {
			t.Errorf("%s：%v", name, err)
		}
	}
	var cards []brain.Card
	at := brain.WithTurnPlace(ownerTurn(), brain.TurnPlace{Thread: "t1", At: time.Now()})
	home := brain.CollectCards(at, func(card brain.Card) { cards = append(cards, card) })
	out, err := callJSONWith[draftedMailOutput](t, home, box, DraftMailTool, draft)
	if err != nil || desk.request.Thread != "t1" || desk.request.To[0].Address != "a@example.com" || desk.request.Origin != outgoingmail.OriginAsked || len(cards) != 1 || cards[0].Kind != brain.CardMail ||
		cards[0].Mail != (brain.MailRef{ID: "m1", Version: 1}) || !strings.Contains(out.Note, "等你处理") || !strings.Contains(out.Note, "只能主人自己在 App 里点") || len(out.Notes) != 5 ||
		!strings.Contains(out.Notes[1], "「[电话]」") || !strings.Contains(out.Notes[3], "2027-01-10 是 Sunday") {
		t.Errorf("%+v %v %+v %+v", out, err, cards, desk.request)
	}
	for name, arguments := range map[string]map[string]any{"只写了会话": {"body": "x", "reply_to_thread_id": "t"}, "什么都没改": {"mail_id": "m1"}} {
		tool := DraftMailTool
		if name == "什么都没改" {
			tool = ReviseMailTool
		}
		if _, err := box.Call(home, brain.ToolCall{Name: tool, Arguments: arguments}); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}
	if _, err := box.Call(home, brain.ToolCall{Name: ReviseMailTool, Arguments: map[string]any{"mail_id": "m1", "body": "客气点"}}); err != nil || desk.id != "m1" || *desk.change.Body != "客气点" || desk.change.To != nil {
		t.Errorf("%v %+v", err, desk.change)
	}
	list, err := callJSONWith[mailListOutput](t, home, box, ListMailsTool, nil)
	if err != nil || len([]rune(list.Waiting[0].Body)) != 900 || len([]rune(list.Sent[0].Body)) > listedBodyRunes+10 || !strings.Contains(list.Sent[0].Note, "不要再起草一封一样的") {
		t.Errorf("等着的给全文、发过的给开头：%v", err)
	}
	for reason, want := range map[outgoingmail.Reason]string{outgoingmail.ReasonNeedsAccess: "重新接入", outgoingmail.ReasonReconnect: "过期", outgoingmail.ReasonNotAttached: "没有接"} {
		desk.err = &outgoingmail.NotSentError{Reason: reason}
		if _, err := box.Call(home, brain.ToolCall{Name: DraftMailTool, Arguments: draft}); !errors.Is(err, brain.ErrNoRetry) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s：%v", reason, err)
		}
	}
}

// 地址、网址是谁写的：主人写过的、查到的分得开；模型自己先写进参数里、结果又写回来的不算出现过；更长的地址的一段不算。
func TestMailEvidence(t *testing.T) {
	call := func(id, tool, address string) brain.ChatMessage {
		return brain.ChatMessage{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: id, Name: tool, Arguments: map[string]any{"query": address}}}}
	}
	evidence := mailEvidence(brain.WithTranscript(t.Context(), []brain.ChatMessage{
		{Role: brain.RoleUser, Text: "给 Wang.Li@example.com 写一封，附上 https://mine.example/a。"},
		{Role: brain.RoleUser, Text: "合成的 fake@example.com", Synthetic: true},
		{Role: brain.RoleAssistant, Text: "好的，said@example.com"},
		call("1", "gmail_search_threads", "from:guess@example.com"),
		{Role: brain.RoleTool, ToolCallID: "1", ToolName: "gmail_search_threads", Text: `{"query":"from:guess@example.com","threads":[{"sender":"zhang@example.com","snippet":"看 https://theirs.example/b"}]}`},
		call("2", DraftMailTool, "made-up@example.com"),
		{Role: brain.RoleTool, ToolCallID: "2", ToolName: DraftMailTool, Text: "made-up@example.com、echo@example.com 哪里都没出现过"},
	}))
	for address, want := range map[string][2]bool{ // 主人写过、出现过
		"wang.li@example.com": {true, true}, "zhang@example.com": {false, true}, "guess@example.com": {false, false}, "made-up@example.com": {false, false}, "echo@example.com": {false, false},
		"fake@example.com": {false, false}, "said@example.com": {false, false}, "li@example.com": {false, false}, "wang.li@example.co": {false, false},
	} {
		if got := [2]bool{evidence.Wrote(address), evidence.Mentioned(address)}; got != want {
			t.Errorf("%s：%v，应是 %v", address, got, want)
		}
	}
	for address, want := range map[string]bool{"ｗang.Li＠example.com": true, "wang.li＠example.com": true} { // 日文输入法打出来的全角
		typed := mailEvidence(brain.WithTranscript(t.Context(), []brain.ChatMessage{{Role: brain.RoleUser, Text: "给" + address + "写一封"}}))
		if typed.Wrote("wang.li@example.com") != want {
			t.Errorf("%q", address)
		}
	}
	if talk := evidence.Talk(); len(talk) != 2 || !talk[0].ByOwner || talk[1].ByOwner || talk[1].Text != "好的，said@example.com" {
		t.Errorf("两边说的话：%+v", talk)
	}
	if links := evidence.NewLinks("见 https://mine.example/a 和 https://theirs.example/b，还有 https://theirs.example/b。"); !slices.Equal(links, []string{"https://theirs.example/b"}) {
		t.Errorf("主人没写过的网址：%q", links)
	}
}

// 没写 https:// 的网址也标：邮箱里多半会自动变成能点的。邮箱地址、文件名、小数、主人自己写过的不标。
func TestBareLinksAreMarked(t *testing.T) {
	evidence := mailEvidence(brain.WithTranscript(t.Context(), []brain.ChatMessage{{Role: brain.RoleUser, Text: "附上我的 mysite.example.com/about 和 www.mine.com"}}))
	for text, want := range map[string][]string{
		"请到 www.evil.example 签字":                                {"www.evil.example"},
		"付款请到evil.example/pay?x=1。":                             {"evil.example/pay?x=1"},
		"看看 evil.com，还有 Shop.Evil.co.jp:8080/a 和 x.github.io":   {"evil.com", "Shop.Evil.co.jp:8080/a", "x.github.io"},
		"见 https://theirs.example/b 和 https://theirs.example/b": {"https://theirs.example/b"},
		"写给 legal@evil.com，a.b+c@evil.co.jp":                    nil,
		"第 3.5 版的 report.pdf，约 2.5kg，e.g. 这样，合计 1,234.50 元":     nil,
		"我的主页 mysite.example.com/about，www.mine.com/":           nil,
	} {
		if got := evidence.NewLinks(text); !slices.Equal(got, want) {
			t.Errorf("%s → %q，应是 %q", text, got, want)
		}
	}
}
