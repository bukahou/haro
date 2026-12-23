package main

import (
	"context"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/spending"
)

// hardTierView 是 App 的接口看到的难题那一档：给不给用（spending.HardTier），加上换过去之前估第一句大约多少钱。
type hardTierView struct {
	*spending.HardTier
	guard         *spending.Guard
	pricing       spending.Pricing
	model         string
	conversations *brain.ConversationBook
	baseTokens    int // 每次请求都带的：系统提示词和工具定义
}

func newHardTierView(deps services, model string, components brain.Components) hardTierView {
	base := brain.EstimateTokens(components.TextFront.Instructions)
	if components.Tools != nil {
		for _, spec := range components.Tools.Specs() {
			base += brain.EstimateTokens(spec.Name) + brain.EstimateTokens(spec.Description) + brain.EstimateTokens(string(spec.Parameters))
		}
	}
	return hardTierView{HardTier: deps.hard, guard: deps.guard, pricing: deps.pricing, model: model, conversations: components.Conversations,
		baseTokens: base}
}

// SwitchCost 实现 appserver.HardTier。
func (v hardTierView) SwitchCost(_ context.Context, person, thread string) (money.Amount, error) {
	tokens := v.baseTokens
	if thread != "" {
		carried, err := v.conversations.EstimatedContext(person, thread)
		if err != nil {
			return money.Amount{}, err
		}
		tokens += carried
	}
	return v.guard.FirstAnswerCost(v.pricing, v.model, tokens)
}
