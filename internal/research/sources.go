package research

import (
	"cmp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/webaddress"
)

// 调查时按网址记下拿到的资料：审查时从这里取草稿列出的那几个来源的摘录（不给调查过程）。读到的正文优先，没读到的用搜索结果的
// 标题和摘要。

const (
	// maxExcerptRunes 是给审查的每个来源最多多少字：和调查时每页给模型的一样多（pageRunes），审查看到的就是调查时看到的
	// （资料给少了会把真话判成没依据：对比试验里摘录截短后删掉过真信息）。搜索结果的摘要一般几百字，碰不到它。
	maxExcerptRunes = pageRunes
	// maxReviewSourceRunes 是给审查的摘录一共最多多少字：草稿按要求列 1 到 3 个来源，三份整页的摘录放得下；
	// 多列的来源放不下就写明没有附上。也管住审查一次的输入（约几千 token）。
	maxReviewSourceRunes = 3 * pageRunes
)

// 给审查的摘录里的说明（取自哪里、为什么没有）。
const (
	fromPage       = "网页正文（调查时读到的）"
	fromSnippet    = "搜索结果的标题和摘要（调查时没读正文）"
	noteMissing    = "调查时没有拿到这个来源的内容"
	noteOmitted    = "超出给审查的总长，没有附上"
	noteTruncation = "太长，后面没有附上"
)

// sourceNotes 是按网址记下的资料（键是 webaddress.Key）。
type sourceNotes map[string]sourceNote

type sourceNote struct {
	url            string // 搜索结果给的写法（第一次的）：要打开、要写进来源的都用它，不用模型写的那份
	title, snippet string // 搜索结果里的
	content        string // 读到的正文（已截到每页的上限）
	order          int    // 第几个拿到的（从 1 起）
	changed        int    // 什么时候变过（同一次查找拿到的是同一个数）：看哪些是之后新拿到的
}

// addHits 记下搜索结果：同一个网址的标题、摘要留第一次的（读到的正文另记，优先用）。
func (n sourceNotes) addHits(hits []SearchHit) {
	at := n.latest() + 1
	for _, hit := range hits {
		key := webaddress.Key(hit.URL)
		if key == "" {
			continue
		}
		note, known := n[key]
		if !known {
			note.order, note.changed = len(n)+1, at
		}
		if note.url == "" {
			note.url = strings.TrimSpace(hit.URL)
		}
		if note.title == "" {
			note.title = hit.Title
		}
		if note.snippet == "" {
			note.snippet = hit.Snippet
		}
		n[key] = note
	}
}

// addPages 记下读到的正文（没读到的那页不记）。
func (n sourceNotes) addPages(pages []Page) {
	at := n.latest() + 1
	for _, page := range pages {
		key := webaddress.Key(page.URL)
		if key == "" || page.Error != "" || strings.TrimSpace(page.Content) == "" {
			continue
		}
		note, known := n[key]
		if !known {
			note.order = len(n) + 1
		}
		if note.url == "" {
			note.url = strings.TrimSpace(page.URL)
		}
		note.content, note.changed = page.Content, at
		n[key] = note
	}
}

// latest 是最近一次变动的那个数（没有时为 0）。
func (n sourceNotes) latest() int {
	latest := 0
	for _, note := range n {
		latest = max(latest, note.changed)
	}
	return latest
}

// after 是 since 之后变过的，照拿到的先后。
func (n sourceNotes) after(since int) []sourceNote {
	var notes []sourceNote
	for _, note := range n {
		if note.changed > since {
			notes = append(notes, note)
		}
	}
	slices.SortFunc(notes, func(a, b sourceNote) int { return cmp.Compare(a.order, b.order) })
	return notes
}

// load 放回上次存下的资料。
func (n sourceNotes) load(notes []Note) {
	for _, note := range notes {
		n[webaddress.Key(note.URL)] = sourceNote{url: note.URL, title: note.Title, snippet: note.Snippet, content: note.Content,
			order: len(n) + 1, changed: 1}
	}
}

// ranked 是 since 之后变过的资料的网址，按写结论时要看的先后：先是列出的（listed），再是读过正文的，最后是只有摘要的。
func (n sourceNotes) ranked(listed []string, since int) []string {
	first, _ := n.obtained(listed)
	var read, glanced []string
	for _, note := range n.after(since) {
		switch {
		case slices.Contains(first, note.url):
		case note.content != "":
			read = append(read, note.url)
		default:
			glanced = append(glanced, note.url)
		}
	}
	first = slices.DeleteFunc(first, func(url string) bool { return n[webaddress.Key(url)].changed <= since })
	return slices.Concat(first, read, glanced)
}

// obtained 是模型列的网址里调查时真的拿到过的（搜索结果给过、读过），按搜索结果给的写法、模型列的顺序，同一个只留一次；
// 还返回去掉了几个。来源会给主人看，前台的模型也照着它打开网页：模型自己写的网址（多半是从问题、网页里抄来的）不能当来源。
func (n sourceNotes) obtained(urls []string) (sources []string, dropped int) {
	for _, raw := range urls {
		note, found := n[webaddress.Key(raw)]
		switch {
		case !found || note.url == "":
			dropped++
		case !slices.Contains(sources, note.url):
			sources = append(sources, note.url)
		}
	}
	return sources, dropped
}

// titlesOf 是这几个来源的标题（搜索结果里的；没有的为空），一一对应。
func (n sourceNotes) titlesOf(sources []string) []string {
	titles := make([]string, len(sources))
	for i, source := range sources {
		titles[i], _ = truncateRunes(n[webaddress.Key(source)].title, maxTitleRunes)
	}
	return titles
}

// maxTitleRunes 是存下的来源标题最多多少字（别的网站写的，可能很长）。定值
const maxTitleRunes = 200

// sourceExcerpt 是草稿列出的一个来源给审查看的摘录。
type sourceExcerpt struct {
	URL     string `json:"url"`
	Title   string `json:"title,omitempty"`
	From    string `json:"from,omitempty"` // 摘录取自哪里
	Excerpt string `json:"excerpt,omitempty"`
	Note    string `json:"note,omitempty"` // 没拿到内容、超出总长没附上、截短了
}

// excerptsFor 是这几个来源的摘录（按给的顺序，同一个网址只给一次）：每个最多 maxExcerptRunes 字，一共最多 total 字；
// 调查时没拿到内容的、放不下的写明。
func (n sourceNotes) excerptsFor(urls []string, total int) []sourceExcerpt {
	excerpts := []sourceExcerpt{}
	seen := map[string]bool{}
	remaining := total
	for _, raw := range urls {
		key := webaddress.Key(raw)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		excerpt := sourceExcerpt{URL: strings.TrimSpace(raw)}
		note := n[key]
		text, from := note.content, fromPage
		if text == "" {
			text, from = note.snippet, fromSnippet
		}
		switch {
		case text == "":
			excerpt.Note = noteMissing
		case remaining <= 0:
			excerpt.Note = noteOmitted
		default:
			var cut bool
			excerpt.Title, excerpt.From = note.title, from
			excerpt.Excerpt, cut = truncateRunes(text, min(maxExcerptRunes, remaining))
			if cut {
				excerpt.Note = noteTruncation
			}
			remaining -= utf8.RuneCountInString(excerpt.Excerpt)
		}
		excerpts = append(excerpts, excerpt)
	}
	return excerpts
}

// truncateRunes 截到 limit 个字（按字符，不切坏中文）；返回有没有截。
func truncateRunes(text string, limit int) (string, bool) {
	if utf8.RuneCountInString(text) <= limit {
		return text, false
	}
	return string([]rune(text)[:limit]), true
}
