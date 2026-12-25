package brain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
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
	// MayBeSummarized 是说过别记、这条对话的摘要里可能还有的几轮（原话都在，早的在前）；LeftSummary 记下这几轮（按说话的时间）摘要里已经没有了
	MayBeSummarized(ctx context.Context, person, thread string) ([]ConversationTurn, error)
	LeftSummary(ctx context.Context, person, thread string, at []time.Time) error
}

// SkipUnremembered 让压摘要时跳过主人说过别记的几轮（语音那条对话一直接着，压进去等于一直记得）。组装时、开始接待之前调用一次。
// 还没压缩的时候它们照常带给模型，接着聊得上。早就压进去了的见 summary_forget.go。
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

// summarizeRemembered 把 turns 里能记的压进 previous，skipped 是跳过了的几轮说话的时间。写的这一会儿主人又说了别记的，那份不要，重新写；都是别记的，摘要不变。
func (b *ConversationBook) summarizeRemembered(ctx context.Context, c *Conversation, agent Agent, previous string, turns []ConversationTurn) (summary string, skipped []time.Time, err error) {
	kept, err := b.remembered(ctx, c, turns)
	for err == nil && len(kept) > 0 {
		if summary, err = summarizeTurns(ctx, b.logger, agent, previous, kept, c.thread, c.summaryLimit()); err != nil {
			return "", nil, err
		}
		var still []ConversationTurn
		if still, err = b.remembered(ctx, c, kept); err == nil && len(still) == len(kept) {
			if summary == "" {
				return "", nil, errEmptySummary
			}
			return summary, skippedIn(turns, kept), nil
		}
		kept = still
	}
	return previous, skippedIn(turns, kept), err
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

// maybeSummarize 在掉出窗口的对话攒够一批、且这份对话没有正在压缩时，在后台压一次（不写盘的对话不压）；旧摘要里可能有说过别记的，一起去掉
// （没攒够一批也做，见 summary_forget.go）。
func (b *ConversationBook) maybeSummarize(c *Conversation) {
	agent := b.summarizerOf(c)
	if agent == nil || c.detached {
		return
	}
	c.mu.Lock()
	forgetting, enough := c.forgetDueLocked(time.Now()), len(c.unsummarized) >= summaryBatch || len(c.unsummarized) > 0 && c.compacted
	if c.summarizing || !enough && !forgetting {
		c.mu.Unlock()
		return
	}
	c.summarizing, c.forgetSettled = true, true // 写的这一会儿又说了别记的，会改回来
	previous := c.summary
	var batch []ConversationTurn
	if enough {
		c.compacted, batch = false, slices.Clone(c.unsummarized)
	}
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
		ctx := WithBillingPerson(b.lifetime, c.person) // 花费算这条对话的人
		summary, left := previous, []time.Time(nil)
		if forgetting {
			var err error
			if summary, left, err = b.withoutForgotten(ctx, c, previous); err != nil {
				b.logger.Log(b.lifetime, UpkeepLogLevel(err), "说过别记的还没能从对话摘要里去掉（过一阵再试）", "person", c.person, "err", err)
				b.forgetLater(c)
			}
		}
		forgot := summary != previous
		var err error
		if len(batch) > 0 {
			var added string
			var skipped []time.Time
			limited, cancel := within(ctx, agent.Timeout)
			if added, skipped, err = b.summarizeRemembered(limited, c, *agent, summary, batch); err == nil {
				summary, left = added, append(left, skipped...)
			}
			cancel()
		}
		c.mu.Lock()
		c.summarizing = false
		c.summary = summary
		switch {
		case err != nil:
			c.summaryFailed++
		case len(batch) > 0:
			c.summaryFailed = 0
			// 按编号去掉压进去的：压缩期间又掉出来的留到下一批；攒得太多时最早的几轮已经被丢掉（trimLocked），按位置去会去错
			last := batch[len(batch)-1].Seq
			c.unsummarized = slices.DeleteFunc(c.unsummarized, func(turn ConversationTurn) bool { return turn.Seq <= last })
		}
		again := len(batch) == 0 || !c.forgetSettled && c.forgetAt.IsZero() // 只看有没有说过别记的那会儿攒够了一批；写的这一会儿又说了别记的
		c.mu.Unlock()
		if err != nil {
			b.logger.Log(b.lifetime, UpkeepLogLevel(err), "对话摘要没写成（下次再试；这几轮先照常带着）", "person", c.person, "err", err)
		}
		if err == nil && len(batch) > 0 || forgot {
			b.logger.Info("对话摘要已更新", "person", c.person, "turns", len(batch), "forgot", forgot, "chars", utf8.RuneCountInString(summary))
			b.save(c)
		}
		b.recordLeft(ctx, c, left)
		if again {
			b.maybeSummarize(c)
		}
	}()
}

// within 是最多等 limit 的 ctx（代理定义里的 timeout：一次压缩、一次去掉各算各的）；0 = 不限。
func within(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, limit)
}

// forgetLater：旧摘要里说过别记的没去成，隔一阵再试；这一会儿又说了别记的（要马上再来）不改。
func (b *ConversationBook) forgetLater(c *Conversation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.forgetSettled {
		c.forgetSettled, c.forgetAt = false, time.Now().Add(min(forgetAgain<<min(c.forgetFailed, 5), forgetAgainAtMost))
		c.forgetFailed++
	}
}

// recordLeft 记下这几轮摘要里已经没有了；摘要没存进库的不记（重启以后还是旧的那份），下次再看。
func (b *ConversationBook) recordLeft(ctx context.Context, c *Conversation, left []time.Time) {
	if len(left) == 0 || b.unremembered == nil {
		return
	}
	var err error
	if c.saveFailed.Load() {
		err = errors.New("摘要还没存进库")
	} else {
		err = b.unremembered.LeftSummary(context.WithoutCancel(ctx), c.person, c.thread, left)
	}
	if err != nil {
		b.logger.Warn("说过别记的几轮已经不在对话摘要里，没记下（过一阵再看一遍）", "person", c.person, "err", err)
		b.forgetLater(c)
		return
	}
	c.mu.Lock()
	c.forgetFailed = 0
	c.mu.Unlock()
}

// summarizeTurns 把旧摘要和掉出窗口的几轮交给代理「摘要」压成新摘要（只看用户与助手的话，不看工具往来；每轮带上时间）。
// thread 是哪条对话，limit 是最多几个字。
func summarizeTurns(ctx context.Context, logger *slog.Logger, agent Agent, previous string, turns []ConversationTurn, thread string, limit int) (string, error) {
	ctx, err := EnterAgent(ctx, logger, agent.Name, Subtask)
	if err != nil {
		return "", err
	}
	if previous == "" {
		previous = "（还没有）"
	}
	messages := []ChatMessage{
		{Role: RoleSystem, Text: agent.Instructions},
		{Role: RoleUser, Text: "旧摘要：\n" + previous + "\n\n新的对话：\n" + turnsText(turns, thread)},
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
