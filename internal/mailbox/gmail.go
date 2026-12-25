package mailbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
)

// 谷歌邮箱：经它的 MCP 服务（主人接的连接器），看信只用搜信（search_threads）、读信（get_thread，按会话读），发信见 gmail_send.go。搜索语句的写法、回答的样子都只在这里。

// Caller 用这个人接的谷歌邮箱调一个工具，返回服务给的全文（组装时接 connectors.Service.ReadUnattended，把它的错误换成这里的几种）。
type Caller func(ctx context.Context, person, tool string, arguments map[string]any) (string, error)

// Gmail 是谷歌邮箱。Check 是这个人的连接器现在用不用得了（组装时接 connectors.Service.CheckUnattended，错误也换成这里的几种）。
type Gmail struct {
	Call  Caller
	Check func(ctx context.Context, person string) error
}

var _ Mailbox = Gmail{}

const (
	gmailSearch = "search_threads"
	gmailRead   = "get_thread"
	// gmailPage 是一次要几个会话（服务最多给 50）；gmailPages 是最多翻几页。定值：条件写得再宽，两百个会话也够几天的
	gmailPage  = 50
	gmailPages = 4
	// gmailSubset 是搜信时一个会话最多带几封（服务定的，没说是哪几封）：多出来的要读一遍会话才看得到
	gmailSubset = 5
	// gmailReaders 是同时读几个会话。定值：两百个长会话每个半秒，二十几秒读完；再多谷歌会说太快
	gmailReaders = 5
)

// query 换成谷歌邮箱的搜索语句：一样里的几个用 { } 括起来（有一个就算），几样之间是「都要」。值都括在引号里，里面的运算符不起作用。
// after 按太平洋时间的零点算，日期往前多算一天。
func (c Conditions) gmailQuery(since time.Time) string {
	var parts []string
	for _, group := range []struct {
		operator string
		values   []string
	}{{"from:", c.From}, {"subject:", c.Subject}, {"", c.Words}} {
		terms := make([]string, len(group.values))
		for i, value := range group.values {
			terms[i] = group.operator + `"` + value + `"`
		}
		switch len(terms) {
		case 0:
		case 1:
			parts = append(parts, terms[0])
		default:
			parts = append(parts, "{"+strings.Join(terms, " ")+"}")
		}
	}
	return strings.Join(append(parts, "after:"+since.AddDate(0, 0, -1).UTC().Format("2006/01/02")), " ")
}

type gmailMessage struct {
	ID        string    `json:"id"`
	Sender    string    `json:"sender"` // 只有地址；显示的名字在 Names 里
	To        []string  `json:"toRecipients"`
	Cc        []string  `json:"ccRecipients"`
	Subject   string    `json:"subject"`
	Snippet   string    `json:"snippet"`
	Date      gmailDate `json:"date"`
	LabelIDs  []string  `json:"labelIds"`
	ViewURL   string    `json:"viewUrl"`
	PlainText string    `json:"plaintextBody"`
	Names     []struct {
		Address string `json:"emailAddress"`
		Name    string `json:"displayName"`
	} `json:"addressDisplayNames"`
}

// gmailDate 是一封信的日期；认不出的是零值，不因为它就看不了邮箱。
type gmailDate struct{ time.Time }

func (d *gmailDate) UnmarshalText(text []byte) error {
	d.Time, _ = time.Parse(time.RFC3339, string(text))
	return nil
}

// own 判断是不是主人自己发的、还没发的。
func (m gmailMessage) own() bool {
	return slices.Contains(m.LabelIDs, "SENT") || slices.Contains(m.LabelIDs, "DRAFT")
}

// from 是发件人显示的名字和地址。
func (m gmailMessage) from() string {
	for _, entry := range m.Names {
		if strings.EqualFold(entry.Address, m.Sender) {
			return entry.Name + " " + m.Sender
		}
	}
	return m.Sender
}

// meets 判断这一封符不符合条件；doubt 是只差信里的词，而正文还没取来看过。
func (m gmailMessage) meets(c Conditions) (meets, doubt bool) {
	if !hasPhrase(m.from(), c.From) || !hasPhrase(m.Subject, c.Subject) {
		return false, false
	}
	worded := hasPhrase(strings.Join([]string{m.from(), m.Subject, m.Snippet, m.PlainText}, "\n"), c.Words)
	return worded, !worded && m.PlainText == ""
}

type gmailThread struct {
	ID       string         `json:"id"`
	ViewURL  string         `json:"viewUrl"`
	Count    int            `json:"messageCount"` // 一共几封
	Messages []gmailMessage `json:"messages"`     // 早的在前
}

type gmailAnswer struct {
	Threads       []gmailThread `json:"threads"`
	NextPageToken string        `json:"nextPageToken"`
	Omitted       struct {
		Counts []struct {
			Reason string `json:"reason"`
			Count  int    `json:"omittedCount"`
		} `json:"omittedReasonCounts"`
	} `json:"omittedContent"`
}

// policyOmitted 是符合条件、因为要本人当场确认而不给看的有几个（平常没有：见 connectors.gmailPreset）。垃圾、可疑的（别的原因）谷歌本来就不让任何程序看，不算。
func (a gmailAnswer) policyOmitted() (count int) {
	for _, omitted := range a.Omitted.Counts {
		if omitted.Reason == "DATA_PROTECTION_POLICY" {
			count += omitted.Count
		}
	}
	return count
}

// Ready 实现 Mailbox。
func (g Gmail) Ready(ctx context.Context, person string) error { return g.Check(ctx, person) }

// Search 实现 Mailbox。谷歌不给看内容的会话，再要一遍只有编号的，能知道来没来新的。
func (g Gmail) Search(ctx context.Context, person string, conditions Conditions, since time.Time, seen func(id string) bool) (Found, error) {
	query := conditions.gmailQuery(since)
	threads, omitted, err := g.list(ctx, person, query, "")
	if err != nil {
		return Found{}, err
	}
	type dated struct {
		letter Letter
		at     time.Time
	}
	var found Found
	var letters []dated
	shown := map[string]bool{}
	picks, err := g.pickAll(ctx, person, conditions, threads, since, seen)
	if err != nil {
		return Found{}, err
	}
	for i, thread := range threads {
		shown[thread.ID] = true
		matched, others := picks[i].matched, picks[i].others
		for _, message := range slices.Backward(matched) {
			letters = append(letters, dated{at: message.Date.Time, letter: Letter{ID: message.ID, Thread: thread.ID, Sender: message.Sender, Subject: message.Subject, Snippet: message.Snippet,
				URL: cmp.Or(gmailLink(message.ViewURL), gmailLink(thread.ViewURL)), At: message.Date.Time}})
		}
		for _, message := range others {
			found.Others = append(found.Others, message.ID)
		}
	}
	slices.SortStableFunc(letters, func(a, b dated) int { return b.at.Compare(a.at) })
	for _, entry := range letters {
		found.Letters = append(found.Letters, entry.letter)
	}
	if omitted == 0 {
		return found, nil
	}
	numbered, _, err := g.list(ctx, person, query, "THREAD_VIEW_IDS_ONLY")
	if err != nil {
		return Found{}, err
	}
	for _, thread := range numbered {
		if !shown[thread.ID] {
			found.Withheld = append(found.Withheld, thread.ID)
		}
	}
	found.Hidden = len(found.Withheld) == 0
	return found, nil
}

// picked 是在一个会话里挑出来的，见 pick。
type picked struct{ matched, others []gmailMessage }

// pickAll 在每个会话里挑（顺序照 threads），同时读几个：长会话要读全才看得到新来的，一个个读赶不上看一次的期限，每次都读不完就一封也看不到。
func (g Gmail) pickAll(ctx context.Context, person string, conditions Conditions, threads []gmailThread, since time.Time, seen func(id string) bool) ([]picked, error) {
	picks := make([]picked, len(threads))
	readers, ctx := errgroup.WithContext(ctx)
	readers.SetLimit(gmailReaders)
	for i, thread := range threads {
		readers.Go(func() (err error) {
			picks[i].matched, picks[i].others, err = g.pick(ctx, person, conditions, thread, since, seen)
			return err
		})
	}
	return picks, readers.Wait()
}

// pick 在一个会话里挑出没见过的、符合条件的几封（matched），别的没见过的是 others；早的在前。
//
// 谷歌只说哪个会话里有符合的，不说是哪一封。会话里只有一封的就是它；有几封的在这里一封封核对，标题、开头看不出有没有要的词时取来正文。
// 一封都对不上的（词在附件名里、谷歌认词的办法和这里不一样），当成最近的那一封。
func (g Gmail) pick(ctx context.Context, person string, conditions Conditions, thread gmailThread, since time.Time, seen func(id string) bool) (matched, others []gmailMessage, err error) {
	if thread.Count > len(thread.Messages) && len(thread.Messages) >= gmailSubset {
		whole, err := g.read(ctx, person, thread.ID, "MINIMAL")
		if err != nil {
			return nil, nil, err
		}
		if len(whole.Messages) > len(thread.Messages) {
			thread.Messages = whole.Messages
		}
	}
	messages := thread.Messages
	var fresh []int
	for i, message := range messages {
		// 会话里早就有的不算新来的；最后一封不看日期：日期是寄信的那边写的，会写错
		if !message.own() && !seen(message.ID) && (i == len(messages)-1 || !message.Date.Before(since)) {
			fresh = append(fresh, i)
		}
	}
	if len(fresh) == 0 {
		return nil, nil, nil
	}
	if len(messages) > 1 && slices.ContainsFunc(fresh, func(i int) bool { _, doubt := messages[i].meets(conditions); return doubt }) {
		whole, err := g.read(ctx, person, thread.ID, "PLAIN_TEXT")
		if err != nil {
			return nil, nil, err
		}
		for _, read := range whole.Messages {
			if i := slices.IndexFunc(messages, func(message gmailMessage) bool { return message.ID == read.ID }); i >= 0 {
				messages[i].PlainText = read.PlainText
			}
		}
	}
	explained := slices.ContainsFunc(messages, func(message gmailMessage) bool { meets, _ := message.meets(conditions); return meets })
	for at, i := range fresh {
		if meets, _ := messages[i].meets(conditions); meets || !explained && at == len(fresh)-1 {
			matched = append(matched, messages[i])
		} else {
			others = append(others, messages[i])
		}
	}
	return matched, others, nil
}

// list 一页页取完（最多 gmailPages 页），omitted 是不给看的有几个。
func (g Gmail) list(ctx context.Context, person, query, view string) (threads []gmailThread, omitted int, err error) {
	token := ""
	for range gmailPages {
		arguments := map[string]any{"query": query, "pageSize": gmailPage}
		if view != "" {
			arguments["view"] = view
		}
		if token != "" {
			arguments["pageToken"] = token
		}
		var answer gmailAnswer
		if err := g.ask(ctx, person, gmailSearch, arguments, &answer); err != nil {
			return nil, 0, err
		}
		for _, thread := range answer.Threads {
			if thread.ID == "" || slices.ContainsFunc(thread.Messages, func(message gmailMessage) bool { return message.ID == "" }) {
				return nil, 0, errors.New("谷歌邮箱的回答里有没写编号的（服务改版了？）")
			}
		}
		threads, omitted, token = append(threads, answer.Threads...), omitted+answer.policyOmitted(), answer.NextPageToken
		if token == "" {
			break
		}
	}
	return threads, omitted, nil
}

// Body 实现 Mailbox。
func (g Gmail) Body(ctx context.Context, person string, letter Letter, limit int) (string, error) {
	thread, err := g.read(ctx, person, letter.Thread, "PLAIN_TEXT")
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(thread.Messages, func(message gmailMessage) bool { return message.ID == letter.ID })
	if i < 0 {
		return "", nil // 刚删掉的
	}
	body := strings.TrimSpace(thread.Messages[i].PlainText)
	if utf8.RuneCountInString(body) > limit {
		body = string([]rune(body)[:limit]) + "…"
	}
	return body, nil
}

// read 读一整个会话。
func (g Gmail) read(ctx context.Context, person, thread, format string) (whole gmailThread, err error) {
	err = g.ask(ctx, person, gmailRead, map[string]any{"threadId": thread, "messageFormat": format}, &whole)
	return whole, err
}

func (g Gmail) ask(ctx context.Context, person, tool string, arguments map[string]any, into any) error {
	text, err := g.Call(ctx, person, tool, arguments)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(text), into); err != nil {
		return fmt.Errorf("谷歌邮箱的回答（%s）认不出：%w", tool, err)
	}
	return nil
}

// gmailLink 只认谷歌邮箱自己的网址：点开要去的地方，别的不给。
func gmailLink(address string) string {
	if strings.HasPrefix(address, "https://mail.google.com/") {
		return address
	}
	return ""
}
