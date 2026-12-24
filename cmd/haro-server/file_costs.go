package main

import (
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/llm"
	"github.com/bukahou/haro/internal/spending"
)

// acceptsFiles 判断对话里收不收文件：有地方存、前台用 Claude 自己的接口（别家的兼容接口没有共同认的 PDF 写法）。
func acceptsFiles(settings config.ServerSettings) bool {
	return settings.AttachmentsDir != "" && settings.LLMProvider != config.LLMLocal && settings.CloudLLMAPI == config.CloudAPIAnthropic
}

// fileCosts 按每一档用的模型估发一份文件大约多少钱（appserver.FileQuoter）。
type fileCosts struct {
	guard   *spending.Guard
	pricing spending.Pricing
	models  map[brain.AnswerTier]spending.QuotedModel
}

func newFileCosts(settings config.ServerSettings, deps services) fileCosts {
	quoted := func(model, cacheTTL string) spending.QuotedModel {
		return spending.QuotedModel{Model: model, CacheKept: llm.CacheKept(cacheTTL), LongCache: cacheTTL == llm.CacheTTL1h}
	}
	costs := fileCosts{guard: deps.guard, pricing: deps.pricing, models: map[brain.AnswerTier]spending.QuotedModel{brain.TierDaily: quoted(settings.CloudLLMModel, settings.CloudLLMCacheTTL)}}
	if settings.HardLLMModel != "" {
		costs.models[brain.TierHard] = quoted(settings.HardLLMModel, settings.HardLLMCacheTTL)
	}
	return costs
}

// QuoteFile 实现 appserver.FileQuoter。
func (c fileCosts) QuoteFile(tier brain.AnswerTier, least, most int) (spending.FileQuote, bool, error) {
	model, ok := c.models[tier]
	if !ok {
		return spending.FileQuote{}, false, nil
	}
	quote, err := c.guard.QuoteFile(c.pricing, model, least, most)
	return quote, err == nil, err
}
