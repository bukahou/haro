package tools

import (
	"cmp"
	"encoding/json"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/webaddress"
)

// CitableResults 实现 brain.CitableResults：搜索的每条结果、读到的每一页、查完的每个调查，各是一份能当出处的资料。交给模型的内容
// 和照文字交时一样（那一项的 JSON，网址、编号都在里面，之后照样拿去读网页、问调查）。只认专门放网址的字段；结果不是完整的 JSON
// （报错、被截断、没带上）时不列，照文字交。连接器的结果不列：别人的服务，哪个字段是网址、标题没有约定。
func CitableResults(messages []brain.ChatMessage) map[int][]brain.CitableResult {
	citable := map[int][]brain.CitableResult{}
	titles := pageTitles{} // 读网页的结果没有标题：用前面搜索结果里同一个网址的
	for index, message := range messages {
		if message.Role != brain.RoleTool {
			continue
		}
		var results []brain.CitableResult
		switch message.ToolName {
		case WebSearchTool:
			results = citableHits(message.Text, titles)
		case ReadWebPagesTool:
			results = citablePages(message.Text, titles)
		case research.StatusTool:
			results = citableTasks(message.Text)
		}
		if len(results) > 0 {
			citable[index] = results
		}
	}
	return citable
}

// maxSourceTitleRunes 是出处的标题最多多少字（别的网站写的，可能很长）。定值
const maxSourceTitleRunes = 200

// pageTitles 是到这里为止见过的网页标题（键是 webaddress.Key）。
type pageTitles map[string]string

// source 是一个网页的出处；不是 http / https 的网址时 ok 为 false。没有标题的写网站名。
func (t pageTitles) source(address, title string) (source brain.Source, ok bool) {
	site := webaddress.Site(address)
	if site == "" {
		return brain.Source{}, false
	}
	key := webaddress.Key(address)
	if title != "" && t[key] == "" {
		t[key] = title
	}
	return brain.Source{Kind: brain.SourceWeb, URL: address, Title: truncateRunes(cmp.Or(t[key], site), maxSourceTitleRunes)}, true
}

func citableHits(text string, titles pageTitles) []brain.CitableResult {
	var found quickSearchOutput
	if json.Unmarshal([]byte(text), &found) != nil {
		return nil
	}
	var results []brain.CitableResult
	rest := quickSearchOutput{}
	for _, item := range found.Results {
		if source, ok := titles.source(item.URL, item.Title); ok {
			results = append(results, brain.CitableResult{Source: source, Text: jsonText(item)})
		} else {
			rest.Results = append(rest.Results, item)
		}
	}
	return withNote(results, len(rest.Results) > 0, rest)
}

func citablePages(text string, titles pageTitles) []brain.CitableResult {
	var read readWebPagesOutput
	if json.Unmarshal([]byte(text), &read) != nil {
		return nil
	}
	var results []brain.CitableResult
	rest := readWebPagesOutput{Pages: []PageContent{}, NotRead: read.NotRead}
	for _, page := range read.Pages {
		if source, ok := titles.source(page.URL, ""); ok && page.Content != "" {
			results = append(results, brain.CitableResult{Source: source, Text: jsonText(page)})
		} else {
			rest.Pages = append(rest.Pages, page)
		}
	}
	return withNote(results, len(rest.Pages)+len(rest.NotRead) > 0, rest)
}

// citableTasks：引用了调查的结论，出处就是那次调查（它自己的来源在调查里看），不当成引用了它的每个来源。
func citableTasks(text string) []brain.CitableResult {
	var report research.StatusReport
	if json.Unmarshal([]byte(text), &report) != nil {
		return nil
	}
	var results []brain.CitableResult
	rest := research.StatusReport{Note: report.Note}
	for _, task := range report.Tasks {
		if task.Conclusion == "" { // 还在查、没查成：没有能引用的
			rest.Tasks = append(rest.Tasks, task)
			continue
		}
		results = append(results, brain.CitableResult{Text: jsonText(task), Source: brain.Source{Kind: brain.SourceResearch, TaskID: task.ID,
			Title: truncateRunes(task.Question, maxSourceTitleRunes)}})
	}
	return withNote(results, len(rest.Tasks) > 0 || rest.Note != "", rest)
}

// withNote 把不能当出处的那部分（rest）接在最后一份资料后面：和资料一起交给模型，引用了它不算。一份资料都没有时整个照文字交。
func withNote(results []brain.CitableResult, needed bool, rest any) []brain.CitableResult {
	if needed && len(results) > 0 {
		results[len(results)-1].Note = jsonText(rest)
	}
	return results
}

func jsonText(value any) string {
	data, err := json.Marshal(value)
	if err != nil { // 都是从 JSON 解出来的，不会出错
		return ""
	}
	return string(data)
}

// maxConsultedPages 是「这次看过的网页」最多列几个。定值：一轮连着搜几次就有几十条，再多没人看
const maxConsultedPages = 20

// ConsultedPages 列出一轮里交给模型的网页（不是逐句的引用）：读过正文的在前，然后是搜索结果，各按先后；同一个网址一条。
// 只认专门放网址的字段（同 CitableResults）；调查的结论、连接器的结果不算。
func ConsultedPages(turn []brain.ChatMessage) []brain.Source {
	citable := CitableResults(turn)
	var pages []brain.Source
	seen := map[string]bool{}
	for _, tool := range []string{ReadWebPagesTool, WebSearchTool} {
		for index, message := range turn {
			if message.ToolName != tool {
				continue
			}
			for _, result := range citable[index] {
				if key := webaddress.Key(result.Source.URL); !seen[key] && len(pages) < maxConsultedPages {
					seen[key] = true
					pages = append(pages, result.Source)
				}
			}
		}
	}
	return pages
}
