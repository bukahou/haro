package appserver

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/text/currency"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

// 一张小票给 App 看的样子。记账页、对话里的卡片、「等你处理」都从这里出：现在怎样、要主人留意什么，只写一处。

// receiptRefreshSeconds：还在读的，隔几秒再取一次。读一张要几秒到二十几秒，三秒一次看得到变化、也不算勤。定值
const receiptRefreshSeconds = 3

func (s *Server) receiptReply(ctx context.Context, receipt expenses.Receipt) appapi.Receipt {
	title, detail := s.receiptTitle(ctx, receipt)
	reply := appapi.Receipt{ReceiptId: receipt.ID, Status: appapi.ReceiptStatus(receipt.Status), Images: nonNil(receipt.Images),
		CreatedAt: receipt.CreatedAt, ExpenseId: optional(receipt.ExpenseID), Revision: receipt.Revision, Title: title, Detail: detail,
		Matches: s.receiptMatches(ctx, receipt), FixedCostMatches: s.receiptFixedCosts(ctx, receipt), Filing: s.receiptFiling(ctx, receipt)}
	reply.Notes = s.receiptNotes(ctx, receipt, reply.Matches, reply.FixedCostMatches)
	if receipt.Draft != nil {
		draft := draftReply(*receipt.Draft, s.draftNote(ctx, receipt))
		reply.Draft = &draft
	}
	switch receipt.Status {
	case expenses.StatusParsing:
		reply.RefreshAfterSeconds = new(receiptRefreshSeconds)
	case expenses.StatusReady:
		if receipt.Draft != nil {
			result, note := s.reconciliation(ctx, *receipt.Draft)
			reply.Reconciliation = &appapi.ReceiptReconciliation{Result: result, Note: note}
		}
	}
	if receipt.Failure != "" {
		failure := appapi.ReceiptFailure(receipt.Failure)
		message := s.texts.say(languageFrom(ctx), "receipt_failure."+receipt.Failure, nil)
		reply.Failure, reply.FailureMessage = &failure, &message
	}
	return reply
}

// receiptCard 是对话里的一张小票卡片：和 getReceipt 给的同一份；看不到了的写明原因。again = 这几张图以前交过，给的是原来那一张。
func (s *Server) receiptCard(ctx context.Context, person, id string, again bool) appapi.ReceiptCard {
	card := appapi.ReceiptCard{ReceiptId: id, Resubmitted: &again}
	if s.opts.Expenses == nil {
		card.Note = optional(s.pendingText(ctx, "unavailable.receipt", nil))
		return card
	}
	receipt, err := s.opts.Expenses.Receipt(ctx, person, id)
	if err != nil {
		if !errors.Is(err, expenses.ErrNotFound) {
			s.logger.Warn("读对话里的小票出错：卡片上说看不到", "receipt", id, "err", err)
		}
		card.Note = optional(s.texts.say(s.languageOf(ctx), "receipt.gone", nil))
		return card
	}
	reply := s.receiptReply(ctx, receipt)
	card.Receipt = &reply
	return card
}

// receiptTitle 是现在怎样，和店名、合计。
func (s *Server) receiptTitle(ctx context.Context, receipt expenses.Receipt) (title string, detail *string) {
	say := func(key string) string { return s.texts.say(s.languageOf(ctx), key, nil) }
	switch receipt.Status {
	case expenses.StatusParsing:
		return say("receipt.reading"), nil
	case expenses.StatusFailed:
		return say("pending.receipt.failed"), nil
	case expenses.StatusConfirmed:
		title = say("receipt.filed." + filedKey(receipt.FiledBy, receipt.Merged))
		if fixed := s.fixedCostFiled(ctx, receipt); fixed != "" && !receipt.Merged {
			title = fixed
		}
	default:
		title = say("pending.receipt.ready")
	}
	if receipt.Draft != nil {
		detail = s.parts(ctx, receipt.Draft.Merchant, s.draftTotal(ctx, *receipt.Draft))
	}
	return title, detail
}

// filedKey 是怎么入账的，用在说明的键里。
func filedKey(filedBy string, merged bool) string {
	switch {
	case merged:
		return "merged"
	case filedBy == expenses.FiledAuto:
		return "auto"
	}
	return "owner"
}

// draftTotal 是草稿的合计；没读出来的为空。
func (s *Server) draftTotal(ctx context.Context, draft expenses.Draft) string {
	amount, err := money.ParseAmount(draft.Total, draft.Currency)
	if err != nil {
		return ""
	}
	return s.opts.Phrases.ValueText(s.languageOf(ctx), brain.ItemValue{Amount: amount})
}

// receiptMatches 是可能和这张小票是同一次消费的几笔账。查不出来时少这几笔（记日志）。
func (s *Server) receiptMatches(ctx context.Context, receipt expenses.Receipt) []appapi.ReceiptMatch {
	matches := []appapi.ReceiptMatch{}
	found, err := s.opts.Expenses.Matches(ctx, receipt)
	if err != nil {
		s.logger.Warn("找和小票像的账目出错：这次不给", "receipt", receipt.ID, "err", err)
	}
	for _, match := range found {
		line := s.opts.Phrases.ConfirmationItems(s.languageOf(ctx), []brain.ActionItem{changeview.ExpenseItem(match.Expense)})[0]
		key := "receipt.match"
		if match.Filed() {
			key = "receipt.match_filed"
		}
		matches = append(matches, appapi.ReceiptMatch{ExpenseId: match.Expense.ID, Label: line.Label, Detail: optional(line.Detail), Likely: match.Likely,
			CanMerge: !match.Filed(), Note: s.texts.say(s.languageOf(ctx), key, map[string]string{"label": line.Label, "detail": line.Detail})})
	}
	return matches
}

// receiptFixedCosts 是可能是哪条固定支出哪一次的单据。查不出来时少这几条（记日志）。
func (s *Server) receiptFixedCosts(ctx context.Context, receipt expenses.Receipt) []appapi.ReceiptFixedCostMatch {
	matches := []appapi.ReceiptFixedCostMatch{}
	found, err := s.opts.Expenses.Asked(ctx, receipt)
	if err != nil {
		s.logger.Warn("找在等的固定支出出错：这次不给", "receipt", receipt.ID, "err", err)
	}
	language := s.languageOf(ctx)
	for _, match := range found {
		day := s.ledgerWords().Day(language, match.Day)
		matches = append(matches, appapi.ReceiptFixedCostMatch{FixedCostId: match.Fixed.ID, DueOn: openapi_types.Date{Time: match.Day}, Label: *s.parts(ctx, match.Fixed.Name, day), Likely: match.Likely,
			Note: s.texts.say(language, "receipt.match_fixed_cost", map[string]string{"name": match.Fixed.Name, "day": day})})
	}
	return matches
}

// fixedCostFiled 是入了账的小票是固定支出哪一次的，写好的一句；不是的、那一条删了的为空。
func (s *Server) fixedCostFiled(ctx context.Context, receipt expenses.Receipt) string {
	expense, err := s.opts.Expenses.Expense(ctx, receipt.Person, receipt.ExpenseID)
	if err != nil || expense.FixedCostID == "" || s.opts.FixedCosts == nil {
		return ""
	}
	f, err := s.opts.FixedCosts.FixedCost(ctx, receipt.Person, expense.FixedCostID)
	day, errDay := time.Parse(time.DateOnly, expense.FixedDay)
	if err != nil || errDay != nil {
		return ""
	}
	language := s.languageOf(ctx)
	return s.texts.say(language, "receipt.filed.fixed_cost", map[string]string{"name": f.Name, "day": s.ledgerWords().Day(language, day)})
}

// receiptFiling 是怎么入的账；没入账的为 nil。
func (s *Server) receiptFiling(ctx context.Context, receipt expenses.Receipt) *appapi.ReceiptFiling {
	if receipt.Status != expenses.StatusConfirmed {
		return nil
	}
	filing := appapi.ReceiptFiling{FiledBy: expenses.FiledByOwner, Merged: receipt.Merged}
	if receipt.FiledBy != "" {
		filing.FiledBy = receipt.FiledBy
	}
	undo, action := "receipt.undo", changes.ActionCreated
	if receipt.Merged {
		undo, action = "receipt.split", changes.ActionUpdated
	}
	language := s.languageOf(ctx)
	filing.Label = s.texts.say(language, "receipt.filed."+filedKey(receipt.FiledBy, receipt.Merged), nil)
	if fixed := s.fixedCostFiled(ctx, receipt); fixed != "" && !receipt.Merged {
		filing.Label = fixed
	}
	filing.UndoLabel = s.texts.say(language, undo, nil)
	if receipt.ChangeID != "" {
		change := s.changeWriter(ctx, receipt.Person).card(ctx, brain.ChangeRef{ID: receipt.ChangeID, Kind: string(changes.KindExpense), Action: string(action)})
		filing.Change = &change
	}
	return &filing
}

// reconciliation 是对账的结果和写好的一句。
func (s *Server) reconciliation(ctx context.Context, draft expenses.Draft) (result, note string) {
	result, reason := draft.Reconciliation()
	key := "receipt_check." + result
	switch result {
	case expenses.ReconciledUnverifiable:
		key += "." + reason
	case expenses.ReconciledMismatched:
		if text, ok := s.mismatchText(s.languageOf(ctx), draft.Currency, draft.Mismatches[0]); ok {
			return result, text
		}
	}
	return result, s.texts.say(s.languageOf(ctx), key, nil)
}

// receiptNotes 是卡片上要主人留意的几条。等确认的：可能记过的在最前，下面几条都没说到的，写明为什么没有直接入账；直接入账的：建议加的、第一次用到的分类。主人自己确认过的没有。
func (s *Server) receiptNotes(ctx context.Context, receipt expenses.Receipt, matches []appapi.ReceiptMatch, fixed []appapi.ReceiptFixedCostMatch) []string {
	notes := []string{}
	if receipt.Draft == nil || receipt.Status == expenses.StatusConfirmed && receipt.FiledBy != expenses.FiledAuto {
		return notes
	}
	for _, match := range matches {
		notes = append(notes, match.Note)
	}
	for _, match := range fixed {
		if match.Likely || len(fixed) == 1 { // 离得远的几次只在选的时候列
			notes = append(notes, match.Note)
		}
	}
	if receipt.Status == expenses.StatusReady {
		switch held := receipt.HeldBecause(time.Now()); held { // 对账、要留意的情况下面写着
		case expenses.HeldUndone, expenses.HeldUnsure, expenses.HeldTime:
			notes = append(notes, s.texts.say(s.languageOf(ctx), "receipt.held."+held, nil))
		}
	}
	return append(notes, s.draftRemarks(ctx, receipt)...)
}

// draftNote 是草稿给主人看的说明：主人上传时写的那句，后面每条一行接着请主人核对时留意的（draftRemarks）。
// 确认时 App 把它随草稿交回，主人可以改、删。总长不超过说明的上限（MaxNoteRunes），放不下的几条不加。
func (s *Server) draftNote(ctx context.Context, receipt expenses.Receipt) string {
	note := strings.TrimSpace(receipt.Draft.Note)
	if receipt.Status == expenses.StatusConfirmed { // 确认时交回的，说明里已经是主人要的样子；直接入账的没有接这几条
		return note
	}
	for _, remark := range s.draftRemarks(ctx, receipt) {
		line := s.texts.say(languageFrom(ctx), "receipt_remark.line", map[string]string{"text": remark})
		if slices.Contains(strings.Split(note, "\n"), line) { // 确认过又撤销的：那时交回的说明里已经有了
			continue
		}
		if note != "" {
			line = "\n" + line
		}
		if utf8.RuneCountInString(note)+utf8.RuneCountInString(line) > expenses.MaxNoteRunes {
			break
		}
		note += line
	}
	return note
}

// draftRemarks 是请主人核对时留意的几条（按请求的语言）：对账对不上的、没法核对的、倒推出来的、模型说的拿不准的情况、建议加的分类、
// 第一次用到的分类（现查：主人可能已经在别的账里用过了）。存的是结构化的（expenses.Draft），这里才写成句子。
// 查不了「用过没有」时少那一条（记日志）。
func (s *Server) draftRemarks(ctx context.Context, receipt expenses.Receipt) []string {
	draft, lang := *receipt.Draft, languageFrom(ctx)
	var remarks []string
	for _, mismatch := range draft.Mismatches {
		if text, ok := s.mismatchText(lang, draft.Currency, mismatch); ok {
			remarks = append(remarks, text)
		}
	}
	if result, reason := draft.Reconciliation(); result == expenses.ReconciledUnverifiable && reason != expenses.UnverifiableDerived { // 倒推的下面写明是哪一行
		_, note := s.reconciliation(ctx, draft)
		remarks = append(remarks, note)
	}
	for i, item := range draft.Items {
		if amount, err := money.ParseAmount(item.Amount, draft.Currency); item.AmountDerived && err == nil {
			remarks = append(remarks, s.texts.say(lang, "receipt_remark.derived", map[string]string{"row": strconv.Itoa(i + 1), "name": item.Name,
				"amount": moneyText(lang, amount)}))
		}
	}
	remarks = append(remarks, draft.Remarks...)
	if draft.SuggestedCategory != "" {
		remarks = append(remarks, s.texts.say(lang, "receipt_remark.suggested_category", map[string]string{"name": draft.SuggestedCategory}))
	}
	if draft.Category != "" && !receipt.Merged {
		if name, first, err := s.firstUse(ctx, receipt.Person, draft.Category, receipt.ExpenseID); err != nil {
			s.logger.Warn("查分类用过没有出错：小票的说明里少一条", "err", err)
		} else if first {
			remarks = append(remarks, s.texts.say(lang, "receipt_remark.first_category", map[string]string{"category": name}))
		}
	}
	return remarks
}

// firstUse 查这个人除了 except 那一笔以外是不是没用过这个分类；是的话一并给出分类给人看的名字。
func (s *Server) firstUse(ctx context.Context, person, category, except string) (string, bool, error) {
	used, err := s.opts.Expenses.CategoryUsed(ctx, person, category, except)
	if err != nil || used {
		return "", false, err
	}
	namer, err := s.categoryNamer(ctx, person)
	if err != nil {
		return "", false, err
	}
	return namer.category(category).Name, true, nil
}

// mismatchText 是对账对不上的那一条（金额按语言写）；读不了的（不该有）不写。
func (s *Server) mismatchText(lang, code string, mismatch expenses.Mismatch) (string, bool) {
	got, errGot := money.ParseAmount(mismatch.Got, code)
	want, errWant := money.ParseAmount(mismatch.Want, code)
	if errGot != nil || errWant != nil {
		return "", false
	}
	diff := money.Amount{Micros: got.Micros - want.Micros, Currency: got.Currency}
	if diff.Micros < 0 {
		diff.Micros = -diff.Micros
	}
	return s.texts.say(lang, "receipt_remark."+mismatch.Check, map[string]string{"got": moneyText(lang, got), "want": moneyText(lang, want),
		"diff": moneyText(lang, diff)}), true
}

// moneyText 是给人看的金额：按语言的货币符号和千位分隔（例如 ¥7,382）。
func moneyText(lang string, amount money.Amount) string {
	unit, err := currency.ParseISO(amount.Currency)
	if err != nil {
		return amount.String()
	}
	return message.NewPrinter(language.Make(lang)).Sprint(currency.Symbol(unit.Amount(amount.Value())))
}
