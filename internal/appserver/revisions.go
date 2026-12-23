package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/money"
)

// 换最后一轮的回答：重新回答、接着写的路由（回答是流，手写挂载，不经生成的代码）。
const (
	regeneratePattern = "POST " + PathPrefix + "conversations/{conversationId}/turns/{seq}/regenerate"
	continuePattern   = "POST " + PathPrefix + "conversations/{conversationId}/turns/{seq}/continue"
)

// reviseTurn 是「重新回答」「接着写」：核对能不能换，能就把新的回答以 Server-Sent Events 写回去。重新回答的请求体可以不带；写了 tier 的换那一档答，接着写总是照这一轮原来的。
func (s *Server) reviseTurn(kind brain.RevisionKind) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account, ok := s.bearerAccount(w, r)
		if !ok {
			return
		}
		if s.opts.Chat == nil {
			s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
			return
		}
		seq, err := strconv.Atoi(r.PathValue("seq"))
		if err != nil || seq < 1 {
			s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
			return
		}
		var options appapi.RegenerateTurn
		if err := json.NewDecoder(r.Body).Decode(&options); err != nil && !errors.Is(err, io.EOF) && kind == brain.Regenerate {
			s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "JSON"})
			return
		}
		tier, known := tierOf(options.Tier)
		if !known {
			_ = s.unknownTier(r.Context()).write(w)
			return
		}
		thread, language := threadOf(r.PathValue("conversationId")), s.languageOf(r.Context())
		turn, err := s.opts.Chat.Revise(r.Context(), speakerOf(account), thread, brain.RevisionRequest{Kind: kind, Seq: seq}, tier, language)
		var blocked *brain.RevisionError
		switch {
		case errors.As(err, &blocked):
			_ = s.conflict(r.Context(), s.revisionReason(language, blocked.Block)).write(w)
			return
		case errors.Is(err, chat.ErrBusy):
			_ = s.conflict(r.Context(), s.revisionReason(language, brain.BlockAnswering)).write(w)
			return
		case errors.Is(err, chat.ErrNotFound):
			s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
			return
		case err != nil:
			if reply := s.tierProblem(r.Context(), err); reply != nil {
				_ = reply.write(w)
				return
			}
			s.logger.Error("换一轮的回答出错", "kind", kind, "err", err)
			s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
			return
		}
		s.streamTurn(w, r, turn, eventWriter{server: s, person: account.OwnerPerson, thread: thread, blocks: streamBlocks(r)})
	})
}

// revisionReason 是不能换的原因，给人看的一句。
func (s *Server) revisionReason(language string, block brain.RevisionBlock) string {
	return s.texts.say(language, "turn.revision."+string(block), map[string]string{"limit": strconv.Itoa(brain.MaxContinuations)})
}

// revisionFailure 是换回答没成时给人看的一句：为什么、现在存着的是哪份。
func (s *Server) revisionFailure(language string, outcome brain.RevisionOutcome) string {
	switch {
	case outcome.Block != "":
		return s.revisionReason(language, outcome.Block)
	case outcome.Said != "" && !outcome.Changed:
		return outcome.Said + " " + s.texts.say(language, "turn.revision.kept", nil)
	case outcome.Said != "":
		return outcome.Said
	case outcome.Changed:
		return s.texts.say(language, "turn.revision.partial", nil)
	}
	return s.texts.say(language, "turn.revision.failed", nil)
}

// offerRevisions 给这条对话的最后一轮写上「重新回答」「接着写」能不能点；家里说的、没有断开的不显示。
func (s *Server) offerRevisions(ctx context.Context, person, thread string, recorded conversationstore.RecordedTurn, turn *appapi.Turn) {
	regenerate, continueWriting := s.opts.Chat.RevisionBlocks(person, thread, recorded)
	action := func(block brain.RevisionBlock) *appapi.AnswerAction {
		switch block {
		case "":
			return &appapi.AnswerAction{Available: true}
		case brain.BlockSpoken, brain.BlockNotCutOff:
			return nil
		}
		return &appapi.AnswerAction{Reason: optional(s.revisionReason(s.languageOf(ctx), block))}
	}
	turn.Regenerate, turn.ContinueWriting = action(regenerate), action(continueWriting)
}

// ListTurnVersions 实现 appapi.StrictServerInterface。
func (s *Server) ListTurnVersions(ctx context.Context, request appapi.ListTurnVersionsRequestObject) (appapi.ListTurnVersionsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	thread := threadOf(request.ConversationId)
	versions, err := s.opts.Chat.Versions(ctx, account.OwnerPerson, thread, request.Seq)
	switch {
	case errors.Is(err, chat.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "读换掉的回答", err), nil
	}
	writer := s.turnWriter(ctx, account, request.Params.Blocks)
	page := appapi.TurnVersions{Versions: []appapi.TurnVersion{}, KeptMax: brain.MaxAnswerVersions}
	for _, version := range versions {
		item := appapi.TurnVersion{Version: version.Version, Reply: writer.replyBlocks(ctx, thread, brain.ViaApp, version.Messages),
			CostLabel: s.costLabel(ctx, account, version.Cost)}
		item.Ending, item.EndingNote = writer.ending(version.Ending)
		item.Tier, item.TierLabel = s.tierLabels(s.languageOf(ctx), version.Tier)
		if !version.At.IsZero() {
			at := version.At
			item.At = &at
		}
		page.Versions = append(page.Versions, item)
	}
	return appapi.ListTurnVersions200JSONResponse(page), nil
}

// costLabel 是一份回答花了多少，写好的（换成账号的货币，换不了照原币种）；不知道时为 nil。
func (s *Server) costLabel(ctx context.Context, account accounts.Account, cost *money.Amount) *string {
	if cost == nil {
		return nil
	}
	amount := *cost
	if s.opts.Rates != nil {
		if total, err := s.opts.Rates.Convert(money.Sum{cost.Currency: cost.Micros}, s.currencyOf(account)); err == nil {
			amount = total.Amount
		}
	}
	return optional(s.texts.say(s.languageOf(ctx), "turn.cost", map[string]string{"amount": smallAmount(amount), "currency": amount.Currency}))
}

// smallAmount 是很小的金额的写法：不到 1 的留两位有效数字（按币种的最小单位四舍五入常常成了 0），别的照平常。
func smallAmount(amount money.Amount) string {
	if value := amount.Value(); value > 0 && value < 1 {
		rounded, err := strconv.ParseFloat(strconv.FormatFloat(value, 'g', 2, 64), 64)
		if err == nil {
			return strconv.FormatFloat(rounded, 'f', -1, 64)
		}
	}
	return amount.Rounded()
}
