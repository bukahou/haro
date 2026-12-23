package spending

import (
	"context"
	"iter"
	"log/slog"
	"sync/atomic"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// HardTier 守着难题那一档（brain.TierHard）：只有管理员能用、每月另有上限、启动时核对没过就关掉。实现 brain.TierGate（开始答之前问一次）；
// Model 套在模型外面，每次请求前再核对一次 —— 真正花钱的地方自己守门，不管是谁、从哪条路调用的。
type HardTier struct {
	guard  *Guard
	closed atomic.Bool
}

var _ brain.TierGate = (*HardTier)(nil)

// NewHardTier 创建难题那一档的门；open 为 false = 没配这一档。
func NewHardTier(guard *Guard, open bool) *HardTier {
	tier := &HardTier{guard: guard}
	tier.closed.Store(!open)
	return tier
}

// Close 关掉这一档（模型不收现在的设置、没有价）：之后都不给用，直到重启。别的档不受影响。
func (h *HardTier) Close() { h.closed.Store(true) }

// Open 判断这一档开没开着。
func (h *HardTier) Open() bool { return !h.closed.Load() }

// AllowHard 实现 brain.TierGate。
func (h *HardTier) AllowHard(ctx context.Context, person string) error {
	return h.allow(brain.WithBillingPerson(ctx, person))
}

// allow 按 ctx 里标的人判断：是不是管理员、开没开着、每月总上限、难题这个月的上限。
func (h *HardTier) allow(ctx context.Context) error {
	if err := h.AllowedToChoose(brain.BillingPersonFrom(ctx)); err != nil {
		return err
	}
	if err := h.guard.allowMonthly(ctx); err != nil { // 先看总的：总的到了日常也停，不能叫主人换回日常
		return err
	}
	return h.guard.allowHardMonthly(ctx)
}

// AllowedToChoose 只看是不是管理员、开没开着，不看花了多少（给对话选哪一档时用）。
func (h *HardTier) AllowedToChoose(person string) error {
	switch {
	case person == brain.VisitorPerson, person == brain.SharedPerson, h.guard.accountOfPerson(person) != "":
		return &brain.TierError{Block: brain.TierAdminOnly}
	case h.closed.Load():
		return &brain.TierError{Block: brain.TierClosed}
	}
	return nil
}

// Model 给 paid 套上这道门：不给用时不调用，交出为什么（⛔ 不换别的模型）；给用时花的钱都算难题那一档。
func (h *HardTier) Model(paid brain.ChatModel, logger *slog.Logger) brain.ChatModel {
	return &hardTierModel{paid: paid, tier: h, logger: logger}
}

type hardTierModel struct {
	paid   brain.ChatModel
	tier   *HardTier
	logger *slog.Logger
}

func (m *hardTierModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	ctx = brain.WithTier(ctx, brain.TierHard)
	if err := m.tier.allow(ctx); err != nil {
		m.logger.Warn("💴 难题这一档不放行", "why", err)
		return func(yield func(brain.ReplyDelta, error) bool) { yield(brain.ReplyDelta{}, err) }
	}
	return m.paid.StreamReply(ctx, request)
}

// allowHardMonthly 看难题这个月的花费到没到它自己的上限（口头提高的月上限不算进来）。
func (g *Guard) allowHardMonthly(ctx context.Context) error {
	if g.limits.HardMonthly.Micros <= 0 {
		return nil
	}
	totals, err := g.hardMonth(ctx)
	if err != nil {
		return err
	}
	spent, err := g.inDefault(totals.Counted())
	if err != nil {
		return err
	}
	if spent.Micros >= g.limits.HardMonthly.Micros {
		return &brain.TierError{Block: brain.TierBudgetReached, Values: map[string]string{"spent": spent.Rounded(),
			"limit": g.limits.HardMonthly.Rounded(), brain.PhraseCurrency: g.limits.Currency}}
	}
	return nil
}

// typicalAnswerTokens 是估一句回答要花多少钱时按输出多少 token 算（思考也在里面）。定值：试过的几句在 400–2,500 之间
const typicalAnswerTokens = 2000

// FirstAnswerCost 估换到 model 以后第一句大约多少钱（默认货币）：contextTokens 个 token 的上下文整个重新读一遍、写进缓存，加上一份平常长短的回答。
func (g *Guard) FirstAnswerCost(pricing Pricing, model string, contextTokens int) (money.Amount, error) {
	cost := pricing.LLMCost(model, brain.ReplyUsage{PromptTokens: contextTokens, CacheWriteTokens: contextTokens,
		CacheWriteLongTokens: contextTokens, OutputTokens: typicalAnswerTokens})
	return g.InDefaultCurrency(cost)
}

// InDefaultCurrency 把一笔钱换成默认货币（给人看的估计用）。
func (g *Guard) InDefaultCurrency(amount money.Amount) (money.Amount, error) {
	return g.inDefault(money.Sum{amount.Currency: amount.Micros})
}
