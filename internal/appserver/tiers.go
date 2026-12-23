package appserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/money"
)

// 用哪一档回答（日常、难题；契约 0.31.0）：能选哪几档、换过去大约多少钱、改一条对话用的、不给用时的回答。
// 给不给用由花钱的那一层定（brain.TierGate），这里只把结果写成给 App 的样子。

// blockThinking 是流的 blocks 里表示「认得正在想」的值。
const blockThinking = "thinking"

// HardTier 是难题那一档（cmd/haro-server 组装）。
type HardTier interface {
	brain.TierGate
	// SwitchCost 估这个人的这条对话（thread；空 = 还没建的）换到难题以后第一句大约多少钱
	SwitchCost(ctx context.Context, person, thread string) (money.Amount, error)
}

// ListAnswerTiers 实现 appapi.StrictServerInterface。
func (s *Server) ListAnswerTiers(ctx context.Context, request appapi.ListAnswerTiersRequestObject) (appapi.ListAnswerTiersResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	thread, current, changeable := "", brain.TierDaily, true
	if id := request.Params.ConversationId; id != nil {
		found, err := s.opts.Chat.Thread(ctx, account.OwnerPerson, threadOf(*id))
		switch {
		case errors.Is(err, chat.ErrNotFound):
			return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
		case err != nil:
			return s.internalError(ctx, "读对话", err), nil
		}
		thread, changeable = found.ID, found.ID != brain.VoiceThread
		if changeable {
			current = found.Tier
		}
	}
	list := appapi.AnswerTierList{Current: string(current), CanChange: &changeable, Choices: []appapi.AnswerTierChoice{s.tierChoice(ctx, brain.TierDaily)}}
	if account.Role == accounts.RoleAdmin && s.opts.Hard != nil {
		hard := s.tierChoice(ctx, brain.TierHard)
		if err := s.opts.Hard.AllowHard(ctx, account.OwnerPerson); err != nil {
			hard.Available, hard.Reason = false, optional(brain.HardFailureOf(err, s.opts.Phrases, s.languageOf(ctx), 0).Said)
		}
		if hard.Available && current != brain.TierHard {
			hard.SwitchNote = s.switchNote(ctx, account.OwnerPerson, thread)
		}
		list.Choices = append(list.Choices, hard)
	}
	return appapi.ListAnswerTiers200JSONResponse(list), nil
}

func (s *Server) tierChoice(ctx context.Context, tier brain.AnswerTier) appapi.AnswerTierChoice {
	language := s.languageOf(ctx)
	return appapi.AnswerTierChoice{Tier: string(tier), Label: s.tierName(language, tier),
		Description: s.texts.say(language, "tier."+string(tier)+".note", nil), Available: true}
}

// tierName 是一档的名字（日常、难题）。
func (s *Server) tierName(language string, tier brain.AnswerTier) string {
	return s.texts.say(language, "tier."+string(tier), nil)
}

// switchNote 是换到难题之前给主人看的一句：第一句大约多少钱；算不出来（汇率、对话读不出）只记日志、不给。
func (s *Server) switchNote(ctx context.Context, person, thread string) *string {
	cost, err := s.opts.Hard.SwitchCost(ctx, person, thread)
	if err != nil {
		s.logger.Warn("估不出换到难题大约多少钱：不给", "err", err)
		return nil
	}
	return optional(s.opts.Phrases.Say(s.languageOf(ctx), brain.PhraseHardSwitchCost,
		map[string]string{"cost": cost.Rounded(), brain.PhraseCurrency: cost.Currency}))
}

// tierOf 读客户端写的一档；没写是空的。不认得的 ok 为 false（回 400，⛔ 不当成日常）。
func tierOf(value *string) (tier brain.AnswerTier, ok bool) {
	if value == nil || *value == "" {
		return "", true
	}
	tier = brain.AnswerTier(*value)
	return tier, tier.Known()
}

// unknownTier 是写了不认得的一档的 400。
func (s *Server) unknownTier(ctx context.Context) problemReply {
	return s.invalid(ctx, fieldIssue{pointer: []string{"tier"}, rule: "invalid"})
}

// tierLabels 是一份回答是哪一档答的：值（不知道的是 nil）和要标在旁边的字（只有难题要标）。
func (s *Server) tierLabels(language string, tier brain.AnswerTier) (value, label *string) {
	if tier == brain.TierHard {
		label = optional(s.tierName(language, tier))
	}
	return optional(string(tier)), label
}

// tierProblem 是难题那一档不给用时的回答（还没开始答）；err 不是这一类的返回 nil。
func (s *Server) tierProblem(ctx context.Context, err error) *problemReply {
	var blocked *brain.TierError
	var spoken brain.SpokenError // 每月总上限、账本用不了
	if !errors.As(err, &blocked) && !errors.As(err, &spoken) {
		return nil
	}
	status, code := http.StatusConflict, appapi.ErrorCodeHardUnavailable
	failure := brain.HardFailureOf(err, s.opts.Phrases, s.languageOf(ctx), 0)
	switch {
	case blocked != nil && blocked.Block == brain.TierAdminOnly:
		status, code = http.StatusForbidden, appapi.ErrorCodeForbidden
	case failure.Code == brain.FailureHardBudget:
		code = appapi.ErrorCodeHardBudgetReached
	case failure.Code == brain.FailureMonthlyBudget:
		code = appapi.ErrorCodeMonthlyBudgetReached
	}
	reply := s.fail(ctx, status, code, nil)
	reply.problem.Detail = &failure.Said
	return &reply
}

// UpdateConversation 实现 appapi.StrictServerInterface：现在只能改用哪一档。
func (s *Server) UpdateConversation(ctx context.Context, request appapi.UpdateConversationRequestObject) (appapi.UpdateConversationResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	tier, ok := tierOf(request.Body.Tier)
	if !ok {
		return s.unknownTier(ctx), nil
	}
	thread := threadOf(request.ConversationId)
	var updated appapi.Conversation
	found, err := s.opts.Chat.Thread(ctx, account.OwnerPerson, thread)
	if err == nil && tier != "" {
		found, err = s.opts.Chat.SetTier(ctx, account.OwnerPerson, thread, tier)
	}
	switch {
	case errors.Is(err, chat.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.Is(err, chat.ErrVoiceThread), err == nil && thread == brain.VoiceThread:
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "tier.voice_fixed", nil)), nil
	case err != nil:
		if reply := s.tierProblem(ctx, err); reply != nil {
			return *reply, nil
		}
		return s.internalError(ctx, "改对话", err), nil
	}
	updated = conversationOf(found)
	return appapi.UpdateConversation200JSONResponse(updated), nil
}
