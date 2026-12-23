package expenses

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 小票和先前记过的账是不是同一次消费，是不是哪条固定支出的单据（「电费」和一张电费单）：金额、币种、日期由代码先筛，意思由模型判断。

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
	Verdict string `json:"verdict" jsonschema:"same = 这张小票就是其中一样（number 写是哪一样）；different = 哪一样都不是；unsure = 拿不准，或者不止一样像"`
	Number  int    `json:"number,omitempty" jsonschema:"same 时：是第几样（清单里的编号，从 1 数）"`
	Not     []int  `json:"not,omitempty" jsonschema:"same、unsure 时：清单里明确不是的那几样的编号；说不准的不写"`
}

var matchSpec = brain.ToolSpec{Name: matchTool, Parameters: brain.ParametersFor[matchInput](), Description: "交回判断。看完一定要调用一次。"}

// Matcher 认一张读好的小票和 recorded（金额、币种一样，日子差不多的几笔账）里的哪一笔是同一次消费，或者是不是 billings 里哪一条固定支出的单据
// （AgentMatcher 实现）。拿不准时 Same 为空。
type Matcher interface {
	Match(ctx context.Context, draft Draft, recorded []Expense, billings []Billing) (Matching, error)
}

// AgentMatcher 用代理「认小票」判断。Location 是写时间用的时区。
type AgentMatcher struct {
	Agent    brain.Agent
	Location *time.Location
}

// Match 实现 Matcher：小票和几样写成文字、编上号，它用 match_receipt 按编号交回。
func (m AgentMatcher) Match(ctx context.Context, draft Draft, recorded []Expense, billings []Billing) (Matching, error) {
	var request strings.Builder
	what := ""
	if draft.Bill {
		what = "（账单、付款通知这类，时间是扣款日、付款期限或者发行日）"
	}
	request.WriteString("小票" + what + "：" + m.line(draft.Merchant, draft.SpentAt, draft.Total+" "+draft.Currency, draftNames(draft), draft.PaymentMethod, draft.Note) + "\n")
	if len(recorded) > 0 {
		request.WriteString("\n已经记过的：\n")
	}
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
	if len(billings) > 0 {
		request.WriteString("\n固定支出：\n")
	}
	for i, billing := range billings {
		slot := billing.Slots[0]
		parts := []string{fmt.Sprintf("%q", billing.Fixed.Name)}
		if billing.Fixed.Note != "" {
			parts = append(parts, fmt.Sprintf("说明 %q", billing.Fixed.Note))
		}
		if slot.Recorded != nil {
			parts = append(parts, fmt.Sprintf("%s 那次记了 %s", slot.Day.Format(time.DateOnly), slot.Recorded.Total))
		} else if parts = append(parts, slot.Day.Format(time.DateOnly)+" 那次还没记"); billing.Fixed.Amount != nil {
			parts = append(parts, "平常 "+billing.Fixed.Amount.String())
		}
		fmt.Fprintf(&request, "%d. %s\n", len(recorded)+i+1, strings.Join(parts, "，"))
	}
	input, err := brain.AskTool[matchInput](ctx, m.Agent.Model,
		[]brain.ChatMessage{{Role: brain.RoleSystem, Text: m.Agent.Instructions}, {Role: brain.RoleUser, Text: request.String()}}, matchSpec)
	if err != nil {
		return Matching{}, err
	}
	ids := candidateIDs(recorded, billings)
	if input.Verdict == verdictDifferent {
		return Matching{RuledOut: ids}, nil
	}
	var matching Matching
	if input.Verdict == verdictSame && input.Number >= 1 && input.Number <= len(ids) {
		matching.Same = ids[input.Number-1]
	}
	for _, number := range input.Not {
		if number >= 1 && number <= len(ids) && ids[number-1] != matching.Same {
			matching.RuledOut = append(matching.RuledOut, ids[number-1])
		}
	}
	return matching, nil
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

// judge 问模型 recorded、billings 里哪一样和这张小票是一回事。没有像的不用问；太多笔、没有 Matcher、没答出来时当成拿不准。花费算交小票的人。
func (s *Service) judge(ctx context.Context, receipt Receipt, recorded []Expense, billings []Billing) Matching {
	if len(recorded)+len(billings) == 0 || len(recorded) > maxMatches || s.matcher == nil {
		return Matching{}
	}
	ctx, cancel := context.WithTimeout(brain.WithBillingPerson(ctx, receipt.Person), matchTimeout)
	defer cancel()
	matching, err := s.matcher.Match(ctx, *receipt.Draft, recorded, billings)
	if err != nil {
		s.logger.Warn("没认出来小票和记过的账、固定支出是不是一回事：留给主人看", "receipt", receipt.ID, "expenses", len(recorded), "fixed_costs", len(billings), "err", err)
		return Matching{}
	}
	s.logger.Info("认过小票和记过的账、固定支出是不是一回事", "receipt", receipt.ID, "expenses", len(recorded), "fixed_costs", len(billings), "same", matching.Same, "ruled_out", len(matching.RuledOut))
	return matching
}

// judgement 记着模型看过哪几样、怎么说。
type judgement struct {
	seen     []string
	asked    bool
	matching Matching
}

// of 是对 candidates 的判断：和上次看的是同样几样时用上次的，不然再问（ask）。
func (j *judgement) of(candidates []string, ask func() Matching) Matching {
	if !j.asked || !slices.Equal(candidates, j.seen) {
		j.seen, j.asked, j.matching = candidates, true, ask()
	}
	return j.matching
}

// candidateIDs 是交给模型认的几样的编号，先账目后固定支出。
func candidateIDs(recorded []Expense, billings []Billing) []string {
	ids := expenseIDsOf(recorded)
	for _, billing := range billings {
		ids = append(ids, billing.id())
	}
	return ids
}
