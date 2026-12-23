package expenses

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// 小票和先前记过的账是不是同一次消费，是不是正在等主人说多少的哪条固定支出的单据（「电费」和一张电费单）：金额、币种、日期由代码先筛，意思由模型判断。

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
}

var matchSpec = brain.ToolSpec{Name: matchTool, Parameters: brain.ParametersFor[matchInput](), Description: "交回判断。看完一定要调用一次。"}

// Matcher 认一张读好的小票和 recorded（金额、币种一样，日子差不多的几笔账）里的哪一笔是同一次消费，或者是不是 asks（在等主人说这次多少的固定支出，
// 每条一次）里哪一条的单据（AgentMatcher 实现）。拿不准时返回零值。
type Matcher interface {
	Match(ctx context.Context, draft Draft, recorded []Expense, asks []Ask) (Matching, error)
}

// AgentMatcher 用代理「认小票」判断。Location 是写时间用的时区。
type AgentMatcher struct {
	Agent    brain.Agent
	Location *time.Location
}

// Match 实现 Matcher：小票和几笔账写成文字、编上号，它用 match_receipt 按编号交回。
func (m AgentMatcher) Match(ctx context.Context, draft Draft, recorded []Expense, asks []Ask) (Matching, error) {
	var request strings.Builder
	total := draft.Total + " " + draft.Currency
	request.WriteString("小票：" + m.line(draft.Merchant, draft.SpentAt, total, draftNames(draft), draft.PaymentMethod, draft.Note) + "\n")
	if len(recorded) > 0 {
		request.WriteString("\n已经记过的：\n")
	}
	for i, expense := range recorded {
		origin := "，主人口头说的或手写的"
		switch {
		case expense.ReceiptID != "":
			origin = "，照另一张小票记的"
		case expense.FixedCostID != "":
			origin = "，固定支出，到写明的日子自动记的，真正付款可能早几天、晚几天"
		}
		var names []string
		for _, item := range expense.Items {
			names = append(names, cmp.Or(item.PlainName, item.Name))
		}
		fmt.Fprintf(&request, "%d. %s%s\n", i+1, m.line(expense.Merchant, &expense.SpentAt, expense.Total.String(), names, expense.PaymentMethod, expense.Note), origin)
	}
	if len(asks) > 0 {
		request.WriteString("\n固定支出，到日子了，还不知道这次多少的：\n")
	}
	for i, ask := range asks {
		parts := []string{fmt.Sprintf("%q", ask.Fixed.Name), ask.Day.Format("2006-01-02") + " 该付的那次"}
		if ask.Fixed.Note != "" {
			parts = append(parts, fmt.Sprintf("说明 %q", ask.Fixed.Note))
		}
		fmt.Fprintf(&request, "%d. %s\n", len(recorded)+i+1, strings.Join(parts, "，"))
	}
	input, err := brain.AskTool[matchInput](ctx, m.Agent.Model,
		[]brain.ChatMessage{{Role: brain.RoleSystem, Text: m.Agent.Instructions}, {Role: brain.RoleUser, Text: request.String()}}, matchSpec)
	if err != nil {
		return Matching{}, err
	}
	switch {
	case input.Verdict == verdictDifferent:
		return Matching{RuledOut: candidateIDs(recorded, asks)}, nil
	case input.Verdict == verdictSame && input.Number >= 1 && input.Number <= len(recorded)+len(asks):
		return Matching{Same: candidateIDs(recorded, asks)[input.Number-1]}, nil
	}
	return Matching{}, nil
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

// judge 问模型 recorded、asks 里哪一样和这张小票是一回事。没有像的不用问；太多笔、没有 Matcher、没答出来时当成拿不准。花费算交小票的人。
func (s *Service) judge(ctx context.Context, receipt Receipt, recorded []Expense, asks []Ask) Matching {
	if len(recorded)+len(asks) == 0 || len(recorded) > maxMatches || s.matcher == nil {
		return Matching{}
	}
	ctx, cancel := context.WithTimeout(brain.WithBillingPerson(ctx, receipt.Person), matchTimeout)
	defer cancel()
	matching, err := s.matcher.Match(ctx, *receipt.Draft, recorded, asks)
	if err != nil {
		s.logger.Warn("没认出来小票和记过的账、在等的固定支出是不是一回事：留给主人看", "receipt", receipt.ID, "expenses", len(recorded), "asks", len(asks), "err", err)
		return Matching{}
	}
	s.logger.Info("认过小票和记过的账、在等的固定支出是不是一回事", "receipt", receipt.ID, "expenses", len(recorded), "asks", len(asks), "same", matching.Same, "ruled_out", len(matching.RuledOut))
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

// Ask 是在等主人说「这次多少」的一次，可能就是手上这张单据的。
type Ask struct {
	Fixed FixedCost
	Day   time.Time
	Sure  bool // 日子对得准：离单据的日子最近，差不出 fixedNearDays 天
}

// id 是交给模型认的时候的编号：认的是哪一条固定支出，哪一次由代码按日子对。
func (a Ask) id() string { return "fixed:" + a.Fixed.ID }

// candidateIDs 是交给模型认的几样的编号，先账目后固定支出。
func candidateIDs(recorded []Expense, asks []Ask) []string {
	ids := expenseIDsOf(recorded)
	for _, ask := range asks {
		ids = append(ids, ask.id())
	}
	return ids
}

const (
	// askWindowDays：单据上的日子和该付的日子最多差几天还拿去认。定值：账单早出、晚付，差不出一个月
	askWindowDays = 31
	// asksPerFixed：让主人自己选时，一条固定支出最多列几次。定值
	asksPerFixed = 3
)

// asksFor 是在等的几次里可能是 draft 这张单据的：币种一样、日子差不出 askWindowDays 天，离得近的在前；一条固定支出最多 each 次。
func (s *Service) asksFor(ctx context.Context, person string, draft Draft, each int) ([]Ask, error) {
	total, err := money.ParseAmount(draft.Total, draft.Currency)
	if err != nil || total.Micros <= 0 || draft.SpentAt == nil {
		return nil, nil
	}
	asking, err := s.AskingFixed(ctx, person)
	if err != nil {
		return nil, err
	}
	spent := dayOf(draft.SpentAt.In(s.location))
	apart := func(day time.Time) time.Duration { return spent.Sub(day).Abs() }
	const day = 24 * time.Hour
	var found []Ask
	for _, f := range asking {
		if f.Currency != total.Currency {
			continue
		}
		days := slices.Clone(f.Asks)
		slices.SortStableFunc(days, func(a, b time.Time) int { return cmp.Compare(apart(a), apart(b)) })
		sure := apart(days[0]) <= fixedNearDays*day && (len(days) == 1 || apart(days[1]) > apart(days[0]))
		for i, at := range days[:min(len(days), each)] {
			if apart(at) <= askWindowDays*day {
				found = append(found, Ask{Fixed: f, Day: at, Sure: sure && i == 0})
			}
		}
	}
	slices.SortStableFunc(found, func(a, b Ask) int { return cmp.Compare(apart(a.Day), apart(b.Day)) })
	return found[:min(len(found), maxMatches*each)], nil
}
