package appserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/outgoingmail"
)

// 替主人发的邮件：看收件人、主题、全文，直接改字，点了才发；发送记录。发送只有这一个入口：登录的本人在 App、网页里点，家里口头说的不算。

// OutgoingMail 是替主人发的邮件（outgoingmail.Service 实现）。
type OutgoingMail interface {
	Find(ctx context.Context, person, id string, version int) (outgoingmail.Mail, error)
	Carried(ctx context.Context, person, id string, version int) (outgoingmail.Mail, error)
	Waiting(ctx context.Context, person string) ([]outgoingmail.Mail, error)
	Expired(ctx context.Context, person string, limit int) ([]outgoingmail.Mail, error)
	Records(ctx context.Context, person, before string, limit int) ([]outgoingmail.Mail, error)
	Edit(ctx context.Context, person, id string, version int, change outgoingmail.Change) (outgoingmail.Mail, error)
	Send(ctx context.Context, person, id string, version int) (outgoingmail.Mail, error)
	Retry(ctx context.Context, person, id string, version int) (outgoingmail.Mail, error)
	Discard(ctx context.Context, person, id string) (outgoingmail.Mail, error)
	Remove(ctx context.Context, person, id string) error
	SentFolder() string
}

const (
	pendingMail = "mail"
	screenMail  = "mail"
	// mailPage 是发送记录一页几封。定值
	mailPage = 30
	// expiredMails 是过期了没发的最多列几封（写在契约里）。定值
	expiredMails = 30
)

// mailStates 是写进契约的状态（MailState），和存着的几种对应。
var mailStates = map[outgoingmail.State]string{outgoingmail.StateOpen: "waiting", outgoingmail.StateSending: "sending", outgoingmail.StateSent: "sent", outgoingmail.StateFailed: "failed",
	outgoingmail.StateUnknown: "unknown", outgoingmail.StateExpired: "expired", outgoingmail.StateCancelled: "discarded"}

const mailSuperseded = "superseded"

// mailOf 写成给 App 直接显示的样子。
func (s *Server) mailOf(ctx context.Context, mail outgoingmail.Mail) appapi.Mail {
	say := func(key string, values map[string]string) string {
		return s.texts.say(s.languageOf(ctx), "mail."+key, values)
	}
	state := mailStates[mail.State]
	if mail.Superseded() {
		state = mailSuperseded
	}
	out := appapi.Mail{MailId: mail.ID, Version: mail.Version, State: state, StateLabel: say("state."+state, nil), OriginLabel: say("origin."+string(mail.Origin), nil),
		To: s.mailRecipients(ctx, mail, mail.Content.To), Cc: s.mailRecipients(ctx, mail, mail.Content.Cc), Subject: mail.Content.Subject, Body: mail.Content.Body, Notices: []string{},
		WrittenLabel: say("written."+string(mail.Author), map[string]string{"time": s.deadlineText(ctx, mail.WrittenAt)}),
		CanSend:      mail.CanSend(), CanEdit: mail.CanChange(), CanDiscard: mail.Waiting(), CanRetry: mail.CanRetry(), CanDelete: mail.Settled() && !mail.Superseded(),
		SentAt: moment(mail.SendingAt), MailUrl: optional(mail.URL)}
	out.ConversationId, out.ConversationTitle = s.mailConversation(ctx, mail)
	if mail.Reply != nil {
		out.ReplyTo = &appapi.MailReplyTo{Subject: mail.Reply.Subject, SentAt: moment(mail.Reply.At), Url: optional(mail.Reply.URL)}
		if from := mail.Reply.From; from != nil {
			out.ReplyTo.From = &appapi.MailSender{Address: from.Address, Name: optional(from.Name)}
		}
	}
	if out.CanRetry {
		out.RetryLabel = optional(say("retry", nil))
	}
	review := mail.Notes.Review
	switch state {
	case "waiting":
		out.ExpiresAt, out.ExpiresNote = &mail.ExpiresAt, optional(say("expires", map[string]string{"time": s.deadlineText(ctx, mail.ExpiresAt)}))
		if len(review.Blanks) > 0 {
			out.StateNote = optional(say("blanks", map[string]string{"quotes": s.quoted(ctx, review.Blanks...)}))
		}
	case "failed":
		out.StateNote = optional(say("failed."+string(mail.Reason), nil))
	case "unknown":
		out.StateNote, out.MailUrl = optional(say("unknown.note", nil)), optional(s.opts.Mail.SentFolder())
	}
	if len(review.Unsaid) > 0 {
		out.Notices = append(out.Notices, say("notice.unsaid", map[string]string{"quotes": s.quoted(ctx, review.Unsaid...)}))
	}
	for _, wrong := range review.Weekdays {
		weekday := func(day time.Weekday) string { return s.opts.Phrases.WeekdayName(s.languageOf(ctx), day) }
		out.Notices = append(out.Notices, say("notice.weekday", map[string]string{"quote": s.quoted(ctx, wrong.Quote), "date": s.opts.Phrases.TimeText(s.languageOf(ctx), wrong.Date, wrong.Date, true),
			"weekday": weekday(wrong.Date.Weekday()), "written": weekday(wrong.Written)}))
	}
	for _, clash := range review.Clashes {
		out.Notices = append(out.Notices, say("notice.clash", map[string]string{"quotes": s.quoted(ctx, clash.One, clash.Other)}))
	}
	if !review.Done && mail.CanChange() {
		out.Notices = append(out.Notices, say("notice.unchecked", nil))
	}
	if mail.SawOutside {
		out.Notices = append(out.Notices, say("notice.outside", nil))
	}
	for _, address := range mail.Notes.LeftOut {
		out.Notices = append(out.Notices, say("notice.left_out", map[string]string{"address": address.Address}))
	}
	for _, link := range mail.Notes.Links {
		out.Notices = append(out.Notices, say("notice.link", map[string]string{"link": link}))
	}
	return out
}

// quoted 是信里的几处原话，按语言加上引号。
func (s *Server) quoted(ctx context.Context, quotes ...string) string {
	var out strings.Builder
	for _, quote := range quotes {
		out.WriteString(s.texts.say(s.languageOf(ctx), "mail.quote", map[string]string{"text": quote}))
	}
	return out.String()
}

func (s *Server) mailRecipients(ctx context.Context, mail outgoingmail.Mail, list []outgoingmail.Address) []appapi.MailRecipient {
	recipients := make([]appapi.MailRecipient, 0, len(list))
	for _, address := range list {
		note := mail.Notes.Of(address)
		recipient := appapi.MailRecipient{Address: address.Address, Name: optional(address.Name), Marks: []appapi.MailMark{}}
		for _, mark := range note.Marks {
			recipient.Marks = append(recipient.Marks, appapi.MailMark{Kind: string(mark), Label: s.texts.say(s.languageOf(ctx), "mail.mark."+string(mark), map[string]string{"like": note.Like})})
		}
		recipients = append(recipients, recipient)
	}
	return recipients
}

// mailConversation 是在哪条对话里写的、那条的标题（还没有的、语音那条没有）；那条删了的都没有。
func (s *Server) mailConversation(ctx context.Context, mail outgoingmail.Mail) (id, title *string) {
	if s.opts.Chat == nil {
		return nil, nil
	}
	thread, err := s.opts.Chat.Thread(ctx, mail.Person, mail.Thread)
	if err != nil {
		return nil, nil
	}
	if mail.Thread == brain.VoiceThread {
		return new(voiceConversationID), nil
	}
	return &mail.Thread, optional(thread.Title)
}

// mailPerson 是这次请求的人；没登录、没开发邮件时 denied 不为 nil。
func (s *Server) mailPerson(ctx context.Context) (person string, denied *problemReply) {
	account, denied := s.me(ctx)
	if denied == nil && s.opts.Mail == nil {
		problem := s.notImplemented(ctx)
		denied = &problem
	}
	return account.OwnerPerson, denied
}

// mailProblem 是这几个接口共用的「出错 → 状态和错误码」。
func (s *Server) mailProblem(ctx context.Context, what string, err error) problemReply {
	say := func(key string, values map[string]string) string {
		return s.texts.say(s.languageOf(ctx), "mail.conflict."+key, values)
	}
	switch {
	case errors.Is(err, outgoingmail.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
	case errors.Is(err, outgoingmail.ErrChanged):
		return s.conflict(ctx, say("changed", nil))
	case errors.Is(err, outgoingmail.ErrExpired):
		return s.conflict(ctx, say("expired", nil))
	case errors.Is(err, outgoingmail.ErrClosed):
		return s.conflict(ctx, say("closed", nil))
	case errors.Is(err, outgoingmail.ErrBlanks):
		return s.conflict(ctx, say("blanks", nil))
	case errors.Is(err, outgoingmail.ErrDailyLimit):
		return s.conflict(ctx, say("daily_limit", map[string]string{"limit": strconv.Itoa(outgoingmail.DailyLimit)}))
	case errors.Is(err, outgoingmail.ErrInvalid):
		if issue, ok := businessIssue(err); ok {
			return s.invalid(ctx, issue)
		}
	}
	return s.internalError(ctx, what, err)
}

// ListMails 实现 appapi.StrictServerInterface。
func (s *Server) ListMails(ctx context.Context, request appapi.ListMailsRequestObject) (appapi.ListMailsResponseObject, error) {
	person, denied := s.mailPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	before := deref(request.Params.Before)
	records, err := s.opts.Mail.Records(ctx, person, before, mailPage+1) // 多取一封：看还有没有更早的
	if err != nil {
		return s.mailProblem(ctx, "读发送记录", err), nil
	}
	out := appapi.MailList{Waiting: []appapi.Mail{}, Expired: []appapi.Mail{}, Records: []appapi.Mail{}}
	for _, mail := range records[:min(len(records), mailPage)] {
		out.Records = append(out.Records, s.mailOf(ctx, mail))
	}
	if len(records) > mailPage {
		out.NextBefore = &records[mailPage-1].ID
	}
	if before == "" {
		waiting, err := s.opts.Mail.Waiting(ctx, person)
		if err != nil {
			return s.mailProblem(ctx, "读等着发的邮件", err), nil
		}
		for _, mail := range waiting {
			out.Waiting = append(out.Waiting, s.mailOf(ctx, mail))
		}
		expired, err := s.opts.Mail.Expired(ctx, person, expiredMails)
		if err != nil {
			return s.mailProblem(ctx, "读过期了没发的邮件", err), nil
		}
		for _, mail := range expired {
			out.Expired = append(out.Expired, s.mailOf(ctx, mail))
		}
	}
	return appapi.ListMails200JSONResponse(out), nil
}

// GetMail 实现 appapi.StrictServerInterface。
func (s *Server) GetMail(ctx context.Context, request appapi.GetMailRequestObject) (appapi.GetMailResponseObject, error) {
	person, denied := s.mailPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	mail, err := s.opts.Mail.Find(ctx, person, request.MailId, deref(request.Params.Version))
	if err != nil {
		return s.mailProblem(ctx, "读一封邮件", err), nil
	}
	return appapi.GetMail200JSONResponse(s.mailOf(ctx, mail)), nil
}

// EditMail 实现 appapi.StrictServerInterface。
func (s *Server) EditMail(ctx context.Context, request appapi.EditMailRequestObject) (appapi.EditMailResponseObject, error) {
	person, denied := s.mailPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	addresses := func(given *[]appapi.MailAddress) *[]outgoingmail.Address {
		if given == nil {
			return nil
		}
		list := make([]outgoingmail.Address, 0, len(*given))
		for _, one := range *given {
			list = append(list, outgoingmail.Address{Address: one.Address, Name: deref(one.Name)})
		}
		return &list
	}
	mail, err := s.opts.Mail.Edit(ctx, person, request.MailId, request.Body.Version, outgoingmail.Change{To: addresses(request.Body.To), Cc: addresses(request.Body.Cc),
		Subject: request.Body.Subject, Body: request.Body.Body})
	if err != nil {
		return s.mailProblem(ctx, "改邮件", err), nil
	}
	return appapi.EditMail200JSONResponse(s.mailOf(ctx, mail)), nil
}

// SendMail 实现 appapi.StrictServerInterface：主人点了头，照他看着的那一版发。
func (s *Server) SendMail(ctx context.Context, request appapi.SendMailRequestObject) (appapi.SendMailResponseObject, error) {
	person, denied := s.mailPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	mail, err := s.opts.Mail.Send(ctx, person, request.MailId, request.Body.Version)
	if err != nil {
		return s.mailProblem(ctx, "发邮件", err), nil
	}
	return appapi.SendMail200JSONResponse(s.mailOf(ctx, mail)), nil
}

// RetryMail 实现 appapi.StrictServerInterface。
func (s *Server) RetryMail(ctx context.Context, request appapi.RetryMailRequestObject) (appapi.RetryMailResponseObject, error) {
	person, denied := s.mailPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	mail, err := s.opts.Mail.Retry(ctx, person, request.MailId, request.Body.Version)
	if err != nil {
		return s.mailProblem(ctx, "再来一次", err), nil
	}
	return appapi.RetryMail200JSONResponse(s.mailOf(ctx, mail)), nil
}

// DiscardMail 实现 appapi.StrictServerInterface。
func (s *Server) DiscardMail(ctx context.Context, request appapi.DiscardMailRequestObject) (appapi.DiscardMailResponseObject, error) {
	person, denied := s.mailPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	mail, err := s.opts.Mail.Discard(ctx, person, request.MailId)
	if err != nil {
		return s.mailProblem(ctx, "不要这封邮件", err), nil
	}
	return appapi.DiscardMail200JSONResponse(s.mailOf(ctx, mail)), nil
}

// DeleteMail 实现 appapi.StrictServerInterface。
func (s *Server) DeleteMail(ctx context.Context, request appapi.DeleteMailRequestObject) (appapi.DeleteMailResponseObject, error) {
	person, denied := s.mailPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	if err := s.opts.Mail.Remove(ctx, person, request.MailId); err != nil {
		return s.mailProblem(ctx, "删发送记录", err), nil
	}
	return appapi.DeleteMail204Response{}, nil
}

// mailCard 是对话里的一张：那次调用写的那一版（主人后来自己改了字的，是他改完的）。记录删掉了、读不出来的为 nil。
func (s *Server) mailCard(ctx context.Context, person string, ref brain.MailRef) *appapi.Mail {
	if s.opts.Mail == nil {
		return nil
	}
	mail, err := s.opts.Mail.Carried(ctx, person, ref.ID, ref.Version)
	if err != nil {
		if !errors.Is(err, outgoingmail.ErrNotFound) {
			s.logger.Warn("读邮件的卡片出错：这一张不显示", "err", err)
		}
		return nil
	}
	return new(s.mailOf(ctx, mail))
}

// mailsToSend 是「等你处理」里等他点发送的。
type mailsToSend struct{ s *Server }

func (mailsToSend) kind() string { return pendingMail }

func (mailsToSend) seenBy(accounts.Account) bool { return true }

func (m mailsToSend) count(ctx context.Context, account accounts.Account) (int, error) {
	waiting, err := m.s.opts.Mail.Waiting(ctx, account.OwnerPerson) // 平常十分钟以内的，没几封
	return len(waiting), err
}

func (m mailsToSend) list(ctx context.Context, account accounts.Account, limit int) ([]appapi.PendingItem, error) {
	waiting, err := m.s.opts.Mail.Waiting(ctx, account.OwnerPerson)
	if err != nil {
		return nil, err
	}
	var items []appapi.PendingItem
	for _, mail := range waiting[:min(len(waiting), limit)] {
		id, expires, first := mail.ID, mail.ExpiresAt, mail.Content.To[0]
		to := first.Address
		if first.Name != "" {
			to = first.Name + " <" + first.Address + ">"
		}
		if others := len(mail.Content.Recipients()) - 1; others > 0 {
			to = m.s.pendingText(ctx, "mail.to_more", map[string]string{"to": to, "count": strconv.Itoa(others)})
		}
		items = append(items, appapi.PendingItem{PendingId: pendingMail + ":" + id + ":" + strconv.Itoa(mail.Version), Kind: pendingMail, Title: m.s.pendingText(ctx, "mail.title", nil),
			Detail: m.s.parts(ctx, to, mail.Content.Subject), Note: optional(m.s.pendingText(ctx, "until", map[string]string{"time": m.s.deadlineText(ctx, expires)})),
			At: mail.ProposedAt, ExpiresAt: &expires, Target: appapi.PendingTarget{Screen: screenMail, MailId: &id}})
	}
	return items, nil
}

// needsSendAccess 判断这个连接器要不要写明「重新接入才能发」。
func (s *Server) needsSendAccess(connector connectors.Connector) bool {
	return s.opts.Mail != nil && s.opts.Connectors != nil && s.opts.Connectors.NeedsSendAccess(connector)
}
