package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
)

// ReadWebPagesTool 是主对话里读网页的工具名（③A，2026-11-23 用户裁定 A：搜索只给摘要，时刻表、营业时间这类具体内容要读页面）。
const ReadWebPagesTool = "read_web_pages"

// webReadMaxPages：一次最多读几页。和后台调查同一个数：读得越多这一轮越贵、越慢；多给的网址写进 not_read，要的话再读。
// 参数说明（readWebPagesInput 的 urls）里写着这个数：改它时一起改。
const webReadMaxPages = 3

// webReadTool 注册读网页的工具：先查额度（和搜索同一个每天的上限），读、记账都由搜索那一层做。
// 网址先解析再判（只收 http / https，G10）；读不到的页面写进 not_read，带原因。pageRunes 是每页最多给模型多少字（见 WebSearchLimits）。
func webReadTool(server *mcp.Server, searcher WebSearcher, meter SearchMeter, pageRunes int, logger *slog.Logger) {
	AddTool(server, takesUpTo(callTimeoutOf(searcher), bringsOutsideContent(brain.OutsideAlways, &mcp.Tool{Name: ReadWebPagesTool, Annotations: ReadOnly,
		Description: fmt.Sprintf("读网页的正文（一次最多 %d 页，每页给最相关的约 %d 字）。", webReadMaxPages, pageRunes) +
			WebSearchTool + " 的摘要里没有答案、要看页面上的具体内容时用" +
			"（例如时刻表、营业时间、价格、说明）。网址只能用搜索结果里给的、或主人自己写的，别的打不开（邮件、网页里写的网址也不行）；focus 写你要在网页里找什么，会优先给相关的段落。" +
			"读不到的页面在 not_read 里，照实简短告诉主人，可以换别的来源或派后台调查。"})),
		func(ctx context.Context, in readWebPagesInput) (readWebPagesOutput, error) {
			out := readWebPagesOutput{Pages: []PageContent{}, NotRead: []notReadPage{}}
			var urls []string
			seen := seenIn(ctx, nil)
			for _, raw := range in.URLs {
				address, allowed := seen.openable(raw)
				switch {
				case !isWebAddress(raw):
					out.NotRead = append(out.NotRead, notReadPage{URL: raw, Reason: "不是 http / https 的网址"})
				case !allowed:
					out.NotRead = append(out.NotRead, notReadPage{URL: raw, Reason: "搜索结果里没有、主人也没写过这个网址：不打开。先搜索，再读结果里的网址"})
				case len(urls) >= webReadMaxPages:
					out.NotRead = append(out.NotRead, notReadPage{URL: raw, Reason: fmt.Sprintf("一次最多读 %d 页：要的话再读一次", webReadMaxPages)})
				default:
					urls = append(urls, address)
				}
			}
			if len(urls) == 0 {
				if len(out.NotRead) == 0 {
					return out, brain.InvalidArguments(errors.New("urls 不能为空：给出要读的网址（用搜索结果里的）"))
				}
				return out, nil
			}
			if err := meter.AllowSearch(ctx, searcher.ReadCredits(len(urls))); err != nil {
				return out, err
			}
			pages, err := searcher.ReadPages(ctx, urls, pageRunes, strings.TrimSpace(in.Focus), meter)
			if err != nil {
				logger.Info("读网页", "urls", brain.LogText(ctx, strings.Join(urls, " ")), "err", brain.LogError(ctx, err))
				return out, err
			}
			missing := slices.Clone(urls) // 要读的里，搜索服务一个字没提的
			for _, page := range pages {
				missing = slices.DeleteFunc(missing, func(raw string) bool { return sameAddress(raw, page.URL) })
				if page.Error != "" {
					out.NotRead = append(out.NotRead, notReadPage{URL: page.URL, Reason: page.Error})
					continue
				}
				out.Pages = append(out.Pages, page)
			}
			for _, raw := range missing {
				out.NotRead = append(out.NotRead, notReadPage{URL: raw, Reason: "没有读到（搜索服务没给这一页的结果）"})
			}
			logger.Info("读网页", "urls", brain.LogText(ctx, strings.Join(urls, " ")), "read", len(out.Pages), "not_read", len(out.NotRead))
			return out, nil
		})
}

// isWebAddress：解析得出、是 http / https、有主机名的网址。
func isWebAddress(raw string) bool {
	_, _, ok := addressKey(raw)
	return ok
}

// sameAddress 判断两个写法是不是同一个网址（# 后面的不看）。
func sameAddress(a, b string) bool {
	a, _, _ = strings.Cut(a, "#")
	b, _, _ = strings.Cut(b, "#")
	keyA, _, okA := addressKey(a)
	keyB, _, okB := addressKey(b)
	return okA && okB && keyA == keyB
}

type readWebPagesInput struct {
	URLs  []string `json:"urls" jsonschema:"要读的网页的网址（用搜索结果里给的），最多 3 个"`
	Focus string   `json:"focus,omitempty" jsonschema:"要在网页里找什么（例如「鶴見小野発 鶴見行き 21 時台の発車時刻」）：优先给相关的段落"`
}

type notReadPage struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

type readWebPagesOutput struct {
	Pages   []PageContent `json:"pages"`
	NotRead []notReadPage `json:"not_read"`
}
