package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// 谷歌邮箱：经它的 MCP 服务（主人接的连接器），只用搜信（search_threads）、读信（get_thread）。搜索语句的写法、回答的样子都只在这里。

// Caller 用这个人接的谷歌邮箱调一个工具，返回服务给的全文（组装时接 connectors.Service.ReadUnattended，把它的错误换成这里的几种）。
type Caller func(ctx context.Context, person, tool string, arguments map[string]any) (string, error)

// Gmail 是谷歌邮箱。
type Gmail struct{ Call Caller }

var _ Mailbox = Gmail{}

const (
	gmailSearch = "search_threads"
	gmailRead   = "get_thread"
	// gmailPage 是一次要几个会话（服务最多给 50）；gmailPages 是最多翻几页。定值：条件写得再宽，两百个会话也够几天的
	gmailPage  = 50
	gmailPages = 4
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
	Sender    string   `json:"sender"`
	Subject   string   `json:"subject"`
	Snippet   string   `json:"snippet"`
	LabelIDs  []string `json:"labelIds"`
	PlainText string   `json:"plaintextBody"`
}

// own 判断是不是主人自己发的、还没发的。
func (m gmailMessage) own() bool {
	return slices.Contains(m.LabelIDs, "SENT") || slices.Contains(m.LabelIDs, "DRAFT")
}

type gmailThread struct {
	ID       string         `json:"id"`
	ViewURL  string         `json:"viewUrl"`
	Messages []gmailMessage `json:"messages"` // 早的在前
}

// latest 是最近一封别人发来的；都是主人自己发的时 ok 为 false。
func (t gmailThread) latest() (message gmailMessage, ok bool) {
	for _, message := range slices.Backward(t.Messages) {
		if !message.own() {
			return message, true
		}
	}
	return gmailMessage{}, false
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

// policyOmitted 是符合条件、因为没有本人逐次同意而不给看的有几个。垃圾、可疑的（别的原因）谷歌本来就不让任何程序看，不算。
func (a gmailAnswer) policyOmitted() (count int) {
	for _, omitted := range a.Omitted.Counts {
		if omitted.Reason == "DATA_PROTECTION_POLICY" {
			count += omitted.Count
		}
	}
	return count
}

// Search 实现 Mailbox。谷歌不给看内容的会话，再要一遍只有编号的，能知道来没来新的。
func (g Gmail) Search(ctx context.Context, person string, conditions Conditions, since time.Time) (Found, error) {
	query := conditions.gmailQuery(since)
	threads, omitted, err := g.list(ctx, person, query, "")
	if err != nil {
		return Found{}, err
	}
	var found Found
	shown := map[string]bool{}
	for _, thread := range threads {
		shown[thread.ID] = true
		entry := Thread{ID: thread.ID, URL: gmailLink(thread.ViewURL)}
		message, received := thread.latest()
		if !received && len(thread.Messages) > 0 {
			message, entry.Own = thread.Messages[len(thread.Messages)-1], true
		}
		entry.Sender, entry.Subject, entry.Snippet = message.Sender, message.Subject, message.Snippet
		found.Threads = append(found.Threads, entry)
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
			if thread.ID == "" {
				return nil, 0, errors.New("谷歌邮箱的回答里有没写编号的会话（服务改版了？）")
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
func (g Gmail) Body(ctx context.Context, person, threadID string, limit int) (string, error) {
	var thread gmailThread
	if err := g.ask(ctx, person, gmailRead, map[string]any{"threadId": threadID, "messageFormat": "PLAIN_TEXT"}, &thread); err != nil {
		return "", err
	}
	message, _ := thread.latest()
	body := strings.TrimSpace(message.PlainText)
	if utf8.RuneCountInString(body) > limit {
		body = string([]rune(body)[:limit]) + "…"
	}
	return body, nil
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
