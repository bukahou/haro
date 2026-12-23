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

// 小票读好以后：读得准的直接入账，像是口头记过的合进去，是固定支出的单据就算答过那一次，别的留给主人看。
//
//   - 准不准只由 HeldBecause 判断：记账页交的、对话里交的都走这里。
//   - 金额一样、日子差不多的账目由代码找（sameAmount），是不是同一次消费由模型说（Matcher）；它拿不准、像的已经有小票了的，都留给主人。
//   - 固定支出也交给模型认：是哪一条由它说，哪一次由代码对（bills.go），对不准的留给主人选（Asked）。单据上没有日子、认得准是哪一次的，日子用那一次的。
//   - 不管为什么留给主人，像的几样都先问一遍模型：认出来的放在第一个，明确不是的不列。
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
	case !r.timely(now):
		return HeldTime
	}
	return ""
}

// timely 判断草稿上的消费时间说得通：不是以后（账单的扣款日、付款期限可以），也不是很久以前。
func (r Receipt) timely(now time.Time) bool {
	latest := now.Add(futureSlack)
	if r.Draft.Bill {
		latest = now.Add(billAhead)
	}
	at := r.Draft.SpentAt
	return at != nil && !at.After(latest) && !at.Before(now.Add(-oldestUnasked))
}

// dated 判断草稿上的消费时间能不能用来对是哪一次：说得通，也没有拿不准。
func (r Receipt) dated(now time.Time) bool {
	return r.timely(now) && !slices.Contains(r.Draft.Uncertain, "spent_at")
}

// dayOn 是找像的账目、固定支出时照哪一天找：单据上的日子；没有、说不通的是交上来的那天。
func (s *Service) dayOn(receipt Receipt) time.Time {
	at := receipt.CreatedAt
	if receipt.timely(s.now()) {
		at = *receipt.Draft.SpentAt
	}
	return dayOf(at.In(s.location))
}

// paidOn 是消费时间换成 at 的这张小票。
func (r Receipt) paidOn(at time.Time) Receipt {
	draft := *r.Draft
	draft.SpentAt, draft.Uncertain = &at, slices.DeleteFunc(slices.Clone(draft.Uncertain), func(field string) bool { return field == "spent_at" })
	r.Draft = &draft
	return r
}

// settleAttempts：找像的账目、问模型、入账之间账目又变了时，最多重来几次；还在变就留给主人。定值
const settleAttempts = 3

// settle 存下读好的小票（receipt.Draft 是草稿）：能直接入账的入账、能合并的合并，别的存成「解析好了」等主人。
// asking 是问模型用的 ctx（服务端停、又改了图时马上停下）；judged 记着模型看过哪几样、怎么说：没存进去再来一次时，像的还是那几样就不再问。
func (s *Service) settle(ctx, asking context.Context, receipt Receipt, judged *judgement) error {
	hold := "账目一直在变"
	for range settleAttempts {
		recorded, billings, err := s.candidates(ctx, receipt)
		if err != nil {
			return err
		}
		seen := candidateIDs(recorded, billings)
		receipt.Matching = judged.of(seen, func() Matching { return s.judge(asking, receipt, recorded, billings) })
		s.changing.Lock()
		recorded, billings, err = s.candidates(ctx, receipt)
		if err == nil && !slices.Equal(candidateIDs(recorded, billings), seen) {
			s.changing.Unlock()
			continue
		}
		if err == nil {
			hold, err = s.fileUnasked(ctx, receipt, recorded, billings)
		}
		s.changing.Unlock()
		if err != nil || hold == "" {
			return err
		}
		break
	}
	s.logger.Info("小票等主人看", "receipt", receipt.ID, "why", hold)
	return finishParse(ctx, s.store.db, receipt)
}

// candidates 是可能和这张小票是一回事的：金额一样、日子差不多的账目，和固定支出。固定支出记过的那笔算在固定支出里，不重复列。
func (s *Service) candidates(ctx context.Context, receipt Receipt) ([]Expense, []Billing, error) {
	billings, err := s.billings(ctx, receipt)
	if err != nil {
		return nil, nil, err
	}
	recorded, err := s.sameAmount(ctx, receipt)
	recorded = slices.DeleteFunc(recorded, func(expense Expense) bool {
		return slices.ContainsFunc(billings, func(billing Billing) bool {
			return slices.ContainsFunc(billing.Slots, func(slot BillSlot) bool { return slot.Recorded != nil && slot.Recorded.ID == expense.ID })
		})
	})
	return recorded, billings, err
}

// fileUnasked 不问主人直接入账；hold 不为空时没入，是为什么。similar、billings 见 candidates（现在的样子）。调用方持有 s.changing。
func (s *Service) fileUnasked(ctx context.Context, receipt Receipt, similar []Expense, billings []Billing) (hold string, err error) {
	same := func(id string) bool { return id == receipt.Matching.Same }
	var slot *BillSlot // 认出来是哪条固定支出的哪一次
	var paid FixedCost
	if at := slices.IndexFunc(billings, func(billing Billing) bool { return same(billing.id()) }); at >= 0 && billings[at].Sure {
		paid, slot = billings[at].Fixed, &billings[at].Slots[0]
		if !receipt.dated(s.now()) { // 只有时间拿不准：就是那一次的日子
			receipt = receipt.paidOn(s.paidAt(receipt, *slot))
		}
	} else if at >= 0 {
		return cmp.Or(receipt.HeldBecause(s.now()), "是固定支出的单据，拿不准是哪一次"), nil
	}
	if hold := receipt.HeldBecause(s.now()); hold != "" {
		return hold, nil
	}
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
	var into *Expense // 合进先前记过的这一笔
	if slot != nil {
		if into = slot.Recorded; into == nil {
			filed.FixedCostID, filed.FixedDay = paid.ID, dayText(slot.Day)
			filed.Category = cmp.Or(receipt.CategoryHint, paid.Category, filed.Category)
		}
	} else {
		ruledOut := func(id string) bool { return slices.Contains(receipt.Matching.RuledOut, id) }
		open := slices.DeleteFunc(slices.Clone(similar), func(expense Expense) bool { return ruledOut(expense.ID) })
		if at := slices.IndexFunc(open, func(expense Expense) bool { return same(expense.ID) }); at >= 0 {
			into = &open[at]
		} else if len(open) > 0 || slices.ContainsFunc(billings, func(billing Billing) bool { return !ruledOut(billing.id()) }) {
			return "可能记过、可能是固定支出的，拿不准", nil
		}
	}
	if into != nil {
		switch {
		case into.ReceiptID != "":
			return "像是交过的", nil
		case into.Total != filed.Total:
			return "记过的金额不一样", nil
		}
		if filed, err = mergeExpense(*into, filed, receipt.CategoryHint, draft.Bill); err != nil {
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

// paidAt 是单据上没有日子时，那一次算在什么时候付的：记过的照记的，没记过的是那天中午；还没到日子、又不是账单的，已经付了，是交上来的时候。
func (s *Service) paidAt(receipt Receipt, slot BillSlot) time.Time {
	if slot.Recorded != nil {
		return slot.Recorded.SpentAt
	}
	at := s.noonOf(slot.Day)
	if at.After(s.now()) && !receipt.Draft.Bill {
		return receipt.CreatedAt
	}
	return at
}

// filed 是入账以后的事：合进去的那笔内容变了，向量重算。
func (s *Service) filed(receipt Receipt, expense Expense) {
	s.logger.Info("小票入账了", "receipt", receipt.ID, "expense", expense.ID, "by", receipt.FiledBy, "merged", receipt.Merged)
	s.index.Remove(vectorKey{expense.Person, expense.ID})
	s.poke()
}

// mergeExpense 是把小票的账 filed 合进先前记过的 recorded 以后的样子：店名、时间、金额、明细以小票的为准；主人说过的分类和说明留着
// （chosen 是交小票时又点过的分类，它在前），图接在原来的后面。bill 是照账单写的日子：固定支出那一次的日子是对的，账单上的可能是半个月前的发行日，照原来的。
func mergeExpense(recorded, filed Expense, chosen string, bill bool) (Expense, error) {
	merged := filed
	if bill && recorded.FixedCostID != "" {
		merged.SpentAt = recorded.SpentAt
	}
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

// sameAmount 是这个人的账目里，合计、币种和小票一样，日子在前后 matchDays 天以内的（按服务端的时区算日子）。账单前后各看 billWindowDays 天，
// 和先前照账单记的比也是：交了账单、付完又交收据，日子常差半个月。读不出合计时没有。最多给 maxMatches+1 笔：多出来的那笔表示太多了。
func (s *Service) sameAmount(ctx context.Context, receipt Receipt) ([]Expense, error) {
	total, err := money.ParseAmount(receipt.Draft.Total, receipt.Draft.Currency)
	if err != nil {
		return nil, nil
	}
	day := s.startOf(s.dayOn(receipt))
	around := func(days int) span { return span{day.AddDate(0, 0, -days), day.AddDate(0, 0, days+1)} }
	near := around(matchDays)
	if receipt.Draft.Bill {
		near = around(billWindowDays)
	}
	return s.store.sameAmount(ctx, receipt.Person, total, near, around(fixedNearDays), around(billWindowDays), maxMatches+1)
}

// Match 是一笔可能和这张小票是同一次消费的账。
type Match struct {
	Expense Expense
	Likely  bool // 模型看过，认为就是这一笔
}

// Filed 表示那笔账已经有小票了：这张多半是又交了一次，合不进去。
func (m Match) Filed() bool { return m.Expense.ReceiptID != "" }

// Matches 是一张等主人确认的小票，可能和哪几笔账是同一次消费（现找的：刚另外记的也在里面；模型说过不是的不算）；模型认出来的那笔在前。
func (s *Service) Matches(ctx context.Context, receipt Receipt) ([]Match, error) {
	if receipt.Status != StatusReady || receipt.Draft == nil {
		return nil, nil
	}
	similar, billings, err := s.candidates(ctx, receipt)
	if err != nil {
		return nil, err
	}
	var matches []Match
	for _, expense := range similar[:min(len(similar), maxMatches)] {
		if !slices.Contains(receipt.Matching.RuledOut, expense.ID) {
			matches = append(matches, Match{Expense: expense, Likely: expense.ID == receipt.Matching.Same})
		}
	}
	for _, billing := range billings {
		if slices.Contains(receipt.Matching.RuledOut, billing.id()) {
			continue
		}
		for i, slot := range billing.Slots {
			if slot.Recorded != nil {
				matches = append(matches, Match{Expense: *slot.Recorded, Likely: i == 0 && billing.id() == receipt.Matching.Same})
			}
		}
	}
	slices.SortStableFunc(matches, func(a, b Match) int { return likelyFirst(a.Likely, b.Likely) })
	return matches[:min(len(matches), maxMatches)], nil
}

// likelyFirst 把模型认出来的排在前面。
func likelyFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// SlotMatch 是一张等主人确认的单据可能是哪条固定支出的哪一次（还没记过的）。
type SlotMatch struct {
	Fixed  FixedCost
	Day    time.Time
	Likely bool // 模型看过，认为就是这一条，日子也最近
}

// Asked 是一张等主人确认的单据，可能是哪几条固定支出还没记过的哪几次（现找的；模型说过不是的那几条不算）；模型认出来的那条在前，一条最多 slotsPerFixed 次。
func (s *Service) Asked(ctx context.Context, receipt Receipt) ([]SlotMatch, error) {
	if receipt.Status != StatusReady || receipt.Draft == nil {
		return nil, nil
	}
	billings, err := s.billings(ctx, receipt)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(billings, func(a, b Billing) int {
		return likelyFirst(a.id() == receipt.Matching.Same, b.id() == receipt.Matching.Same)
	})
	var matches []SlotMatch
	for _, billing := range billings {
		if slices.Contains(receipt.Matching.RuledOut, billing.id()) {
			continue
		}
		listed := 0
		for i, slot := range billing.Slots {
			if slot.Recorded == nil && listed < slotsPerFixed {
				matches = append(matches, SlotMatch{Fixed: billing.Fixed, Day: slot.Day, Likely: i == 0 && billing.id() == receipt.Matching.Same})
				listed++
			}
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
	// FixedCostID、DueOn：是这条固定支出那一天的那次（在等他说多少的，或者还没到日子的下一次），和 MergeInto 只写一样；DueOn 零值 = 最近在等的那次。
	// 都不是的 ErrNotDue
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
		if options.DueOn.IsZero() && !slices.ContainsFunc(f.Asks, day.Equal) { // 没说是哪次，又没有在等的
			return Expense{}, ErrNotDue
		}
		expense.FixedCostID, expense.FixedDay = f.ID, dayText(day)
	}
	draft.Bill = receipt.Draft.Bill
	billed := draft.Bill && receipt.Draft.SpentAt != nil && draft.SpentAt.Equal(*receipt.Draft.SpentAt) // 日子没改过，还是账单上写的
	receipt.Draft, receipt.FiledBy = &draft, FiledByOwner
	if options.MergeInto != "" {
		recorded, err := s.Expense(ctx, person, options.MergeInto)
		if err != nil {
			return Expense{}, err
		}
		if recorded.ReceiptID != "" {
			return Expense{}, ErrHasReceipt
		}
		if expense, err = mergeExpense(recorded, expense, receipt.CategoryHint, billed); err != nil {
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
