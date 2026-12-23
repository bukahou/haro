package appserver

import (
	"cmp"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/webaddress"
)

// 回答的出处（契约 0.29.0）：引用到了哪些资料、哪一段引用了哪几条。只给在 blocks 里写了 sources 的：旧的客户端遇到不认识的块、
// 事件会整个读不出来。

// blockSources 是 blocks 里表示「认得出处」的值。
const blockSources = "sources"

// sourceKinds 是出处的种类（契约 CitedSource.kind 列的，测试守着）。
var sourceKinds = []brain.SourceKind{brain.SourceWeb, brain.SourceResearch}

// maxSourceTextRunes 是出处的标题、网站名最多给人看多少字。定值
const maxSourceTextRunes = 200

// sourceText 是给人看的出处文字：标题是别的网站写的，网站名取自它的网址 —— 只占一行、去掉看不见和改变显示方向的字
// （和确认卡片同一个办法），太长的截短。
func sourceText(text string) string {
	return brain.HeadRunes(brain.VisibleLine(text), maxSourceTextRunes)
}

// citedSources 是给 App 的出处，编号从 1 起。
func (s *Server) citedSources(language string, sources []brain.Source) []appapi.CitedSource {
	list := make([]appapi.CitedSource, 0, len(sources))
	for index, source := range sources {
		item := appapi.CitedSource{Number: index + 1, Kind: string(source.Kind), Title: sourceText(source.Title)}
		switch source.Kind {
		case brain.SourceResearch:
			item.Site, item.ResearchTaskId = s.texts.say(language, "source.research", nil), &source.TaskID
		default:
			web := webSource(source.Title, source.URL)
			item.Title, item.Site, item.Url = web.Title, web.Site, web.Url
		}
		list = append(list, item)
	}
	return list
}

// sourcesHeading 是一份清单是哪一种（引用到的、只是看过的）和它的标题。
func (s *Server) sourcesHeading(language string, sources brain.TurnSources) (kind, label string) {
	kind = sourcesConsulted
	if sources.Cited {
		kind = sourcesCited
	}
	return kind, s.texts.say(language, "sources."+kind, nil)
}

// 清单的两种（契约 SourcesKind 列的，测试守着）。
const (
	sourcesCited     = "cited"
	sourcesConsulted = "consulted"
)

// webSource 是一个网页（回答的出处、调查的来源都用它）：没有标题的写网站名；不是 http / https 的网址不给点（写成标题）。
func webSource(title, address string) appapi.WebSource {
	site := sourceText(webaddress.Site(address))
	source := appapi.WebSource{Title: cmp.Or(sourceText(title), site, sourceText(address)), Site: site}
	if site != "" {
		source.Url = &address
	}
	return source
}

// textPassages 是一段文字按引用分成的几段；没有引用时为 nil。
func textPassages(message brain.ChatMessage, shown string, sources []brain.Source) *[]appapi.TextPassage {
	passages := brain.PassagesOf(message, shown, sources)
	if len(passages) == 0 {
		return nil
	}
	list := make([]appapi.TextPassage, 0, len(passages))
	for _, passage := range passages {
		item := appapi.TextPassage{Text: passage.Text, Sources: []int{}}
		for _, index := range passage.Sources {
			item.Sources = append(item.Sources, index+1)
		}
		list = append(list, item)
	}
	return &list
}
