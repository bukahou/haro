package spending

import (
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// FileQuote 是一份文件发出去大约多少钱（默认货币，最少、最多）：First 是带着它的第一句，Later 是之后在这条对话里每说一句：
// 便宜是因为从缓存读，隔了 KeptFor 以上再说，缓存没了，又要付一次 First 那么多。
type FileQuote struct {
	First, Later [2]money.Amount
	KeptFor      time.Duration
}

// QuotedModel 是一档回答用的模型；CacheKept 是缓存留多久，LongCache = 按留得久的那种收写进缓存的钱（贵一些）。
type QuotedModel struct {
	Model     string
	CacheKept time.Duration
	LongCache bool
}

// quotedBase：带着文件的一次请求里，别的内容（系统提示词、工具、说过的话）大约多少 token。只用来看超没超过单价高一档的门槛。定值
const quotedBase = 20_000

// QuoteFile 按现在的单价算一份 least 到 most 个 token 的文件大约多少钱：第一句写进缓存，之后从缓存里读；一次请求超过门槛（日常档 10 万 token）时，
// 连别的内容也按高一档的价算，多出来的算在文件头上。
func (g *Guard) QuoteFile(pricing Pricing, model QuotedModel, least, most int) (FileQuote, error) {
	if !pricing.Knows(model.Model) {
		return FileQuote{}, fmt.Errorf("不知道模型 %s 的价格", model.Model)
	}
	without := pricing.LLMCost(model.Model, brain.ReplyUsage{PromptTokens: quotedBase, CacheReadTokens: quotedBase}).Micros
	quote := FileQuote{KeptFor: model.CacheKept}
	for i, tokens := range []int{least, most} {
		first := brain.ReplyUsage{PromptTokens: quotedBase + tokens, CacheReadTokens: quotedBase, CacheWriteTokens: tokens}
		if model.LongCache {
			first.CacheWriteLongTokens = tokens
		}
		later := brain.ReplyUsage{PromptTokens: quotedBase + tokens, CacheReadTokens: quotedBase + tokens}
		for into, usage := range map[*money.Amount]brain.ReplyUsage{&quote.First[i]: first, &quote.Later[i]: later} {
			cost := pricing.LLMCost(model.Model, usage)
			var err error
			if *into, err = g.InDefaultCurrency(money.Amount{Micros: max(cost.Micros-without, 0), Currency: cost.Currency}); err != nil {
				return FileQuote{}, err
			}
		}
	}
	return quote, nil
}
