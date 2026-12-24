package brain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// 换一轮的回答（App 里打字的对话）：
//   - 重新回答：用当时那句话、当时之前的历史，按现在的时间和情况从头再答一次；换掉的那份存成旧版本；
//   - 接着写：到输出上限停下的那一轮，从断开的地方接着写，接在同一轮后面（不调用工具）。
//
// 只动最后一轮。新的写成之前，原来的一个字都不动（历史、完整的记录、旧版本都是）；写成时在一个事务里一起换
// （ConversationStore.ReviseTurn），写库失败就当没换。没答成、被停下的：
//   - 重新回答：留着原来的。只有新的那次已经改了东西（记了日程……）时才换上它：做过的事要留在历史里，原来的在旧版本里；
//   - 接着写：写出来的接上去，还算没写完（能再接）；一个字都没写出来就和原来一样。
//
// 重新回答已经改了东西、却换不上（写库失败、家里又说过话了）：当成单独的一轮接在历史后面，不请主人再点。

// RevisionKind 是怎么换。
type RevisionKind string

const (
	Regenerate     RevisionKind = "regenerate"      // 重新回答
	ContinueAnswer RevisionKind = "continue_answer" // 接着写
)

const (
	// MaxAnswerVersions 是一轮最多留几份换掉的回答，多了去掉最旧的。定值：平常重新回答一两次
	MaxAnswerVersions = 10
	// MaxContinuations 是一轮最多接着写几次。定值：一次输出上限几千 token，接五次已经是上万字，再长的该换个问法
	MaxContinuations = 5
)

// RevisionRequest 是主人点了「重新回答」「接着写」：换哪一轮。
type RevisionRequest struct {
	Kind RevisionKind
	Seq  int
}

// RevisionBlock 是为什么不能换（给人看的说明由接口那层按语言写）；空 = 能。
type RevisionBlock string

const (
	BlockNotLast     RevisionBlock = "not_last"     // 不是最后一轮了
	BlockSpoken      RevisionBlock = "spoken"       // 家里说的
	BlockAnswering   RevisionBlock = "answering"    // 正在答
	BlockActed       RevisionBlock = "acted"        // 办过事了
	BlockAwaiting    RevisionBlock = "awaiting"     // 有事在等主人确认
	BlockUnknown     RevisionBlock = "unknown"      // 以前的版本答的，不知道办没办过事、断在哪
	BlockOutOfReach  RevisionBlock = "out_of_reach" // 已经不在带给模型的历史里（压进摘要了），或者对话现在读不出来
	BlockImageGone   RevisionBlock = "image_gone"   // 那句带的图片没有了
	BlockNotCutOff   RevisionBlock = "not_cut_off"  // 接着写：不是到输出上限停下的
	BlockTooManyMore RevisionBlock = "too_many"     // 接着写：接过太多次了
	BlockNotSaved    RevisionBlock = "not_saved"    // 答好了，没存进去
	BlockActedApart  RevisionBlock = "acted_apart"  // 没换上，但已经办了事：另记成单独的一轮，不用再点
)

// RevisionBlocks 是全部（接口那层每一个都要有说明）。
var RevisionBlocks = []RevisionBlock{BlockNotLast, BlockSpoken, BlockAnswering, BlockActed, BlockAwaiting, BlockUnknown, BlockOutOfReach,
	BlockImageGone, BlockNotCutOff, BlockTooManyMore, BlockNotSaved, BlockActedApart}

// RevisionError 是这一轮不能换。
type RevisionError struct{ Block RevisionBlock }

func (e *RevisionError) Error() string { return "这一轮的回答不能换：" + string(e.Block) }

// RevisionOutcome 是换一轮的结果，给 App 用。
type RevisionOutcome struct {
	Changed bool          // 存着的这一轮变了
	Block   RevisionBlock // 答出来了、却没换上的原因
	Said    string        // 没答成时要告诉主人的话（固定的话，已经按语言选好）；空 = 按一般的出错说
}

// RevisionBlockOf 判断这条对话（thread）最后的一轮能不能这样换；awaiting 判断一次要确认的操作还等不等着主人。
// 只看这一轮自己：是不是最后一轮、现在有没有在答，由调用方看。
func RevisionBlockOf(kind RevisionKind, thread string, turn ConversationTurn, awaiting func(actionID string) bool) RevisionBlock {
	if thread == VoiceThread && turn.Via != ViaApp { // 家里说的（开始记从哪来之前的，也当成家里说的）
		return BlockSpoken
	}
	if kind == ContinueAnswer {
		switch last := len(turn.Messages) - 1; {
		case turn.Ending != EndingIncomplete:
			return BlockNotCutOff
		case last < 0 || turn.Messages[last].SystemTail == 0:
			return BlockUnknown
		case turn.Continued >= MaxContinuations:
			return BlockTooManyMore
		}
		return ""
	}
	return regenerateBlock(turn, awaiting)
}

func regenerateBlock(turn ConversationTurn, awaiting func(actionID string) bool) RevisionBlock {
	usedTools := false
	for _, message := range turn.Messages {
		if message.Role != RoleTool {
			continue
		}
		usedTools = true
		switch {
		case message.Changed, len(message.Changes) > 0, message.Card != nil && message.Card.Kind == CardResearch, isGateTool(message.ToolName):
			return BlockActed
		case message.Card != nil && message.Card.Kind == CardConfirmation && awaiting(message.Card.ActionID):
			return BlockAwaiting
		}
	}
	if usedTools && turn.Ending == "" {
		return BlockUnknown
	}
	return ""
}

// question 是主人那一句和带的图片、文件。
func (t ConversationTurn) question() (text string, pictures []Attachment, files []FileAttachment) {
	for _, message := range t.Messages {
		if message.Role == RoleUser && !message.Synthetic {
			return message.Text, message.Pictures(), message.Files
		}
	}
	return "", nil, nil
}

// lookup 是主人那一句接着什么问的（TextInput.Lookup、About）；平常的一句都是 nil。
func (t ConversationTurn) lookup() (*ToolCall, *About) {
	for _, message := range t.Messages {
		if message.Role == RoleUser && !message.Synthetic {
			return message.Lookup, message.About
		}
	}
	return nil, nil
}

// Turn 是对话里编号为 seq 的那一轮；没有时为 nil。
func (r ConversationRecord) Turn(seq int) *ConversationTurn {
	for _, turns := range [][]ConversationTurn{r.History, r.Unsummarized} {
		for i := range turns {
			if turns[i].Seq == seq {
				return &turns[i]
			}
		}
	}
	return nil
}

// revision 是会话正在换的一轮。
type revision struct {
	RevisionRequest
	previous ConversationTurn // 原来的那一轮
	settled  bool             // 有结果了（换上、或者留着原来的）
}

// awaits 判断这条对话里提出的一次操作还等不等着主人。
func (c *Conversation) awaits(actionID string) bool {
	action, ok, err := c.confirmation(actionID)
	return err != nil || ok && action.StateAt(time.Now()) == ConfirmationOpen // 读不出来当成还等着
}

// beginRevision 核对这一轮能不能换，能就占住（同时只换一次）：之后要么 replaceTurn，要么 endRevision。
func (c *Conversation) beginRevision(request RevisionRequest) (ConversationTurn, error) {
	block := func(reason RevisionBlock) (ConversationTurn, error) {
		return ConversationTurn{}, &RevisionError{Block: reason}
	}
	if c.detached {
		return block(BlockOutOfReach)
	}
	c.mu.Lock()
	last := len(c.history) - 1
	if last < 0 {
		c.mu.Unlock()
		return block(BlockOutOfReach)
	}
	turn := cloneTurns(c.history[last:])[0]
	busy := c.revising || c.answering.Load() > 0 || len(c.openTurns) > 0
	c.mu.Unlock()
	switch {
	case turn.Seq > request.Seq:
		return block(BlockNotLast)
	case turn.Seq != request.Seq:
		return block(BlockOutOfReach)
	case busy:
		return block(BlockAnswering)
	}
	if reason := RevisionBlockOf(request.Kind, c.thread, turn, c.awaits); reason != "" {
		return block(reason)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revising {
		return block(BlockAnswering)
	}
	c.revising = true
	return turn, nil
}

// endRevision 放开占住的这一轮；open 是这次回答的编号（中途存下的那份一起清掉）。
func (c *Conversation) endRevision(open int64) {
	c.mu.Lock()
	c.revising = false
	_, kept := c.openTurns[open]
	delete(c.openTurns, open)
	c.mu.Unlock()
	if kept {
		c.book.save(c)
	}
}

// replaceTurn 把最后一轮 previous 换成 next（编号、说话的时间不变），写进存储以后才换内存里的；archive = 把原来的存成旧版本。
// 占住它以后主人又在家里说了一句（不是最后一轮了）、写库失败时什么都不改，返回 *RevisionError。
func (c *Conversation) replaceTurn(open int64, previous, next ConversationTurn, archive bool) error {
	next.Seq, next.At, next.Via, next.TerminalID = previous.Seq, previous.At, previous.Via, previous.TerminalID
	next.AnsweredAt, next.Revises = time.Now(), 0
	c.saveMu.Lock() // 和别的保存排队：后取的快照后写，换好的不会被旧的盖掉
	defer c.saveMu.Unlock()
	c.mu.Lock()
	last := len(c.history) - 1
	if last < 0 || c.history[last].Seq != previous.Seq {
		c.mu.Unlock()
		return &RevisionError{Block: BlockNotLast}
	}
	if !archive { // 接着写：答的时候可能刚记下这一轮的工具结果、图不再带（见 withholdToolResults），不拿开始时的那份盖掉
		next.ResultsWithheld, next.PicturesWithheld, next.FilesWithheld = c.history[last].ResultsWithheld, c.history[last].PicturesWithheld, c.history[last].FilesWithheld
	}
	c.mu.Unlock()
	record := c.record()
	if turn := record.Turn(previous.Seq); turn != nil {
		*turn = cloneTurns([]ConversationTurn{next})[0]
	}
	record.OpenTurns = slices.DeleteFunc(record.OpenTurns, func(turn ConversationTurn) bool { return turn.Revises == previous.Seq })
	switch {
	case c.forgotten.Load(): // 正在彻底删这个人：不再写
		return &RevisionError{Block: BlockNotSaved}
	case c.book.store != nil:
		var old *ConversationTurn
		if archive {
			old = &previous
		}
		if err := c.book.store.ReviseTurn(record, previous.Seq, old); err != nil {
			c.book.logger.Error("换回答没写进对话库：留着原来的", "person", c.person, "seq", previous.Seq, "err", err)
			return &RevisionError{Block: BlockNotSaved}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.openTurns, open)
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for i := range turns {
			if turns[i].Seq == previous.Seq {
				turns[i] = next
			}
		}
	}
	return nil
}

// recoverRevision 接上中途被强制结束的一次重新回答：它已经改过东西（只有这时才存下，见 keepOpenTurn），换上它，原来的存成旧版本。
// 换不上时返回 false，由调用方当成单独的一轮接进历史。只在对话刚读出来、还没交给别人时调用。
func (c *Conversation) recoverRevision(open ConversationTurn) bool {
	if last := len(c.history) - 1; last >= 0 && c.history[last].Seq == open.Revises {
		return c.replaceTurn(noOpenTurn, c.history[last], open, true) == nil
	}
	return false
}

// 给模型看的附注。
const (
	continueInstruction = "（系统附注：你上一条回答到了输出上限，写到一半停在那里。从断开的地方接着往下写，直接写后面的内容：" +
		"不要重复已经写过的，不要说「接着写」这类话，断在一句话中间就把那句写完；该换行、该接着列表往下列的，先换行。）"
	regenerateNote = "主人点了「重新回答」：下面这句话是他在%s说的，你答过一次，他想要重新答一遍。按现在的时间和情况从头回答；不要提以前答过。"
)

// prepareRevision 核对能不能换这一轮，能就占住它。
func (s *Session) prepareRevision(person string, request RevisionRequest) (*revision, error) {
	s.useConversationOf(person)
	previous, err := s.currentConversation().beginRevision(request)
	if err != nil {
		return nil, err
	}
	return &revision{RevisionRequest: request, previous: previous}, nil
}

// revisionInput 是换一轮时交给模型的这一句：重新回答用当时那句话和现在的情况；接着写只请它往下写，不带情况说明
// （不顺带说别的事），也不许调用工具。
func (s *Session) revisionInput(record *turnRecord) (situation []ChatMessage, input ChatMessage) {
	if record.revision.Kind == ContinueAnswer {
		record.noTools = true
		return nil, ChatMessage{Role: RoleUser, Text: continueInstruction, Synthetic: true}
	}
	record.extraNotes = append(record.extraNotes, fmt.Sprintf(regenerateNote, turnTimeLabel(record.revision.previous.At)))
	return s.userTurn(record.question, record)
}

// finishRevision 收尾：按这次答成没答成换上新的，或者留着原来的，告诉 App，给出 response.done。
func (s *Session) finishRevision(ctx context.Context, record *turnRecord, answer string, usage *ReplyUsage, err error) realtimeproto.ResponseDone {
	ending, done := turnCompleted, realtimeproto.ResponseDone{Status: realtimeproto.StatusCompleted}
	outcome := RevisionOutcome{}
	switch {
	case ctx.Err() != nil:
		ending, done = turnInterrupted, realtimeproto.ResponseDone{Status: realtimeproto.StatusCancelled}
	case err != nil && record.tier == TierHard:
		s.logger.Warn("换回答：难题那档没答成", "kind", record.revision.Kind, "tools_done", record.executedTools(), "err", LogModelError(ctx, err))
		outcome.Said, ending, done = s.reviseHardFailed(err), turnFailed, s.failed(failureReason(err), "换回答（难题）", err)
	case err != nil:
		s.logger.Warn("换回答：模型没答成", "kind", record.revision.Kind, "tools_done", record.executedTools(), "err", LogModelError(ctx, err))
		var spoken SpokenError
		switch {
		case errors.As(err, &spoken): // 额度用完……：说清楚原因
			key, values := spoken.Phrase()
			outcome.Said = s.opts.Phrases.Say(s.currentLanguage(), key, values)
		case errors.Is(err, ErrThinkingTimeout):
			outcome.Said = s.opts.Phrases.Say(s.currentLanguage(), PhraseThinkingTimeout, nil)
		case errors.Is(err, ErrModelUnavailable):
			outcome.Said = s.opts.Phrases.Say(s.currentLanguage(), PhraseModelUnavailable, map[string]string{"time": time.Now().Format("15:04")})
		}
		ending, done = turnFailed, s.failed(failureReason(err), "换回答", err)
	case answer == "" && record.tier == TierHard:
		s.logger.Warn("换回答：难题那档一个字都没写就结束了", "kind", record.revision.Kind, "truncated", record.truncated)
		outcome.Said, ending, done = s.reviseHardFailed(errNoAnswer), turnFailed, s.failed(realtimeproto.ReasonGenerationFailed, "换回答（难题）", errNoAnswer)
	case answer == "":
		s.logger.Warn("换回答：模型一个字都没说就结束了", "kind", record.revision.Kind, "truncated", record.truncated)
		phrase := PhraseNoAnswer
		if record.truncated {
			phrase = PhraseNoAnswerTooLong
		}
		outcome.Said = s.opts.Phrases.Say(s.currentLanguage(), phrase, nil)
		ending, done = turnFailed, s.failed(realtimeproto.ReasonGenerationFailed, "换回答", errors.New("模型没有给出回答"))
	case record.truncated:
		ending, done = turnTruncated, realtimeproto.ResponseDone{Status: realtimeproto.StatusIncomplete, Reason: realtimeproto.ReasonMaxOutputTokens}
	}
	changed, settleErr := s.settleRevision(record, ending)
	outcome.Changed = changed
	var blocked *RevisionError
	if errors.As(settleErr, &blocked) {
		outcome.Block = blocked.Block
		if ending == turnCompleted || ending == turnTruncated {
			done = s.failed(realtimeproto.ReasonGenerationFailed, "换回答", settleErr)
		}
	}
	if s.parts.Activity != nil {
		s.parts.Activity.RevisionSettled(outcome)
	}
	if usage.InputKnown() && usage.OutputKnown() {
		done.Usage = &realtimeproto.Usage{InputTokens: usage.PromptTokens, OutputTokens: usage.OutputTokens}
	}
	s.logger.Info("换回答结束", "kind", record.revision.Kind, "seq", record.revision.Seq, "ending", endingLabel(ending), "changed", changed,
		"block", outcome.Block)
	return done
}

// reviseHardFailed 告诉 App 难题那档没答成的原因，返回给人看的那句（后面由接口那层接上现在存着的是哪份）。
func (s *Session) reviseHardFailed(err error) string {
	failure := HardFailureOf(err, s.opts.Phrases, s.currentLanguage(), s.opts.HardThinkingLimit)
	if s.parts.Activity != nil {
		s.parts.Activity.AnswerFailed(failure)
	}
	return failure.Said
}

// settleRevision 按这次怎么结束换上新的（changed = true）或者留着原来的。err 不为空 = 该换却没换上：已经改了东西的另记成一轮
// （BlockActedApart）；没改东西的什么都不留，这次提出的要确认的操作也作废（卡片只在没换上的那份里）。
func (s *Session) settleRevision(record *turnRecord, ending turnEnding) (changed bool, err error) {
	record.revision.settled = true
	if ending == turnInterrupted {
		for _, interrupted := range record.interrupted {
			interrupted()
		}
	}
	conversation := s.currentConversation()
	defer conversation.endRevision(record.turn)
	answered := ending == turnCompleted || ending == turnTruncated
	s.mu.Lock()
	said := spokenText(s.spoken, record.finalRound()) // 停下、出错时：已经发出去的
	s.mu.Unlock()
	if answered {
		said = record.final.String()
	}
	next, archive := record.revision.previous, false
	if record.revision.Kind == ContinueAnswer {
		if strings.TrimSpace(said) == "" {
			return false, nil
		}
		more := strings.TrimRightFunc(said, unicode.IsSpace)
		next = next.extended(more, record.citedIn(more), ending == turnCompleted)
		next.Cost = addCost(record.revision.previous.Cost, record.cost.total())
	} else {
		if answered {
			s.markAsked(record)
		} else { // 没答成：这次存下的要确认的操作作废（卡片只在这份没答成的回答里）
			s.dropProposed(record)
		}
		if !answered && len(record.changed) == 0 {
			return false, nil
		}
		next, archive = record.turnAnswered(ending, said), true
	}
	switch err = conversation.replaceTurn(record.turn, record.revision.previous, next, archive); {
	case err == nil:
		conversation.compactAfterTurn(record.contextTokens, record.contextUnknown)
	case len(record.changed) == 0:
		s.dropProposed(record)
		return false, err
	default: // 和强制结束以后换不上时一样（见 recoverRevision）。没存进库的留在内存里，下次保存时补上
		s.logger.Warn("重新回答没换上，已经改了东西：另记成单独的一轮", "seq", record.revision.Seq, "err", err)
		next.At, err = record.startedAt, &RevisionError{Block: BlockActedApart}
		s.rememberTurn(record.turn, next, record.contextTokens, record.contextUnknown)
	}
	s.showSources(next.Messages)
	if ending == turnCompleted {
		for _, delivered := range record.delivered {
			delivered()
		}
	}
	return err == nil, err
}

// dropProposed 作废重新回答的这次提出的、还等着主人确认的操作：它的卡片不会留在对话里。
func (s *Session) dropProposed(record *turnRecord) {
	if len(record.proposed) == 0 {
		return
	}
	conversation := s.currentConversation()
	dropped, err := conversation.confirmations.CancelConfirmations(conversation.Person(), conversation.Thread(), record.proposed, ReasonNotAsked, time.Now())
	s.logger.Info("重新回答没换上：撤掉这次存下的待确认操作", "dropped", dropped, "err", err)
}

// extended 是接上 more（cited 是它里面的引用）以后的这一轮；finished = 写完了，否则最后照样补上「没写完」那句（还能再接）。
func (t ConversationTurn) extended(more string, cited *Citations, finished bool) ConversationTurn {
	t.Messages = slices.Clone(t.Messages)
	last := &t.Messages[len(t.Messages)-1]
	written := last.Text[:len(last.Text)-last.SystemTail]
	last.Text, last.SystemTail, last.Citations = written+more, 0, last.Citations.joined(cited, len(written))
	t.Ending = EndingCompleted
	if !finished {
		last.Text, last.SystemTail, t.Ending = last.Text+answerTruncated, len(answerTruncated), EndingIncomplete
	}
	t.Continued++
	return t
}

// turnAnswered 是重新回答出来的这一轮（said 是最后一段说了的）。
func (r *turnRecord) turnAnswered(ending turnEnding, said string) ConversationTurn {
	answer, standIn := strings.TrimSpace(said), ""
	switch {
	case ending == turnTruncated:
		answer += answerTruncated
	case answer != "":
	case ending == turnInterrupted:
		standIn = stoppedBeforeAnswering
	default:
		standIn = failedBeforeSpeaking
	}
	return ConversationTurn{Messages: r.messages(ending, answer+standIn, standIn != ""), ResultsWithheld: r.resultsWithheld,
		OutsideSeen: r.guard.seen(), Ending: ending.stored(), Cost: r.cost.total(), Tier: r.tier}
}
