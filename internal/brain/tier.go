package brain

import (
	"context"
	"slices"
)

// 回答用哪一档模型（App 里打字的对话）：每条对话记着自己用哪一档，单独一句能临时换；家里说的永远是平常那档。
// 难题那档出错就是出错：不换平常的模型悄悄答（见 hardFailure），给不给用由执行的一方守门（TierGate，记账那层再守一次）。

// AnswerTier 是回答用哪一档。记进每一轮、账本、对话；接口照这几个值给 App。
type AnswerTier string

const (
	TierDaily AnswerTier = "daily" // 平常的
	TierHard  AnswerTier = "hard"  // 难题：更强、更贵的模型，只有管理员能用，每月另有上限
)

// AnswerTiers 是全部（顺序和契约一样）。
var AnswerTiers = []AnswerTier{TierDaily, TierHard}

// Known 判断是不是认得的一档。
func (t AnswerTier) Known() bool { return slices.Contains(AnswerTiers, t) }

type tierKey struct{}

// WithTier 标明 ctx 里花的钱算哪一档（记账的那一层照它记）。整件事都算难题的（难题的一轮、仔细的调查），从头标上。
func WithTier(ctx context.Context, tier AnswerTier) context.Context {
	return context.WithValue(ctx, tierKey{}, tier)
}

// TierFrom 取出 ctx 里花的钱算哪一档；没标的算平常的。
func TierFrom(ctx context.Context) AnswerTier {
	if tier, ok := ctx.Value(tierKey{}).(AnswerTier); ok && tier != "" {
		return tier
	}
	return TierDaily
}

// TierBlock 是为什么这一档不给用。
type TierBlock string

const (
	TierAdminOnly     TierBlock = "admin_only"     // 不是管理员
	TierClosed        TierBlock = "closed"         // 没配，或者启动时核对没过（模型不收现在的设置、没有价）
	TierBudgetReached TierBlock = "budget_reached" // 难题这个月的花费到上限了
)

// TierError 是这一档不给用（errors.As 判断）；Phrase 是给人看的说明。
type TierError struct {
	Block  TierBlock
	Values map[string]string // 填进说明里的数
}

func (e *TierError) Error() string { return "难题这一档不给用：" + string(e.Block) }

// Phrase 实现 SpokenError。
func (e *TierError) Phrase() (key string, values map[string]string) {
	switch e.Block {
	case TierAdminOnly:
		return PhraseHardAdminOnly, nil
	case TierBudgetReached:
		return PhraseOverHardMonthly, e.Values
	}
	return PhraseHardClosed, nil
}

// TierGate 判断这个人现在能不能用难题那档：不能时返回 *TierError，或者每月总上限到了、账本用不了的错误（都是 SpokenError）。
type TierGate interface {
	AllowHard(ctx context.Context, person string) error
}

// FailureCode 是一轮没答成的原因，给 App 判断用（契约 ChatEvent.code）。
type FailureCode string

const (
	FailureGeneration      FailureCode = "generation_failed"      // 模型出错
	FailureHardBudget      FailureCode = "hard_budget_reached"    // 难题这个月的花费到上限了
	FailureMonthlyBudget   FailureCode = "monthly_budget_reached" // 这个月的总花费到上限了
	FailureHardUnavailable FailureCode = "hard_unavailable"       // 难题这一档现在用不了：关着、连不上
	FailureThinkingTimeout FailureCode = "thinking_timeout"       // 想得太久，停下了
)

// FailureCodes 是全部（契约里每一个都要有）。
var FailureCodes = []FailureCode{FailureGeneration, FailureHardBudget, FailureMonthlyBudget, FailureHardUnavailable, FailureThinkingTimeout}

// AnswerFailure 是难题的一轮没答成：原因和给人看的一句。
type AnswerFailure struct {
	Code FailureCode
	Said string
}
