package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/outgoingmail"
)

// GmailSender 用主人自己接的谷歌邮箱替他发（outgoingmail.Mailer）：原信、以前有没有给他发过信用读信的两个只读工具查，发用 send_message。
// 回答的样子、参数的写法都只在这个包里；几种发不了的原因由组装的一方换成 outgoingmail 的（*outgoingmail.NotSentError）。
type GmailSender struct {
	Read    Caller // 同 Gmail.Call
	CanSend func(ctx context.Context, person string) error
	// SendMessage 照参数发一封，只调一次（组装时接 connectors.Service.SendApproved）
	SendMessage func(ctx context.Context, person string, arguments map[string]any) (string, error)
	Now         func() time.Time // nil = time.Now
}

var _ outgoingmail.Mailer = GmailSender{}

// SentFolder 实现 outgoingmail.Mailer。
func (GmailSender) SentFolder() string { return "https://mail.google.com/mail/#sent" }

// Ready 实现 outgoingmail.Mailer。
func (g GmailSender) Ready(ctx context.Context, person string) error { return g.CanSend(ctx, person) }

// Original 实现 outgoingmail.Mailer：按会话读，只要地址和主题，不要正文。
func (g GmailSender) Original(ctx context.Context, person, threadID, messageID string) (outgoingmail.Reply, error) {
	text, err := g.Read(ctx, person, gmailRead, map[string]any{"threadId": threadID, "messageFormat": "MINIMAL"})
	if err != nil {
		return outgoingmail.Reply{}, err
	}
	var thread struct {
		gmailThread
		gmailAnswer
	}
	if err := errors.Join(json.Unmarshal([]byte(text), &thread.gmailThread), json.Unmarshal([]byte(text), &thread.gmailAnswer)); err != nil {
		return outgoingmail.Reply{}, fmt.Errorf("谷歌邮箱的回答（%s）认不出：%w", gmailRead, err)
	}
	i := slices.IndexFunc(thread.Messages, func(message gmailMessage) bool { return message.ID == messageID })
	switch {
	case i < 0 && (thread.policyOmitted() > 0 || thread.Count > len(thread.Messages)):
		return outgoingmail.Reply{}, outgoingmail.ErrOriginalWithheld
	case i < 0:
		return outgoingmail.Reply{}, outgoingmail.ErrOriginalNotFound
	}
	message := thread.Messages[i]
	reply := outgoingmail.Reply{MessageID: message.ID, ThreadID: threadID, Subject: message.Subject, To: message.addresses([]string{message.Sender}),
		Others: message.addresses(append(slices.Clone(message.To), message.Cc...)), URL: gmailLink(message.ViewURL)}
	if from := message.addresses([]string{message.Sender}); len(from) > 0 {
		reply.From = &from[0]
	}
	if !message.Date.IsZero() {
		reply.At = message.Date.UTC().Truncate(time.Second)
	}
	if message.own() { // 接着自己发过的那封写：还是发给那封的收件人
		reply.To, reply.Others = message.addresses(message.To), message.addresses(message.Cc)
	}
	if len(reply.To) == 0 {
		return outgoingmail.Reply{}, outgoingmail.ErrOriginalWithheld
	}
	return reply, nil
}

// addresses 配上显示的名字；空的不要。
func (m gmailMessage) addresses(list []string) []outgoingmail.Address {
	var out []outgoingmail.Address
	for _, address := range list {
		if address = strings.TrimSpace(address); address == "" {
			continue
		}
		named := outgoingmail.Address{Address: address}
		for _, entry := range m.Names {
			if strings.EqualFold(entry.Address, address) {
				named.Name = entry.Name
			}
		}
		out = append(out, named)
	}
	return out
}

// SentTo 实现 outgoingmail.Mailer：只搜发过的信（收件人、抄送、密送里有这个地址）；搜得到、谷歌不给看内容的也算有。
func (g GmailSender) SentTo(ctx context.Context, person, address string) (bool, error) {
	quoted := `"` + strings.ReplaceAll(address, `"`, "") + `"`
	text, err := g.Read(ctx, person, gmailSearch, map[string]any{"query": "in:sent {to:" + quoted + " cc:" + quoted + " bcc:" + quoted + "}", "pageSize": 1, "view": "THREAD_VIEW_IDS_ONLY"})
	if err != nil {
		return false, err
	}
	var answer gmailAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		return false, fmt.Errorf("谷歌邮箱的回答（%s）认不出：%w", gmailSearch, err)
	}
	return len(answer.Threads) > 0 || answer.policyOmitted() > 0, nil
}

// Send 实现 outgoingmail.Mailer。发之前自己再核对一遍：是他点的、就是点的那一版、没有过期。
func (g GmailSender) Send(ctx context.Context, approval outgoingmail.Approval, content outgoingmail.Content, reply *outgoingmail.Reply) (outgoingmail.Sent, error) {
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	if err := approval.Check(approval.Person, content, reply, now()); err != nil {
		return outgoingmail.Sent{}, &outgoingmail.NotSentError{Reason: outgoingmail.ReasonRefused, Err: err}
	}
	plain := func(list []outgoingmail.Address) []string {
		addresses := make([]string, 0, len(list))
		for _, address := range list {
			addresses = append(addresses, address.Address)
		}
		return addresses
	}
	arguments := map[string]any{"to": plain(content.To), "subject": content.Subject, "body": content.Body}
	if len(content.Cc) > 0 {
		arguments["cc"] = plain(content.Cc)
	}
	if reply != nil { // 只有发信权限时要用会话的编号（replyToMessageId 要读信的权限）
		arguments["replyThreadId"] = reply.ThreadID
	}
	text, err := g.SendMessage(ctx, approval.Person, arguments)
	if err != nil {
		return outgoingmail.Sent{}, err
	}
	var sent gmailMessage
	_ = json.Unmarshal([]byte(text), &sent) // 已经发出去了：回答认不出只是少了编号和网址
	return outgoingmail.Sent{MessageID: sent.ID, URL: gmailLink(sent.ViewURL)}, nil
}
