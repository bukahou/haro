package llm

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 被打断、出错的请求，服务照样按生成了的收钱，却来不及报用量。这里往多了估一份（brain.ReplyUsage.Estimated），只用来判断花没花到上限：
//   - 输出按时间估：从发出到停下的秒数 × outputTokensPerSecond，不超过这次的输出上限。想的内容不发过来，看不见写了多少，只能按时间；
//   - 输入知道就用知道的（Claude 在流的开头就报了），不知道的按请求里的文字估，刚进过缓存的开头（cachedPrefixes）当成从缓存读，别的当成全部要写进缓存；
//   - 请求没发出去（连不上）、服务明说没收（回了错误状态码）的不收钱，不估。

// outputTokensPerSecond 是模型每秒最多写多少 token。定值：实测 Haiku 5.5 约 120、Opus 5.6 约 90，往多了取
const outputTokensPerSecond = 200

// usageEstimator 看着一次请求，没正常结束时估它的用量。
type usageEstimator struct {
	request   brain.ChatRequest
	maxTokens int
	longCache bool            // 写进留得久的缓存（单价更高）
	cached    *cachedPrefixes // 刚进过缓存的；nil = 不知道
	sentAt    atomic.Int64    // 请求写完发出去的时间（UnixNano）；0 = 没发出去
	now       func() time.Time
}

func newUsageEstimator(request brain.ChatRequest, maxTokens int, longCache bool, cached *cachedPrefixes) *usageEstimator {
	return &usageEstimator{request: request, maxTokens: maxTokens, longCache: longCache, cached: cached, now: time.Now}
}

// watch 返回用来发这次请求的 ctx：请求写完时记下。
func (e *usageEstimator) watch(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			e.sentAt.Store(e.now().UnixNano())
		}
	}})
}

// estimated 给没正常结束的用量 known 补上估的那份；failure 是为什么没正常结束。
func (e *usageEstimator) estimated(known *brain.ReplyUsage, failure error) *brain.ReplyUsage {
	sentAt := e.sentAt.Load()
	if status, _ := apiErrorOf(failure); sentAt == 0 || status >= http.StatusBadRequest {
		return known
	}
	whole := *known
	whole.Incomplete, whole.TokensUnknown = false, false
	if known.TokensUnknown {
		whole.PromptTokens = estimatedRequestTokens(e.request)
		whole.CacheReadTokens = e.cached.cachedTokens(e.request, time.Unix(0, sentAt))
		whole.CacheWriteTokens = whole.PromptTokens - whole.CacheReadTokens
		if e.longCache {
			whole.CacheWriteLongTokens = whole.CacheWriteTokens
		}
	}
	whole.OutputTokens = int(e.now().Sub(time.Unix(0, sentAt)).Seconds()*outputTokensPerSecond) + 1
	if e.maxTokens > 0 {
		whole.OutputTokens = min(whole.OutputTokens, e.maxTokens)
	}
	estimated := *known
	estimated.Estimated = &whole
	return &estimated
}

// estimatedRequestTokens 估一次请求的输入大约多少 token（消息、图片、工具定义）。
func estimatedRequestTokens(request brain.ChatRequest) int {
	tokens := 0
	for _, message := range request.Messages {
		tokens += brain.EstimateMessageTokens(message)
	}
	for _, tool := range request.Tools {
		tokens += brain.EstimateTokens(tool.Name) + brain.EstimateTokens(tool.Description) + brain.EstimateTokens(string(tool.Parameters))
	}
	return tokens
}

// answered 在开始响应以后调用：usage 说用到了缓存的话，记下这次请求的开头进了缓存，从发出去算起留 ttl。
func (e *usageEstimator) answered(usage *brain.ReplyUsage, ttl time.Duration) {
	if usage.TokensUnknown || usage.CacheReadTokens+usage.CacheWriteTokens == 0 {
		return
	}
	sent := time.Unix(0, e.sentAt.Load())
	e.cached.remember(e.request, sent, sent.Add(ttl))
}
