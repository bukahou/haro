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

// citedSources 是给 App 的出处，编号从 1 起。
func (s *Server) citedSources(language string, sources []brain.Source) []appapi.CitedSource {
	list := make([]appapi.CitedSource, 0, len(sources))
	for index, source := range sources {
		item := appapi.CitedSource{Number: index + 1, Kind: string(source.Kind), Title: source.Title}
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

// webSource 是一个网页：没有标题的写网站名；不是 http / https 的网址不给点（照原样写成标题）。
func webSource(title, address string) appapi.WebSource {
	site := webaddress.Site(address)
	source := appapi.WebSource{Title: cmp.Or(title, site, address), Site: site}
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
