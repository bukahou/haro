package expenses

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/money"
)

// 小票读好以后：读得准的直接入账，像是口头记过的合进去，是在等他说多少的固定支出的单据就算答过那一次，别的留给主人看。
//
//   - 准不准只由 HeldBecause 判断：记账页交的、对话里交的都走这里。
//   - 金额一样、日子差不多的账目由代码找（sameAmount），是不是同一次消费由模型说（Matcher）；它拿不准、像的已经有小票了的，都留给主人。
//   - 在等他说「这次多少」的固定支出也交给模型认：是哪一条由它说，哪一次由代码按单据的日子对，对不准的留给主人选（Asked）。
//   - 读完到入账之间主人可能改了图、把小票作废、删了账号，也可能另外记了一笔：小票的状态和 revision 在入账的事务里核对，
//     像的账目在锁里再找一遍，和给模型看的不一样就重新来。

// 为什么没有直接入账（HeldBecause）。给主人看的话在 App 的文字里，按这几个键写。
const (
	HeldUndone     = "undone"     // 主人撤销过
	HeldUnbalanced = "unbalanced" // 对账对不上，或者没法核对
	HeldRemarked   = "remarked"   // 有要主人留意的情况
	HeldUnsure     = "unsure"     // 有看不清、拿不准的
	HeldTime       = "time"       // 没有消费时间，或者在以后
)

// HeldBecause 判断读出来的草稿（Draft）为什么不能直接入账；空 = 能。
func (r Receipt) HeldBecause(now time.Time) string {
	draft := *r.Draft
	switch result, _ := draft.Reconciliation(); {
	case r.Returned:
		return HeldUndone
	case result != ReconciledMatched: // 倒推出来的也在这里
		return HeldUnbalanced
	case len(draft.Remarks) > 0:
		return HeldRemarked
	case draft.Unsure():
		return HeldUnsure
	case draft.SpentAt == nil || draft.SpentAt.After(now.Add(futureSlack)) || draft.SpentAt.Before(now.Add(-oldestUnasked)):
		return HeldTime
	}
	return ""
}

// settleAttempts：找像的账目、问模型、入账之间账目又变了时，最多重来几次；还在变就留给主人。定值
const settleAttempts = 3

// settle 存下读好的小票（receipt.Draft 是草稿）：能直接入账的入账、能合并的合并，别的存成「解析好了」等主人。
// asking 是问模型用的 ctx（服务端停、又改了图时马上停下）；judged 记着模型看过哪几笔、怎么说：没存进去再来一次时，像的还是那几笔就不再问。
func (s *Service) settle(ctx, asking context.Context, receipt Receipt, judged *judgement) error {
	hold := receipt.HeldBecause(s.now())
	for range settleAttempts {
		if hold != "" {
			break
		}
		recorded, asks, err := s.candidates(ctx, receipt)
		if err != nil {
			return err
		}
		seen := candidateIDs(recorded, asks)
		receipt.Matching = judged.of(seen, func() Matching { return s.judge(asking, receipt, recorded, asks) })
		s.changing.Lock()
		recorded, asks, err = s.candidates(ctx, receipt)
		if err == nil && !slices.Equal(candidateIDs(recorded, asks), seen) {
			s.changing.Unlock()
			continue
		}
		if err == nil {
			hold, err = s.fileUnasked(ctx, receipt, recorded, asks)
		}
		s.changing.Unlock()
		if err != nil || hold == "" {
			return err
		}
	}
	s.logger.Info("小票等主人看", "receipt", receipt.ID, "why", cmp.Or(hold, "账目一直在变"))
	return finishParse(ctx, s.store.db, receipt)
}

// candidates 是可能和这张小票是一回事的：金额一样、日子差不多的账目，在等主人说多少的固定支出（每条只给日子最近的一次）。
func (s *Service) candidates(ctx context.Context, receipt Receipt) ([]Expense, []Ask, error) {
	recorded, err := s.sameAmount(ctx, receipt.Person, *receipt.Draft)
	if err != nil {
		return nil, nil, err
	}
	asks, err := s.asksFor(ctx, receipt.Person, *receipt.Draft, 1)
	return recorded, asks, err
}

// fileUnasked 不问主人直接入账；hold 不为空时没入，是为什么。similar、asks 见 candidates（现在的样子）。调用方持有 s.changing。
func (s *Service) fileUnasked(ctx context.Context, receipt Receipt, similar []Expense, asks []Ask) (hold string, err error) {
	draft := *receipt.Draft
	draft.FromOutside = true // 店名、明细是照着小票写的，没有人看过
	filed, err := s.expenseOf(ctx, receipt.Person, draft)
	if errors.Is(err, ErrInvalid) {
		return "必填的不齐", nil
	}
	if err != nil {
		return "", err
	}
	filed.ReceiptID, filed.Images, receipt.FiledBy = receipt.ID, receipt.Images, FiledAuto
	ruledOut := func(id string) bool { return slices.Contains(receipt.Matching.RuledOut, id) }
	open := slices.DeleteFunc(slices.Clone(similar), func(expense Expense) bool { return ruledOut(expense.ID) })
	waiting := slices.DeleteFunc(slices.Clone(asks), func(ask Ask) bool { return ruledOut(ask.id()) })
	if at := slices.IndexFunc(waiting, func(ask Ask) bool { return ask.id() == receipt.Matching.Same }); at >= 0 {
		if !waiting[at].Sure {
			return "是固定支出的单据，拿不准是哪一次", nil
		}
		filed.FixedCostID, filed.FixedDay = waiting[at].Fixed.ID, dayText(waiting[at].Day)
		filed.Category = cmp.Or(receipt.CategoryHint, waiting[at].Fixed.Category, filed.Category)
	} else if len(open)+len(waiting) > 0 {
		same := slices.IndexFunc(open, func(expense Expense) bool { return expense.ID == receipt.Matching.Same })
		switch {
		case same < 0:
			return "可能记过、可能是固定支出的，拿不准", nil
		case open[same].ReceiptID != "":
			return "像是交过的", nil
		}
		if filed, err = mergeExpense(open[same], filed, receipt.CategoryHint); err != nil {
			return "合不进去：" + err.Error(), nil
		}
		receipt.Merged = true
	}
	if err := s.recordFiling(ctx, receipt, filed, true); err != nil {
		return "", err
	}
	s.filed(receipt, filed)
	return "", nil
}

// filed 是入账以后的事：合进去的那笔内容变了，向量重算。
func (s *Service) filed(receipt Receipt, expense Expense) {
	s.logger.Info("小票入账了", "receipt", receipt.ID, "expense", expense.ID, "by", receipt.FiledBy, "merged", receipt.Merged)
	s.index.Remove(vectorKey{expense.Person, expense.ID})
	s.poke()
}

// mergeExpense 是把小票的账 filed 合进先前记过的 recorded 以后的样子：店名、时间、金额、明细以小票的为准；主人说过的分类和说明留着
// （chosen 是交小票时又点过的分类，它在前），图接在原来的后面。
func mergeExpense(recorded, filed Expense, chosen string) (Expense, error) {
	merged := filed
	merged.ID, merged.CreatedAt = recorded.ID, recorded.CreatedAt
	merged.FixedCostID, merged.FixedDay, merged.FixedAuto = recorded.FixedCostID, recorded.FixedDay, recorded.FixedAuto
	merged.Category = cmp.Or(chosen, recorded.Category, filed.Category)
	merged.PaymentMethod = cmp.Or(filed.PaymentMethod, recorded.PaymentMethod)
	merged.FromOutside = recorded.FromOutside || filed.FromOutside
	if merged.Images = slices.Concat(recorded.Images, filed.Images); len(merged.Images) > MaxImages {
		return Expense{}, ErrImageLimit
	}
	merged.Note = recorded.Note
	if filed.Note != "" && filed.Note != recorded.Note {
		merged.Note = strings.TrimSpace(recorded.Note + "\n" + filed.Note)
	}
	if utf8.RuneCountInString(merged.Note) > MaxNoteRunes {
		return Expense{}, fieldissue.InBody(ErrInvalid, "maxLength", map[string]string{"limit": fmt.Sprint(MaxNoteRunes)},
			fmt.Sprintf("两边的说明加起来最多 %d 字", MaxNoteRunes), "note")
	}
	return merged, nil
}

// sameAmount 是这个人的账目里，合计、币种和草稿一样，日子在前后 matchDays 天以内的（按服务端的时区算日子）。草稿上没有时间、
// 读不出合计时没有。最多给 maxMatches+1 笔：多出来的那笔表示太多了。
func (s *Service) sameAmount(ctx context.Context, person string, draft Draft) ([]Expense, error) {
	total, err := money.ParseAmount(draft.Total, draft.Currency)
	if err != nil || draft.SpentAt == nil {
		return nil, nil
	}
	spent := draft.SpentAt.In(s.location)
	day := time.Date(spent.Year(), spent.Month(), spent.Day(), 0, 0, 0, 0, s.location)
	return s.store.sameAmount(ctx, person, total, day.AddDate(0, 0, -matchDays), day.AddDate(0, 0, matchDays+1), (fixedNearDays-matchDays)*24*time.Hour, maxMatches+1)
}

// Match 是一笔可能和这张小票是同一次消费的账。
type Match struct {
	Expense Expense
	Likely  bool // 模型看过，认为就是这一笔
}

// Filed 表示那笔账已经有小票了：这张多半是又交了一次，合不进去。
func (m Match) Filed() bool { return m.Expense.ReceiptID != "" }

// Matches 是一张等主人确认的小票，可能和哪几笔账是同一次消费（现找的：刚另外记的也在里面；模型说过不是的不算）。
func (s *Service) Matches(ctx context.Context, receipt Receipt) ([]Match, error) {
	if receipt.Status != StatusReady || receipt.Draft == nil {
		return nil, nil
	}
	similar, err := s.sameAmount(ctx, receipt.Person, *receipt.Draft)
	if err != nil {
		return nil, err
	}
	var matches []Match
	for _, expense := range similar[:min(len(similar), maxMatches)] {
		if !slices.Contains(receipt.Matching.RuledOut, expense.ID) {
			matches = append(matches, Match{Expense: expense, Likely: expense.ID == receipt.Matching.Same})
		}
	}
	return matches, nil
}

// AskMatch 是一张等主人确认的单据可能是哪条固定支出的哪一次。
type AskMatch struct {
	Ask
	Likely bool // 模型看过，认为就是这一条，日子也最近
}

// Asked 是一张等主人确认的单据，可能是在等他说多少的哪几次（现找的；模型说过不是的那几条不算）。
func (s *Service) Asked(ctx context.Context, receipt Receipt) ([]AskMatch, error) {
	if receipt.Status != StatusReady || receipt.Draft == nil {
		return nil, nil
	}
	asks, err := s.asksFor(ctx, receipt.Person, *receipt.Draft, asksPerFixed)
	if err != nil {
		return nil, err
	}
	var matches []AskMatch
	seen := map[string]bool{}
	for _, ask := range asks {
		if !slices.Contains(receipt.Matching.RuledOut, ask.id()) {
			matches = append(matches, AskMatch{Ask: ask, Likely: ask.id() == receipt.Matching.Same && !seen[ask.id()]})
			seen[ask.id()] = true
		}
	}
	return matches, nil
}

// ConfirmOptions 是确认小票时另外说的。
type ConfirmOptions struct {
	// Revision：交回的草稿是按哪一次的图读的（Receipt.Revision）；和现在的不一样时 ErrStaleDraft。nil = 客户端没说（旧版的），核对不了
	Revision *int64
	// MergeInto：合进先前记过的这一笔，不另记；它已经有小票时 ErrHasReceipt。空 = 新记一笔
	MergeInto string
	// FixedCostID、DueOn：是这条固定支出那一天的那次（在等他说多少的），和 MergeInto 只写一样；DueOn 零值 = 最近在等的那次。没在等的 ErrNotDue
	FixedCostID string
	DueOn       time.Time
}

// Confirm 交回（可能改过的）草稿：校验后入账，小票标成已入账。解析中、解析失败、已经入账的不行（ErrState）。
func (s *Service) Confirm(ctx context.Context, person, id string, draft Draft, options ConfirmOptions) (Expense, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	receipt, err := s.Receipt(ctx, person, id)
	if err != nil {
		return Expense{}, err
	}
	switch {
	case options.Revision != nil && *options.Revision != receipt.Revision:
		return Expense{}, ErrStaleDraft
	case receipt.Status != StatusReady:
		return Expense{}, ErrState
	}
	expense, err := s.expenseOf(ctx, person, draft)
	if err != nil {
		return Expense{}, err
	}
	expense.Images, expense.ReceiptID = receipt.Images, receipt.ID
	if options.FixedCostID != "" {
		f, err := s.FixedCost(ctx, person, options.FixedCostID)
		if err != nil {
			return Expense{}, err
		}
		day, err := s.slotFor(f, options.DueOn)
		if err != nil {
			return Expense{}, err
		}
		if !slices.ContainsFunc(f.Asks, day.Equal) { // 还没到日子的
			return Expense{}, ErrNotDue
		}
		expense.FixedCostID, expense.FixedDay = f.ID, dayText(day)
	}
	receipt.Draft, receipt.FiledBy = &draft, FiledByOwner
	if options.MergeInto != "" {
		recorded, err := s.Expense(ctx, person, options.MergeInto)
		if err != nil {
			return Expense{}, err
		}
		if recorded.ReceiptID != "" {
			return Expense{}, ErrHasReceipt
		}
		if expense, err = mergeExpense(recorded, expense, receipt.CategoryHint); err != nil {
			return Expense{}, err
		}
		receipt.Merged = true
	}
	if err := s.recordFiling(ctx, receipt, expense, false); err != nil {
		return Expense{}, err
	}
	s.filed(receipt, expense)
	return expense, nil
}

func expenseIDsOf(list []Expense) []string {
	ids := make([]string, 0, len(list))
	for _, expense := range list {
		ids = append(ids, expense.ID)
	}
	return ids
}
