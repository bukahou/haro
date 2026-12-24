package brain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"
)

// 滚动摘要（v5 R4 b）：只留最近 MaxHistoryTurn 轮会忘事；掉出窗口的对话攒够一批，
// 在后台交给代理「摘要」（子任务）压成一小段摘要，之后每轮放进系统提示词。成本几乎不涨：只在有对话掉出窗口时多一次小调用。
// 还没压进摘要的那几轮照常带着（不会出现「刚掉出去、摘要还没写」的空档）。怎么写摘要在它的定义里（系统提示词）。

const (
	summaryBatch = 3 // 掉出窗口的对话攒够几轮压一次
	// summaryChars 是语音那条对话的摘要的字数上限（打字的见 typedSummaryChars）：经 SummaryPromptValues 写进代理「摘要」的提示词（{{.SummaryChars}}）。
	// 写到它的 summaryHardFactor 倍以上时不截断（会截在句子中间），请它压短一次；还超就不用，留着旧摘要下次再压，免得越滚越长
	summaryChars      = 300
	summaryHardFactor = 2
)

// 交给代理「摘要」的对话里，主人和助手说的话前面的标签。
const (
	summaryOwnerLabel     = "主人："
	summaryAssistantLabel = "助手："
)

// SummaryPromptValues 是代理「摘要」的提示词里引用的值。
func SummaryPromptValues() map[string]any { return map[string]any{"SummaryChars": summaryChars} }

// SummarizeWith 开启滚动摘要：交给 agent 压缩（它的模型已按自己的用途记账）。不调用 = 掉出窗口的对话直接丢掉（旧行为）。
func (b *ConversationBook) SummarizeWith(agent Agent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.summaryAgent = &agent
}

// SummarizeTypedWith 另定写打字对话的摘要的代理（留得更多、写得更长，见 typed_context.go）；不调用 = 和语音的用同一个。
func (b *ConversationBook) SummarizeTypedWith(agent Agent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.typedSummary = &agent
}

// UnrememberedTurns 说得出一条对话里主人说过别记的是哪几轮：按说话的时间（Unix 秒；conversationstore.SQLiteStore 实现）。
type UnrememberedTurns interface {
	Unremembered(ctx context.Context, person, thread string) (map[int64]bool, error)
}

// SkipUnremembered 让压摘要时跳过主人说过别记的几轮（语音那条对话一直接着，压进去等于一直记得）。组装时、开始接待之前调用一次。
// 还没压缩的时候它们照常带给模型，接着聊得上。
func (b *ConversationBook) SkipUnremembered(turns UnrememberedTurns) { b.unremembered = turns }

// remembered 是 turns 里能压进摘要的，去掉主人说过别记的。
func (b *ConversationBook) remembered(ctx context.Context, c *Conversation, turns []ConversationTurn) ([]ConversationTurn, error) {
	if b.unremembered == nil {
		return turns, nil
	}
	marked, err := b.unremembered.Unremembered(ctx, c.person, c.thread)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(turns), func(turn ConversationTurn) bool { return !turn.At.IsZero() && marked[turn.At.Unix()] }), nil
}

// summarizeRemembered 把 turns 里能记的压进 previous。写的这一会儿主人又说了别记的，那份不要，重新写；都是别记的，摘要不变。
func (b *ConversationBook) summarizeRemembered(ctx context.Context, c *Conversation, agent Agent, previous string, turns []ConversationTurn) (string, error) {
	kept, err := b.remembered(ctx, c, turns)
	for err == nil && len(kept) > 0 {
		var summary string
		if summary, err = summarizeTurns(ctx, b.logger, agent, previous, kept, c.summaryLimit()); err != nil {
			return "", err
		}
		var still []ConversationTurn
		if still, err = b.remembered(ctx, c, kept); err == nil && len(still) == len(kept) {
			if summary == "" {
				return "", errEmptySummary
			}
			return summary, nil
		}
		kept = still
	}
	return previous, err
}

var errEmptySummary = errors.New("摘要是空的")

// summarizerOf 是写这条对话的摘要的代理；没开摘要时为 nil。
func (b *ConversationBook) summarizerOf(c *Conversation) *Agent {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.typed() && b.summaryAgent != nil && b.typedSummary != nil {
		return b.typedSummary
	}
	return b.summaryAgent
}

func (b *ConversationBook) summarizer() *Agent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.summaryAgent
}

// maybeSummarize 在掉出窗口的对话攒够一批、且这份对话没有正在压缩时，在后台压一次（不写盘的对话不压）。
func (b *ConversationBook) maybeSummarize(c *Conversation) {
	agent := b.summarizerOf(c)
	if agent == nil || c.detached {
		return
	}
	c.mu.Lock()
	if c.summarizing || len(c.unsummarized) == 0 || (len(c.unsummarized) < summaryBatch && !c.compacted) {
		c.mu.Unlock()
		return
	}
	c.summarizing, c.compacted = true, false
	previous, batch := c.summary, append([]ConversationTurn(nil), c.unsummarized...)
	c.mu.Unlock()

	b.mu.Lock() // 和 Close 排开：它开始等之后不再有新的
	stopped := b.lifetime.Err() != nil
	if !stopped {
		b.summaries.Add(1)
		c.users++ // 写好、存好之前不能从内存里拿掉
	}
	b.mu.Unlock()
	if stopped {
		return
	}
	go func() {
		defer b.summaries.Done()
		defer b.leave(c)
		ctx, cancel := context.WithCancel(b.lifetime)
		if agent.Timeout > 0 { // 一次压缩最多等多久（定义里的 timeout）
			ctx, cancel = context.WithTimeout(b.lifetime, agent.Timeout)
		}
		defer cancel()
		summary, err := b.summarizeRemembered(WithBillingPerson(ctx, c.person), c, *agent, previous, batch) // 花费算这条对话的人
		c.mu.Lock()
		c.summarizing = false
		if err != nil {
			c.summaryFailed++
		} else {
			c.summary, c.summaryFailed = summary, 0
			// 按编号去掉压进去的：压缩期间又掉出来的留到下一批；攒得太多时最早的几轮已经被丢掉（trimLocked），按位置去会去错
			last := batch[len(batch)-1].Seq
			c.unsummarized = slices.DeleteFunc(c.unsummarized, func(turn ConversationTurn) bool { return turn.Seq <= last })
		}
		c.mu.Unlock()
		if err != nil {
			b.logger.Log(b.lifetime, UpkeepLogLevel(err), "对话摘要没写成（下次再试；这几轮先照常带着）", "person", c.person, "err", err)
			return
		}
		b.logger.Info("对话摘要已更新", "person", c.person, "turns", len(batch), "chars", utf8.RuneCountInString(summary))
		b.save(c)
	}()
}

// summarizeTurns 把旧摘要和掉出窗口的几轮交给代理「摘要」压成新摘要（只看用户与助手的话，不看工具往来；每轮带上时间）。
// limit 是最多几个字。
func summarizeTurns(ctx context.Context, logger *slog.Logger, agent Agent, previous string, turns []ConversationTurn, limit int) (string, error) {
	ctx, err := EnterAgent(ctx, logger, agent.Name, Subtask)
	if err != nil {
		return "", err
	}
	var transcript strings.Builder
	for _, turn := range turns {
		transcript.WriteString(turnTimeLabel(turn.At) + "\n")
		for _, message := range turn.Messages {
			switch {
			case message.ByOwner():
				transcript.WriteString(summaryOwnerLabel + message.OwnerWords() + "\n")
			case message.Role == RoleAssistant && message.Text != "":
				transcript.WriteString(summaryAssistantLabel + message.Text + "\n")
			}
		}
	}
	if previous == "" {
		previous = "（还没有）"
	}
	messages := []ChatMessage{
		{Role: RoleSystem, Text: agent.Instructions},
		{Role: RoleUser, Text: "旧摘要：\n" + previous + "\n\n新的对话：\n" + transcript.String()},
	}
	reply, err := CollectReply(ctx, agent.Model, ChatRequest{Messages: messages})
	if err != nil { // 包括写到一半到了输出上限：半份摘要不用，留着旧摘要和没压进去的对话，下次再压
		return "", err
	}
	text := strings.TrimSpace(reply.Text)
	if utf8.RuneCountInString(text) <= limit*summaryHardFactor {
		return text, nil
	}
	messages = append(messages, ChatMessage{Role: RoleAssistant, Text: text},
		ChatMessage{Role: RoleUser, Text: fmt.Sprintf("太长了：压到 %d 字以内，只输出摘要本身。", limit)})
	if reply, err = CollectReply(ctx, agent.Model, ChatRequest{Messages: messages}); err != nil {
		return "", err
	}
	text = strings.TrimSpace(reply.Text)
	if n := utf8.RuneCountInString(text); n > limit*summaryHardFactor {
		return "", fmt.Errorf("摘要压短后还有 %d 字，超过上限 %d 字的 %d 倍", n, limit, summaryHardFactor)
	}
	return text, nil
}

// summaryNote 是放进系统提示词的摘要段落。
func summaryNote(summary string) string {
	if summary == "" {
		return ""
	}
	return "【之前聊过的（摘要，比下面的对话更早）】\n" + summary
}
