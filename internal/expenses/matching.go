package expenses

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 小票和先前记过的账是不是同一次消费：金额、日期由代码先筛，意思由模型判断（「午饭」和一张拉面店的小票）。

// matchTool 是代理「认小票」交回判断用的工具（只在这里定义一处；正文里用 {{.MatchTool}} 引用）。
const matchTool = "match_receipt"

// MatchPromptValues 是代理「认小票」正文里引用的值。
func MatchPromptValues() map[string]any { return map[string]any{"MatchTool": matchTool} }

// matchTool 的 verdict 的几种写法（只在这里定义一处；别的写法当成拿不准）。
const (
	verdictSame      = "same"
	verdictDifferent = "different"
	verdictUnsure    = "unsure"
)

type matchInput struct {
	Verdict string `json:"verdict" jsonschema:"same = 这张小票就是其中一笔（number 写是哪一笔）；different = 哪一笔都不是；unsure = 拿不准，或者不止一笔像"`
	Number  int    `json:"number,omitempty" jsonschema:"same 时：是第几笔（清单里的编号，从 1 数）"`
}

var matchSpec = brain.ToolSpec{Name: matchTool, Parameters: brain.ParametersFor[matchInput](), Description: "交回判断。看完一定要调用一次。"}

// Matcher 认一张读好的小票和 recorded（金额、币种一样，日子差不多的几笔账）里的哪一笔是同一次消费（AgentMatcher 实现）。
// 拿不准时返回零值。
type Matcher interface {
	Match(ctx context.Context, draft Draft, recorded []Expense) (Matching, error)
}

// AgentMatcher 用代理「认小票」判断。Location 是写时间用的时区。
type AgentMatcher struct {
	Agent    brain.Agent
	Location *time.Location
}

// Match 实现 Matcher：小票和几笔账写成文字、编上号，它用 match_receipt 按编号交回。
func (m AgentMatcher) Match(ctx context.Context, draft Draft, recorded []Expense) (Matching, error) {
	var request strings.Builder
	total := draft.Total + " " + draft.Currency
	request.WriteString("小票：" + m.line(draft.Merchant, draft.SpentAt, total, draftNames(draft), draft.PaymentMethod, draft.Note) + "\n\n已经记过的：\n")
	for i, expense := range recorded {
		origin := "，主人口头说的或手写的"
		if expense.ReceiptID != "" {
			origin = "，照另一张小票记的"
		}
		var names []string
		for _, item := range expense.Items {
			names = append(names, cmp.Or(item.PlainName, item.Name))
		}
		fmt.Fprintf(&request, "%d. %s%s\n", i+1, m.line(expense.Merchant, &expense.SpentAt, expense.Total.String(), names, expense.PaymentMethod, expense.Note), origin)
	}
	reply, err := brain.CollectReply(ctx, m.Agent.Model, brain.ChatRequest{Tools: []brain.ToolSpec{matchSpec},
		Messages: []brain.ChatMessage{{Role: brain.RoleSystem, Text: m.Agent.Instructions}, {Role: brain.RoleUser, Text: request.String()}}})
	if err != nil {
		return Matching{}, err
	}
	for _, call := range reply.ToolCalls {
		if call.Name != matchTool { // 执行方自己守门：只认给了它的工具
			continue
		}
		input, err := brain.DecodeArguments[matchInput](call.Arguments)
		if err != nil {
			return Matching{}, fmt.Errorf("代理交回的判断不对: %w", err)
		}
		switch {
		case input.Verdict == verdictDifferent:
			return Matching{RuledOut: expenseIDsOf(recorded)}, nil
		case input.Verdict == verdictSame && input.Number >= 1 && input.Number <= len(recorded):
			return Matching{Same: recorded[input.Number-1].ID}, nil
		}
		return Matching{}, nil
	}
	return Matching{}, errors.New("代理没有交回判断（没调用 " + matchTool + "）")
}

// line 是给模型看的一笔：店名、时间、金额，买了什么（最多几样），付款方式，说明。
func (m AgentMatcher) line(merchant string, spent *time.Time, total string, items []string, payment, note string) string {
	parts := []string{fmt.Sprintf("%q", merchant)}
	if spent != nil {
		parts = append(parts, spent.In(cmp.Or(m.Location, time.Local)).Format("2006-01-02 15:04"))
	}
	parts = append(parts, total)
	if len(items) > 0 {
		parts = append(parts, fmt.Sprintf("买了 %q（一共 %d 样）", items[:min(len(items), matchItems)], len(items)))
	}
	if payment != "" {
		parts = append(parts, fmt.Sprintf("付款 %q", payment))
	}
	if note != "" {
		parts = append(parts, fmt.Sprintf("说明 %q", note))
	}
	return strings.Join(parts, "，")
}

// matchItems 是给模型看的明细最多几样：认得出是什么店、买的哪一类就够了。定值
const matchItems = 10

func draftNames(draft Draft) []string {
	var names []string
	for _, item := range draft.Items {
		names = append(names, cmp.Or(item.PlainName, item.Name))
	}
	return names
}

// judge 问模型 recorded 里哪一笔和这张小票是同一次消费。没有像的不用问；太多笔、没有 Matcher、没答出来时当成拿不准。花费算交小票的人。
func (s *Service) judge(ctx context.Context, receipt Receipt, recorded []Expense) Matching {
	if len(recorded) == 0 || len(recorded) > maxMatches || s.matcher == nil {
		return Matching{}
	}
	ctx, cancel := context.WithTimeout(brain.WithBillingPerson(ctx, receipt.Person), matchTimeout)
	defer cancel()
	matching, err := s.matcher.Match(ctx, *receipt.Draft, recorded)
	if err != nil {
		s.logger.Warn("没认出来小票和记过的账是不是同一笔：留给主人看", "receipt", receipt.ID, "expenses", len(recorded), "err", err)
		return Matching{}
	}
	s.logger.Info("认过小票和记过的账是不是同一笔", "receipt", receipt.ID, "expenses", len(recorded), "same", matching.Same, "ruled_out", len(matching.RuledOut))
	return matching
}

// judgement 记着模型看过哪几笔账、怎么说。
type judgement struct {
	seen     []string
	asked    bool
	matching Matching
}

// of 是对 recorded 的判断：和上次看的是同样几笔时用上次的，不然再问（ask）。
func (j *judgement) of(recorded []Expense, ask func() Matching) Matching {
	if ids := expenseIDsOf(recorded); !j.asked || !slices.Equal(ids, j.seen) {
		j.seen, j.asked, j.matching = ids, true, ask()
	}
	return j.matching
}
