package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outgoingmail"
)

// 发邮件的工具：只能起草、改、不要了、列出来。⛔ 没有发送的工具：发只能主人在 App 里点（internal/appserver）。

// 工具名（只在这里定义一处）。
const (
	DraftMailTool   = "draft_mail"
	ReviseMailTool  = "revise_mail"
	DiscardMailTool = "discard_mail"
	ListMailsTool   = "list_mails"
)

// MailToolNames 是发邮件的全部工具：只给接了邮箱的人（Toolbox.OfferOnlyTo）。
var MailToolNames = []string{DraftMailTool, ReviseMailTool, DiscardMailTool, ListMailsTool}

// MailDesk 是发邮件的工具要用的（outgoingmail.Service 实现）。
type MailDesk interface {
	Draft(ctx context.Context, person string, request outgoingmail.Request) (outgoingmail.Mail, error)
	Revise(ctx context.Context, person, id string, change outgoingmail.Change, sawOutside bool, evidence outgoingmail.Evidence) (outgoingmail.Mail, error)
	Discard(ctx context.Context, person, id string) (outgoingmail.Mail, error)
	Waiting(ctx context.Context, person string) ([]outgoingmail.Mail, error)
	Records(ctx context.Context, person, before string, limit int) ([]outgoingmail.Mail, error)
}

const (
	// mailToolTimeout：起草时要去邮箱取原信、查以前发没发过、另请代理核对一遍，比别的工具久。定值
	mailToolTimeout = 40 * time.Second
	// listedMails、listedBodyRunes：列发过的最多几封、正文最多几个字。定值
	listedMails     = 10
	listedBodyRunes = 500
)

// onlyInApp 写在说明和结果里：谁能发。
const onlyInApp = "发送只能主人自己在 App 里点：你发不了，主人说「发吧」「好」也不算，请他在 App 里看过收件人、主题、全文再点「发送」。"

// MailTools 是发邮件的工具。
func MailTools(desk MailDesk, location *time.Location, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "mail")
	written := func(ctx context.Context, mail outgoingmail.Mail) draftedMailOutput {
		brain.ShowCard(ctx, brain.Card{Kind: brain.CardMail, Mail: brain.MailRef{ID: mail.ID, Version: mail.Version}})
		if mail.Reply != nil { // 收件人、主题是从别人的信里取的
			brain.NoteOutsideContent(ctx)
		}
		note := "草稿放在 App 的「等你处理」里了。" + onlyInApp
		if brain.OwnerSeesCards(ctx) {
			note = "草稿的卡片已经出现在回答下面。" + onlyInApp
		}
		return draftedMailOutput{Mail: mailView(mail, location), Notes: markTexts(mail), Note: note}
	}
	return func(server *mcp.Server) {
		AddTool(server, takesUpTo(mailToolTimeout, &mcp.Tool{Name: DraftMailTool, Annotations: Changes,
			Description: "替主人起草一封邮件（新写一封，或者回一封），放在 App 里等他看。" + onlyInApp +
				"收件人要写完整的邮箱地址，⛔ 不猜：主人只说了名字的，先从邮件里找，找到的地址列给他选。" +
				"回信时填 reply_to_thread_id 和 reply_to_message_id：收件人、主题照原信自己填好，to、subject 都空着，只写 body；主人明说要加人、换人时才填 to、cc。" +
				"正文按主人平时说话的语气写，纯文字，不用 Markdown；拿不准的事不要替他写。" +
				"结果里 notes 是要提醒主人看一眼的，简短说一句。"}),
			func(ctx context.Context, in draftMailInput) (draftedMailOutput, error) {
				request := outgoingmail.Request{Thread: brain.TurnPlaceFrom(ctx).Thread, Origin: outgoingmail.OriginAsked, To: in.To.addresses(), Cc: in.Cc.addresses(), Subject: in.Subject, Body: in.Body,
					SawOutside: brain.SeesOutsideContent(ctx), Evidence: mailEvidence(ctx)}
				if in.ReplyToMessageID != "" || in.ReplyToThreadID != "" {
					if in.ReplyToMessageID == "" || in.ReplyToThreadID == "" {
						return draftedMailOutput{}, brain.InvalidArguments(errors.New("回信要同时填 reply_to_thread_id 和 reply_to_message_id"))
					}
					request.ReplyTo = &outgoingmail.ReplyTo{ThreadID: in.ReplyToThreadID, MessageID: in.ReplyToMessageID}
				}
				mail, err := desk.Draft(ctx, brain.SpeakerFrom(ctx), request)
				if err != nil {
					return draftedMailOutput{}, mailFailure(err)
				}
				logger.Info("起草了一封邮件", "mail", mail.ID, "reply", mail.Reply != nil)
				return written(ctx, mail), nil
			})
		AddTool(server, takesUpTo(mailToolTimeout, &mcp.Tool{Name: ReviseMailTool, Annotations: Changes,
			Description: "改一封还没发的草稿（主人说「语气客气点」「加一句」「换个主题」）：出新的一版，旧的作废。只填要改的；body 写改完以后的整篇。" + onlyInApp +
				"mail_id 用起草时、" + ListMailsTool + " 结果里的。"}),
			func(ctx context.Context, in reviseMailInput) (draftedMailOutput, error) {
				change := outgoingmail.Change{}
				if in.To != nil {
					to := in.To.addresses()
					change.To = &to
				}
				if in.Cc != nil {
					cc := in.Cc.addresses()
					change.Cc = &cc
				}
				if in.Subject != "" {
					change.Subject = &in.Subject
				}
				if in.Body != "" {
					change.Body = &in.Body
				}
				if change == (outgoingmail.Change{}) {
					return draftedMailOutput{}, brain.InvalidArguments(errors.New("要改什么没有填"))
				}
				mail, err := desk.Revise(ctx, brain.SpeakerFrom(ctx), in.MailID, change, brain.SeesOutsideContent(ctx), mailEvidence(ctx))
				if err != nil {
					return draftedMailOutput{}, mailFailure(err)
				}
				return written(ctx, mail), nil
			})
		AddTool(server, &mcp.Tool{Name: DiscardMailTool, Annotations: Changes,
			Description: "主人说这封不发了、不要了时用：草稿作废。已经发出去的收不回来。"},
			func(ctx context.Context, in mailIDInput) (mailJSON, error) {
				mail, err := desk.Discard(ctx, brain.SpeakerFrom(ctx), in.MailID)
				if err != nil {
					return mailJSON{}, mailFailure(err)
				}
				return mailView(mail, location), nil
			})
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListMailsTool, Annotations: ReadOnly,
			Description: fmt.Sprintf("列出还在等主人点发送的草稿，和最近点过发送的 %d 封（发没发出去、发了什么）。主人问「那封发了吗」「上次给他写了什么」、要改以前的草稿时用。", listedMails)}),
			func(ctx context.Context, _ struct{}) (mailListOutput, error) {
				person := brain.SpeakerFrom(ctx)
				waiting, err := desk.Waiting(ctx, person)
				if err != nil {
					return mailListOutput{}, err
				}
				records, err := desk.Records(ctx, person, "", listedMails)
				if err != nil {
					return mailListOutput{}, err
				}
				out := mailListOutput{Waiting: []mailJSON{}, Sent: []mailJSON{}}
				for _, mail := range waiting {
					out.Waiting = append(out.Waiting, mailView(mail, location))
				}
				for _, mail := range records {
					out.Sent = append(out.Sent, mailView(mail, location))
				}
				for _, mail := range append(waiting, records...) {
					if mail.SawOutside || mail.Reply != nil {
						brain.NoteOutsideContent(ctx)
						break
					}
				}
				return out, nil
			})
	}
}

type mailAddressInput struct {
	Address string `json:"address" jsonschema:"完整的邮箱地址"`
	Name    string `json:"name,omitempty" jsonschema:"显示的名字，知道才填"`
}

type mailAddressesInput []mailAddressInput

func (in mailAddressesInput) addresses() []outgoingmail.Address {
	addresses := make([]outgoingmail.Address, 0, len(in))
	for _, one := range in {
		addresses = append(addresses, outgoingmail.Address{Address: one.Address, Name: one.Name})
	}
	return addresses
}

type draftMailInput struct {
	To               mailAddressesInput `json:"to,omitempty" jsonschema:"收件人；回信时空着就是照原信"`
	Cc               mailAddressesInput `json:"cc,omitempty" jsonschema:"抄送"`
	Subject          string             `json:"subject,omitempty" jsonschema:"主题；回信时空着"`
	Body             string             `json:"body" jsonschema:"正文，纯文字：写完整、能直接寄出去的。⛔ 不留要他填的空（「[电话]」「○○」）：缺的那一样先问他，或者不写那一句。只写他说了的事，客套话可以加；不替他许诺（「今天会交接好」）、不编理由，他没说的星期几、时间、细节不写"`
	ReplyToThreadID  string             `json:"reply_to_thread_id,omitempty" jsonschema:"回信：原信所在的会话的编号（查邮件的结果里的）"`
	ReplyToMessageID string             `json:"reply_to_message_id,omitempty" jsonschema:"回信：回的是会话里的哪一封"`
}

type reviseMailInput struct {
	MailID  string             `json:"mail_id" jsonschema:"哪一封"`
	To      mailAddressesInput `json:"to,omitempty" jsonschema:"改完以后的全部收件人"`
	Cc      mailAddressesInput `json:"cc,omitempty" jsonschema:"改完以后的全部抄送"`
	Subject string             `json:"subject,omitempty" jsonschema:"新的主题；回信的主题照原信，改不了"`
	Body    string             `json:"body,omitempty" jsonschema:"改完以后的整篇正文，能直接寄出去的。⛔ 不留要他填的空（「[电话]」「○○」）：要加的话里缺了什么（他的电话号码），先问他，问到了再改。照样不加他没说的事、不替他许诺"`
}

type mailIDInput struct {
	MailID string `json:"mail_id" jsonschema:"哪一封"`
}

// mailJSON 是交给模型的一封。
type mailJSON struct {
	MailID  string   `json:"mail_id"`
	State   string   `json:"state"` // outgoingmail.State
	To      []string `json:"to"`
	Cc      []string `json:"cc,omitempty"`
	Subject string   `json:"subject"`
	Body    string   `json:"body"`
	At      string   `json:"at"`             // 拿给主人看的、点了发送的时间
	Note    string   `json:"note,omitempty"` // 要照实说的
}

type draftedMailOutput struct {
	Mail  mailJSON `json:"mail"`
	Notes []string `json:"notes,omitempty"` // 要提醒主人看一眼的
	Note  string   `json:"note"`
}

type mailListOutput struct {
	Waiting []mailJSON `json:"waiting"` // 还在等主人在 App 里点发送的
	Sent    []mailJSON `json:"sent"`    // 点过发送的，新的在前；state 说明发没发出去
}

func mailView(mail outgoingmail.Mail, location *time.Location) mailJSON {
	line := func(list []outgoingmail.Address) (lines []string) {
		for _, address := range list {
			lines = append(lines, strings.TrimSpace(address.Name+" <"+address.Address+">"))
		}
		return lines
	}
	at := mail.SendingAt
	if at.IsZero() {
		at = mail.ProposedAt
	}
	view := mailJSON{MailID: mail.ID, State: string(mail.State), To: line(mail.Content.To), Cc: line(mail.Content.Cc), Subject: mail.Content.Subject, Body: mail.Content.Body, At: at.In(location).Format(time.RFC3339)}
	if short := brain.HeadRunes(view.Body, listedBodyRunes); short != view.Body && mail.State != outgoingmail.StateOpen { // 等着的可能要改：给全文
		view.Body = short + "……（后面还有）"
	}
	switch mail.State {
	case outgoingmail.StateUnknown:
		view.Note = "不知道发出去没有：照实说，请主人去邮箱的「已发送」里看一眼。不要再起草一封一样的。"
	case outgoingmail.StateFailed:
		view.Note = "没发出去。"
	case outgoingmail.StateExpired:
		view.Note = "过期了，没有发；主人在 App 里能一键再来一次。"
	}
	return view
}

// markTexts 是要提醒主人看一眼的（App 的卡片上另有写好的）。
func markTexts(mail outgoingmail.Mail) (texts []string) {
	for _, note := range mail.Notes.Recipients {
		for _, mark := range note.Marks {
			switch mark {
			case outgoingmail.MarkFirstTime:
				texts = append(texts, note.Address+"：第一次发给这个地址")
			case outgoingmail.MarkLooksLike:
				texts = append(texts, note.Address+"：看起来像 "+note.Like+"，但是地址不一样")
			case outgoingmail.MarkNotInOriginal:
				texts = append(texts, note.Address+"：原信里没有这个人")
			case outgoingmail.MarkFromOutside:
				texts = append(texts, note.Address+"：主人没说过这个地址，是从邮件、网页里找来的")
			}
		}
	}
	for _, address := range mail.Notes.LeftOut {
		texts = append(texts, "没有发给写信来的 "+address.Address)
	}
	for _, link := range mail.Notes.Links {
		texts = append(texts, "正文里的网址主人没写过："+link)
	}
	quoted := func(quotes []string) string { return "「" + strings.Join(quotes, "」「") + "」" }
	review := mail.Notes.Review
	if len(review.Blanks) > 0 {
		texts = append(texts, "还留着要主人填的空，填上以前发不了："+quoted(review.Blanks)+"。现在就问他，问到了用 "+ReviseMailTool+" 改")
	}
	if len(review.Unsaid) > 0 {
		texts = append(texts, "这几处主人没说过，照实告诉他："+quoted(review.Unsaid))
	}
	for _, wrong := range review.Weekdays {
		texts = append(texts, "「"+wrong.Quote+"」的星期几写错了："+wrong.Date.Format(time.DateOnly)+" 是 "+wrong.Date.Weekday().String()+"。用 "+ReviseMailTool+" 改")
	}
	for _, clash := range review.Clashes {
		texts = append(texts, "前后对不上："+quoted([]string{clash.One, clash.Other}))
	}
	return texts
}

// mailFailure 把发邮件的错误换成交给模型的：参数不对的叫它改，再试也一样的叫它别试。
func mailFailure(err error) error {
	var notSent *outgoingmail.NotSentError
	switch {
	case errors.As(err, &notSent):
		why := map[outgoingmail.Reason]string{
			outgoingmail.ReasonNeedsAccess: "主人接谷歌邮箱时只同意了读，没同意发：请他在 App 或网页的「连接器」里重新接入一次谷歌邮箱，同意发信，再来写",
			outgoingmail.ReasonReconnect:   "谷歌邮箱的授权过期了：请主人在「连接器」里重新接入",
			outgoingmail.ReasonNotAttached: "主人没有接谷歌邮箱：请他在「连接器」里接入",
		}[notSent.Reason]
		return brain.NoRetry(errors.New("没有起草：" + cmp.Or(why, err.Error())))
	case errors.Is(err, outgoingmail.ErrOriginalWithheld):
		return brain.NoRetry(errors.New("没有起草：邮箱没有把原信给 haro 看，不知道该回给谁。照实告诉主人；他说出收件人的地址的话，可以新写一封"))
	case errors.Is(err, outgoingmail.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这一封：先用 " + ListMailsTool + " 找到编号"))
	case errors.Is(err, outgoingmail.ErrClosed):
		return brain.NoRetry(errors.New("这一封已经点了发送、或者正在发，改不了、收不回来：要另说的新写一封"))
	case errors.Is(err, outgoingmail.ErrInvalid), errors.Is(err, outgoingmail.ErrUnknownAddress), errors.Is(err, outgoingmail.ErrOriginalNotFound), errors.Is(err, outgoingmail.ErrChanged):
		return brain.InvalidArguments(err)
	case errors.Is(err, outgoingmail.ErrReplySubject):
		return brain.InvalidArguments(errors.New("回信的主题照原信：subject 空着"))
	}
	return err
}

// conversationEvidence 从这条对话里看一个地址、一个网址是不是主人自己写的、有没有出现过，主人和 haro 说了什么（outgoingmail.Evidence）。
type conversationEvidence struct {
	owner []string            // 主人自己说的话
	talk  []outgoingmail.Line // 两边说的话
	found []string            // 工具的结果里写着的（模型先写进参数里的那几次不算：结果会把参数原样写回来）
	seen  *seenAddresses
}

func mailEvidence(ctx context.Context) *conversationEvidence {
	evidence := &conversationEvidence{seen: &seenAddresses{addresses: map[string]bool{}, owner: map[string]bool{}, names: map[string]bool{}}}
	asked := map[string]string{} // 哪次调用的参数里写了什么
	for _, message := range brain.TranscriptFrom(ctx) {
		switch {
		case message.Role == brain.RoleUser && !message.Synthetic:
			evidence.owner = append(evidence.owner, message.Text)
			evidence.talk = append(evidence.talk, outgoingmail.Line{ByOwner: true, Text: message.Text})
			evidence.seen.add(addressesIn(message.Text)...)
			evidence.seen.addOwnerWords(message.Text)
		case message.Role == brain.RoleAssistant:
			if strings.TrimSpace(message.Text) != "" {
				evidence.talk = append(evidence.talk, outgoingmail.Line{Text: message.Text})
			}
			for _, call := range message.ToolCalls {
				asked[call.ID] = strings.Join(stringsIn(call.Arguments), "\n")
			}
		case message.Role == brain.RoleTool && !slices.Contains(MailToolNames, message.ToolName):
			for _, text := range textsIn(message.Text) {
				if given := asked[message.ToolCallID]; given != "" {
					text = withoutWritten(text, given)
				}
				evidence.found = append(evidence.found, text)
			}
		}
	}
	return evidence
}

// withoutWritten 去掉 text 里模型在参数里写过的邮箱地址。
func withoutWritten(text, arguments string) string {
	for word := range strings.FieldsFuncSeq(arguments, func(r rune) bool { return !partOfAddress(r) }) {
		if strings.Contains(word, "@") {
			text = strings.ReplaceAll(text, word, " ")
		}
	}
	return text
}

// partOfAddress 是能写在邮箱地址里的字。
func partOfAddress(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._%+-@", r)
}

// mentions 判断 text 里有没有写着整个 address（不是别的更长的地址的一段）。日文、中文输入法打出来的全角 ＠、字母也认得。
func mentions(text, address string) bool {
	text = norm.NFKC.String(text)
	return slices.ContainsFunc(strings.FieldsFunc(text, func(r rune) bool { return !partOfAddress(r) }), func(word string) bool {
		return strings.EqualFold(strings.Trim(word, "."), address)
	})
}

// Talk、Wrote、Mentioned、NewLinks 实现 outgoingmail.Evidence。
func (e *conversationEvidence) Talk() []outgoingmail.Line { return outgoingmail.RecentTalk(e.talk) }

func (e *conversationEvidence) Wrote(address string) bool {
	return slices.ContainsFunc(e.owner, func(text string) bool { return mentions(text, address) })
}

func (e *conversationEvidence) Mentioned(address string) bool {
	return e.Wrote(address) || slices.ContainsFunc(e.found, func(text string) bool { return mentions(text, address) })
}

func (e *conversationEvidence) NewLinks(text string) (links []string) {
	for _, found := range addressPattern.FindAllString(text, -1) {
		if link := strings.TrimRight(found, trailingMarks); !e.seen.allows(found) && !e.seen.allows(link) && !slices.Contains(links, link) {
			links = append(links, link)
		}
	}
	for _, link := range bareLinks(addressPattern.ReplaceAllString(text, " ")) {
		if !e.seen.allows("https://"+link) && !slices.Contains(links, link) {
			links = append(links, link)
		}
	}
	return links
}

// bareLink 是没写 https:// 的网址：邮箱里多半会自动变成能点的。前面是 @ 的（邮箱地址）由 bareLinks 去掉。
var bareLink = regexp.MustCompile(`(?i)[@.\w%+-]*(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*[a-z0-9](?::\d+)?(?:/[^\s"<>` + "`" + `、，。；：！？）】」』]*)?`)

// bareLinks 找出 text 里没写 https:// 的网址：www. 开头的、后面跟着路径的、结尾是真有的域名的（公共后缀表）。
func bareLinks(text string) (links []string) {
	for _, found := range bareLink.FindAllString(text, -1) {
		link := strings.TrimRight(found, trailingMarks)
		host, _, path := strings.Cut(link, "/")
		host, _, _ = strings.Cut(strings.ToLower(host), ":")
		suffix, listed := publicsuffix.PublicSuffix(host) // 不在表里的 suffix 就是最后一段；github.io 这类私人的带着点
		if !strings.Contains(host, "@") && (listed || strings.Contains(suffix, ".") || path || strings.HasPrefix(host, "www.")) {
			links = append(links, link)
		}
	}
	return links
}
