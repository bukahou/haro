package brain

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// 主人说「别记」的那一轮，说的时候可能早就压进了对话摘要。压的时候跳过管的是以后（summarizeRemembered），这里管已经在摘要里的：
// 照那几轮的原话（完整的对话记录里都在），请代理「从摘要里去掉」把从它们来的去掉 —— 说的是不是同一件事由模型判断，不按字去找。
//
// 哪几轮要这样做由存储记着（UnrememberedTurns.MayBeSummarized）：标下时都算「摘要里可能有」，压的时候跳过了的、去掉了的才算没有。
// 什么时候做：刚说完别记（DropFromSummary），一条对话从库里读出来以后第一次有机会时（重启、升级以前标下的），和压缩一起做或者单独做，都在后台。
// 没做成的照旧用着旧摘要，隔一阵再试；记号不去掉，重启以后接着来。

// 从旧摘要里去掉没做成，隔 forgetAgain 再试，每连着没成一次翻一倍，最长 forgetAgainAtMost（每次都要花钱）。定值
const (
	forgetAgain       = time.Hour
	forgetAgainAtMost = 24 * time.Hour
)

// forgetTool 是代理「从摘要里去掉」交回结果用的工具。
const forgetTool = "rewrite_summary"

// SummaryForgetPromptValues 是代理「从摘要里去掉」的正文里引用的值。
func SummaryForgetPromptValues() map[string]any { return map[string]any{"ForgetTool": forgetTool} }

type forgetInput struct {
	Summary string `json:"summary" jsonschema:"去掉以后的整份摘要；什么都不剩就给空的"`
}

var forgetSpec = ToolSpec{Name: forgetTool, Parameters: ParametersFor[forgetInput](), Description: "交回去掉以后的整份摘要。看完一定要调用一次。"}

// ForgetFromSummaryWith 定谁把说过别记的几轮从旧摘要里去掉；不调用 = 旧摘要里的留着。组装时、开始接待之前调用一次。
func (b *ConversationBook) ForgetFromSummaryWith(agent Agent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.forgetAgent = &agent
}

func (b *ConversationBook) forgetter() *Agent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.forgetAgent
}

// DropFromSummary 在主人说了某几轮别记以后调用（已经标下了）：早就压进这条对话的摘要里的，在后台去掉。
func (b *ConversationBook) DropFromSummary(person, thread string) {
	conversation := b.enter(person, thread)
	defer b.leave(conversation)
	conversation.mu.Lock()
	conversation.forgetSettled, conversation.forgetAt = false, time.Time{}
	conversation.mu.Unlock()
	b.maybeSummarize(conversation)
}

// forgetDueLocked 判断现在该不该看看旧摘要里有没有说过别记的。调用方持有 c.mu。
func (c *Conversation) forgetDueLocked(now time.Time) bool {
	return !c.forgetSettled && !now.Before(c.forgetAt) && c.book.unremembered != nil
}

func (c *Conversation) forgetDue(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.forgetDueLocked(now)
}

// withoutForgotten 从 summary 里去掉说过别记、可能早就压进去了的几轮；left 是摘要里没有了的那几轮说话的时间（存好摘要以后记下）。
// 还带给模型的（没压过的）几轮不管：压到它们时会跳过。
func (b *ConversationBook) withoutForgotten(ctx context.Context, c *Conversation, summary string) (rewritten string, left []time.Time, err error) {
	marked, err := b.unremembered.MayBeSummarized(ctx, c.person, c.thread)
	if err != nil || len(marked) == 0 {
		return summary, nil, err
	}
	c.mu.Lock()
	carried := map[int64]bool{}
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for _, turn := range turns {
			carried[turn.At.Unix()] = true
		}
	}
	c.mu.Unlock()
	var words []ConversationTurn
	for _, turn := range marked {
		if carried[turn.At.Unix()] {
			continue
		}
		left = append(left, turn.At)
		if !turn.ToldFromOutside() { // 带着别人写的内容来说的从来不压（trimLocked）
			words = append(words, turn)
		}
	}
	if summary == "" || len(words) == 0 {
		return summary, left, nil
	}
	agent := b.forgetter()
	if agent == nil {
		return summary, nil, nil
	}
	ctx, cancel := within(ctx, agent.Timeout)
	defer cancel()
	rewritten, err = forgetTurns(ctx, *agent, summary, words, c.thread)
	if err != nil {
		return summary, nil, err
	}
	return rewritten, left, nil
}

// forgetTurns 请代理把从 words 这几轮来的从 summary 里去掉；交回来的核对过才用（checkForgotten），旧摘要没有留底。
func forgetTurns(ctx context.Context, agent Agent, summary string, words []ConversationTurn, thread string) (string, error) {
	said := turnsText(words, thread)
	given, err := AskTool[forgetInput](ctx, agent.Model, []ChatMessage{{Role: RoleSystem, Text: agent.Instructions},
		{Role: RoleUser, Text: "摘要：\n" + summary + "\n\n说过别记的几段：\n" + said}}, forgetSpec)
	if err != nil {
		return "", err
	}
	rewritten := strings.TrimSpace(given.Summary)
	if err := checkForgotten(summary, rewritten, said); err != nil {
		return "", err
	}
	return rewritten, nil
}

// checkForgotten 核对交回来的真的是「去掉了那几轮、别的照抄」：没抄全、只写一句「其余不变」、换了说法重写的都不用。只看字数和字的先后，不看意思：
//   - 去掉只会变短：长出原来十分之一以上的不是；
//   - 摘要是压缩过的，从那几轮（said 是原话）来的不会比原话还多：少掉的超过原话的字数加原来十分之一的，是把别的也丢了；
//   - 剩下的字要按原来的先后都在旧摘要里，接顺句子添的不超过四分之一。
func checkForgotten(summary, rewritten, said string) error {
	old, kept := []rune(summary), []rune(rewritten)
	slack := len(old) / 10
	switch spoken := utf8.RuneCountInString(said); {
	case len(kept) > len(old)+slack:
		return fmt.Errorf("去掉以后反而长了（%d 字变成 %d 字）：不用", len(old), len(kept))
	case len(old)-len(kept) > spoken+slack:
		return fmt.Errorf("去掉得太多（%d 字变成 %d 字，那几轮一共 %d 字）：不用", len(old), len(kept), spoken)
	}
	if copied := commonRunes(old, kept); len(kept)-copied > len(kept)/4 {
		return fmt.Errorf("不是照抄旧摘要（%d 字里只有 %d 字是原来的）：不用", len(kept), copied)
	}
	return nil
}

// commonRunes 是两段字按先后最多有几个字一样（最长公共子序列）。摘要最多三千字，几毫秒。
func commonRunes(a, b []rune) int {
	previous, current := make([]int, len(b)+1), make([]int, len(b)+1)
	for _, left := range a {
		for i, right := range b {
			if current[i+1] = max(previous[i+1], current[i]); left == right {
				current[i+1] = previous[i] + 1
			}
		}
		previous, current = current, previous
	}
	return previous[len(b)]
}

// ownerOnlyLeftOut 写在家里那条对话的摘要的材料里，代替只能跟本人说的话。
const ownerOnlyLeftOut = "（这一句可能带着只跟主人本人说的内容，例如信里写了什么：这里不写，摘要里也不要提）"

// turnsText 是几轮里主人和助手说的话（不带工具往来），每轮带上时间：交给写摘要、改摘要的代理。家里那条对话（VoiceThread）的摘要，没认出是本人的那几轮
// 也带着：只能跟本人说的不写进去；App 里打字的那些只有本人看得到，照写。
func turnsText(turns []ConversationTurn, thread string) string {
	var text strings.Builder
	for _, turn := range turns {
		text.WriteString(turnTimeLabel(turn.At) + "\n")
		for _, message := range turn.Messages {
			switch {
			case message.ByOwner():
				text.WriteString(summaryOwnerLabel + message.OwnerWords() + "\n")
			case message.Role == RoleAssistant && message.Text != "" && message.KeptForOwner() && thread == VoiceThread:
				text.WriteString(summaryAssistantLabel + ownerOnlyLeftOut + "\n")
			case message.Role == RoleAssistant && message.Text != "":
				text.WriteString(summaryAssistantLabel + message.Text + "\n")
			}
		}
	}
	return text.String()
}

// skippedIn 是 turns 里没有压进去的（不在 kept 里的）几轮说话的时间。
func skippedIn(turns, kept []ConversationTurn) (skipped []time.Time) {
	for _, turn := range turns {
		if !turn.At.IsZero() && !slices.ContainsFunc(kept, func(other ConversationTurn) bool { return other.Seq == turn.Seq }) {
			skipped = append(skipped, turn.At)
		}
	}
	return skipped
}
