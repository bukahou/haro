package watches

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/webaddress"
)

// 盯话题：到点搜一次，没见过的网页才交给模型看是不是主人要的新消息。
//
//   - 见过的不再给模型：网址一样的、标题一字不差的（转载）。都见过就是没有新的，不问模型。
//   - 换了标题的转载、同一件事的第二篇、旧闻，由模型对着以前见过的标题、今天的日期判断。
//   - 依据是网址和标题，都是搜索给的，模型只交是第几条。

// Searcher 搜一次（组装时接上现有的联网搜索，额度和记账都在那里）。
type Searcher interface {
	// Search 拿 query 去搜；recent 时只要最近几天的（搜索服务分不出时照平常的给）
	Search(ctx context.Context, query string, recent bool) ([]SearchHit, error)
}

// SearchHit 是搜到的一条。
type SearchHit struct{ Title, URL, Snippet string }

// ErrSearchesUsed 是今天的搜索次数用完了、也没有别的能接着用（Searcher 交回，errors.Is 判断）。
var ErrSearchesUsed = errors.New("今天的搜索次数用完了")

// 记多少、给模型多少（定值）。
const (
	maxTopicKnown  = 1000 // 见过的网址、标题的摘要最多记这么多，旧的先去掉
	maxTopicTitles = 25   // 给模型对照的、以前见过的标题
	maxTitleRunes  = 100
	maxPicked      = 5  // 一次最多告诉几条
	sameTitleRunes = 12 // 标题至少这么长，一字不差才算转载：短的多半是网站名、栏目名
)

// topicMemo 是下次拿来比的。
type topicMemo struct {
	Known  []string `json:"known,omitempty"`  // 见过的网址、标题（摘要）
	Titles []string `json:"titles,omitempty"` // 最近见过的标题：换了标题的转载要对着它认
}

// topicEye 看话题。
type topicEye struct {
	searcher Searcher
	judge    Judge
	now      func() time.Time
	location *time.Location
}

func (e topicEye) look(ctx context.Context, w Watch) (reading, error) {
	if e.searcher == nil {
		return reading{}, &UnwatchableError{Problem: ProblemNoSearch, Err: errors.New("没开联网搜索")}
	}
	first := w.Progress.Memo == ""
	var memo topicMemo
	if !first && json.Unmarshal([]byte(w.Progress.Memo), &memo) != nil { // 库里的坏了：从头记
		first = true
	}
	hits, err := e.searcher.Search(ctx, w.Target.Topic.Search, !first)
	switch {
	case errors.Is(err, ErrSearchesUsed):
		return reading{}, &UnwatchableError{Problem: ProblemSearchesUsed, Err: err}
	case err != nil:
		return reading{}, &UnwatchableError{Problem: ProblemSearch, Err: err}
	}
	fresh := memo.unseen(hits)
	unchanged := reading{first: first, value: w.Progress.Value}
	if len(fresh) == 0 { // 没搜到、都见过：没有新的。现在还没有不等于盯不了
		return unchanged.remember(memo)
	}
	picked, note, err := e.pick(ctx, w, first, memo.Titles, fresh)
	if err != nil {
		return reading{}, err
	}
	memo.learn(fresh)
	if len(picked) == 0 {
		return unchanged.remember(memo)
	}
	return arrived(picked, func(hit SearchHit) reading {
		return reading{value: cutTo(hit.Title, maxTitleRunes), evidence: cutText(hit.Snippet), url: hit.URL}
	}, note, w.Progress.Value, first).remember(memo)
}

// arrived 把一次来的几条新的（新的在前）写成看到的：最新的是这一次的值，别的各记一条。第一次看只记最新的，没有「变了」可言。
func arrived[T any](items []T, show func(T) reading, note, previous string, first bool) reading {
	latest := show(items[0])
	latest.note = note
	if first {
		latest.first = true
		return latest
	}
	for _, item := range slices.Backward(items) {
		one := show(item)
		one.previous, one.change, one.wanted, previous = previous, ChangeEntries, true, one.value
		latest.earlier = append(latest.earlier, one)
	}
	last := len(latest.earlier) - 1
	latest.previous, latest.change, latest.wanted = latest.earlier[last].previous, ChangeEntries, true
	latest.earlier = latest.earlier[:last]
	return latest
}

// pick 请模型挑出主人要的新消息（最新的在前）；说的是第几条对不上的请它再挑一次，还不行就算没看清。
func (e topicEye) pick(ctx context.Context, w Watch, first bool, seen []string, fresh []SearchHit) ([]SearchHit, string, error) {
	request := NewsRequest{Watch: w, First: first, Seen: seen, Today: e.now().In(e.location).Format(time.DateOnly)}
	for i, hit := range fresh {
		request.Items = append(request.Items, NewsItem{Number: i + 1, Title: cutTo(hit.Title, maxTitleRunes), Site: webaddress.Site(hit.URL), Snippet: cutText(hit.Snippet)})
	}
	for range 2 {
		answer, err := e.judge.News(ctx, request)
		if err != nil {
			return nil, "", err
		}
		if at, ok := positions(answer.Items, len(fresh)); ok {
			var picked []SearchHit
			for _, i := range at[:min(len(at), maxPicked)] {
				picked = append(picked, fresh[i])
			}
			return picked, answer.Note, nil
		}
		request.Retry = true
	}
	return nil, "", &UnwatchableError{Problem: ProblemUnclear, Err: errors.New("模型说的不是给它看的那几条")}
}

// positions 把模型说的第几条（从 1 数起）换成位置，去掉重复的；有不在范围里的 ok 为 false。
func positions(numbers []int, count int) (at []int, ok bool) {
	for _, number := range numbers {
		if number < 1 || number > count {
			return nil, false
		}
		if !slices.Contains(at, number-1) {
			at = append(at, number-1)
		}
	}
	return at, true
}

// marks 是一条拿来认见没见过的几个摘要：网址，和够长的标题。
func (h SearchHit) marks() []string {
	marks := []string{digestOf(webaddress.Key(h.URL))}
	if title := squeezed(h.Title); utf8.RuneCountInString(title) >= sameTitleRunes {
		marks = append(marks, digestOf(title))
	}
	return marks
}

// unseen 是没见过的几条；没有网址的不要（说不出依据）。
func (m topicMemo) unseen(hits []SearchHit) (fresh []SearchHit) {
	seen := map[string]bool{}
	for _, mark := range m.Known {
		seen[mark] = true
	}
	for _, hit := range hits {
		marks := hit.marks()
		if webaddress.Site(hit.URL) == "" || slices.ContainsFunc(marks, func(mark string) bool { return seen[mark] }) {
			continue
		}
		for _, mark := range marks { // 同一次里的转载也只给一条
			seen[mark] = true
		}
		fresh = append(fresh, hit)
	}
	return fresh
}

func (m *topicMemo) learn(hits []SearchHit) {
	for _, hit := range hits {
		m.Known, m.Titles = append(m.Known, hit.marks()...), append(m.Titles, cutTo(hit.Title, maxTitleRunes))
	}
	m.Known, m.Titles = lastOf(m.Known, maxTopicKnown), lastOf(m.Titles, maxTopicTitles)
}

func lastOf[T any](items []T, limit int) []T { return items[max(0, len(items)-limit):] }

func cutTo(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}
