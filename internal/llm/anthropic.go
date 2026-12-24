package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"

	"github.com/bukahou/haro/internal/brain"
)

// ClaudeAPI 是全进程共用的一个 Claude API 客户端（凭证、令牌缓存、HTTP 连接都在里面）。
//
// 认证（v7 D3）：配了 key 就用它；没配时只认 Workload Identity Federation（集群里：ANTHROPIC_FEDERATION_RULE_ID 等环境变量
// + 投射的服务账号令牌，SDK 换成短期令牌并自动续期），不放任何长期密钥。见 claudeCredential。
//
// ⛔ 全进程只能建一个，所有 Claude 模型共用，HTTP 客户端也只能是这一个（2026-11-18 集群实测）：
// SDK 按「客户端 × HTTP 客户端」各建一份令牌缓存、各自去换令牌；集群令牌带 jti，同一张只能换一次 ⇒
// 第二份缓存再去换就被拒（401）——当时主对话能用，摘要和后台调查全挂。
type ClaudeAPI struct {
	client anthropic.Client
}

// CheckCredentials 确认凭证现在能用、连得上 Claude（就绪检查用）：数一次 token，不调用模型、不花钱
// （数 token 是免费的，限流与生成分开算）。集群里用 WIF 时，令牌过期了这一步会顺带换新令牌。
func (a *ClaudeAPI) CheckCredentials(ctx context.Context, model string) error {
	_, err := a.client.Messages.CountTokens(ctx, anthropic.MessageCountTokensParams{
		Model:    anthropic.Model(model),
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("ping"))},
	}, option.WithMaxRetries(0))
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return fmt.Errorf("Claude 认证失败（%d）: %w", apiErr.StatusCode, err)
	}
	return err
}

// CheckSettings 确认这个模型收现在的设置（思考的写法、名字）：同样只数一次 token、不花钱。不收时交回的错误 errors.Is
// brain.ErrRequestRejected 或 ErrModelNotFound；连不上是别的错误（和设置没关系）。
func (m *AnthropicChatModel) CheckSettings(ctx context.Context) error {
	_, err := m.api.client.Messages.CountTokens(ctx, anthropic.MessageCountTokensParams{Model: anthropic.Model(m.model), Thinking: m.thinkingConfig(),
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("ping"))}}, option.WithMaxRetries(0))
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w（%s）: %w", ErrModelNotFound, m.model, err)
	}
	return markUnavailable(ctx, err)
}

// ErrModelNotFound 表示没有这个模型（名字写错、退役了）。
var ErrModelNotFound = errors.New("没有这个模型")

// claudeProductionURL 是 Claude API 的正式地址（和 SDK 的 option.WithEnvironmentProduction 一样）。
const claudeProductionURL = "https://api.anthropic.com/"

// ClaudeAPIURL 是客户端实际连的地址：baseURL 为空时是正式地址（隐私政策列收到数据的服务时也用它）。
func ClaudeAPIURL(baseURL string) string {
	if baseURL != "" {
		return baseURL
	}
	return claudeProductionURL
}

// NewClaudeAPI 创建客户端（不发请求）。apiKey 为空 = 用环境里配的 Workload Identity Federation，没配齐时报错；
// baseURL 为空 = 正式地址（ClaudeAPIURL）；httpClient 全进程只用这一个（见类型说明），各用途的超时用请求自己的 context 控制。
func NewClaudeAPI(apiKey, baseURL string, httpClient *http.Client) (*ClaudeAPI, error) {
	credential, err := claudeCredential(apiKey, os.Getenv)
	if err != nil {
		return nil, err
	}
	options := []option.RequestOption{option.WithoutEnvironmentDefaults(), credential}
	if httpClient != nil {
		options = append(options, option.WithHTTPClient(httpClient))
	}
	options = append(options, option.WithBaseURL(ClaudeAPIURL(baseURL)))
	return &ClaudeAPI{client: anthropic.NewClient(options...)}, nil
}

// Workload Identity Federation 的环境变量（和 SDK 认的名字一样；这里显式读，见 claudeCredential）。
const (
	envFederationRuleID  = "ANTHROPIC_FEDERATION_RULE_ID"
	envOrganizationID    = "ANTHROPIC_ORGANIZATION_ID"
	envServiceAccountID  = "ANTHROPIC_SERVICE_ACCOUNT_ID"
	envWorkspaceID       = "ANTHROPIC_WORKSPACE_ID"
	envIdentityTokenFile = "ANTHROPIC_IDENTITY_TOKEN_FILE"
	envIdentityToken     = "ANTHROPIC_IDENTITY_TOKEN"
)

// claudeCredential 选凭证：填了 haro 自己的 key（HARO_ANTHROPIC_API_KEY）就用它；没填时只认配齐的 Workload Identity
// Federation（规则、组织、身份令牌文件或令牌）。不走 SDK 的默认凭证链：链里 ANTHROPIC_API_KEY、ANTHROPIC_AUTH_TOKEN、
// 登录档案排在 WIF 前面，开发机上会捡到 Claude Code 的 key，花到别的账上。
func claudeCredential(apiKey string, getenv func(string) string) (option.RequestOption, error) {
	if apiKey != "" {
		return option.WithAPIKey(apiKey), nil
	}
	var token option.IdentityTokenFunc
	if path := getenv(envIdentityTokenFile); path != "" {
		token = option.IdentityTokenFile(path)
	} else if literal := getenv(envIdentityToken); literal != "" {
		token = func(context.Context) (string, error) { return literal, nil }
	}
	rule, organization := getenv(envFederationRuleID), getenv(envOrganizationID)
	var missing []string
	if rule == "" {
		missing = append(missing, envFederationRuleID)
	}
	if organization == "" {
		missing = append(missing, envOrganizationID)
	}
	if token == nil {
		missing = append(missing, envIdentityTokenFile+"（或 "+envIdentityToken+"）")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("没有 Claude 的凭证：开发机填 HARO_ANTHROPIC_API_KEY；集群里配齐 Workload Identity Federation（缺 %s）",
			strings.Join(missing, "、"))
	}
	return option.WithFederationTokenProvider(token, option.FederationOptions{FederationRuleID: rule, OrganizationID: organization,
		ServiceAccountID: getenv(envServiceAccountID), WorkspaceID: getenv(envWorkspaceID)}), nil
}

// CheckClaudeCredentials 检查凭证配齐了没有（启动时查，见 claudeCredential）。
func CheckClaudeCredentials(apiKey string) error {
	_, err := claudeCredential(apiKey, os.Getenv)
	return err
}

// AnthropicChatModel 调用 Claude API 的 Messages 接口（官方 Go SDK，流式；v7 D2）。不同用途（聊天 / 摘要 / 调查）各一个，
// 共用同一个 ClaudeAPI。
//
// 思考默认关掉：聊天 4 秒内要开始回答，关掉最快。回答花多少力气由 Effort 管。各模型「关掉」的写法不同，见 Thinking。
// 开着思考时，回答里的思考块记在 brain.ReplyDelta.Replay 上，调用方带回时按原样放回（anthropic_replay.go）。
//
// 提示词缓存两个断点：① 系统提示词末尾（工具定义 + 系统提示词）② 上一轮结束处（之前的对话）。
// 不放在请求末尾：每轮附在主人这句话前面的「现在的情况」（时间、位置……）每轮都变、也不进历史，
// 断点放末尾的话，下一轮从上一句主人的话开始就对不上，之前的对话每轮整段重写（2026-11-18 集群实测：缓存写占花费 8 成）。
type AnthropicChatModel struct {
	api                *ClaudeAPI
	model              string
	maxTokens          int
	effort             anthropic.OutputConfigEffort
	thinking           string
	maxRetries         int
	firstTokenTimeout  time.Duration
	firstOutputTimeout time.Duration
	requestTimeout     time.Duration
	cacheTTL           anthropic.CacheControlEphemeralTTL // 缓存断点留多久；空 = API 的默认（5 分钟）
	citable            brain.CitableResults               // nil = 不开引用（见 anthropic_citations.go）
	web                WebTool                            // 空 = 不用 Claude 自己的联网工具
	cached             *cachedPrefixes                    // 刚进过提示词缓存的
}

// 提示词缓存留多久（AnthropicOptions.CacheTTL 的取值），用在断点 ① ②；一轮里连着调工具的断点 ③ 总是 5 分钟（见 markToolLoopForCache）。
const (
	CacheTTL5m = string(anthropic.CacheControlEphemeralTTLTTL5m)
	CacheTTL1h = string(anthropic.CacheControlEphemeralTTLTTL1h)
)

// CacheKept 是 CacheTTL 的取值对应多久（空 = 默认的 5 分钟）。
func CacheKept(ttl string) time.Duration {
	if ttl == CacheTTL1h {
		return time.Hour
	}
	return 5 * time.Minute
}

// ValidateClaudeCacheTTL 检查缓存留多久（空 = 默认的 5 分钟）。
func ValidateClaudeCacheTTL(ttl string) error {
	if !slices.Contains([]string{"", CacheTTL5m, CacheTTL1h}, ttl) {
		return fmt.Errorf("只能是 %s 或 %s，现在是 %q", CacheTTL5m, CacheTTL1h, ttl)
	}
	return nil
}

// Thinking 的取值。
const (
	// ThinkingDisabled 关掉思考（Haiku 5.5 等）。
	ThinkingDisabled = "disabled"
	// ThinkingBetweenTools 是 Sonnet 5.5 关掉思考的写法：它不接受 disabled（400）；回答前不思考，
	// 只在两次工具调用之间写几句进度说明（以思考块返回；调用方带回 Replay 时照样带回，不带就丢掉）。
	ThinkingBetweenTools = "between_tools"
	// ThinkingAdaptive 让模型自己决定想多少（思考关不掉的模型用这个）。
	ThinkingAdaptive = "adaptive"
)

// Claude 接受的回答力度（空 = 模型默认）：claudeEfforts 哪种思考写法都行；claudeThinkingEfforts 要开着思考（adaptive），
// 思考关掉时 API 只接受 high 及以下（400）。between_tools 是否接受更高的没有写明，按关掉思考处理。
var (
	claudeEfforts         = []string{"", "low", "medium", "high"}
	claudeThinkingEfforts = []string{"xhigh", "max"}
)

// ValidateClaudeEffort 检查回答力度和它搭配的思考写法（启动时按配置检查，写错了起不来）。
func ValidateClaudeEffort(effort, thinking string) error {
	switch {
	case slices.Contains(claudeEfforts, effort):
		return nil
	case slices.Contains(claudeThinkingEfforts, effort) && thinking == ThinkingAdaptive:
		return nil
	case slices.Contains(claudeThinkingEfforts, effort):
		return fmt.Errorf("%s 要和思考写法 %s 一起用（思考写法是 %q 时只能 low、medium、high）", effort, ThinkingAdaptive, thinking)
	}
	return fmt.Errorf("只能是 low、medium、high，思考写法是 %s 时还可以是 xhigh、max；现在是 %q", ThinkingAdaptive, effort)
}

// ValidateClaudeThinking 检查思考的写法（ThinkingDisabled 等）。
func ValidateClaudeThinking(thinking string) error {
	if !slices.Contains([]string{ThinkingDisabled, ThinkingBetweenTools, ThinkingAdaptive}, thinking) {
		return fmt.Errorf("只能是 %s、%s 或 %s，现在是 %q", ThinkingDisabled, ThinkingBetweenTools, ThinkingAdaptive, thinking)
	}
	return nil
}

// AnthropicOptions 是创建 AnthropicChatModel 的参数。
type AnthropicOptions struct {
	API       *ClaudeAPI // 全进程共用的客户端（必填，见 ClaudeAPI）
	Model     string     // 例如 claude-haiku-5-5
	MaxTokens int        // 每次最多输出多少 token
	Effort    string     // low / medium / high（思考关掉时只能用这三档）；空 = 模型默认
	Thinking  string     // 见 ThinkingDisabled 等；空 = disabled
	// MaxRetries 是 SDK 在 429 / 5xx / 断线时自己重试几次。当主模型时用 0：等不到就早点告诉主人连不上，
	// 不要在这里多等；后台调查不急，可以重试。
	MaxRetries int
	// FirstTokenTimeout 是等 Claude 开始回答（第一个流式事件）最多多久，超时就取消这次请求、按连不上报错；0 = 不限。
	// 不用单独的 HTTP 客户端做「响应头超时」：多一个 HTTP 客户端就多一份令牌缓存（见 ClaudeAPI）。
	FirstTokenTimeout time.Duration
	// FirstOutputTimeout 是等它开始说话或调工具最多多久：开着思考时，第一个流式事件在思考之前就来了，之后可以想很久一声不吭。
	// 超时同样取消、按连不上报错；0 = 不限（后台的用途）。
	FirstOutputTimeout time.Duration
	// RequestTimeout 是一次请求从发出到流结束最多多久；0 = 只受调用方的 context 管（例如后台调查有自己的总时限）。
	// 不放在共用的 HTTP 客户端上：客户端的总超时连读流也算在内，各用途要的长短不同。
	RequestTimeout time.Duration
	// CacheTTL 是提示词缓存留多久：CacheTTL1h 给隔一阵才再说话的对话用（写缓存贵一些，一小时内回来都读得到）；
	// 连着请求的（后台调查一步接一步）用默认的 5 分钟就够。空 = 5 分钟
	CacheTTL string
	// Citable 不为 nil 时开着引用：它列出的工具结果用 search_result 块交给模型，回答里引用了哪几份随文字一起交出
	// （brain.ReplyDelta.Cited，见 anthropic_citations.go）；nil = 工具结果照文字交，请求和不支持引用时一样
	Citable brain.CitableResults
	// Web 让模型用 Claude 自己的联网工具（见 anthropic_web.go）；空 = 不用
	Web WebTool
}

// NewAnthropicChatModel 创建模型（不发请求）。
func NewAnthropicChatModel(options AnthropicOptions) *AnthropicChatModel {
	return &AnthropicChatModel{api: options.API, model: options.Model, maxTokens: options.MaxTokens,
		effort: anthropic.OutputConfigEffort(options.Effort), thinking: options.Thinking, maxRetries: options.MaxRetries,
		firstTokenTimeout: options.FirstTokenTimeout, firstOutputTimeout: options.FirstOutputTimeout, requestTimeout: options.RequestTimeout,
		cacheTTL: anthropic.CacheControlEphemeralTTL(options.CacheTTL), citable: options.Citable, web: options.Web, cached: &cachedPrefixes{}}
}

// cacheControl 是这个模型的缓存断点（留多久按 CacheTTL）。
func (m *AnthropicChatModel) cacheControl() anthropic.CacheControlEphemeralParam {
	breakpoint := anthropic.NewCacheControlEphemeralParam() // 带上 type：零值的结构体整个不发
	breakpoint.TTL = m.cacheTTL
	return breakpoint
}

// cacheKept 是缓存留多久。
func (m *AnthropicChatModel) cacheKept() time.Duration { return CacheKept(string(m.cacheTTL)) }

// thinkingConfig 按 Thinking 组装请求里的 thinking。
func (m *AnthropicChatModel) thinkingConfig() anthropic.ThinkingConfigParamUnion {
	switch m.thinking {
	case ThinkingBetweenTools:
		return anthropic.ThinkingConfigParamUnion{OfBetweenTools: &anthropic.ThinkingConfigBetweenToolsParam{}}
	case ThinkingAdaptive:
		return anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{}}
	default:
		return anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}}
	}
}

// RefusalError 是模型的安全审核拒绝回答（Claude：HTTP 200、stop_reason = refusal；OpenAI 兼容：finish_reason = content_filter）。
// 当作这一次请求失败：有备用模型的（强模型接手时）这一次改用备用；没有的念固定的话。
type RefusalError struct {
	Category    string
	Explanation string
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("模型拒绝回答（%s）：%s", e.Category, e.Explanation)
}

// LogSafe 见 brain.LogModelError：Explanation 会说到主人问了什么，不写。
func (e *RefusalError) LogSafe() string { return fmt.Sprintf("模型拒绝回答（%s）", e.Category) }

// Phrase 见 brain.SpokenError。
// Is 让 errors.Is(err, brain.ErrAnswerRefused) 认得它。
func (e *RefusalError) Is(target error) bool { return target == brain.ErrAnswerRefused }

func (e *RefusalError) Phrase() (string, map[string]string) { return brain.PhraseRefused, nil }

// StreamReply 流式产出文字；工具调用、用量和停下的原因在流结束时一次性产出（与 OpenAIChatModel 相同）。
// 流要以停下的原因（message_delta）和 message_stop 收尾：连接正常关掉却没收到它们，按流没收尾报错（和断开同一类）。
// 用着 Claude 自己的联网工具时，一次回答可能分几次请求才说得完（pause_turn）：接着请求，合成一次交出。
func (m *AnthropicChatModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) {
		release, err := holdDocuments(ctx, request)
		if err != nil {
			yield(brain.ReplyDelta{}, err)
			return
		}
		defer release()
		params, sent, err := m.request(request)
		if err != nil {
			yield(brain.ReplyDelta{}, err)
			return
		}
		deadline := newStreamDeadline(ctx, longerWith(request, m.requestTimeout), longerWith(request, m.firstTokenTimeout), longerWith(request, m.firstOutputTimeout))
		defer deadline.close()
		paused := pausedTurn{}
		for m.streamOnce(ctx, deadline, request, params, sent, &paused, yield) {
			params.Messages = append(params.Messages, paused.last.ToParam()) // 原样带回：思考、签名、搜索结果的密文都不能动
		}
	}
}

// streamOnce 发一次请求、产出它的回答。返回 true = Claude 停在半路（pause_turn），要带着这一次的回答接着请求；
// 这时什么结尾都没交出，之前几次的用量、联网拿到的记在 paused 里。
func (m *AnthropicChatModel) streamOnce(ctx context.Context, deadline *streamDeadline, request brain.ChatRequest, params anthropic.MessageNewParams,
	sent []brain.CitableResult, paused *pausedTurn, yield func(brain.ReplyDelta, error) bool) (again bool) {
	estimator := newUsageEstimator(request, m.maxTokens, m.cacheTTL == anthropic.CacheControlEphemeralTTLTTL1h, m.cached)
	stream := m.api.client.Messages.NewStreaming(estimator.watch(deadline.ctx), params, option.WithMaxRetries(m.maxRetries))
	defer stream.Close() // 调用方提前 break 时关掉连接，即中止生成
	var message anthropic.Message
	defer func() { estimator.answered(partialUsage(message), m.cacheKept()) }()
	stopped := false // 收到了 message_stop
	cited := citationReader{sent: sent}
	for stream.Next() {
		deadline.started()
		event := stream.Current()
		if err := message.Accumulate(event); err != nil {
			yield(brain.ReplyDelta{Usage: paused.with(estimator.estimated(partialUsage(message), err))}, fmt.Errorf("解析 Claude 的流式响应: %w", err))
			return false
		}
		switch event := event.AsAny().(type) {
		case anthropic.MessageStopEvent:
			stopped = true
		case anthropic.ContentBlockStartEvent:
			cited.begin()
			if event.ContentBlock.Type != "thinking" && event.ContentBlock.Type != "redacted_thinking" { // 开始说话、开始调工具
				deadline.speaking()
			} else if deadline.thinking(); !yield(brain.ReplyDelta{Thinking: true}, nil) {
				return false
			}
		case anthropic.ContentBlockDeltaEvent:
			switch delta := event.Delta.AsAny().(type) {
			case anthropic.TextDelta:
				cited.wrote(delta.Text)
				if delta.Text != "" && !yield(brain.ReplyDelta{Text: delta.Text}, nil) {
					return false
				}
			case anthropic.CitationsDelta:
				cited.add(delta.Citation)
			}
		case anthropic.ContentBlockStopEvent:
			if passage := cited.end(); passage != nil && !yield(brain.ReplyDelta{Cited: passage}, nil) {
				return false
			}
		}
	}
	if err := stream.Err(); err != nil { // 出错、被取消：照样交出知道的那部分用量（记账不漏）
		yield(brain.ReplyDelta{Usage: paused.with(estimator.estimated(partialUsage(message), err))},
			markUnavailable(ctx, fmt.Errorf("请求 Claude: %w", deadline.explain(err))))
		return false
	}
	if !stopped || message.StopReason == "" {
		yield(brain.ReplyDelta{Usage: paused.with(estimator.estimated(partialUsage(message), errStreamUnfinished))},
			markUnavailable(ctx, fmt.Errorf("请求 Claude: %w", errStreamUnfinished)))
		return false
	}
	usage := paused.with(usageOf(message.Usage))
	switch message.StopReason {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonToolUse, anthropic.StopReasonStopSequence:
		calls, err := toolCallsOf(message.Content)
		if err != nil {
			yield(brain.ReplyDelta{Usage: usage}, err)
			return false
		}
		yield(brain.ReplyDelta{ToolCalls: calls, Usage: usage, Stop: brain.StopCompleted, Replay: replayOf(message.Content), Web: m.findings(paused, message)}, nil)
	case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
		// 截断（到了输出上限，或上下文满了）：不交出工具调用（写到一半的参数不完整）
		yield(brain.ReplyDelta{Usage: usage, Stop: brain.StopMaxTokens, Web: m.findings(paused, message)}, nil)
	case anthropic.StopReasonRefusal:
		// 带上用量：被拒的请求照样计费，记账的装饰器先记下这一笔
		yield(brain.ReplyDelta{Usage: usage}, &RefusalError{Category: string(message.StopDetails.Category),
			Explanation: message.StopDetails.Explanation})
	default: // 停在半路的（用着联网工具时）接着请求；认不出的原因（以后新加的）不当成说完
		if message.StopReason == anthropic.StopReasonPauseTurn && m.web != "" && len(paused.messages) < maxPauses {
			paused.add(message, usage)
			return true
		}
		yield(brain.ReplyDelta{Usage: usage}, fmt.Errorf("Claude 停下的原因是 %s: %w", message.StopReason, brain.ErrStopUnknown))
	}
	return false
}

// request 组装一次请求；sent 是用 search_result 块交出去的资料（按在请求里的先后，引用按这个次序指回来）。
func (m *AnthropicChatModel) request(request brain.ChatRequest) (params anthropic.MessageNewParams, sent []brain.CitableResult, err error) {
	messages, tools := request.Messages, request.Tools
	params = anthropic.MessageNewParams{
		Model:     anthropic.Model(m.model),
		MaxTokens: int64(m.maxTokens),
		Thinking:  m.thinkingConfig(),
	}
	if m.effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{Effort: m.effort}
	}
	var citable map[int][]brain.CitableResult
	if m.citable != nil {
		citable = m.citable(messages)
	}
	system, converted, sent, err := convertMessages(messages, citable)
	if err != nil {
		return params, nil, err
	}
	if system != "" {
		// 断点 ①：工具定义 + 系统提示词。对话窗口滑动（最早一轮掉出去）时它们照样命中缓存
		params.System = []anthropic.TextBlockParam{{Text: system, CacheControl: m.cacheControl()}}
	}
	markPreviousTurnForCache(converted, m.cacheControl())                      // 断点 ②
	markFilesForCache(converted, m.cacheControl())                             // 断点 ④：主人发的文件
	markToolLoopForCache(converted, anthropic.NewCacheControlEphemeralParam()) // 断点 ③：只给这一轮的下一步读，5 分钟够了
	params.Messages = converted
	if len(tools) == 0 {
		// 没有工具的请求，历史里却可能有工具往来（例如后台调查到上限后不再给工具、逼模型用已有资料写结论）：
		// Claude 要求有工具往来的请求带上工具定义，所以按历史里的工具名补上，并声明不许调用
		tools = toolsSeenIn(messages)
	}
	if len(tools) > 0 && (request.ForbidToolCalls || len(request.Tools) == 0) {
		// 工具定义照给（和前几轮一样，断点 ① 之前的缓存照样命中），这一轮不许调用
		params.ToolChoice = anthropic.ToolChoiceUnionParam{OfNone: &anthropic.ToolChoiceNoneParam{}}
	}
	if len(tools) > 0 {
		converted, err := toAnthropicTools(tools)
		if err != nil {
			return params, nil, err
		}
		params.Tools = converted
	}
	if m.web != "" {
		params.Tools = append(params.Tools, m.web.definition())
	}
	return params, sent, nil
}

// ——— 消息转换 ———

// convertMessages 把 brain 的消息转成 Claude 的格式：
//   - 系统消息合并成顶层 system（haro 只在开头放一条）
//   - 工具结果放进紧随其后的用户消息里（Claude 要求如此），看画面的那条用户消息排在工具结果之后、并进同一条
//   - 连续同角色的消息合并成一条
//   - 工具调用 ID 统一重写成 call_N（Claude 只认字母数字、下划线、横线；本地模型 / 别家给的 ID 不一定合格），调用与结果同步改
//   - 配不上对的工具调用 / 结果（Claude 要求每个调用紧跟着它的结果，缺了直接 400）：调用去掉，结果改成普通文字
//   - citable 里列出的工具结果（键是消息的下标）用 search_result 块交；它们按先后列在 sent 里
func convertMessages(messages []brain.ChatMessage, citable map[int][]brain.CitableResult) (_ string, _ []anthropic.MessageParam,
	sent []brain.CitableResult, _ error) {
	answered := answeredToolCalls(messages)
	ids := map[string]string{}
	toolUseID := func(original string) string {
		if id, ok := ids[original]; ok {
			return id
		}
		id := "call_" + strconv.Itoa(len(ids))
		ids[original] = id
		return id
	}

	var system []string
	var converted []anthropic.MessageParam
	addUser := func(blocks ...anthropic.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if last := len(converted) - 1; last >= 0 && converted[last].OfUser != nil {
			converted[last].OfUser.Content = append(converted[last].OfUser.Content, blocks...)
			return
		}
		converted = append(converted, anthropic.NewUserMessage(blocks...))
	}
	addAssistant := func(blocks ...anthropic.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if last := len(converted) - 1; last >= 0 && converted[last].OfAssistant != nil {
			converted[last].OfAssistant.Content = append(converted[last].OfAssistant.Content, blocks...)
			return
		}
		converted = append(converted, anthropic.NewAssistantMessage(blocks...))
	}
	for index, msg := range messages {
		switch msg.Role {
		case brain.RoleSystem:
			if strings.TrimSpace(msg.Text) != "" {
				system = append(system, msg.Text)
			}
		case brain.RoleAssistant:
			toolUse := func(call brain.ToolCall) (anthropic.ContentBlockParamUnion, bool) {
				if !answered[index][call.ID] {
					return anthropic.ContentBlockParamUnion{}, false
				}
				input := call.Arguments
				if input == nil {
					input = map[string]any{} // Claude 要求 input 是对象
				}
				return anthropic.NewToolUseBlock(toolUseID(call.ID), input, call.Name), true
			}
			if blocks, ok := replayedAssistant(msg, toolUse); ok { // 开着思考：思考块原样带回
				addAssistant(blocks...)
				continue
			}
			var blocks []anthropic.ContentBlockParamUnion
			if strings.TrimSpace(msg.Text) != "" { // 空的、只有空白的文字块接口不收
				blocks = append(blocks, anthropic.NewTextBlock(msg.Text))
			}
			for _, call := range msg.ToolCalls {
				if block, keep := toolUse(call); keep {
					blocks = append(blocks, block)
				}
			}
			addAssistant(blocks...)
		case brain.RoleTool:
			id, called := ids[msg.ToolCallID]
			switch paired := called && pairedResult(messages, index); {
			case paired && len(citable[index]) > 0:
				addUser(searchResultsBlock(id, citable[index]))
				sent = append(sent, citable[index]...)
			case paired:
				addUser(anthropic.NewToolResultBlock(id, toolResultText(msg.Text), false))
			default:
				addUser(anthropic.NewTextBlock(fmt.Sprintf("（工具 %s 的结果）%s", msg.ToolName, msg.Text)))
			}
		default: // 用户
			var blocks []anthropic.ContentBlockParamUnion
			if strings.TrimSpace(msg.Text) != "" { // 空的、只有空白的文字块接口不收
				blocks = append(blocks, anthropic.NewTextBlock(msg.Text))
			}
			for _, image := range msg.Images {
				blocks = append(blocks, anthropic.NewImageBlockBase64("image/jpeg", base64.StdEncoding.EncodeToString(image)))
			}
			for _, document := range msg.Documents {
				block, err := documentBlock(document)
				if err != nil {
					return "", nil, nil, err
				}
				blocks = append(blocks, block)
			}
			addUser(blocks...)
		}
	}
	return strings.Join(system, "\n\n"), converted, sent, nil
}

// emptyToolResult 代替空的工具结果：Claude 不收空的文字块，带着它的请求（和之后每一次带着这段历史的请求）都会被拒。
const emptyToolResult = "（没有内容）"

func toolResultText(text string) string {
	if strings.TrimSpace(text) == "" {
		return emptyToolResult
	}
	return text
}

// markPreviousTurnForCache 在「上一轮结束处」打缓存断点：这一轮主人说的话（最后一条不以工具结果开头的用户消息）
// 前面那条消息的最后一块。这一轮的话附着「现在的情况」、每轮都变，放在断点之后；之前的对话下一轮原样再发，从缓存读。
// 第一轮（前面没有对话）不打。
func markPreviousTurnForCache(messages []anthropic.MessageParam, breakpoint anthropic.CacheControlEphemeralParam) {
	for index := len(messages) - 1; index > 0; index-- {
		user := messages[index].OfUser
		if user == nil || len(user.Content) == 0 || user.Content[0].OfToolResult != nil {
			continue // 助手消息，或这一轮工具往来的结果
		}
		previous := messages[index-1]
		var blocks []anthropic.ContentBlockParamUnion
		switch {
		case previous.OfAssistant != nil:
			blocks = previous.OfAssistant.Content
		case previous.OfUser != nil:
			blocks = previous.OfUser.Content
		}
		if len(blocks) > 0 {
			if cache := blocks[len(blocks)-1].GetCacheControl(); cache != nil {
				*cache = breakpoint
			}
		}
		return
	}
}

// documentBlock 是主人发的一份文件：PDF 照原样，文字文件照文字。
func documentBlock(file brain.File) (anthropic.ContentBlockParamUnion, error) {
	content, err := file.Content()
	if err != nil {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("读主人发的文件: %w", err)
	}
	if file.Kind == brain.FilePDF {
		return anthropic.NewDocumentBlock(anthropic.Base64PDFSourceParam{Data: base64.StdEncoding.EncodeToString(content)}), nil
	}
	return anthropic.NewDocumentBlock(anthropic.PlainTextSourceParam{Data: string(content)}), nil
}

// markFilesForCache 在最后一份文件后面打缓存断点：一份几十万 token，刚发的这一轮就写进缓存，下一轮、调完工具的下一步都读得到
// （brain 把它排在每轮都变的「现在的情况」前面，历史里的一模一样）。没有文件时不打。
func markFilesForCache(messages []anthropic.MessageParam, breakpoint anthropic.CacheControlEphemeralParam) {
	for index := len(messages) - 1; index >= 0; index-- {
		user := messages[index].OfUser
		if user == nil {
			continue
		}
		for i := len(user.Content) - 1; i >= 0; i-- {
			if document := user.Content[i].OfDocument; document != nil {
				document.CacheControl = breakpoint
				return
			}
		}
	}
}

// markToolLoopForCache 在一轮里连着调工具时（最后一条消息以工具结果开头）给最后一条消息的最后一块打缓存断点：
// 这一轮的下一步原样带着到这里为止的全部内容，从缓存读，不再每一步都按没缓存的价格重付这一轮已有的工具往来
// （后台调查一个任务就是一轮里十几步）。总是用留 5 分钟的：下一轮的开头和这里不一样（现在的情况不进历史），读不到它，
// 留得久的写缓存更贵、白花；留得久的断点（① ②）排在它前面，符合接口的要求。这一轮的第一步（最后一条是主人的话）不打：一问一答的轮次不多付写缓存的钱。
func markToolLoopForCache(messages []anthropic.MessageParam, breakpoint anthropic.CacheControlEphemeralParam) {
	if len(messages) == 0 {
		return
	}
	last := messages[len(messages)-1].OfUser
	if last == nil || len(last.Content) == 0 || last.Content[0].OfToolResult == nil {
		return
	}
	if cache := last.Content[len(last.Content)-1].GetCacheControl(); cache != nil {
		*cache = breakpoint
	}
}

// answeredToolCalls 找出每条助手消息里「后面紧跟着结果」的工具调用：answered[助手消息下标][调用 ID]。
// 结果必须紧跟在调用之后（中间只能是别的工具结果）。
func answeredToolCalls(messages []brain.ChatMessage) map[int]map[string]bool {
	answered := map[int]map[string]bool{}
	for index, msg := range messages {
		if msg.Role != brain.RoleAssistant || len(msg.ToolCalls) == 0 {
			continue
		}
		called := map[string]bool{}
		for _, call := range msg.ToolCalls {
			called[call.ID] = true
		}
		set := map[string]bool{}
		for next := index + 1; next < len(messages) && messages[next].Role == brain.RoleTool; next++ {
			if called[messages[next].ToolCallID] {
				set[messages[next].ToolCallID] = true
			}
		}
		answered[index] = set
	}
	return answered
}

// pairedResult 判断 messages[index]（工具结果）是否紧跟在发起它的那条助手消息之后。
func pairedResult(messages []brain.ChatMessage, index int) bool {
	id := messages[index].ToolCallID
	for previous := index - 1; previous >= 0; previous-- {
		switch messages[previous].Role {
		case brain.RoleTool:
			continue
		case brain.RoleAssistant:
			for _, call := range messages[previous].ToolCalls {
				if call.ID == id {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}

// toolsSeenIn 列出历史里出现过的工具（只有名字）：这一轮不许调用工具、但历史里有工具往来时补上定义用。
func toolsSeenIn(messages []brain.ChatMessage) []brain.ToolSpec {
	seen := map[string]bool{}
	var specs []brain.ToolSpec
	for _, msg := range messages {
		for _, call := range msg.ToolCalls {
			if !seen[call.Name] {
				seen[call.Name] = true
				specs = append(specs, brain.ToolSpec{Name: call.Name})
			}
		}
	}
	return specs
}

// toAnthropicTools 转换工具定义。参数定义（JSON Schema）整段编成键按固定顺序排的 JSON 再交给 SDK：工具定义排在提示词缓存的
// 最前面，同样的工具每次请求的字节都要一样 —— SDK 自己写多余的键（$schema 之类）时按 map 的随机顺序。
func toAnthropicTools(tools []brain.ToolSpec) ([]anthropic.ToolUnionParam, error) {
	converted := make([]anthropic.ToolUnionParam, 0, len(tools))
	for _, tool := range tools {
		schema := map[string]any{}
		if len(tool.Parameters) > 0 {
			if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
				return nil, fmt.Errorf("工具 %s 的参数定义不是合法 JSON: %w", tool.Name, err)
			}
		}
		if schema == nil { // 参数定义是 null
			schema = map[string]any{}
		}
		schema["type"] = "object"
		if schema["properties"] == nil { // 没有参数的工具（以及按历史补上的工具）也要有
			schema["properties"] = map[string]any{}
		}
		if schema["required"] == nil {
			delete(schema, "required")
		}
		encoded, err := json.Marshal(schema) // map 的键按字典序写出
		if err != nil {
			return nil, fmt.Errorf("工具 %s 的参数定义: %w", tool.Name, err)
		}
		wire := anthropic.ToolParam{Name: tool.Name, InputSchema: param.Override[anthropic.ToolInputSchemaParam](json.RawMessage(encoded))}
		if tool.Description != "" {
			wire.Description = anthropic.String(tool.Description)
		}
		converted = append(converted, anthropic.ToolUnionParam{OfTool: &wire})
	}
	return converted, nil
}

// ——— 响应转换 ———

// toolCallsOf 取出回答里的工具调用（参数解析成对象）。
func toolCallsOf(content []anthropic.ContentBlockUnion) ([]brain.ToolCall, error) {
	var calls []brain.ToolCall
	for _, block := range content {
		use, ok := block.AsAny().(anthropic.ToolUseBlock)
		if !ok {
			continue
		}
		arguments := map[string]any{}
		if text := strings.TrimSpace(string(use.Input)); text != "" && text != "null" {
			var err error
			if arguments, err = decodeArguments(use.Input); err != nil {
				return nil, fmt.Errorf("工具 %s 的参数不是合法 JSON: %w", use.Name, err)
			}
		}
		calls = append(calls, brain.ToolCall{ID: use.ID, Name: use.Name, Arguments: arguments})
	}
	return calls, nil
}

// usageOf 换算用量：PromptTokens 是输入的总数（没命中缓存的 + 缓存读 + 缓存写），三者价格不同，分开记。
// partialUsage 是请求没正常结束时知道的用量：Claude 在流的开头（message_start）就报了输入（含缓存读写），
// 输出数要到结尾（message_delta）才给，所以输出不知道。连开头都没收到时什么都不知道。
func partialUsage(message anthropic.Message) *brain.ReplyUsage {
	if message.ID == "" {
		return &brain.ReplyUsage{Incomplete: true, TokensUnknown: true}
	}
	usage := usageOf(message.Usage)
	usage.OutputTokens, usage.Incomplete = 0, true
	usage.WebSearches = searchesStarted(message.Content) // 搜了几次要到结尾才报：开始了的都算上，宁可多记
	return usage
}

func usageOf(usage anthropic.Usage) *brain.ReplyUsage {
	read, write := int(usage.CacheReadInputTokens), int(usage.CacheCreationInputTokens)
	return &brain.ReplyUsage{PromptTokens: int(usage.InputTokens) + read + write, OutputTokens: int(usage.OutputTokens),
		CacheReadTokens: read, CacheWriteTokens: write, CacheWriteLongTokens: min(int(usage.CacheCreation.Ephemeral1hInputTokens), write),
		WebSearches: int(usage.ServerToolUse.WebSearchRequests)}
}
