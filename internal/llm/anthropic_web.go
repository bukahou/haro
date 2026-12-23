package llm

import (
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/bukahou/haro/internal/brain"
)

// Claude 自己的联网工具（https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool 、web-fetch-tool）：服务商那边
// 执行，搜到、读到的直接进模型的上下文，回答里带着执行的经过。规则：
//   - 搜到的正文只给密文（encrypted_content），我们看不到；拿得到的是标题、网址，和回答里引用了它们的那几句（引用总是开着）；
//   - 停在半路（pause_turn）时，把这次的回答原样带回接着请求，工具清单不能变；
//   - 工具没做成时照样回 200，错误码在结果块里；整个没开的回 400；
//   - 搜索按次另收钱（没做成的不收），读网页只收 token。
//
// 用在只为了搜一次、读一页的单独请求里，不加进对话的请求：对话的工具清单一变，提示词缓存就失效，已经想过的也带不回来；
// 搜到的又是密文，进不了记录，核对结论、「给过的网址」也看不到。

// WebTool 是让模型用哪一个联网工具。
type WebTool string

const (
	WebToolSearch WebTool = "web_search"
	WebToolFetch  WebTool = "web_fetch"
)

const (
	// maxPauses 是一次回答最多接着请求几次。定值：只搜一次、读一页，平常一次都不用
	maxPauses = 3
	// maxFetchTokens 是读一页最多让多少 token 进上下文。定值：一般的网页两三千，长的截到这里
	maxFetchTokens = 10_000
)

// definition 是请求里的工具：一次请求只许用一次（再要由调用方再请求，次数、花费都由它管）。
func (t WebTool) definition() anthropic.ToolUnionParam {
	if t == WebToolFetch {
		return anthropic.ToolUnionParam{OfWebFetchTool20250910: &anthropic.WebFetchTool20250910Param{MaxUses: anthropic.Int(1),
			MaxContentTokens: anthropic.Int(maxFetchTokens)}}
	}
	return anthropic.ToolUnionParam{OfWebSearchTool20250305: &anthropic.WebSearchTool20250305Param{MaxUses: anthropic.Int(1)}}
}

// pausedTurn 是停在半路、接着请求之前的几次。
type pausedTurn struct {
	messages []anthropic.Message
	last     anthropic.Message
	usage    *brain.ReplyUsage // 这几次一共的用量
}

func (p *pausedTurn) add(message anthropic.Message, total *brain.ReplyUsage) {
	p.messages, p.last, p.usage = append(p.messages, message), message, total
}

// with 把之前几次的用量加进这一次的。
func (p *pausedTurn) with(usage *brain.ReplyUsage) *brain.ReplyUsage {
	if p.usage == nil {
		return usage
	}
	plus := func(usage brain.ReplyUsage) brain.ReplyUsage {
		usage.PromptTokens += p.usage.PromptTokens
		usage.OutputTokens += p.usage.OutputTokens
		usage.CacheReadTokens += p.usage.CacheReadTokens
		usage.CacheWriteTokens += p.usage.CacheWriteTokens
		usage.CacheWriteLongTokens += p.usage.CacheWriteLongTokens
		usage.WebSearches += p.usage.WebSearches
		return usage
	}
	total := plus(*usage)
	if usage.Estimated != nil {
		total.Estimated = new(plus(*usage.Estimated))
	}
	return &total
}

// findings 是这次回答里用联网工具拿到的；没用着联网工具时为 nil。
func (m *AnthropicChatModel) findings(paused *pausedTurn, last anthropic.Message) *brain.WebFindings {
	if m.web == "" {
		return nil
	}
	found := &brain.WebFindings{}
	for _, message := range append(slices.Clone(paused.messages), last) {
		for _, block := range message.Content {
			switch block := block.AsAny().(type) {
			case anthropic.ServerToolUseBlock:
				found.Asked = true
			case anthropic.WebSearchToolResultBlock:
				if block.Content.ErrorCode != "" {
					found.Failure = string(block.Content.ErrorCode)
				}
				for _, hit := range block.Content.OfWebSearchResultBlockArray {
					found.Hits = append(found.Hits, brain.WebHit{URL: hit.URL, Title: hit.Title})
				}
			case anthropic.WebFetchToolResultBlock:
				if block.Content.ErrorCode != "" {
					found.Failure = string(block.Content.ErrorCode)
					continue
				}
				page := block.Content.AsResponseWebFetchResultBlock()
				text := ""
				if source := page.Content.Source; source.Type == "text" { // PDF 是 base64
					text = source.Data
				}
				found.Pages = append(found.Pages, brain.WebPage{URL: page.URL, Title: page.Content.Title, Text: text})
			case anthropic.TextBlock:
				quote(found.Hits, block)
			}
		}
	}
	return found
}

// quote 把一段回答记到它引用了的网页上。
func quote(hits []brain.WebHit, block anthropic.TextBlock) {
	for i := range hits {
		if text := strings.TrimSpace(block.Text); text != "" && slices.ContainsFunc(block.Citations, func(citation anthropic.TextCitationUnion) bool {
			location, ok := citation.AsAny().(anthropic.CitationsWebSearchResultLocation)
			return ok && location.URL == hits[i].URL
		}) {
			hits[i].Text = strings.TrimSpace(hits[i].Text + "\n" + text)
		}
	}
}

// searchesStarted 数开始了的搜索（没做成的不收钱，不算）。
func searchesStarted(content []anthropic.ContentBlockUnion) int {
	failed := map[string]bool{}
	for _, block := range content {
		if result, ok := block.AsAny().(anthropic.WebSearchToolResultBlock); ok && result.Content.ErrorCode != "" {
			failed[result.ToolUseID] = true
		}
	}
	count := 0
	for _, block := range content {
		if use, ok := block.AsAny().(anthropic.ServerToolUseBlock); ok && string(use.Name) == string(WebToolSearch) && !failed[use.ID] {
			count++
		}
	}
	return count
}
