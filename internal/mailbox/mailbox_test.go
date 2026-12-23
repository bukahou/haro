package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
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

// 回答：最近一封别人发来的、只有自己发的、翻页、谷歌不给看的（按编号补上；连编号都不给的说出来）、垃圾邮件不算；认不出的回答报错。
func TestGmail(t *testing.T) {
	message := func(sender, subject string, labels ...string) map[string]any {
		return map[string]any{"id": "m", "sender": sender, "subject": subject, "snippet": "开头", "labelIds": labels, "plaintextBody": " 正文" + subject}
	}
	omitted := func(reason string, count int) map[string]any {
		return map[string]any{"omittedReasonCounts": []any{map[string]any{"reason": reason, "omittedCount": count}}}
	}
	pages := map[string]map[string]any{
		"": {"threads": []any{map[string]any{"id": "t1", "viewUrl": "https://mail.google.com/mail/#all/t1", "messages": []any{message("a@example.com", "一"), message("a@example.com", "二"), message("me@example.com", "Re: 二", "SENT")}}},
			"nextPageToken": "p2", "omittedContent": omitted("DATA_PROTECTION_POLICY", 1)},
		"p2": {"threads": []any{map[string]any{"id": "t2", "viewUrl": "https://evil.example.com/", "messages": []any{message("me@example.com", "自己发的", "SENT")}}}, "omittedContent": omitted("SPAM", 4)},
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
			answer = map[string]any{"id": arguments["threadId"], "messages": []any{message("a@example.com", "二"), message("me@example.com", "Re: 二", "SENT")}}
		}
		data, _ := json.Marshal(answer)
		return string(data), nil
	}}
	found, err := box.Search(t.Context(), "主人", Conditions{From: []string{"a@example.com"}}, time.Now())
	if err != nil || len(found.Threads) != 2 || found.Threads[0] != (Thread{ID: "t1", Sender: "a@example.com", Subject: "二", Snippet: "开头", URL: "https://mail.google.com/mail/#all/t1"}) ||
		!found.Threads[1].Own || found.Threads[1].URL != "" || !slices.Equal(found.Withheld, []string{"t9"}) || found.Hidden || len(calls) != 3 {
		t.Errorf("%+v %v %q", found, err, calls)
	}
	numbered = numbered[:1:1]
	numbered = append(numbered, map[string]any{"id": "t2"})
	if found, err := box.Search(t.Context(), "主人", Conditions{}, time.Now()); err != nil || !found.Hidden || len(found.Withheld) != 0 {
		t.Errorf("连编号都没给：%+v %v", found, err)
	}
	if body, err := box.Body(t.Context(), "主人", "t1", 2); err != nil || body != "正文…" {
		t.Errorf("正文：%q %v", body, err)
	}
	for _, answer := range []string{"没找到", `{"threads":[{"messages":[]}]}`} {
		broken := Gmail{Call: func(context.Context, string, string, map[string]any) (string, error) { return answer, nil }}
		if _, err := broken.Search(t.Context(), "主人", Conditions{}, time.Now()); err == nil {
			t.Errorf("认不出的回答不能当成没有信：%s", answer)
		}
	}
	empty := Gmail{Call: func(context.Context, string, string, map[string]any) (string, error) { return "{}", nil }}
	if found, err := empty.Search(t.Context(), "主人", Conditions{}, time.Now()); err != nil || len(found.Threads) != 0 || found.Hidden {
		t.Errorf("没有符合的：%+v %v", found, err)
	}
}
