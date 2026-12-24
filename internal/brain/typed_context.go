package brain

import (
	"context"
	"encoding/json"
	"math"
	"time"
	"unicode"
)

// App 里打字的对话（VoiceThread 以外的）怎么压缩、什么时候从内存里拿掉。语音那条照旧：按轮数、上下文大小、闲置压缩，
// 只留最近两轮，摘要几百字 —— 它要开口快，隔一阵多半换了话题；打字的话题常常隔几天接着聊，要记得住细节：
//   - 不因为闲着压缩，只在放不下（一次请求的输入到了 Options.CompactContextTokens）时压缩；
//   - 压缩时按大小留最近的原文，更早的写成一份长一些的摘要。
//
// 数字集中在这里。
const (
	// typedKeepTokens 是压缩后留多少最近的原文（token）。定值：大约两万个汉字，几十轮；加上系统提示词、工具定义（一万上下）和摘要，
	// 离门槛（默认 8 万）还有一半多，不会没聊几轮又压一次
	typedKeepTokens = 30_000
	// typedSummaryChars 是这种摘要最多几个字，经 TypedSummaryPromptValues 写进代理「打字对话的摘要」的提示词
	typedSummaryChars = 1500
	// typedIdleInMemory 是一条打字的对话闲多久就从内存里拿掉（库里的不动，再说话时读回来）；evictEvery 是多久看一次。定值
	typedIdleInMemory = 30 * time.Minute
	evictEvery        = time.Minute
	// 估 token 用的：汉字、假名、谚文这类一个字几个 token，别的（字母、数字、空格）一个字符几个 token。
	// 后一个来自官方文档（100 万 token 约合 250 万个 Unicode 字符）；前一个没有官方数字，往多估：估多了只是少留几轮
	tokensPerWideRune   = 1.5
	tokensPerNarrowRune = 0.4
	// messageOverheadTokens 是一条消息的角色、分隔大约占多少
	messageOverheadTokens = 8
)

// TypedSummaryPromptValues 是代理「打字对话的摘要」的提示词里引用的值。
func TypedSummaryPromptValues() map[string]any {
	return map[string]any{"SummaryChars": typedSummaryChars}
}

// typed 判断这是不是打字的对话（App 里新建的）。
func (c *Conversation) typed() bool { return c.thread != VoiceThread }

// summaryLimit 是这条对话的摘要最多几个字。
func (c *Conversation) summaryLimit() int {
	if c.typed() {
		return typedSummaryChars
	}
	return summaryChars
}

// EstimateTokens 估这段文字大约多少 token（往多估，见上）。
func EstimateTokens(text string) int {
	tokens := 0.0
	for _, r := range text {
		if r >= 0x2E80 && unicode.IsPrint(r) {
			tokens += tokensPerWideRune
		} else {
			tokens += tokensPerNarrowRune
		}
	}
	return int(math.Ceil(tokens))
}

// estimatedTokens 估这一轮带给模型时大约多少 token（不再带给模型的工具结果、图不算）。
func (t ConversationTurn) estimatedTokens() int {
	messages, tokens := t.Messages, 0
	if t.ResultsWithheld {
		messages, _ = withoutToolResults(messages, 0)
	}
	for _, message := range messages {
		if t.PicturesWithheld {
			message = withoutPictures(message)
		}
		tokens += EstimateMessageTokens(message)
	}
	most, _ := loadOf(t.files())
	return tokens + most
}

// EstimatedContext 估一个人的一条对话带给模型时大约多少 token（历史和摘要，不含系统提示词、工具定义）；没有这条对话、没设对话库为 0。
func (b *ConversationBook) EstimatedContext(person, thread string) (int, error) {
	if b.store == nil {
		return 0, nil
	}
	record, ok, err := b.store.LoadConversation(person, thread)
	if err != nil || !ok {
		return 0, err
	}
	tokens := EstimateTokens(record.Summary)
	for _, turns := range [][]ConversationTurn{record.Unsummarized, record.History} { // 还没压进摘要的也照常带着
		for _, turn := range turns {
			tokens += turn.estimatedTokens()
		}
	}
	return tokens, nil
}

// EstimateMessageTokens 估一条消息（文字、图片、带上的文件、工具调用）大约多少 token。
func EstimateMessageTokens(message ChatMessage) int {
	tokens := messageOverheadTokens + EstimateTokens(message.Text) + estimatedPictureTokens(message)
	for _, document := range message.Documents {
		_, most := document.Tokens()
		tokens += most
	}
	for _, call := range message.ToolCalls {
		arguments, _ := json.Marshal(call.Arguments)
		tokens += messageOverheadTokens + EstimateTokens(call.Name) + EstimateTokens(string(arguments))
	}
	return tokens
}

// makeRoomLocked 在上下文到了门槛时把较早的几轮移出窗口、准备压缩：从最近的往前数，留到 typedKeepTokens 为止（最后一轮总是留）。
// 模型服务没报用量时按估的算。调用方持有 c.mu。
func (c *Conversation) makeRoomLocked(contextTokens int, contextUnknown, summarizing bool) {
	threshold := c.book.opts.CompactContextTokens
	if threshold <= 0 {
		return
	}
	if contextUnknown {
		for _, turns := range [][]ConversationTurn{c.unsummarized, c.history} {
			for _, turn := range turns {
				contextTokens += turn.estimatedTokens()
			}
		}
	}
	if contextTokens < threshold {
		return
	}
	keep, kept := 0, 0
	for i := len(c.history) - 1; i >= 0; i-- {
		tokens := c.history[i].estimatedTokens()
		if keep > 0 && kept+tokens > typedKeepTokens {
			break
		}
		keep, kept = keep+1, kept+tokens
	}
	c.book.logger.Info("打字的对话放不下了：较早的几轮移出窗口、压缩", "person", c.person, "context_tokens", contextTokens, "threshold", threshold,
		"moved_turns", len(c.history)-keep, "kept_turns", keep, "kept_tokens_estimated", kept)
	c.trimLocked(keep, summarizing)
	c.compacted = summarizing && len(c.unsummarized) > 0
}

// enter 取出一条对话用（没有就读出来）：用着的时候不会从内存里拿掉，用完要 leave。
func (b *ConversationBook) enter(person, thread string) *Conversation {
	for {
		conversation := b.ConversationIn(person, thread)
		b.mu.Lock()
		if conversation.detached || b.byKey[conversationKey{person: conversation.person, thread: thread}] == conversation {
			conversation.users++
			b.mu.Unlock()
			return conversation
		}
		b.mu.Unlock() // 取出来、占住之前正好被拿掉：重新读
	}
}

// hold 占着一条已经拿到的对话（也要 leave）。
func (b *ConversationBook) hold(conversation *Conversation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	conversation.users++
}

// leave 说明这一处用完了。
func (b *ConversationBook) leave(conversation *Conversation) {
	b.mu.Lock()
	defer b.mu.Unlock()
	conversation.users--
	conversation.lastUsed = time.Now()
}

// RunEviction 在后台把闲了很久的打字对话从内存里拿掉，直到 ctx 结束。语音那条每人只有一份、终端一直连着，不拿。
func (b *ConversationBook) RunEviction(ctx context.Context) {
	ticker := time.NewTicker(evictEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			b.evictIdle(now)
		}
	}
}

// evictIdle 拿掉到 now 为止闲了 typedIdleInMemory 以上、没有人在用的打字对话。上次没存进库的先补存，存进了下次再拿掉。
func (b *ConversationBook) evictIdle(now time.Time) {
	if b.store == nil { // 只在内存里：拿掉就没了
		return
	}
	var unsaved []*Conversation
	evicted := 0
	b.mu.Lock()
	for key, conversation := range b.byKey {
		switch {
		case !conversation.typed(), conversation.users > 0, now.Sub(conversation.lastUsed) < typedIdleInMemory:
		case conversation.saveFailed.Load():
			unsaved = append(unsaved, conversation)
		default:
			delete(b.byKey, key)
			evicted++
		}
	}
	left := len(b.byKey)
	b.mu.Unlock()
	for _, conversation := range unsaved {
		b.save(conversation)
	}
	if evicted > 0 {
		b.logger.Info("闲了很久的打字对话从内存里拿掉（库里的不动）", "evicted", evicted, "in_memory", left)
	}
}
