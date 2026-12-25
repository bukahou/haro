package brain

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/money"
)

// 回合收尾：一轮里的进展随时记进 turnRecord（主人的话、每次工具往来和结果、最后说的话），
// 不管这一轮怎么结束（说完、被打断、模型出错），都由 closeTurn 整理成一组完整的消息写进历史：
//   - 模型要求的每个工具调用都有结果：做完的照实记，没做的补「没有执行」（历史里没有落单的工具调用）；
//   - 已经做完的工具（例如记事已经存了）即使之后被打断、出错，也留在历史里，模型下一轮知道自己做过；
//   - 调用工具前说的话记在那条工具调用的消息里；最后一条回答只记最后一段，不重复；被打断时只记听到的部分。

// turnEnding 是一轮怎么结束的。
type turnEnding int

const (
	turnCompleted   turnEnding = iota // 说完了
	turnInterrupted                   // 被打断（主人又说话、终端取消）
	turnFailed                        // 模型或合成出错
	turnRestarted                     // 服务端在这一轮中途重启（只用来预先存一份，重启后接进历史）
	turnTruncated                     // 回答到了模型的输出上限，没说完
)

// TurnEnding 是一轮怎么结束的，跟着对话存、交给 App（契约 Turn.ending）。
type TurnEnding string

// 一轮怎么结束的。
const (
	EndingCompleted  TurnEnding = "completed"  // 说完了
	EndingStopped    TurnEnding = "stopped"    // 被打断、主人停下的
	EndingFailed     TurnEnding = "failed"     // 出错了（服务端在这一轮中途重启的也算）
	EndingIncomplete TurnEnding = "incomplete" // 到了输出上限，没说完
)

// TurnEndings 是全部（顺序和契约一样）。
var TurnEndings = []TurnEnding{EndingCompleted, EndingStopped, EndingFailed, EndingIncomplete}

func (e turnEnding) stored() TurnEnding {
	switch e {
	case turnCompleted:
		return EndingCompleted
	case turnInterrupted:
		return EndingStopped
	case turnTruncated:
		return EndingIncomplete
	}
	return EndingFailed
}

// turnRecord 是这一轮到目前为止的进展。只在回答的那个 goroutine 里写，收尾时读。
type turnRecord struct {
	turn      int64     // 这一轮的编号（确认闸：确认必须在发起之后的一轮）
	startedAt time.Time // 主人这句话的时间（历史里每一轮标的时间）
	// voiceVerified：这句话的声纹认出了登记过的人（确认闸只让这样的人发起、确认会破坏的操作）
	voiceVerified bool
	// voiceSure：而且这次醒着期间有一句确实像他：确认危险的操作时才要（叫醒时的门槛低，登记的人多了可能认错人）
	voiceSure bool
	// endConversation：模型调用了 end_conversation（主人要结束这次对话）：这一轮说完，终端播完就休眠
	endConversation bool
	question        string           // 主人的原话（不含每轮附带的情况说明）
	lookup          *ToolCall        // 主人这句是接着什么问的（TextInput.Lookup）
	about           *About           // 主人这句带着的是哪一条
	outsideBriefing bool             // 这一轮附的情况里有别人写的字（Briefing.FromOutside）
	basis           []string         // 这一轮附的、要他告诉主人的几件是什么事（Briefing.Basis）：跟着这一轮留在历史里
	pictures        []Attachment     // 主人这句带的图片；历史里记编号，不记图片本身
	files           []FileAttachment // 主人这句带的文件
	filesWithheld   bool             // 模型服务没收下这句带的文件：之后不再带
	rounds          []toolRound      // 调用了工具的那几段（按顺序）
	// final 是最后一段（不再调用工具时）说的话。段号：第 i 段工具往来是第 i 段，最后一段的段号 = 工具往来的段数
	// （和说出口的句子上的段号对上：被打断时只算最后一段里听到的）
	final strings.Builder
	// finalCited：final 里的引用（位置按 final 算）；draft：正在写的那一段（写完并进 final，或者归工具往来那一段）
	finalCited Citations
	draft      *roundDraft
	// proposed：这一轮新存下的待确认的操作（问话没说完就被打断时作废）；asking：这一轮的最后要问主人的（加上要再问一遍的）；
	// asked：其中真的交出去了的（念了、出了卡片；模型中途出错时一件都没有）
	proposed, asking, asked []string
	// truncated：最后一段到了模型的输出上限，没说完
	truncated bool
	// capRaisedTo：这一轮主人确认后把月度上限提高到了多少（默认货币）；零值 = 没提高
	capRaisedTo money.Amount
	// changed：哪几次调用改过东西（按调用编号，见 ChatMessage.Changed）
	changed map[string]bool
	// private：带给模型的历史里有没有只跟本人说的（读过信以后接着问的）；ownerOnly：这一轮哪几次调用的结果是（按调用编号，见 ToolSpec.OwnerOnly）
	private   privacy
	ownerOnly []string
	// contextTokens：这一轮请求模型时带的上下文——最大的那次请求的输入 token（模型报的；不知道时为 0）
	contextTokens int
	// contextUnknown：这一轮有说完了的请求没报输入用量（模型服务不报）：按 token 压缩对这一轮不起作用
	contextUnknown bool
	// transcript：这一步请求模型时带的对话（工具核对用，见 WithTranscript）；resultRunes：这一轮的工具结果一共多少字
	transcript  []ChatMessage
	resultRunes int
	// guard：这一轮模型看没看过别人写的内容（要不要先问主人据此判断）
	guard *TurnGuard
	// resultsWithheld：带着这一轮的工具结果的请求被模型服务拒收过，去掉就收了：之后不再带给模型（记录里照样留着）
	resultsWithheld bool
	// summary：这一轮系统提示词里带的滚动摘要
	summary string
	// extraNotes：这一轮情况说明里额外的附注（例如叫醒后的第一句）
	extraNotes []string
	// delivered：要「主人听完这一轮才算告诉了」的事——附上的情况的确认（任务板、额度提醒）和工具登记的（OnDelivered）；
	// 只在说完、播放没被打断时调用
	delivered []func()
	// interrupted：这一轮附上的情况被打断时要通知的（Briefing.Interrupted）
	interrupted []func()
	// decision：主人在确认卡片上点的（打字会话）：这一轮先按它确认或取消，再请模型说结果
	decision *Decision
	// cost：这一轮花了多少（记账的那一层加进来）
	cost *TurnSpending
	// revision：正在换哪一轮的回答（重新回答、接着写）；nil = 平常的一轮
	revision *revision
	// noTools：这一轮不许调用工具（接着写）：定义照给，提示词缓存不失效
	noTools bool
	// tier：用哪一档回答；consulted：从这一轮的消息里列出查到、读过的网页（回答的模型自己标引用时为 nil）
	tier      AnswerTier
	consulted func(turn []ChatMessage) []Source
}

// toolRound 是模型一次要求调用工具：调用前说的话、要求的调用、各自的结果。
type toolRound struct {
	text       string
	calls      []ToolCall
	results    map[string]string // 按调用编号；没有 = 没执行完
	remembered map[string]string // 历史里换一种说法的结果（只对这一轮有用的要求不存进历史，换成中性的记录）
	frameShown bool              // 这一段把摄像头画面直接交给了模型（历史里只留一句「当时看了画面」）
	cards      map[string]Card   // 按调用编号：这次调用在聊天里出的卡片（记在历史里那次结果上）
	changes    map[string][]ChangeRef
	receipts   map[string]Card     // 按调用编号：这次调用交的小票
	memoryPage map[string]bool     // 按调用编号：这次调用出了记忆页的入口
	mails      map[string]*MailRef // 按调用编号：这次调用起草、改了哪一封邮件
	cited      *Citations          // 调用前说的话里的引用
}

func newTurnRecord(question string) *turnRecord {
	return &turnRecord{turn: turnCounter.Add(1), startedAt: time.Now(), question: question, guard: NewTurnGuard(false), cost: &TurnSpending{}}
}

// finalRound 是最后一段的段号（之前每段工具往来各占一个段号）。
func (r *turnRecord) finalRound() int { return len(r.rounds) }

// beginRound 记下模型要求的一批工具调用，返回这一段的编号（结果用 recordResult 填）。
func (r *turnRecord) beginRound(text string, calls []ToolCall) int {
	r.rounds = append(r.rounds, toolRound{text: text, calls: calls, results: make(map[string]string, len(calls))})
	return len(r.rounds) - 1
}

// finishDraft 把正在写的那一段并进最后的回答。
func (r *turnRecord) finishDraft() {
	if joined := r.finalCited.joined(&r.draft.citations, r.final.Len()); joined != nil {
		r.finalCited = *joined
	}
	r.final.WriteString(r.draft.text.String())
	r.draft = nil
}

// citedIn 是最后的回答 answer（收尾时整理过的、被打断时只剩说出去的）里的引用。
func (r *turnRecord) citedIn(answer string) *Citations {
	if r.draft != nil && r.final.Len() == 0 { // 写到一半停下的
		return r.draft.citations.movedTo(r.draft.text.String(), answer)
	}
	return r.finalCited.movedTo(r.final.String(), answer)
}

func (r *turnRecord) recordResult(round int, call ToolCall, result string) {
	r.rounds[round].results[call.ID] = result
}

// attachCard 记下这次调用在聊天里出的卡片。
func (r *turnRecord) attachCard(round int, call ToolCall, card Card) {
	if card.Kind == CardChange {
		if r.rounds[round].changes == nil {
			r.rounds[round].changes = map[string][]ChangeRef{}
		}
		r.rounds[round].changes[call.ID] = append(r.rounds[round].changes[call.ID], card.Change)
		return
	}
	if card.Kind == CardReceipt {
		if r.rounds[round].receipts == nil {
			r.rounds[round].receipts = map[string]Card{}
		}
		r.rounds[round].receipts[call.ID] = card
		return
	}
	if card.Kind == CardMail {
		if r.rounds[round].mails == nil {
			r.rounds[round].mails = map[string]*MailRef{}
		}
		r.rounds[round].mails[call.ID] = &card.Mail
		return
	}
	if card.Kind == CardMemory {
		if r.rounds[round].memoryPage == nil {
			r.rounds[round].memoryPage = map[string]bool{}
		}
		r.rounds[round].memoryPage[call.ID] = true
		return
	}
	if r.rounds[round].cards == nil {
		r.rounds[round].cards = map[string]Card{}
	}
	r.rounds[round].cards[call.ID] = card
}

// markChanged 记下这次调用改过东西。
func (r *turnRecord) markChanged(call ToolCall) {
	if r.changed == nil {
		r.changed = map[string]bool{}
	}
	r.changed[call.ID] = true
}

// Add 实现 Deliveries：工具登记的「主人听完才算数」的事，和附上的情况一起在主人听完这一轮之后调用。
func (r *turnRecord) Add(delivered func()) { r.delivered = append(r.delivered, delivered) }

// rememberAs 让这个调用的结果在历史里记成 text（交给模型的仍是 recordResult 那份）。
func (r *turnRecord) rememberAs(round int, call ToolCall, text string) {
	if r.rounds[round].remembered == nil {
		r.rounds[round].remembered = map[string]string{}
	}
	r.rounds[round].remembered[call.ID] = text
}

// executedTools 是这一轮做完了几个工具调用。
func (r *turnRecord) executedTools() int {
	n := 0
	for _, round := range r.rounds {
		n += len(round.results)
	}
	return n
}

// 收尾时补的话（给模型看的历史，不念给主人）。
const (
	toolNotRunInterrupted  = "（这一轮被主人打断，这个调用没有执行）"
	toolNotRunFailed       = "（这一轮出错了，这个调用没有执行）"
	toolNotRunRestarted    = "（服务端在这一轮中途重启了，这个调用没有执行）"
	stoppedBeforeAnswering = "（还没开始回答就停止了）"
	failedBeforeSpeaking   = "（这一轮出错了，没有说出回答）"
	restartedUnfinished    = "（服务端在这一轮中途重启了，没有说完）"
	nothingSaid            = "（这一轮没有说话）"
	answerTruncated        = "（回答到了输出上限，后面的没有说出来）"
)

// messages 把这一轮整理成写进历史的一组消息：主人的话 → 每段工具往来（每个调用都有结果）→ 最后的回答。
// standIn：answer 不是模型说的，是系统补的说明（ChatMessage.StandIn）。
func (r *turnRecord) messages(ending turnEnding, answer string, standIn bool) []ChatMessage {
	notRun := toolNotRunInterrupted
	switch ending {
	case turnFailed:
		notRun = toolNotRunFailed
	case turnRestarted:
		notRun = toolNotRunRestarted
	}
	question := ChatMessage{Role: RoleUser, Text: r.question, Lookup: r.lookup, About: r.about}
	question.attach(r.pictures)
	question.Files = r.files
	turn := []ChatMessage{question}
	if len(r.basis) > 0 {
		turn = append(turn, basisMessage(r.basis))
	}
	private := r.private
	for _, round := range r.rounds {
		turn = append(turn, ChatMessage{Role: RoleAssistant, Text: round.text, ToolCalls: round.calls, Citations: round.cited, OwnerOnlyCalls: private.seen, OwnerOnlyEnds: private.seen && !private.source})
		for _, call := range round.calls {
			result, ok := round.results[call.ID]
			switch remembered, replaced := round.remembered[call.ID]; {
			case !ok:
				result = notRun
			case replaced:
				result = remembered
			}
			message := ChatMessage{Role: RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: result, Changes: round.changes[call.ID],
				Receipt: round.receipts[call.ID].ReceiptID, ReceiptAgain: round.receipts[call.ID].Again, MemoryPage: round.memoryPage[call.ID],
				Mail:    round.mails[call.ID],
				Changed: r.changed[call.ID], OwnerOnly: slices.Contains(r.ownerOnly, call.ID)}
			if card, ok := round.cards[call.ID]; ok {
				message.Card = &card
			}
			if turn = append(turn, message); message.OwnerOnly { // 从这里往后说的都是看着它说的
				private = privacy{seen: true, source: true}
			}
		}
		if round.frameShown {
			turn = append(turn, ChatMessage{Role: RoleUser, Text: frameRecalledNote, Synthetic: true})
		}
	}
	last := ChatMessage{Role: RoleAssistant, Text: answer, StandIn: standIn, OwnerOnly: private.seen, OwnerOnlyEnds: private.seen && !private.source}
	if ending == turnTruncated {
		last.SystemTail = len(answerTruncated)
	}
	if !standIn {
		last.Citations = r.citedIn(answer)
	}
	if !standIn && r.consulted != nil {
		last.Consulted = r.consulted(turn)
	}
	return append(turn, last)
}

// closeTurn 收尾：按这一轮怎么结束整理出最后的回答，连同工具往来一起写进历史。
// 语音里什么都没发生（没做任何工具、终端没报播到哪、也没说出一句）的被打断 / 出错的一轮不记；打字的都记：主人打的话已经在
// 对话里了，重新打开时不能没有。返回记没记。
func (s *Session) closeTurn(record *turnRecord, ending turnEnding) bool {
	s.mu.Lock()
	var answer, standIn string // standIn：没有回答时系统补的说明
	switch ending {
	case turnCompleted:
		if answer = strings.TrimSpace(record.final.String()); answer == "" {
			standIn = nothingSaid
		}
	case turnTruncated:
		answer = strings.TrimSpace(strings.TrimSpace(record.final.String()) + answerTruncated)
	case turnInterrupted:
		if s.truncateAtMs >= 0 { // 终端报了播到哪：一句没听到也记（模型要知道自己被打断了）
			if answer = heardText(s.spoken, s.truncateAtMs, record.finalRound()); answer == "" {
				standIn = interruptedBeforeSpeaking
			}
		} else if played, ok := s.playedAtMostLocked(); ok { // 语音没报播到哪（断线、服务端关停）：按时间最多放到哪，之后才报来的再改
			answer = heardText(s.spoken, played, record.finalRound())
		} else { // 打字、没有音箱：发出去的文字就是看到了
			answer = spokenText(s.spoken, record.finalRound())
		}
	case turnFailed:
		answer = spokenText(s.spoken, record.finalRound())
	}
	s.answerRound = record.finalRound()
	item := s.responseItem
	s.mu.Unlock()

	if ending != turnCompleted && answer == "" && standIn == "" && record.executedTools() == 0 && !s.parts.TextOnly { // 什么都没发生（例如没播就取消了）
		return false
	}
	switch {
	case ending == turnInterrupted && answer == "" && s.parts.TextOnly:
		standIn = stoppedBeforeAnswering
	case ending == turnInterrupted && answer == "":
		standIn = interruptedBeforeSpeaking
	case ending == turnFailed && answer == "":
		standIn = failedBeforeSpeaking
	}
	answer = cmp.Or(answer, standIn)
	switch {
	case ending == turnCompleted, ending == turnTruncated: // 问话（或卡片）都交出去了
		s.markAsked(record)
	case ending == turnInterrupted && len(record.proposed) > 0: // 问确认时被打断：主人没听完问话，这一轮存下的作废
		conversation := s.currentConversation()
		dropped, err := conversation.confirmations.CancelConfirmations(conversation.Person(), conversation.Thread(), record.proposed, ReasonNotAsked, time.Now())
		s.logger.Info("问确认时被打断：撤掉这一轮存下的待确认操作", "dropped", dropped, "err", err)
	}
	messages := record.messages(ending, answer, standIn != "")
	s.showSources(messages)
	s.rememberTurn(record.turn, ConversationTurn{At: record.startedAt, Messages: messages,
		ResultsWithheld: record.resultsWithheld, FilesWithheld: record.filesWithheld, OutsideSeen: record.guard.seen(), Ending: ending.stored(), Cost: record.cost.total(), Tier: record.tier},
		record.contextTokens, record.contextUnknown)
	cut := ending == turnInterrupted
	if ending == turnCompleted && s.parts.TextOnly { // 打字：文字发出去就是告诉了（没有播放可等；打字会话答完这一句就关，留到下一轮会丢）
		for _, delivered := range record.delivered {
			delivered()
		}
	} else if ending == turnCompleted && (len(record.delivered) > 0 || len(record.interrupted) > 0) { // 被打断、出错时不算告诉了，下一轮再附上
		s.mu.Lock()
		if s.truncateAtMs < 0 { // 说完了，还要等主人听完（见 pendingDelivered）
			s.pendingDelivered, s.pendingInterrupted = record.delivered, record.interrupted
		} else { // 生成完之前就被打断在播放里了
			cut = true
		}
		s.mu.Unlock()
	}
	if cut {
		for _, interrupted := range record.interrupted {
			interrupted()
		}
	}
	if ending != turnCompleted {
		s.logger.Info("这一轮没说完：照实记进历史", "item", item, "ending", endingLabel(ending),
			"tools_done", record.executedTools(), "answer", logText(s.privateLog(), answer))
	}
	return true
}

// keepOpenTurn 这一轮做完了一个工具（打字的一开始就）：先按「服务端重启、没说完」的样子存一份。之后正常收尾时被替换掉；
// 万一服务端在这一轮中途重启，下次读到它照实接进历史（做过的工具不会丢）。
// 重新回答时原来的那份还在，只有新的这次已经改了东西才存（见 recoverRevision）。
func (s *Session) keepOpenTurn(record *turnRecord) {
	revises := 0
	if record.revision != nil {
		if len(record.changed) == 0 {
			return
		}
		revises = record.revision.Seq
	}
	s.currentConversation().keepOpenTurn(record.turn, ConversationTurn{At: record.startedAt, Via: s.via(), TerminalID: s.parts.TerminalID,
		Messages: record.messages(turnRestarted, restartedUnfinished, true), ResultsWithheld: record.resultsWithheld, FilesWithheld: record.filesWithheld, OutsideSeen: record.guard.seen(),
		Ending: turnRestarted.stored(), Cost: record.cost.total(), Tier: record.tier, Revises: revises})
}

func endingLabel(ending turnEnding) string {
	switch ending {
	case turnInterrupted:
		return "被打断"
	case turnFailed:
		return "出错"
	case turnTruncated:
		return "到了输出上限"
	default:
		return "说完"
	}
}
