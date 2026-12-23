package brain

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// 答不成的时候怎么告诉主人（不能一声不出）：
//   - 模型出错、合成是好的：念一句固定的话，说清是哪种情况（Phrases，每种语言一份）。念出来了这一轮就算正常结束，终端不用再响；
//   - 合成坏了：念不出话，以「合成出错」结束，由终端用本机的提示音告诉主人；知道合成现在用不了时不去问模型（synthesisUnavailable）；
//   - 打字：照失败交给 App，原因带在错误码和说明里（屏幕上看得到，不用另说一句）。能说给主人听的错误（额度用完……）两边都说。
//
// 主人自己打断、取消的不算出错，不走这里（finishAnswer 先判断）。

// errSynthesisFailed 标出这一轮是语音合成出的错（和模型出的错分开）。
var errSynthesisFailed = errors.New("语音合成出错")

// synthesisUnavailable 是现在念不出话的原因（合成刚才不回答、还没到再试的时候）；念得出来、这台终端不用念（没有音箱、打字）时为 nil。
func (s *Session) synthesisUnavailable() error {
	s.mu.Lock()
	noSpeaker := s.noSpeaker
	s.mu.Unlock()
	synthesizer, ok := s.parts.Synthesizer.(SynthesisAvailable)
	if noSpeaker || !ok {
		return nil
	}
	return synthesizer.Unavailable()
}

// modelFailed 收尾一次模型出了错的回答。nothingSaid = 模型这一轮一个字都没说。
func (s *Session) modelFailed(ctx context.Context, record *turnRecord, nothingSaid bool, err error) realtimeproto.ResponseDone {
	s.logger.Warn("模型没答成", "nothing_said", nothingSaid, "tools_done", record.executedTools(), "err", LogModelError(ctx, err))
	if record.tier == TierHard {
		return s.hardFailed(ctx, record, err)
	}
	var spoken SpokenError
	speakable := errors.As(err, &spoken)
	if nothingSaid && record.executedTools() == 0 {
		switch {
		case errors.Is(err, ErrThinkingTimeout): // 也算 ErrModelUnavailable，先看它：服务通着，不说连不上
			return s.answerFixed(ctx, record, s.opts.Phrases.Say(s.currentLanguage(), PhraseThinkingTimeout, nil))
		case errors.Is(err, ErrModelUnavailable):
			// 最低能力：连不上就不调用任何模型，念一句固定的话：连不上 + 现在的时间（报时是顺带给的，不用判断主人问的是什么）
			return s.answerFixed(ctx, record, s.opts.Phrases.Say(s.currentLanguage(), PhraseModelUnavailable,
				map[string]string{"time": time.Now().Format("15:04")}))
		case errors.Is(err, ErrMonthlyCapReached) && s.canRaiseMonthlyCap(): // 上限到了：不回答，但主人可以口头临时提高
			return s.answerOverBudget(ctx, record, err)
		case speakable:
			key, values := spoken.Phrase()
			return s.answerFixed(ctx, record, s.opts.Phrases.Say(s.currentLanguage(), key, values))
		}
	}
	if s.parts.TextOnly && !speakable {
		s.closeTurn(record, turnFailed)
		return s.failed(failureReason(err), "生成回答", err)
	}
	key, values := failurePhrase(err, record.executedTools() > 0)
	done, ending := s.speakFixedReply(ctx, record.finalRound(), s.opts.Phrases.Say(s.currentLanguage(), key, values)), turnFailed
	if done.Status == realtimeproto.StatusCancelled {
		ending = turnInterrupted
	}
	s.closeTurn(record, ending) // 历史里记说出来的：已经说了的那一半 + 这句说明
	return done
}

// errNoAnswer 是难题那档想完了却一个字都没写（多半是输出上限都用在思考上了）。
var errNoAnswer = errors.New("模型没有写出回答")

// hardFailed 收尾难题那档没答成的一轮：照失败记（已经写出来的留着），把原因交给 App。⛔ 不念固定的话当成回答，也不换前台的模型答。
func (s *Session) hardFailed(ctx context.Context, record *turnRecord, err error) realtimeproto.ResponseDone {
	s.closeTurn(record, turnFailed)
	if s.parts.Activity != nil {
		failure := HardFailureOf(err, s.opts.Phrases, s.currentLanguage(), s.opts.HardThinkingLimit)
		if len(record.changed) > 0 { // 记过日程、账目以后才没答成：照原话再发一遍会办两次
			failure.Said = s.opts.Phrases.Say(s.currentLanguage(), PhraseHardDoneBefore, nil) + " " + failure.Said
		}
		s.parts.Activity.AnswerFailed(failure)
	}
	return s.failed(failureReason(err), "生成回答（难题）", err)
}

// HardFailureOf 是难题那档没答成（或者还没答就不给用，见 TierGate）的原因：错误码和给人看的一句。thinkingLimit 是最多想多久。
func HardFailureOf(err error, phrases Phrases, language string, thinkingLimit time.Duration) AnswerFailure {
	say := func(key string, values map[string]string) string { return phrases.Say(language, key, values) }
	var blocked *TierError
	var spoken SpokenError
	switch {
	case errors.As(err, &blocked):
		key, values := blocked.Phrase()
		if blocked.Block == TierBudgetReached {
			return AnswerFailure{Code: FailureHardBudget, Said: say(key, values)}
		}
		return AnswerFailure{Code: FailureHardUnavailable, Said: say(key, values)}
	case errors.Is(err, ErrThinkingTimeout):
		return AnswerFailure{Code: FailureThinkingTimeout, Said: say(PhraseHardThinkingTimeout,
			map[string]string{"minutes": strconv.Itoa(max(int(thinkingLimit.Round(time.Minute).Minutes()), 1))})}
	case errors.As(err, &spoken): // 每月总上限、账本用不了、模型拒绝回答
		key, values := spoken.Phrase()
		code := FailureGeneration
		if errors.Is(err, ErrMonthlyCapReached) {
			code = FailureMonthlyBudget
			if key == PhraseOverMonthlyBudgetRaisable { // 在这里说「提高上限」也会被拦下
				key = PhraseOverMonthlyInHard
			}
		}
		return AnswerFailure{Code: code, Said: say(key, values)}
	case errors.Is(err, ErrModelUnavailable):
		return AnswerFailure{Code: FailureHardUnavailable, Said: say(PhraseHardUnavailable, nil)}
	case refusedByService(err):
		return AnswerFailure{Code: FailureGeneration, Said: say(PhraseModelRefused, nil)}
	case errors.Is(err, errNoAnswer):
		return AnswerFailure{Code: FailureGeneration, Said: say(PhraseHardNoAnswer, nil)}
	}
	return AnswerFailure{Code: FailureGeneration, Said: say(PhraseAnswerFailed, nil)}
}

// failureReason 是模型出错的一轮的原因码。
func failureReason(err error) realtimeproto.ResponseReason {
	if refusedByService(err) {
		return realtimeproto.ReasonModelRefused
	}
	return realtimeproto.ReasonGenerationFailed
}

// failurePhrase 选答到一半（或做完了工具）模型出错时念哪一句。连不上在这里不单独说：已经说过话、做过事，
// 要紧的是做没做、答没答完；主人再问时照「连不上」说。
func failurePhrase(err error, toolsDone bool) (key string, values map[string]string) {
	var spoken SpokenError
	switch {
	case errors.As(err, &spoken):
		return spoken.Phrase()
	case refusedByService(err):
		return PhraseModelRefused, nil
	case toolsDone:
		return PhraseNoAnswerDone, nil
	}
	return PhraseAnswerFailed, nil
}
