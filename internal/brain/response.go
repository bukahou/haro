package brain

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// transcriptionJob 是一句话的识别任务：识别流报「说完了」时登记，识别结果到达时完成。
type transcriptionJob struct {
	item    string // 识别流给这句话的编号（终端日志里同一个编号）
	done    chan struct{}
	text    string
	err     error
	started time.Time
	// 声纹：speakerChecked 为 true 时比对过，speaker 为空表示不是登记的人
	speaker        string
	speakerChecked bool
	language       string        // 识别出的语种（固定的话用哪种语言念）
	wake, bargeIn  bool          // 叫醒后的第一句；在 haro 说话时打断说的
	audio          time.Duration // 这句话多长

	speakerSure        bool // 这次醒着期间有一句确实像他（realtimeproto.InputAudioTranscriptionCompleted.SpeakerSure）
	speakerCheckFailed bool // 开着声纹、这句却算不出声纹（声纹的第三种结果，和没比对分开）

	pictures []Picture  // 打字会话：这句带的图片
	files    []File     // 打字会话：这句带的文件
	about    *About     // 打字会话：这句带着的是哪一条
	lookup   *ToolCall  // 打字会话：这句是接着什么问的
	decision *Decision  // 打字会话：主人在确认卡片上点的
	revision *revision  // 打字会话：主人要换哪一轮的回答
	tier     AnswerTier // 打字会话：用哪一档回答；空 = 平常的
}

// speakerFor 决定这句接谁的对话：认出是谁就接这个人的（对话跟人走），并记作这次醒着期间最近认出的人；
// 开着声纹、这句却算不出来（很短的话常这样）时沿用最近认出的人——只接上他的对话，不算声纹确认（确认闸看 voiceVerified）；
// 这次醒着还没认出过谁、或没开声纹时进全家共用的对话。
func (s *Session) speakerFor(job *transcriptionJob) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case job.speakerChecked:
		s.lastSpeaker = s.parts.Residents.personFor(job.speaker)
		if s.lastSpeaker == VisitorPerson && s.visitorVoice != job.speaker { // 换了一位访客：前一位说的不带给他
			s.visitor, s.visitorVoice = nil, job.speaker
		}
		return s.lastSpeaker
	case job.speakerCheckFailed && s.lastSpeaker != "":
		s.logger.Info("这句的声纹没算出来：沿用这次醒着期间最近认出的人（不算声纹确认）", "item", job.item,
			"person", s.lastSpeaker, "speaker_check_failed", true)
		return s.lastSpeaker
	case job.speakerCheckFailed:
		s.logger.Warn("这句的声纹没算出来，这次醒着期间也还没认出过谁：进全家共用的对话", "item", job.item,
			"speaker_check_failed", true)
	}
	return s.parts.Residents.shared()
}

// runResponse 执行一次回答：开始时发 response.created，结束时恰好发出一个 response.done。
func (s *Session) runResponse(ctx context.Context, job *transcriptionJob) {
	s.emit(realtimeproto.ResponseCreated{})
	item := ""
	if job != nil {
		item = job.item
	}
	s.beginResponse(item)
	defer func() {
		s.mu.Lock()
		s.cancelResponse()
		s.cancelResponse = nil
		// 回答已经记进历史之后才收到截断（打断发生在生成刚结束的一瞬间）：回头改
		changed := s.playbackCutLocked()
		conversation := s.conversation
		s.answerLeftoverLocked()
		s.startAnnouncementLocked() // 答完了：排着要开口的话等终端播完再说（终端还在播时 playing 挡着）
		s.mu.Unlock()
		if changed {
			conversation.persist()
		}
	}()
	done := s.respond(ctx, job)
	s.emit(done)
}

// beginResponse 开始新的一次回答（或开口）：上一次说完后一直没收到截断 = 主人听完了，那一轮附上的情况算告诉了；
// 重新记这次播出的句子。item 是回答的那句话的编号（开口时为空）。
func (s *Session) beginResponse(item string) {
	s.mu.Lock()
	heard := s.pendingDelivered
	s.pendingDelivered, s.pendingInterrupted, s.lastAsked = nil, nil, nil
	s.spoken, s.truncateAtMs, s.answeredSeq, s.outreachNote, s.responseItem, s.audioUnplayed, s.firstAudioAt = nil, -1, 0, "", item, false, time.Time{}
	s.mu.Unlock()
	for _, delivered := range heard { // 在这一轮附上情况之前：告诉过的不再附上
		delivered()
	}
}

func (s *Session) respond(ctx context.Context, job *transcriptionJob) (done realtimeproto.ResponseDone) {
	if job == nil {
		return realtimeproto.ResponseDone{Status: realtimeproto.StatusIncomplete, Reason: realtimeproto.ReasonNoInputAudio}
	}
	if job.revision != nil {
		defer func() { // 没走到收尾就停下的（刚点就停）：放开那一轮
			if !job.revision.settled {
				s.currentConversation().endRevision(noOpenTurn)
			}
		}()
	}
	ctx = WithBillingPerson(ctx, s.parts.Residents.Owner) // 认出说话的人之前（受限回答）：算这台终端所在的账号（管理员的终端为空）
	if s.privateLog() {
		ctx = WithPrivateLog(ctx)
	}
	var tools []string // 这一轮调用了哪些工具（按调用顺序）
	defer func() {
		s.logger.Info("一轮结束", "item", job.item, "status", done.Status, "reason", done.Reason, "tools", tools,
			"camera", slices.Contains(tools, lookAtCameraTool), "elapsed", since(job.started))
	}()
	wait := time.NewTimer(transcriptionWaitTimeout)
	defer wait.Stop()
	select {
	case <-job.done:
	case <-ctx.Done():
		return realtimeproto.ResponseDone{Status: realtimeproto.StatusCancelled}
	case <-wait.C: // 识别服务既没给结果也没报失败（例如卡住了）：这一轮不再等
		s.takeJob(job.item)
		return s.failed(realtimeproto.ReasonTranscriptionFailed, "语音转文字",
			fmt.Errorf("等了 %v 还没有识别结果", transcriptionWaitTimeout))
	}
	if job.err != nil {
		return s.failed(realtimeproto.ReasonTranscriptionFailed, "语音转文字", job.err)
	}
	// 分账号时别人的声纹名不发给这台终端（只说是访客）
	s.emit(realtimeproto.InputAudioTranscriptionCompleted{Transcript: job.text, Speaker: s.parts.Residents.reported(job.speaker),
		SpeakerChecked: job.speakerChecked})
	if job.speakerChecked && job.speaker == "" { // 不是登记的人说的（这次醒着认出了谁时，haro-asr 已经按他报）
		s.logger.Info("不是登记的人说的，不回答", "text", LogText(ctx, job.text))
		return realtimeproto.ResponseDone{Status: realtimeproto.StatusIncomplete, Reason: realtimeproto.ReasonUnknownSpeaker}
	}
	speaker := s.speakerFor(job)
	s.useConversationOf(speaker)
	ctx = WithBillingPerson(ctx, speaker) // 这一轮的花费算说话的人所在的账号
	s.rememberLanguage(job.language)
	if !hasSpokenText(job.text) && !s.parts.TextOnly { // 听到的只有标点 = 没听清；打字时「？」「👍」是主人真的发的
		return realtimeproto.ResponseDone{Status: realtimeproto.StatusIncomplete, Reason: realtimeproto.ReasonEmptyTranscript}
	}
	if s.parts.Notices != nil {
		s.parts.Notices.saidWords(s, s.currentConversation().Person())
	}
	if err := s.synthesisUnavailable(); err != nil { // 念不出来：不白问一次模型，终端马上响一声
		s.logger.Warn("语音合成现在用不了：这句不问模型，由终端响一声", "item", job.item, "err", err)
		return s.failed(realtimeproto.ReasonSynthesisFailed, "语音合成", err)
	}
	// 画面不直接附在这句话上：模型需要看时调用 look_at_camera，闲聊时手里就没有画面
	record := newTurnRecord(job.text)
	record.voiceVerified = job.speakerChecked && s.parts.Residents.verified(job.speaker)
	record.voiceSure = record.voiceVerified && job.speakerSure
	s.useConnectorsOf(speaker, record.voiceVerified) // 连接器的工具只给声纹认出的本人（系统提示词里的工具介绍跟着这一轮的清单）
	record.lookup, record.about, record.decision, record.revision = job.lookup, job.about, job.decision, job.revision
	record.extraNotes = s.wakeNotes(job)
	record.tier = cmp.Or(job.tier, TierDaily)
	if record.tier == TierDaily { // 难题那档由模型自己标到每一句
		record.consulted = s.parts.Consulted
	}
	ctx = WithTier(WithTurnSpending(ctx, record.cost), record.tier)
	for _, picture := range job.pictures {
		record.pictures = append(record.pictures, picture.Attachment)
	}
	for _, file := range job.files {
		record.files = append(record.files, file.FileAttachment)
	}
	switch wordless := strings.TrimSpace(job.text) == ""; {
	case wordless && len(record.pictures) > 0:
		record.extraNotes = append(record.extraNotes, fmt.Sprintf(onlyPicturesNote, len(record.pictures)))
	case wordless && len(record.files) > 0:
		record.extraNotes = append(record.extraNotes, fmt.Sprintf(onlyFilesNote, len(record.files)))
	}
	conversation := s.currentConversation()
	conversation.answering.Add(1) // 取历史之前就占住：「找你」的一轮要么在这份历史里，要么排在这一轮后面（appendUnlessAnswering）
	defer conversation.answering.Add(-1)
	situation, input := s.turnInput(job.text, record)
	if record.revision == nil || record.revision.Kind == Regenerate { // 接着写时那几张图在历史里
		input.attach(record.pictures)
		for _, picture := range job.pictures {
			if len(picture.JPEG) > 0 {
				input.Images = append(input.Images, picture.JPEG)
			}
		}
		if len(input.Images) > 0 {
			input.Text = withNote(input.Text, pictureNumbers(record.pictures))
		}
	}
	defer func() {
		for _, round := range record.rounds {
			for _, call := range round.calls {
				tools = append(tools, call.Name)
			}
		}
	}()
	fresh := record.files
	if record.revision != nil && record.revision.Kind == ContinueAnswer { // 接着写时文件在历史里
		fresh = nil
	}
	history, summary, outside := s.historyWithInstructions(record.revision, fresh)
	record.summary, record.guard = summary, NewTurnGuard(outside || s.hasOutsideDescriptions())
	if record.outsideBriefing {
		record.guard.noteOutside()
	}
	if !record.voiceVerified {
		history = withoutOwnerOnly(history)
	}
	record.private = privacyOf(history) // 换掉以后再看：没认出是本人的那句看不到，答的也不用标
	if len(input.Images) > 0 {          // 图片里的字可能是别人写的（截图、海报）
		record.guard.noteOutside()
	}
	if len(fresh) > 0 {
		attached := filesMessage(fresh)
		attached.Documents, attached.fresh = job.files, true
		history = append(history, attached) // 排在每轮都变的情况前面：下一轮从历史里带的一模一样，读得到缓存
		record.guard.noteOutside()
	}
	history = append(history, situation...)
	if s.parts.TextOnly { // 主人打的话先存下：答到一半服务端重启也不丢
		s.keepOpenTurn(record)
	}
	answer, usage, err := s.speakAnswer(ctx, history, input, cameraView{request: job.text}, record)
	return s.finishAnswer(ctx, record, answer, usage, err)
}

// turnInput 是这一轮交给模型的：现在的情况单独成一条、不进历史；历史里只存原话。换一轮的回答时见 revisionInput。
func (s *Session) turnInput(text string, record *turnRecord) (situation []ChatMessage, input ChatMessage) {
	if record.revision != nil {
		return s.revisionInput(record)
	}
	return s.userTurn(text, record)
}

// finishAnswer 按这一轮怎么结束收尾（写进历史），给出 response.done。
func (s *Session) finishAnswer(ctx context.Context, record *turnRecord, answer string, usage *ReplyUsage,
	err error) realtimeproto.ResponseDone {
	if record.revision != nil {
		return s.finishRevision(ctx, record, answer, usage, err)
	}
	switch {
	case ctx.Err() != nil:
		s.closeTurn(record, turnInterrupted)
		return realtimeproto.ResponseDone{Status: realtimeproto.StatusCancelled}
	case errors.Is(err, errSynthesisFailed): // 念不出话：终端响一声（原因 speakUtterance 已经写进日志）
		s.closeTurn(record, turnFailed)
		return s.failed(realtimeproto.ReasonSynthesisFailed, "生成回答", err)
	case err != nil:
		return s.modelFailed(ctx, record, answer == "", err)
	}
	if answer == "" && record.tier == TierHard {
		return s.hardFailed(ctx, record, errNoAnswer)
	}
	if answer == "" && !record.endConversation { // 思考把输出上限用完了，或者模型给了空的回答：不能让主人干等一场什么都听不到
		s.logger.Warn("模型一个字都没说就结束了：告诉主人没答上来", "truncated", record.truncated, "tools_done", record.executedTools())
		phrase := PhraseNoAnswer
		if record.truncated {
			phrase = PhraseNoAnswerTooLong
		}
		if record.executedTools() > 0 {
			phrase = PhraseNoAnswerDone
		}
		return s.answerFixed(ctx, record, s.opts.Phrases.Say(s.currentLanguage(), phrase, nil))
	}
	ending, done := turnCompleted, realtimeproto.ResponseDone{Status: realtimeproto.StatusCompleted,
		EndConversation: record.endConversation} // 主人要结束对话：终端播完就休眠
	if record.truncated { // 到了输出上限：照「没说完」告诉终端（OpenAI Realtime 同样的状态和原因）
		ending, done = turnTruncated, realtimeproto.ResponseDone{Status: realtimeproto.StatusIncomplete, Reason: realtimeproto.ReasonMaxOutputTokens}
	}
	s.closeTurn(record, ending)
	if usage.InputKnown() && usage.OutputKnown() { // 用量不知道时不发（不编成 0）
		done.Usage = &realtimeproto.Usage{InputTokens: usage.PromptTokens, OutputTokens: usage.OutputTokens}
	}
	return done
}

// transcriptionWaitTimeout：判定说完之后等识别结果最多这么久。识别一句一般不到 0.1 秒；
// 识别服务断开时等的回答立刻失败，这个期限只兜「它还连着却一直不给结果」的情况。
var transcriptionWaitTimeout = 10 * time.Second

// answerFixed 用一句固定的话回答这一轮（连不上模型、到上限了……），和平常的回答一样记进历史。
// 这一轮附上的情况（任务板、提醒……）没有告诉主人：不算告诉了，下一轮再附上。
func (s *Session) answerFixed(ctx context.Context, record *turnRecord, text string) realtimeproto.ResponseDone {
	record.delivered, record.interrupted = nil, nil
	done, ending := s.speakFixedReply(ctx, record.finalRound(), text), turnCompleted
	switch done.Status {
	case realtimeproto.StatusCancelled:
		ending = turnInterrupted
	case realtimeproto.StatusFailed:
		ending = turnFailed
	default:
		record.final.Reset()
		record.finalCited, record.draft = Citations{}, nil
		record.final.WriteString(stripEmotionTags(text))
	}
	s.closeTurn(record, ending)
	return done
}

// speakFixedReply 不经过大模型，直接合成一句固定的话；round 是它属于这一轮的第几段。
func (s *Session) speakFixedReply(ctx context.Context, round int, text string) realtimeproto.ResponseDone {
	return s.speakAlone(ctx, round, Utterance{Text: stripEmotionTags(text), Emotion: s.voiceEmotion(EmotionDefault)})
}

// speakAlone 只说这一句，说完（或没说成）就是一次回答的结果。
func (s *Session) speakAlone(ctx context.Context, round int, utterance Utterance) realtimeproto.ResponseDone {
	if err := s.speakUtterance(ctx, 0, round, utterance); err != nil {
		if ctx.Err() != nil {
			return realtimeproto.ResponseDone{Status: realtimeproto.StatusCancelled}
		}
		return s.failed(realtimeproto.ReasonSynthesisFailed, "念固定的话", err)
	}
	return realtimeproto.ResponseDone{Status: realtimeproto.StatusCompleted}
}

// hasSpokenText 判断识别结果里有没有字（只有标点、空白的算没有）。
func hasSpokenText(text string) bool {
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// failed 结束一次出错的回答：先发错误（给人看的说明带上是哪一步），再发 status=failed、带原因码的 response.done。
func (s *Session) failed(reason realtimeproto.ResponseReason, step string, err error) realtimeproto.ResponseDone {
	code := realtimeproto.CodeServerError
	if reason == realtimeproto.ReasonTranscriptionFailed {
		code = realtimeproto.CodeTranscriptionFailed
	}
	s.emit(realtimeproto.Error{Code: code, Message: step + ": " + err.Error()})
	return realtimeproto.ResponseDone{Status: realtimeproto.StatusFailed, Reason: reason}
}

// cameraView 是看画面时要带上的这一轮信息：主人这一轮的原话（看画面的专家要知道主人问的是什么）。
type cameraView struct {
	request string
}

// sentence 是切好的一句话，带着它属于这一轮回答的第几段（被打断时按段算听到了什么）。
type sentence struct {
	text    string
	round   int
	emotion Emotion // 这句用的语气（情绪标记管到下一个标记为止）
	// sent 不为 nil 时这不是一句话：前面的都发出去了，关掉它
	sent chan struct{}
}

// allSent 等交进 sentences 的都发出去。
func allSent(ctx context.Context, sentences chan<- sentence) error {
	sent := make(chan struct{})
	select {
	case sentences <- sentence{sent: sent}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-sent:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// speakAnswer 并行执行「模型流式生成 → 切句」与「逐句合成 → 发给终端」，返回这一轮说的全部文字。
// 这一轮的进展（工具往来、最后一段话）随时记进 record，不管怎么结束都由调用方收尾。
func (s *Session) speakAnswer(ctx context.Context, history []ChatMessage, input ChatMessage, view cameraView,
	record *turnRecord) (string, *ReplyUsage, error) {
	group, groupCtx := errgroup.WithContext(ctx)
	sentences := make(chan sentence, 4)
	var answer strings.Builder
	var usage *ReplyUsage
	var generation error // 模型出的错不取消合成：已经切好的几句先念完，再说明出了什么事

	group.Go(func() error {
		defer close(sentences)
		usage, generation = s.generateSentences(groupCtx, history, input, view, sentences, &answer, record)
		return nil
	})
	group.Go(func() error {
		index := 0
		for next := range sentences {
			if next.sent != nil {
				close(next.sent)
				continue
			}
			if !hasSpokenText(next.text) && !s.parts.TextOnly { // 只剩标点：不念（打字的照样发）
				continue
			}
			if tag, ok := leadingUnknownTag(next.text); ok {
				s.logger.Warn("模型写了清单外的情绪标记：照原样念出", "tag", tag)
			}
			if err := s.speakUtterance(groupCtx, index, next.round, Utterance{Text: next.text, Emotion: s.voiceEmotion(next.emotion)}); err != nil {
				return err
			}
			index++
		}
		return nil
	})
	err := group.Wait() // 只有合成会让它出错；合成出错时生成随之取消，generation 是那次取消
	return strings.TrimSpace(answer.String()), usage, cmp.Or(err, generation)
}

// generateSentences 拉取模型的流式输出，切好的句子（带段号）写进 sentences。
// 模型要求调用工具时：先把调用前说的话说出去 → 执行 → 把结果交回模型 → 再生成（步数和死循环见 tool_steps.go）；
// 要确认的工具先不执行：核对声音、存下参数（确认闸，见 confirmation.go），家里由代码在最后念给主人听，主人同意后再执行。
// 工具往来和最后一段话随时记进 record（每个工具一做完就记，之后被打断、出错也不丢）。
func (s *Session) generateSentences(ctx context.Context, history []ChatMessage, input ChatMessage, view cameraView,
	sentences chan<- sentence, answer *strings.Builder, record *turnRecord) (*ReplyUsage, error) {
	ctx, span := tracer.Start(ctx, "brain.llm.stream")
	defer span.End()
	started := time.Now()
	segmenter := s.parts.NewSegmenter()
	tags := &emotionStream{} // 情绪标记在进切句器之前认出来
	emotion := EmotionDefault
	var usage *ReplyUsage
	sawToken, sawSentence := false, false

	// 段号：和 turnRecord 一致——调用了工具的那次请求，段号就是它在 record.rounds 里的位置；
	// 最后一段（不再调用工具、直接念专家那句、问确认）的段号是之前工具往来的段数。从已经记下的段之后接着编（确认删除时先执行了一段）
	baseRound := len(record.rounds)
	segment := baseRound
	send := func(batch []string) error {
		for _, text := range batch {
			if !sawSentence {
				sawSentence = true
				elapsed := time.Since(started)
				span.AddEvent("first_sentence")
				timeToFirstSentence.Record(ctx, elapsed.Seconds())
				s.logger.Info("模型切出第一句", "elapsed", elapsed.Round(time.Millisecond))
			}
			select {
			case sentences <- sentence{text: text, round: segment, emotion: emotion}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	// speak 把模型的文字交给切句器；遇到情绪标记，先把前面的文字收尾成句，之后的句子换成新的语气
	speak := func(pieces []emotionPiece) error {
		for _, piece := range pieces {
			if !piece.tag {
				if err := send(segmenter.Push(piece.text)); err != nil {
					return err
				}
				continue
			}
			if err := send(segmenter.Flush()); err != nil {
				return err
			}
			emotion = piece.emotion
		}
		return nil
	}
	pushText := func(text string) error { return speak(tags.Push(text)) }
	flushText := func() error { // 剩下的文字都收尾成句（调用工具前、这一轮说完时）
		if err := speak(tags.Flush()); err != nil {
			return err
		}
		return send(segmenter.Flush())
	}

	turnStart := len(history) // 从这里起是这一轮的（之前是系统提示词、历史、现在的情况）
	messages := append(history, input)
	if record.decision != nil { // 主人在确认卡片上点了：先确认或作废（记成这一轮的一次工具往来），模型再照结果说
		messages = append(messages, s.applyDecision(ctx, record)...)
		baseRound = len(record.rounds)
	}
	if record.lookup != nil && !record.noTools { // 接着一个调查问的：先把它的结论和来源取出来
		messages = append(messages, s.lookUp(ctx, record)...)
		baseRound = len(record.rounds)
	}
	specs := s.toolSpecs()
	// 这一轮先由前台回答（选了难题的，从头到尾由难题那档）；交给接手的代理后，剩下的请求都由它回答（带着同样的历史和系统提示词），步数从交接时重新算
	agent, handedOver, firstRound := s.parts.Front, false, 0
	if record.tier == TierHard {
		agent = *s.parts.Hard
	}
	accepted := false // 现在这个代理收下过这一轮的请求：之前的历史它收得下
	ctx = startAgent(ctx, agent.Name)
	span.SetAttributes(semconv.GenAIOperationNameInvokeAgent, semconv.GenAIAgentName(agent.Name))
	defer func() { span.SetAttributes(semconv.GenAIAgentName(agent.Name)) }() // 交给了接手的代理时，记最后回答的那个
	offered := agent.offer(specs)
	steps, forceFinal := newToolSteps(agent), record.noTools
	for round := 0; ; round++ {
		segment = baseRound + round
		// 最后一步（或刚停下一个死循环）：工具定义照给（提示词缓存不失效）、但不许调用，逼模型直接回答
		record.transcript = messages
		request := ChatRequest{Messages: messages, Tools: offered, ForbidToolCalls: round-firstRound >= agent.maxSteps()-1 || forceFinal}
		var calls []ToolCall
		draft := &roundDraft{} // 这一段的文字和里面的引用
		record.draft = draft
		var roundUsage *ReplyUsage
		var roundReplay *ProviderReplay // 开着思考时这次回答的思考块：调完工具的下一次请求原样带回（见 ProviderReplay）
		stop := StopUnknown             // 这次请求为什么停：最后一段说了算
		// receive 发一次请求，边收边交出去
		receive := func(request ChatRequest) error {
			asked := time.Now()
			defer s.showThinking(time.Time{})
			for delta, err := range agent.Model.StreamReply(ctx, request) {
				if err != nil {
					return err
				}
				accepted = true
				if delta.Thinking {
					s.showThinking(asked)
				} else if delta.Text != "" || len(delta.ToolCalls) > 0 {
					s.showThinking(time.Time{})
				}
				if delta.Text != "" {
					if !sawToken {
						sawToken = true
						span.AddEvent("first_token")
						timeToFirstToken.Record(ctx, time.Since(started).Seconds())
					}
					answer.WriteString(delta.Text)
					draft.text.WriteString(delta.Text)
					if err := pushText(delta.Text); err != nil {
						return err
					}
				}
				if delta.Cited != nil {
					draft.cite(*delta.Cited)
				}
				calls = append(calls, delta.ToolCalls...)
				if delta.Usage != nil {
					roundUsage = delta.Usage
				}
				if delta.Replay != nil {
					roundReplay = delta.Replay
				}
				stop = delta.Stop
			}
			return nil
		}
		knownGood := accepted // 这一轮收过带着这些工具的请求：定义没问题
		err := receive(request)
		if errors.Is(err, ErrRequestRejected) && ctx.Err() == nil && draft.text.Len() == 0 && len(calls) == 0 {
			from := 0
			if accepted { // 之前的历史它收下过：只可能是这一轮新查到的
				from = turnStart
			}
			if slimmed, results, pictures := slimmedMessages(messages, from, turnStart); results+pictures > 0 {
				s.logger.Warn("模型服务不收这次请求：去掉工具结果和以前的图、文件再试一次", "results", results, "history_pictures", pictures,
					"this_turn_only", from > 0, "err", LogModelError(ctx, err))
				request.Messages, accepted = slimmed, false
				if err = receive(request); accepted {
					messages = slimmed
					s.withholdFromNowOn(record, from == 0)
				}
			}
			if errors.Is(err, ErrRequestRejected) && ctx.Err() == nil && len(record.files) > 0 && !knownGood { // 这一句的文件它不收（坏的、太大）：去掉了答，照实说看不到
				if slimmed, _, _ := slimmedMessages(messages, from, turnStart); dropFresh(slimmed) {
					s.logger.Warn("模型服务不收这次请求：去掉这一句带的文件再试一次", "files", len(record.files), "err", LogModelError(ctx, err))
					request.Messages, accepted = slimmed, false
					if err = receive(request); accepted {
						messages, record.filesWithheld = slimmed, true
					}
				}
			}
			if kept, removed := withoutOutsideTools(offered); removed > 0 && !knownGood && !accepted && errors.Is(err, ErrRequestRejected) && ctx.Err() == nil {
				s.logger.Warn("模型服务不收这次请求：去掉主人自己接的服务的工具再试一次", "tools", removed, "err", LogModelError(ctx, err))
				request.Messages, request.Tools = messages, kept
				if err = receive(request); accepted {
					specs, _ = withoutOutsideTools(specs)
					offered = kept
					s.parts.Connectors.NotAccepted(s.connectorsFor())
				}
			}
		}
		if errors.Is(err, ErrAnswerRefused) && ctx.Err() == nil && draft.text.Len() == 0 && len(calls) == 0 { // 多半是以前发的某张图：不去掉的话，之后每一句都答不了
			if slimmed, pictures := withoutHistoryPictures(messages, turnStart); pictures > 0 {
				s.logger.Warn("模型拒绝回答：去掉以前的图再问一次", "history_pictures", pictures)
				request.Messages, accepted = slimmed, false
				if err = receive(request); accepted {
					messages = slimmed
					s.currentConversation().withholdPictures()
					s.currentConversation().withholdFiles()
				}
			}
		}
		if err != nil {
			recordSpanError(span, err)
			return usage.add(roundUsage), err
		}
		usage = usage.add(roundUsage)
		if roundUsage.InputKnown() {
			record.contextTokens = max(record.contextTokens, roundUsage.PromptTokens)
		} else { // 不报用量的服务：「上下文太长就提前压缩」对它不起作用，记下来（不限轮数时改按轮数截，见 appendTurn）
			record.contextUnknown = true
		}
		if stop == StopUnknown { // 流结束了却没说为什么停：不当成说完，按出错收尾（说出口的照样记进历史）
			s.logger.Warn("模型的流结束了却没说为什么停：按出错收尾", "agent", agent.Name, "round", round, "tools", toolNames(calls))
			recordSpanError(span, ErrStopUnknown)
			return usage, ErrStopUnknown
		}
		if len(calls) > 0 && request.ForbidToolCalls { // 不许调用时还要调用：不执行，说了的话就是回答
			s.logger.Warn("模型在不许调用工具的一轮要求调用工具：不执行", "tools", toolNames(calls))
			calls = nil
		}
		if stop == StopMaxTokens { // 到了输出上限：说出去的就是这些（适配不交出被截断的工具调用）
			s.logger.Warn("回答到了模型的输出上限，没说完", "round", round, "output_tokens", outputTokens(roundUsage))
			record.finishDraft()
			record.truncated = true
			break
		}
		if len(calls) == 0 {
			record.finishDraft()
			break
		}
		s.assignToolCallIDs(calls)
		// 调用工具前说的话（「我查一下」）先说出去：工具执行时主人就能听到，也不和之后的回答拼成一句
		if err := flushText(); err != nil {
			return usage, err
		}
		if s.parts.TextOnly { // 打字的：等前面的话真的发出去再用工具，不然 App 先看到卡片、后看到这句话。家里的不等（要念完）
			if err := allSent(ctx, sentences); err != nil {
				return usage, err
			}
		}
		toolRoundIndex := record.beginRound(draft.text.String(), calls)
		record.rounds[toolRoundIndex].cited, record.draft = draft.citations.orNil(), nil
		// 思考块只跟着这一轮里接下来的请求（不进对话历史：历史记的是 record 那份）
		exchange := []ChatMessage{{Role: RoleAssistant, Text: draft.text.String(), ToolCalls: calls, Replay: roundReplay}}
		var frameMessages []ChatMessage // 看画面：图片只能放在用户消息里，排在所有工具结果之后
		var directAnswer string         // 专家那句直接当这一轮的回答（不再请求前台模型）
		switched, handOff := false, false
		steps.begin()
		for _, call := range calls {
			if count, loop := steps.repeated(call); loop { // 死循环：不执行，告诉模型为什么停，下一步不许再调用
				s.logger.Warn("同一个调用反复出现：不再执行", "tool", call.Name, "times", count)
				result := loopStoppedResult(count)
				record.recordResult(toolRoundIndex, call, result)
				exchange = append(exchange, ChatMessage{Role: RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: result})
				forceFinal = true
				continue
			}
			if ctx.Err() != nil { // 被打断：后面的调用不再执行（收尾时记成「没有执行」）
				break
			}
			if !executable(agent, offered, call.Name) { // 这一步没给它的工具（照着历史里见过的名字调用）：不执行
				s.logger.Warn("模型调用了这一步没提供的工具：不执行", "tool", call.Name, "agent", agent.Name)
				result := notOfferedResult(call.Name)
				record.recordResult(toolRoundIndex, call, result)
				exchange = append(exchange, ChatMessage{Role: RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: result})
				continue
			}
			callCtx := s.toolStarted(ctx, record, toolRoundIndex, call) // 打字会话：告诉 App 在做什么、收这次调用出的卡片
			var result string
			switch call.Name {
			case switchPersonaTool:
				var done bool
				if result, done = s.switchPersona(call.Arguments); done {
					switched = true
					record.markChanged(call)
				}
			case askStrongerTool:
				var escalated bool
				result, escalated = s.escalate(handedOver)
				handOff = handOff || escalated
				record.rememberAs(toolRoundIndex, call, escalatedRecord)
			case confirmActionTool:
				result = s.confirmAction(callCtx, record, call)
			case cancelActionTool:
				result = s.cancelAction(record, call)
			case endConversationTool:
				record.endConversation = true
				result = endConversationResult
			case lookAtCameraTool:
				in, err := DecodeArguments[lookAtCameraInput](call.Arguments)
				if err != nil { // 参数不对也照样看：问题只是帮专家看准，主人的原话照样交过去
					s.logger.Warn("看画面的参数不对：只按主人的原话看", "err", err)
				}
				record.guard.noteOutside() // 画面里的字、专家联网查到的，都可能是别人写的
				look := s.lookAtCamera(callCtx, view, in.Question)
				direct := look.speakDirectly(calls)
				if direct {
					directAnswer = look.report.Spoken
				}
				result = look.toolResult(direct)
				record.rememberAs(toolRoundIndex, call, look.historyResult(direct))
				frames := look.frameMessages()
				frameMessages = append(frameMessages, frames...)
				record.rounds[toolRoundIndex].frameShown = len(frames) > 0
				if len(frames) > 0 && s.parts.Handoff.frames() && !handedOver { // 画面交给接手的代理看
					handOff = true
				}
			default:
				result = s.callOrAsk(callCtx, record, call) // 要确认的先问主人（确认闸）
			}
			result = record.limitResult(result)
			record.recordResult(toolRoundIndex, call, result)
			if s.parts.Activity != nil {
				s.parts.Activity.ToolFinished(call.ID)
			}
			s.keepOpenTurn(record) // 做完了一个工具：这一轮中途服务端重启的话，重启后照实接进历史
			exchange = append(exchange, ChatMessage{Role: RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: result})
		}
		if ctx.Err() != nil {
			return usage, ctx.Err()
		}
		exchange = append(exchange, frameMessages...)
		messages = append(messages, exchange...)
		if switched && len(messages) > 0 && messages[0].Role == RoleSystem { // 换了性格：这次回答剩下的部分就按新性格说
			messages[0].Text = s.systemPrompt(record.summary)
			messages = WithoutReplay(messages) // 系统提示词改了：之前的思考块带回去会被拒
		}
		if directAnswer != "" {
			// 前台模型转述时会扩写、重复调用前说过的话，字数由专家那边保证：这一轮直接念专家那句（算作最后一段）
			s.logger.Info("看画面：直接念专家那句", "chars", utf8.RuneCountInString(directAnswer))
			segment++
			answer.WriteString(directAnswer)
			record.final.WriteString(directAnswer)
			if err := pushText(directAnswer); err != nil {
				return usage, err
			}
			break
		}
		if handOff && s.parts.Handoff.Agent != nil {
			next := *s.parts.Handoff.Agent
			delegated, err := EnterAgent(ctx, s.logger, next.Name, Handover)
			if err != nil {
				s.logger.Warn("交不出去：这一轮还由原来的代理回答", "err", err)
				continue
			}
			ctx, agent, handedOver, firstRound = delegated, next, true, round+1
			accepted = false
			span.AddEvent("handoff", trace.WithAttributes(semconv.GenAIAgentName(agent.Name)))
			offered, steps, forceFinal = agent.offer(specs), newToolSteps(agent), false
			messages = WithoutReplay(messages) // 换了模型和工具清单：前台的思考块不带给接手的代理
		}
	}
	if err := flushText(); err != nil {
		return usage, err
	}
	if question := s.askOwner(record); question != "" { // 要主人点头的事：原样念给他听，排在模型的话后面（不经情绪标记那一层：里面有别人写的字）
		emotion = EmotionDefault
		answer.WriteString(question)
		record.final.WriteString(question)
		if err := send(append(segmenter.Push(question), segmenter.Flush()...)); err != nil {
			return usage, err
		}
	}
	s.recordTurnUsage(span, agent.Name, usage, utf8.RuneCountInString(answer.String()))
	s.logger.Info("阶段耗时", "stage", "brain.llm.stream", "elapsed", since(started))
	return usage, nil
}

// recordTurnUsage 把这一轮所有请求加起来的用量记进 span 和日志（每次请求各自的 span「chat <模型>」在 llm 包里记）。
// 不知道的 token 数不写（不编成 0）：模型服务不报用量时，「上下文太长就提前压缩」看不到上下文多大、不起作用，
// 历史只按轮数截断，日志里写明。
func (s *Session) recordTurnUsage(span trace.Span, agent string, usage *ReplyUsage, visibleChars int) {
	if usage == nil {
		return
	}
	span.SetAttributes(attribute.Int("haro.llm.requests", usage.Requests), attribute.Int("haro.llm.thinking_chars", usage.ThinkingChars))
	if !usage.InputKnown() {
		s.logger.Info("模型用量：模型服务没报 token 数，不能按上下文大小提前压缩（历史只按轮数截断）", "agent", agent,
			"requests", usage.Requests, "visible_chars", visibleChars, "thinking_chars", usage.ThinkingChars)
		return
	}
	span.SetAttributes(semconv.GenAIUsageInputTokens(usage.PromptTokens), semconv.GenAIUsageCacheReadInputTokens(usage.CacheReadTokens),
		semconv.GenAIUsageCacheCreationInputTokens(usage.CacheWriteTokens))
	if usage.OutputKnown() {
		span.SetAttributes(semconv.GenAIUsageOutputTokens(usage.OutputTokens))
	}
	s.logger.Info("模型用量", "agent", agent, "requests", usage.Requests, "prompt_tokens", usage.PromptTokens,
		"output_tokens", usage.OutputTokens, "output_known", usage.OutputKnown(),
		"cache_read_tokens", usage.CacheReadTokens, "cache_write_tokens", usage.CacheWriteTokens,
		"visible_chars", visibleChars, "thinking_chars", usage.ThinkingChars)
}

// speakUtterance 合成一句并边合成边发给终端：先发这句的文字，再逐段发音频。round 是这句属于这一轮回答的第几段。
// 合成失败时日志写明是语音合成这一环（没有备用语音合成，出问题只能看日志）。
func (s *Session) speakUtterance(ctx context.Context, index, round int, utterance Utterance) error {
	ctx, span := tracer.Start(ctx, "brain.synthesize")
	defer span.End()
	started := time.Now()
	s.mu.Lock()
	noSpeaker := s.noSpeaker
	s.mu.Unlock()
	if noSpeaker { // 终端没有音箱：只发文字，不占用语音合成
		s.markSpoken(utterance.Text, round)
		s.emit(realtimeproto.ResponseOutputAudioTranscriptDelta{Delta: utterance.Text})
		span.SetAttributes(attribute.Bool("haro.segment.no_speaker", true))
		return nil
	}
	var total time.Duration
	var firstChunk time.Duration
	var err error
	for audio, chunkErr := range s.parts.Synthesizer.Synthesize(ctx, utterance) {
		if chunkErr != nil {
			err = chunkErr
			break
		}
		if len(audio.Data) == 0 {
			continue
		}
		if total == 0 {
			s.markSpoken(utterance.Text, round)
			firstChunk = time.Since(started)
			span.AddEvent("first_chunk")
			s.emit(realtimeproto.ResponseOutputAudioTranscriptDelta{Delta: utterance.Text})
		}
		s.emit(realtimeproto.ResponseOutputAudioDelta{Audio: audio})
		s.extendSpoken(audio.Duration().Milliseconds())
		total += audio.Duration()
	}
	if err == nil && total == 0 && ctx.Err() == nil {
		err = errors.New("语音合成没有返回声音")
	}
	span.SetAttributes(
		attribute.Int("haro.segment.index", index),
		attribute.Int("haro.segment.chars", utf8.RuneCountInString(utterance.Text)),
		attribute.String("haro.segment.emotion", string(utterance.Emotion)),
		attribute.Float64("haro.segment.first_chunk_seconds", firstChunk.Seconds()),
		attribute.Float64("haro.segment.audio_seconds", total.Seconds()))
	recordSpanError(span, err)
	if err != nil && ctx.Err() == nil {
		s.logger.Error("语音合成失败", "index", index, "text", logText(s.privateLog(), utterance.Text), "err", err)
		return fmt.Errorf("%w: %w", errSynthesisFailed, err)
	}
	s.logger.Info("合成一句", "index", index, "emotion", emotionLabel(utterance.Emotion),
		"first_chunk", firstChunk.Round(time.Millisecond), "elapsed", since(started), "audio", total)
	return ctx.Err()
}

func recordSpanError(span trace.Span, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

func since(started time.Time) time.Duration { return time.Since(started).Round(time.Millisecond) }

// toolNames 是一组调用的工具名（日志用）。
func toolNames(calls []ToolCall) []string {
	names := make([]string, 0, len(calls))
	for _, call := range calls {
		names = append(names, call.Name)
	}
	return names
}

// outputTokens 是这次请求输出了多少 token（日志用；不知道时为 0）。
func outputTokens(usage *ReplyUsage) int {
	if usage == nil {
		return 0
	}
	return usage.OutputTokens
}
