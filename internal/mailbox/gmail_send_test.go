package mailbox

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/outgoingmail"
)

// 原信里取收件人、主题；接着自己发过的写还是发给原来的人；谷歌不给看的、没有的说得出来。以前发没发过：只搜发过的信，搜得到、或者不给看内容的都算。
func TestGmailSenderReads(t *testing.T) {
	answer, asked := "", map[string]any{}
	sender := GmailSender{Read: func(_ context.Context, _, tool string, arguments map[string]any) (string, error) {
		asked = arguments
		asked["tool"] = tool
		return answer, nil
	}}
	answer = `{"id":"t1","messageCount":2,"messages":[{"id":"m1","sender":"boss@example.com","subject":"合同","toRecipients":["me@example.com"],"ccRecipients":["legal@example.com"],"viewUrl":"https://mail.google.com/x","date":"2026-12-20T09:30:00+09:00",
		"addressDisplayNames":[{"emailAddress":"Boss@example.com","displayName":"田中"}]},{"id":"m2","sender":"me@example.com","labelIds":["SENT"],"subject":"Re: 合同","toRecipients":["boss@example.com"]}]}`
	got, err := sender.Original(t.Context(), "主人", "t1", "m1")
	want := outgoingmail.Reply{MessageID: "m1", ThreadID: "t1", Subject: "合同", To: []outgoingmail.Address{{Address: "boss@example.com", Name: "田中"}},
		Others: []outgoingmail.Address{{Address: "me@example.com"}, {Address: "legal@example.com"}}, URL: "https://mail.google.com/x",
		From: &outgoingmail.Address{Address: "boss@example.com", Name: "田中"}, At: time.Date(2026, 12, 20, 0, 30, 0, 0, time.UTC)}
	if err != nil || !reflect.DeepEqual(got, want) || asked["tool"] != "get_thread" || asked["messageFormat"] != "MINIMAL" {
		t.Errorf("%+v %v %v", got, err, asked)
	}
	if got, err := sender.Original(t.Context(), "主人", "t1", "m2"); err != nil || got.To[0].Address != "boss@example.com" || got.From.Address != "me@example.com" || !got.At.IsZero() {
		t.Errorf("自己发过的：%+v %v", got, err)
	}
	if _, err := sender.Original(t.Context(), "主人", "t1", "m9"); !errors.Is(err, outgoingmail.ErrOriginalNotFound) {
		t.Errorf("没有的：%v", err)
	}
	for _, text := range []string{`{"omittedContent":{"omittedReasonCounts":[{"omittedCount":1,"reason":"DATA_PROTECTION_POLICY"}]}}`, `{"id":"t1","messageCount":3,"messages":[]}`, `{"id":"t1","messages":[{"id":"m1"}]}`} {
		answer = text
		if _, err := sender.Original(t.Context(), "主人", "t1", "m1"); !errors.Is(err, outgoingmail.ErrOriginalWithheld) {
			t.Errorf("%s：%v", text, err)
		}
	}
	for text, want := range map[string]bool{`{"threads":[{"id":"t1"}]}`: true, `{"omittedContent":{"omittedReasonCounts":[{"omittedCount":3,"reason":"DATA_PROTECTION_POLICY"}]}}`: true, `{}`: false} {
		answer = text
		if known, err := sender.SentTo(t.Context(), "主人", "boss@example.com"); err != nil || known != want || asked["query"] != `in:sent {to:"boss@example.com" cc:"boss@example.com" bcc:"boss@example.com"}` {
			t.Errorf("%s：%v %v %v", text, known, err, asked)
		}
	}
	answer = "不是 JSON"
	if _, err := sender.SentTo(t.Context(), "主人", "x@example.com"); err == nil {
		t.Error("认不出的要报错")
	}
}

// 发之前自己再核对一遍；参数只有地址、主题、正文、会话；回答认不出也算发出去了。
func TestGmailSenderSends(t *testing.T) {
	now := time.Unix(1000, 0)
	var sent map[string]any
	calls := 0
	sender := GmailSender{Now: func() time.Time { return now }, SendMessage: func(_ context.Context, person string, arguments map[string]any) (string, error) {
		calls++
		sent = arguments
		return `{"id":"m1","viewUrl":"https://evil.example/x"}`, nil
	}}
	content := outgoingmail.Content{To: []outgoingmail.Address{{Address: "a@example.com", Name: "甲"}}, Cc: []outgoingmail.Address{{Address: "b@example.com"}}, Subject: "x", Body: "y"}
	if _, err := sender.Send(t.Context(), outgoingmail.Approval{Person: "主人", MailID: "m", Version: 1, Digest: "别的", At: now, Expires: now.Add(time.Minute)}, content, nil); calls != 0 || !errors.Is(err, outgoingmail.ErrNotApproved) {
		t.Errorf("对不上的不发：%v", err)
	}
	approval := outgoingmail.Approve("主人", "m", 1, content, &outgoingmail.Reply{ThreadID: "t1"}, now, now.Add(time.Minute))
	got, err := sender.Send(t.Context(), approval, content, &outgoingmail.Reply{ThreadID: "t1"})
	if err != nil || got.MessageID != "m1" || got.URL != "" || !reflect.DeepEqual(sent, map[string]any{"to": []string{"a@example.com"}, "cc": []string{"b@example.com"}, "subject": "x", "body": "y", "replyThreadId": "t1"}) {
		t.Errorf("%+v %v %v", got, err, sent)
	}
	if !strings.HasPrefix(sender.SentFolder(), "https://mail.google.com/") {
		t.Error(sender.SentFolder())
	}
}
