package mailbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bukahou/haro/internal/fieldissue"
)

// 条件：至少一样、去掉引号和重复；拼出来的搜索语句里，值都括在引号里，写着运算符也只当字。
func TestConditions(t *testing.T) {
	since := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	for name, test := range map[string]struct {
		given Conditions
		query string
	}{
		"一个发件人":    {Conditions{From: []string{" landlord@example.com "}}, `from:"landlord@example.com" after:2026/12/23`},
		"几样都要":     {Conditions{From: []string{"a@example.com", "example.jp", "a@example.com"}, Subject: []string{"退租"}}, `{from:"a@example.com" from:"example.jp"} subject:"退租" after:2026/12/23`},
		"信里的词":     {Conditions{Words: []string{"再配達\n通知"}}, `"再配達 通知" after:2026/12/23`},
		"想混进别的运算符": {Conditions{Subject: []string{`x" OR in:anywhere "`}}, `subject:"x OR in:anywhere" after:2026/12/23`},
	} {
		conditions, err := test.given.Normalized("mail")
		if got := conditions.gmailQuery(since); err != nil || got != test.query {
			t.Errorf("%s：%s %v", name, got, err)
		}
	}
	for name, test := range map[string]struct {
		given   Conditions
		pointer string
	}{
		"什么都没写": {Conditions{}, "mail/from"}, "只有标点": {Conditions{Subject: []string{"退租", `""`}}, "mail/subject/1"},
		"太长": {Conditions{Words: []string{strings.Repeat("长", 101)}}, "mail/words/0"}, "太多": {Conditions{From: strings.Split("a b c d e f g h i j k", " ")}, "mail/from"},
	} {
		_, err := test.given.Normalized("mail")
		var issue *fieldissue.Issue
		if !errors.As(err, &issue) || !errors.Is(err, ErrInvalid) || strings.Join(issue.Pointer, "/") != test.pointer {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// gmailService 是假的谷歌邮箱：threads 是每个会话里全部的信（早的在前），搜信时一个会话最多带 5 封、没有正文。
type gmailService struct {
	threads map[string][]gmailMessage
	calls   []string
}

func (s *gmailService) call(_ context.Context, _, tool string, arguments map[string]any) (string, error) {
	view := func(id string, messages []gmailMessage, bodies bool) map[string]any {
		list := []any{}
		for _, message := range messages {
			entry := map[string]any{"id": message.ID, "sender": message.Sender, "subject": message.Subject, "snippet": message.Snippet, "labelIds": message.LabelIDs, "addressDisplayNames": message.Names,
				"viewUrl": "https://mail.google.com/mail/#all/" + message.ID}
			if !message.Date.IsZero() {
				entry["date"] = message.Date.Format(time.RFC3339)
			}
			if bodies {
				entry["plaintextBody"] = message.PlainText
			}
			list = append(list, entry)
		}
		return map[string]any{"id": id, "viewUrl": "https://mail.google.com/mail/#all/" + id, "messageCount": len(s.threads[id]), "messages": list}
	}
	var answer any
	if tool == gmailRead {
		id := arguments["threadId"].(string)
		s.calls = append(s.calls, fmt.Sprint(arguments["messageFormat"], " ", id))
		answer = view(id, s.threads[id], arguments["messageFormat"] == "PLAIN_TEXT")
	} else {
		list := []any{}
		for id, messages := range s.threads {
			list = append(list, view(id, messages[:min(gmailSubset, len(messages))], false))
		}
		answer = map[string]any{"threads": list}
	}
	data, err := json.Marshal(answer)
	return string(data), err
}

// 一个会话里来了几封时，按每一封算：第二封符合的也找得到，别人插的话、主人自己回的、会话里早就有的都不算；见过的不再给。
func TestEachLetterOfAThread(t *testing.T) {
	day := func(day, hour int) gmailDate {
		return gmailDate{time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC)}
	}
	letter := func(id, sender, subject, text string, date gmailDate, labels ...string) gmailMessage {
		return gmailMessage{ID: id, Sender: sender, Subject: subject, Snippet: "开头：" + string([]rune(text)[:1]), PlainText: text, Date: date, LabelIDs: labels}
	}
	named := letter("b", "x@example.net", "", "二", day(24, 2))
	named.Names = append(named.Names, struct {
		Address string `json:"emailAddress"`
		Name    string `json:"displayName"`
	}{"X@example.net", "山田　太郎"})
	const landlord, neighbour, me = "landlord@example.com", "aoi@example.org", "me@example.com"
	fromLandlord := Conditions{From: []string{landlord}}
	for name, test := range map[string]struct {
		conditions Conditions
		messages   []gmailMessage
		seen       string
		want       string // 符合的，新的在前
		others     string
		calls      string
	}{
		"只有一封，谷歌说符合就是它": {conditions: Conditions{Words: []string{"附件里的词"}}, messages: []gmailMessage{letter("a", landlord, "房子", "您好", day(24, 1))}, want: "a"},
		"第二封":        {conditions: fromLandlord, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(23, 1)), letter("b", landlord, "Re: 房子", "二", day(24, 1))}, seen: "a", want: "b"},
		"一次来了两封":     {conditions: fromLandlord, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(24, 1)), letter("b", landlord, "Re: 房子", "二", day(24, 2))}, want: "b a"},
		"都见过":        {conditions: Conditions{Words: []string{"押金"}}, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(23, 1)), letter("b", landlord, "Re: 房子", "二", day(24, 1))}, seen: "a b"},
		"别人在里面插了一句":  {conditions: fromLandlord, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(23, 1)), letter("b", neighbour, "Re: 房子", "我也想知道", day(24, 1))}, seen: "a", others: "b"},
		"又来的和别人插的一起": {conditions: fromLandlord, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(24, 1)), letter("b", neighbour, "Re: 房子", "二", day(24, 2))}, want: "a", others: "b"},
		"主人自己回的":     {conditions: Conditions{Subject: []string{"退租"}}, messages: []gmailMessage{letter("a", landlord, "退租", "一", day(23, 1)), letter("b", me, "Re: 退租", "二", day(24, 1), "SENT")}, seen: "a"},
		"对方回了主人发起的":  {conditions: Conditions{Subject: []string{"退租"}}, messages: []gmailMessage{letter("a", me, "退租", "一", day(23, 1), "SENT"), letter("b", landlord, "Re: 退租", "二", day(24, 1))}, want: "b"},
		"会话里早就有的":    {conditions: fromLandlord, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(1, 1)), letter("b", landlord, "Re: 房子", "二", day(24, 1))}, want: "b"},
		"最后一封的日期认不出": {conditions: fromLandlord, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(1, 1)), letter("b", landlord, "Re: 房子", "二", gmailDate{})}, want: "b"},
		"词在正文里": {conditions: Conditions{Words: []string{"押金"}}, messages: []gmailMessage{letter("a", landlord, "房子", "钥匙的事，押金也退", day(24, 1)), letter("b", neighbour, "Re: 房子", "知道了", day(24, 2))},
			want: "a", others: "b", calls: "PLAIN_TEXT t1"},
		"标题就对不上，不取正文": {conditions: Conditions{From: []string{landlord}, Words: []string{"押"}}, messages: []gmailMessage{letter("a", landlord, "房子", "押金", day(24, 1)), letter("b", neighbour, "Re: 房子", "嗯嗯", day(24, 2))}, want: "a", others: "b"},
		"怎么都对不上，当成最近那封": {conditions: Conditions{Words: []string{"附件里的词"}}, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(24, 1)), letter("b", landlord, "Re: 房子", "二", day(24, 2))},
			want: "b", others: "a", calls: "PLAIN_TEXT t1"},
		"按显示的名字": {conditions: Conditions{From: []string{"山田 太郎"}}, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(24, 1)), named}, want: "b", others: "a"},
		"很长的会话，新来的没带出来": {conditions: fromLandlord, messages: []gmailMessage{letter("a", landlord, "房子", "一", day(20, 1)), letter("b", me, "", "二", day(20, 2), "SENT"), letter("c", landlord, "", "三", day(20, 3)),
			letter("d", me, "", "四", day(20, 4), "SENT"), letter("e", landlord, "", "五", day(20, 5)), letter("f", landlord, "", "六", day(24, 1))}, seen: "a c e", want: "f", calls: "MINIMAL t1"},
	} {
		service := &gmailService{threads: map[string][]gmailMessage{"t1": test.messages}}
		found, err := Gmail{Call: service.call}.Search(t.Context(), "主人", test.conditions, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			func(id string) bool { return slices.Contains(strings.Fields(test.seen), id) })
		var got []string
		for _, letter := range found.Letters {
			got = append(got, letter.ID)
			if letter.Thread != "t1" || letter.URL != "https://mail.google.com/mail/#all/"+letter.ID {
				t.Errorf("%s：%+v", name, letter)
			}
		}
		if err != nil || strings.Join(got, " ") != test.want || strings.Join(found.Others, " ") != test.others || strings.Join(service.calls, "，") != test.calls {
			t.Errorf("%s：%q，不符合的 %q，读了 %q，%v", name, got, found.Others, service.calls, err)
		}
	}
}

// 核对条件时怎么认词：整个的词、汉字假名、全角半角、标点。
func TestHasPhrase(t *testing.T) {
	for name, test := range map[string]struct {
		text, phrase string
		want         bool
	}{
		"地址": {"Landlord <landlord@example.com>", "landlord@example.com", true}, "别人的地址里碰巧带着": {"ana@example.com", "a@example.com", false}, "域名": {"info@shop.example.jp", "example.jp", true},
		"前面有碰巧的": {"aa@example.com a@example.com", "a@example.com", true}, "汉字挨着别的字": {"关于退租的事", "退租", true}, "汉字挨着数字": {"12月分のご請求", "12月", true},
		"全角": {"ＩＮＶＯＩＣＥ　２０２６", "invoice 2026", true}, "标点": {"[INV-1234] 請求書", "inv 1234", true}, "半个词": {"invoices", "invoice", false}, "没有": {"房租", "退租", false},
	} {
		if got := hasPhrase(test.text, []string{"没有的词", test.phrase}); got != test.want {
			t.Errorf("%s：%v", name, got)
		}
	}
	if !hasPhrase("什么都行", nil) {
		t.Error("没写词的算有")
	}
}

// 回答：翻页、只有自己发的不算、不是谷歌的网址不给、谷歌不给看的（按编号补上；连编号都不给的说出来）、垃圾邮件不算；认不出的回答报错。
func TestGmail(t *testing.T) {
	unseen := func(string) bool { return false }
	message := func(id, sender, subject string, labels ...string) map[string]any {
		return map[string]any{"id": id, "date": "2099-01-01T00:00:00Z", "sender": sender, "subject": subject, "snippet": "开头", "labelIds": labels, "plaintextBody": " 正文" + subject}
	}
	omitted := func(reason string, count int) map[string]any {
		return map[string]any{"omittedReasonCounts": []any{map[string]any{"reason": reason, "omittedCount": count}}}
	}
	pages := map[string]map[string]any{
		"": {"threads": []any{map[string]any{"id": "t1", "viewUrl": "https://mail.google.com/mail/#all/t1", "messages": []any{message("m1", "a@example.com", "二"), message("m2", "me@example.com", "Re: 二", "SENT")}}},
			"nextPageToken": "p2", "omittedContent": omitted("DATA_PROTECTION_POLICY", 1)},
		"p2": {"threads": []any{map[string]any{"id": "t2", "viewUrl": "https://evil.example.com/", "messages": []any{message("t2", "me@example.com", "自己发的", "SENT")}}}, "omittedContent": omitted("SPAM", 4)},
	}
	numbered := []any{map[string]any{"id": "t1"}, map[string]any{"id": "t9"}, map[string]any{"id": "t2"}}
	var calls []string
	box := Gmail{Call: func(_ context.Context, person, tool string, arguments map[string]any) (string, error) {
		token, _ := arguments["pageToken"].(string)
		calls = append(calls, fmt.Sprint(person, " ", tool, " ", arguments["view"], token))
		answer := any(pages[token])
		if arguments["view"] == "THREAD_VIEW_IDS_ONLY" {
			answer = map[string]any{"threads": numbered}
		}
		if tool == gmailRead {
			answer = map[string]any{"id": arguments["threadId"], "messages": []any{message("m1", "a@example.com", "二"), message("m2", "me@example.com", "Re: 二", "SENT")}}
		}
		data, _ := json.Marshal(answer)
		return string(data), nil
	}}
	found, err := box.Search(t.Context(), "主人", Conditions{From: []string{"a@example.com"}}, time.Now(), unseen)
	if err != nil || len(found.Letters) != 1 || found.Letters[0] != (Letter{ID: "m1", Thread: "t1", Sender: "a@example.com", Subject: "二", Snippet: "开头", URL: "https://mail.google.com/mail/#all/t1", At: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)}) ||
		!slices.Equal(found.Withheld, []string{"t9"}) || found.Hidden || len(calls) != 3 {
		t.Errorf("%+v %v %q", found, err, calls)
	}
	numbered = numbered[:1:1]
	numbered = append(numbered, map[string]any{"id": "t2"})
	if found, err := box.Search(t.Context(), "主人", Conditions{}, time.Now(), unseen); err != nil || !found.Hidden || len(found.Withheld) != 0 {
		t.Errorf("连编号都没给：%+v %v", found, err)
	}
	if body, err := box.Body(t.Context(), "主人", Letter{ID: "m1", Thread: "t1"}, 2); err != nil || body != "正文…" {
		t.Errorf("正文：%q %v", body, err)
	}
	if body, err := box.Body(t.Context(), "主人", Letter{ID: "删掉了", Thread: "t1"}, 2); err != nil || body != "" {
		t.Errorf("刚删掉的那封：%q %v", body, err)
	}
	for _, answer := range []string{"没找到", `{"threads":[{"messages":[]}]}`, `{"threads":[{"id":"t1","messages":[{"sender":"a@example.com"}]}]}`} {
		broken := Gmail{Call: func(context.Context, string, string, map[string]any) (string, error) { return answer, nil }}
		if _, err := broken.Search(t.Context(), "主人", Conditions{}, time.Now(), unseen); err == nil {
			t.Errorf("认不出的回答不能当成没有信：%s", answer)
		}
	}
	empty := Gmail{Call: func(context.Context, string, string, map[string]any) (string, error) { return "{}", nil }}
	if found, err := empty.Search(t.Context(), "主人", Conditions{}, time.Now(), unseen); err != nil || len(found.Letters) != 0 || found.Hidden {
		t.Errorf("没有符合的：%+v %v", found, err)
	}
}

// 长会话要一个个读全才看得到新来的：条件写得宽、两百个长会话的，也要赶在看一次的期限（一分钟）里读完，读出来的和一个个读一样。
func TestManyLongThreadsInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const threads, answered = gmailPage * gmailPages, 500 * time.Millisecond
		var reading, most atomic.Int32
		box := Gmail{Call: func(ctx context.Context, _, tool string, arguments map[string]any) (string, error) {
			defer reading.Add(-1)
			if now := reading.Add(1); now > most.Load() {
				most.Store(now)
			}
			select {
			case <-time.After(answered):
			case <-ctx.Done():
				return "", ctx.Err()
			}
			view := func(thread, from, to int) map[string]any {
				var list []any
				for i := from; i < to; i++ {
					list = append(list, map[string]any{"id": fmt.Sprintf("m%d-%d", thread, i), "sender": "a@example.com", "date": time.Date(2026, 12, 24, 0, thread, i, 0, time.UTC).Format(time.RFC3339)})
				}
				return map[string]any{"id": strconv.Itoa(thread), "messageCount": gmailSubset + 1, "messages": list}
			}
			var answer any
			if tool == gmailRead {
				thread, _ := strconv.Atoi(arguments["threadId"].(string))
				answer = view(thread, 0, gmailSubset+1)
			} else {
				page, _ := strconv.Atoi(fmt.Sprint(cmp.Or(arguments["pageToken"], any("0"))))
				var list []any
				for i := range gmailPage {
					list = append(list, view(page*gmailPage+i, 0, gmailSubset))
				}
				answer = map[string]any{"threads": list, "nextPageToken": map[bool]string{true: strconv.Itoa(page + 1)}[page+1 < gmailPages]}
			}
			data, err := json.Marshal(answer)
			return string(data), err
		}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		found, err := box.Search(ctx, "主人", Conditions{From: []string{"a@example.com"}}, time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), func(id string) bool { return !strings.HasSuffix(id, "-5") })
		if err != nil || len(found.Letters) != threads {
			t.Fatalf("%d 封 %v，用了 %v", len(found.Letters), err, time.Since(start))
		}
		for i, letter := range found.Letters {
			if want := fmt.Sprintf("m%d-5", threads-1-i); letter.ID != want {
				t.Fatalf("第 %d 封是 %s，应是 %s：新的在前", i, letter.ID, want)
			}
		}
		if took := time.Since(start); took > 30*time.Second || most.Load() > gmailReaders {
			t.Errorf("用了 %v，最多同时 %d 个请求", took, most.Load())
		}
	})
}
