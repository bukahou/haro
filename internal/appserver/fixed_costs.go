package appserver

import (
	"context"
	"errors"
	"slices"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"
	"golang.org/x/text/currency"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/ledgercare"
	"github.com/bukahou/haro/internal/money"
)

// 固定支出、看着像固定支出的规律、每月总额、和前几个月同期比：字都在这里写好。

// FixedCosts 是固定支出和比花费的几样（expenses.Service 实现）。
type FixedCosts interface {
	CreateFixed(ctx context.Context, person string, input expenses.FixedInput) (expenses.FixedCost, error)
	SuggestedStart(rule string) (time.Time, error)
	FixedCosts(ctx context.Context, person string) ([]expenses.FixedCost, error)
	FixedCost(ctx context.Context, person, id string) (expenses.FixedCost, error)
	AmendFixed(ctx context.Context, person, id string, patch expenses.FixedPatch) (expenses.FixedCost, error)
	DeleteFixed(ctx context.Context, person, id string) (expenses.FixedCost, error)
	AnswerFixed(ctx context.Context, person, id string, dueOn time.Time, amount, currency string) (expenses.Answered, error)
	SkipFixed(ctx context.Context, person, id string, dueOn time.Time) (expenses.Answered, error)
	SettleWith(ctx context.Context, person, id, expenseID string, dueOn time.Time) (expenses.FixedCost, error)
	MonthlyFixed(ctx context.Context, person, currency string, converter money.Converter) (expenses.MonthlyFixed, error)
	NextInChange(ctx context.Context, shown expenses.FixedCost) (time.Time, error)
	AskingFixed(ctx context.Context, person string) ([]expenses.FixedCost, error)
	Habits(ctx context.Context, person string) ([]expenses.Habit, error)
	AcceptHabit(ctx context.Context, person, id, language string) (expenses.FixedCost, error)
	DismissHabit(ctx context.Context, person, id string) error
	MonthlyTotal(ctx context.Context, person string) (*money.Amount, error)
	SetMonthlyTotal(ctx context.Context, person string, total *money.Amount) error
	BudgetOf(ctx context.Context, person string, month time.Time, converter money.Converter) (*expenses.Budget, error)
	CompareMonth(ctx context.Context, person, currency string, converter money.Converter, through time.Time) (*expenses.Comparison, error)
}

func (s *Server) ledgerWords() ledgercare.Words { return ledgercare.Words{Phrases: s.opts.Phrases} }

func dateOrNil(day time.Time) *openapi_types.Date {
	if day.IsZero() {
		return nil
	}
	return &openapi_types.Date{Time: day}
}

// homeMidnight 是家里的日子 day（00:00 UTC）那天零点：「什么时候的事」照它写，不然当天早上会写成几小时以后。
func homeMidnight(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.Local)
}

func dateOf(day *openapi_types.Date) time.Time {
	if day == nil {
		return time.Time{}
	}
	return day.Time
}

// symbolPrinter 写币种的符号：用国际通用的写法（¥ 是日元、CN¥ 是人民币），不随界面语言变，和网页、App 写金额的一样。
var symbolPrinter = message.NewPrinter(language.English)

// currencySymbol 是币种的符号；没有符号的就是代码。
func currencySymbol(code string) string {
	unit, err := currency.ParseISO(code)
	if err != nil {
		return code
	}
	return symbolPrinter.Sprint(currency.Symbol(unit))
}

// fixedCostWriter 把固定支出写成给 App 的样子。
type fixedCostWriter struct {
	server   *Server
	language string
	words    ledgercare.Words
	names    categoryNamer
}

func (s *Server) fixedCostWriter(ctx context.Context, person string) (fixedCostWriter, error) {
	names, err := s.categoryNamer(ctx, person)
	return fixedCostWriter{server: s, language: s.languageOf(ctx), words: s.ledgerWords(), names: names}, err
}

func (w fixedCostWriter) say(key string, values map[string]string) string {
	return w.server.opts.Phrases.Say(w.language, key, values)
}

func (w fixedCostWriter) onDay(key string, day time.Time) *string {
	return optional(w.say(key, map[string]string{"day": w.words.Day(w.language, day)}))
}

func (w fixedCostWriter) fixedCost(f expenses.FixedCost) appapi.FixedCost {
	state := "active"
	switch {
	case f.Paused:
		state = "paused"
	case f.Ended():
		state = "ended"
	}
	out := appapi.FixedCost{FixedCostId: f.ID, Name: f.Name, PaymentMethod: optional(f.PaymentMethod), Note: optional(f.Note), Currency: f.Currency, CurrencySymbol: currencySymbol(f.Currency), Asking: []appapi.FixedCostAsk{}, AmountLabel: w.say(brain.PhraseFixedVaries, nil), Rrule: f.Rule,
		RepeatLabel: w.server.opts.Phrases.ValueText(w.language, changeview.FixedRepeat(f.Rule)), Start: openapi_types.Date{Time: f.Start}, Last: dateOrNil(f.Last), State: state,
		StateLabel: w.server.texts.say(w.language, "fixed_cost.state."+state, nil), CanPause: !f.Paused, CanResume: f.Paused, CreatedAt: f.CreatedAt, UpdatedAt: f.UpdatedAt}
	if f.Category != "" {
		category := w.names.category(f.Category)
		out.Category = &category
	}
	if f.Amount != nil {
		amount := moneyOf(*f.Amount)
		out.Amount, out.AmountLabel = &amount, w.words.Money(w.language, *f.Amount)
	}
	if state == "active" {
		key := brain.PhraseFixedNextRecords
		if f.Amount == nil {
			key = brain.PhraseFixedNextAsks
		}
		out.Next, out.NextLabel = dateOrNil(f.Next), w.onDay(key, f.Next)
		if f.Said != nil {
			said := moneyOf(*f.Said)
			out.NextAmount = &said
			out.NextLabel = optional(w.say(brain.PhraseFixedNextSaid, map[string]string{"day": w.words.Day(w.language, f.Next), "amount": w.words.Money(w.language, *f.Said)}))
		}
	}
	if !f.Paused {
		for _, day := range slices.Backward(f.Asks) {
			out.Asking = append(out.Asking, appapi.FixedCostAsk{DueOn: openapi_types.Date{Time: day}, Label: *w.onDay(brain.PhraseFixedAsking, day)})
		}
	}
	return out
}

func (w fixedCostWriter) hint(habit expenses.Habit) appapi.FixedCostHint {
	return appapi.FixedCostHint{HintId: habit.ID, Name: habit.Name, Amount: moneyOf(habit.Amount), Note: w.words.HabitDays(w.language, habit)}
}

// fixedCostsFor 是这次请求的账号和写法；没有记账时回 501。
func (s *Server) fixedCostsFor(ctx context.Context) (string, fixedCostWriter, *problemReply) {
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return "", fixedCostWriter{}, denied
	}
	writer, err := s.fixedCostWriter(ctx, person)
	if err != nil {
		reply := s.expensesProblem(ctx, "读分类", err)
		return "", writer, &reply
	}
	return person, writer, nil
}

// fixedCostProblem 同 expensesProblem，另有固定支出自己的几种。
func (s *Server) fixedCostProblem(ctx context.Context, what string, err error) problemReply {
	for _, conflict := range []struct {
		err error
		key string
	}{{expenses.ErrFixedCostsFull, "fixed_cost.full"}, {expenses.ErrState, "fixed_cost.nothing_due"}, {expenses.ErrNotDue, "fixed_cost.not_due"}, {expenses.ErrNotThisOne, "fixed_cost.not_this_one"}} {
		if errors.Is(err, conflict.err) {
			return s.conflict(ctx, s.texts.say(s.languageOf(ctx), conflict.key, nil))
		}
	}
	if have, already := expenses.AlreadyFixed(err); already {
		language, amount := s.languageOf(ctx), s.opts.Phrases.Say(s.languageOf(ctx), brain.PhraseFixedVaries, nil)
		if have.Amount != nil {
			amount = s.ledgerWords().Money(language, *have.Amount)
		}
		return s.conflict(ctx, s.texts.say(language, "fixed_cost.exists", map[string]string{"name": have.Name, "amount": amount,
			"repeat": s.opts.Phrases.ValueText(language, changeview.FixedRepeat(have.Rule))}))
	}
	return s.expensesProblem(ctx, what, err)
}

func (s *Server) fixedCostsMoved() {
	if s.opts.FixedCostsChanged != nil {
		s.opts.FixedCostsChanged()
	}
}

// ListFixedCosts 实现 appapi.StrictServerInterface。
func (s *Server) ListFixedCosts(ctx context.Context, _ appapi.ListFixedCostsRequestObject) (appapi.ListFixedCostsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	person, writer, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	list, err := s.opts.FixedCosts.FixedCosts(ctx, person)
	if err != nil {
		return s.fixedCostProblem(ctx, "读固定支出", err), nil
	}
	habits, err := s.opts.FixedCosts.Habits(ctx, person)
	if err != nil {
		return s.fixedCostProblem(ctx, "读像固定支出的规律", err), nil
	}
	monthly, err := s.opts.FixedCosts.MonthlyFixed(ctx, person, s.currencyOf(account), s.rates())
	if err != nil {
		return s.fixedCostProblem(ctx, "算固定支出一个月多少", err), nil
	}
	out := appapi.FixedCostList{FixedCosts: []appapi.FixedCost{}, Hints: []appapi.FixedCostHint{}, MonthlyNote: optional(writer.words.MonthlyFixed(writer.language, monthly)),
		MonthlyRestNote: optional(writer.words.MonthlyRest(writer.language, monthly))}
	if monthly.Known() {
		out.MonthlyTotal = new(s.convertedTotal(ctx, monthly.Sum, monthly.Total))
	}
	for _, f := range list {
		out.FixedCosts = append(out.FixedCosts, writer.fixedCost(f))
	}
	for _, habit := range habits {
		out.Hints = append(out.Hints, writer.hint(habit))
	}
	for _, rule := range expenses.FixedRules {
		start, err := s.opts.FixedCosts.SuggestedStart(rule)
		if err != nil {
			return s.fixedCostProblem(ctx, "算建议的第一天", err), nil
		}
		out.Repeats = append(out.Repeats, struct {
			Label          string             `json:"label"`
			Rrule          string             `json:"rrule"`
			SuggestedStart openapi_types.Date `json:"suggested_start"`
		}{s.opts.Phrases.ValueText(writer.language, changeview.FixedRepeat(rule)), rule, openapi_types.Date{Time: start}})
	}
	return appapi.ListFixedCosts200JSONResponse(out), nil
}

// CreateFixedCost 实现 appapi.StrictServerInterface。
func (s *Server) CreateFixedCost(ctx context.Context, request appapi.CreateFixedCostRequestObject) (appapi.CreateFixedCostResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	person, writer, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	body := request.Body
	input := expenses.FixedInput{Name: body.Name, Category: deref(body.Category), PaymentMethod: deref(body.PaymentMethod), Note: deref(body.Note), Currency: deref(body.Currency), Rule: body.Rrule,
		Start: body.Start.Time, Source: expenses.SourceApp, Language: writer.language}
	if body.Amount != nil {
		input.Amount, input.Currency = body.Amount.Amount, body.Amount.Currency
	}
	if input.Currency == "" {
		input.Currency = s.currencyOf(account)
	}
	created, err := s.opts.FixedCosts.CreateFixed(ctx, person, input)
	if err != nil {
		return s.fixedCostProblem(ctx, "加固定支出", err), nil
	}
	s.fixedCostsMoved()
	return appapi.CreateFixedCost201JSONResponse(writer.fixedCost(created)), nil
}

// GetFixedCost 实现 appapi.StrictServerInterface。
func (s *Server) GetFixedCost(ctx context.Context, request appapi.GetFixedCostRequestObject) (appapi.GetFixedCostResponseObject, error) {
	person, writer, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	f, err := s.opts.FixedCosts.FixedCost(ctx, person, request.FixedCostId)
	if err != nil {
		return s.fixedCostProblem(ctx, "读固定支出", err), nil
	}
	return appapi.GetFixedCost200JSONResponse(writer.fixedCost(f)), nil
}

// UpdateFixedCost 实现 appapi.StrictServerInterface。
func (s *Server) UpdateFixedCost(ctx context.Context, request appapi.UpdateFixedCostRequestObject) (appapi.UpdateFixedCostResponseObject, error) {
	person, writer, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	body := request.Body
	patch := expenses.FixedPatch{Name: body.Name, Category: body.Category, PaymentMethod: body.PaymentMethod, Note: body.Note, Rule: body.Rrule, Paused: body.Paused, ByOwner: true}
	switch {
	case body.Amount != nil && deref(body.ClearAmount):
		return s.invalid(ctx, fieldIssue{pointer: []string{"clear_amount"}, rule: "exclusive", values: map[string]string{"other": "amount"}}), nil
	case body.Amount != nil && body.Currency != nil:
		return s.invalid(ctx, fieldIssue{pointer: []string{"currency"}, rule: "exclusive", values: map[string]string{"other": "amount"}}), nil
	case body.Amount != nil:
		patch.Amount, patch.Currency = &body.Amount.Amount, &body.Amount.Currency
	case deref(body.ClearAmount):
		patch.Amount, patch.Currency = new(""), body.Currency
	default:
		patch.Currency = body.Currency
	}
	if body.Start != nil {
		patch.Start = &body.Start.Time
	}
	f, err := s.opts.FixedCosts.AmendFixed(ctx, person, request.FixedCostId, patch)
	if err != nil {
		return s.fixedCostProblem(ctx, "改固定支出", err), nil
	}
	s.fixedCostsMoved()
	return appapi.UpdateFixedCost200JSONResponse(writer.fixedCost(f)), nil
}

// DeleteFixedCost 实现 appapi.StrictServerInterface。
func (s *Server) DeleteFixedCost(ctx context.Context, request appapi.DeleteFixedCostRequestObject) (appapi.DeleteFixedCostResponseObject, error) {
	person, _, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	if _, err := s.opts.FixedCosts.DeleteFixed(ctx, person, request.FixedCostId); err != nil {
		return s.fixedCostProblem(ctx, "删固定支出", err), nil
	}
	return appapi.DeleteFixedCost204Response{}, nil
}

// RecordFixedCost 实现 appapi.StrictServerInterface。
func (s *Server) RecordFixedCost(ctx context.Context, request appapi.RecordFixedCostRequestObject) (appapi.RecordFixedCostResponseObject, error) {
	person, writer, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	body, id, dueOn := request.Body, request.FixedCostId, dateOf(request.Body.DueOn)
	var err error
	switch {
	case body.Amount != nil && body.ExpenseId != nil:
		return s.invalid(ctx, fieldIssue{pointer: []string{"expense_id"}, rule: "exclusive", values: map[string]string{"other": "amount"}}), nil
	case deref(body.Skip) && (body.Amount != nil || body.ExpenseId != nil):
		return s.invalid(ctx, fieldIssue{pointer: []string{"skip"}, rule: "exclusive", values: map[string]string{"other": "amount"}}), nil
	case body.Amount != nil:
		_, err = s.opts.FixedCosts.AnswerFixed(ctx, person, id, dueOn, body.Amount.Amount, body.Amount.Currency)
	case body.ExpenseId != nil:
		_, err = s.opts.FixedCosts.SettleWith(ctx, person, id, *body.ExpenseId, dueOn)
	case deref(body.Skip):
		_, err = s.opts.FixedCosts.SkipFixed(ctx, person, id, dueOn)
	default:
		return s.invalid(ctx, fieldIssue{pointer: []string{"amount"}, rule: "required"}), nil
	}
	if err != nil {
		return s.fixedCostProblem(ctx, "记固定支出这一次", err), nil
	}
	f, err := s.opts.FixedCosts.FixedCost(ctx, person, id)
	if err != nil {
		return s.fixedCostProblem(ctx, "读固定支出", err), nil
	}
	return appapi.RecordFixedCost200JSONResponse(writer.fixedCost(f)), nil
}

// AcceptFixedCostHint 实现 appapi.StrictServerInterface。
func (s *Server) AcceptFixedCostHint(ctx context.Context, request appapi.AcceptFixedCostHintRequestObject) (appapi.AcceptFixedCostHintResponseObject, error) {
	person, writer, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	f, err := s.opts.FixedCosts.AcceptHabit(ctx, person, request.HintId, writer.language)
	if err != nil {
		return s.fixedCostProblem(ctx, "照规律加固定支出", err), nil
	}
	s.fixedCostsMoved()
	return appapi.AcceptFixedCostHint201JSONResponse(writer.fixedCost(f)), nil
}

// DismissFixedCostHint 实现 appapi.StrictServerInterface。
func (s *Server) DismissFixedCostHint(ctx context.Context, request appapi.DismissFixedCostHintRequestObject) (appapi.DismissFixedCostHintResponseObject, error) {
	person, _, denied := s.fixedCostsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	if err := s.opts.FixedCosts.DismissHabit(ctx, person, request.HintId); err != nil {
		return s.fixedCostProblem(ctx, "不当固定支出", err), nil
	}
	return appapi.DismissFixedCostHint204Response{}, nil
}

func (s *Server) expenseSettings(ctx context.Context, person string) (appapi.ExpenseSettings, error) {
	total, err := s.opts.FixedCosts.MonthlyTotal(ctx, person)
	if err != nil || total == nil {
		return appapi.ExpenseSettings{}, err
	}
	limit := moneyOf(*total)
	return appapi.ExpenseSettings{MonthlyTotal: &limit}, nil
}

// GetExpenseSettings 实现 appapi.StrictServerInterface。
func (s *Server) GetExpenseSettings(ctx context.Context, _ appapi.GetExpenseSettingsRequestObject) (appapi.GetExpenseSettingsResponseObject, error) {
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	settings, err := s.expenseSettings(ctx, person)
	if err != nil {
		return s.expensesProblem(ctx, "读记账的设置", err), nil
	}
	return appapi.GetExpenseSettings200JSONResponse(settings), nil
}

// UpdateExpenseSettings 实现 appapi.StrictServerInterface。
func (s *Server) UpdateExpenseSettings(ctx context.Context, request appapi.UpdateExpenseSettingsRequestObject) (appapi.UpdateExpenseSettingsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	body := request.Body
	var total *money.Amount
	switch {
	case body.MonthlyTotal != nil && deref(body.ClearMonthlyTotal):
		return s.invalid(ctx, fieldIssue{pointer: []string{"clear_monthly_total"}, rule: "exclusive", values: map[string]string{"other": "monthly_total"}}), nil
	case body.MonthlyTotal != nil:
		amount, err := money.ParseAmount(body.MonthlyTotal.Amount, body.MonthlyTotal.Currency)
		if err != nil {
			return s.expensesProblem(ctx, "定每月总额", fieldissue.InBody(expenses.ErrInvalid, "amount", nil, err.Error(), "monthly_total")), nil
		}
		if amount.Currency != s.currencyOf(account) {
			return s.invalid(ctx, fieldIssue{pointer: []string{"monthly_total", "currency"}, rule: "currency"}), nil
		}
		total = &amount
	case !deref(body.ClearMonthlyTotal): // 只写了 false：什么都没要改
		settings, err := s.expenseSettings(ctx, person)
		if err != nil {
			return s.expensesProblem(ctx, "读记账的设置", err), nil
		}
		return appapi.UpdateExpenseSettings200JSONResponse(settings), nil
	}
	if err := s.opts.FixedCosts.SetMonthlyTotal(ctx, person, total); err != nil {
		return s.expensesProblem(ctx, "定每月总额", err), nil
	}
	settings, err := s.expenseSettings(ctx, person)
	if err != nil {
		return s.expensesProblem(ctx, "读记账的设置", err), nil
	}
	return appapi.UpdateExpenseSettings200JSONResponse(settings), nil
}

// comparison、budget 是统计里加的两块；比不了、没定的为 nil。
func (s *Server) comparison(ctx context.Context, person, currency string, summary expenses.Summary, names categoryNamer) (*appapi.ExpenseComparison, error) {
	now := time.Now()
	through := summary.To.In(time.Local).AddDate(0, 0, -1)
	if through.After(now) {
		through = now
	}
	through = time.Date(through.Year(), through.Month(), through.Day(), 0, 0, 0, 0, time.UTC)
	found, err := s.opts.FixedCosts.CompareMonth(ctx, person, currency, s.rates(), through)
	if err != nil || found == nil {
		return nil, err
	}
	words, language := s.ledgerWords(), s.languageOf(ctx)
	row := func(compared expenses.Compared, note string) appapi.ExpenseComparedRow {
		biggest := []appapi.ExpenseComparedItem{}
		for _, expense := range compared.Biggest {
			biggest = append(biggest, appapi.ExpenseComparedItem{ExpenseId: expense.ID, Merchant: expense.Merchant, SpentAt: expense.SpentAt, Total: moneyOf(expense.Total)})
		}
		return appapi.ExpenseComparedRow{Spent: moneyOf(compared.Spent), Usual: moneyOf(compared.Usual), Over: compared.Over, Note: note, Biggest: biggest}
	}
	note := words.ComparedTotal(language, *found)
	out := &appapi.ExpenseComparison{Months: found.Months, Through: openapi_types.Date{Time: found.Through}, Note: note, ShortNote: words.ComparedShort(language, *found), Total: row(found.Total, note), Categories: []appapi.ExpenseComparedRow{}}
	for _, compared := range found.Categories {
		name := s.opts.Phrases.Say(language, brain.PhraseLedgerUncategorized, nil)
		var category *appapi.ExpenseCategory
		if compared.Category != "" {
			category = new(names.category(compared.Category))
			name = category.Name
		}
		line := row(compared, words.ComparedCategory(language, *found, compared, name))
		line.Category = category
		out.Categories = append(out.Categories, line)
	}
	return out, nil
}

func (s *Server) budget(ctx context.Context, person string, summary expenses.Summary) (*appapi.ExpenseBudget, error) {
	if now := time.Now(); now.Before(summary.From) || !now.Before(summary.To) { // 只看这个月的
		return nil, nil
	}
	budget, err := s.opts.FixedCosts.BudgetOf(ctx, person, summary.From, s.rates())
	if err != nil || budget == nil {
		return nil, err
	}
	return &appapi.ExpenseBudget{Limit: moneyOf(budget.Limit), Spent: moneyOf(budget.Spent), Share: float32(budget.Share()), Note: s.ledgerWords().BudgetNote(s.languageOf(ctx), *budget)}, nil
}

// fixedCostsAsking 是「等你处理」里固定支出问这次多少的；fixedCostHints 是问要不要当固定支出的。
type fixedCostsAsking struct{ s *Server }

func (fixedCostsAsking) kind() string { return pendingFixedCost }

func (fixedCostsAsking) seenBy(accounts.Account) bool { return true }

func (f fixedCostsAsking) count(ctx context.Context, account accounts.Account) (int, error) {
	list, err := f.s.opts.FixedCosts.AskingFixed(ctx, account.OwnerPerson) // 每人没几条
	count := 0
	for _, asking := range list {
		count += len(asking.Asks)
	}
	return count, err
}

func (f fixedCostsAsking) list(ctx context.Context, account accounts.Account, limit int) ([]appapi.PendingItem, error) {
	list, err := f.s.opts.FixedCosts.AskingFixed(ctx, account.OwnerPerson)
	if err != nil {
		return nil, err
	}
	words, language := f.s.ledgerWords(), f.s.languageOf(ctx)
	var items []appapi.PendingItem
	for _, asking := range list {
		id, code, symbol := asking.ID, asking.Currency, currencySymbol(asking.Currency)
		for _, day := range slices.Backward(asking.Asks) { // 最近的在前
			items = append(items, appapi.PendingItem{PendingId: pendingFixedCost + ":" + id + ":" + day.Format(time.DateOnly), Kind: pendingFixedCost, Title: f.s.pendingText(ctx, "fixed_cost.title", nil),
				Detail: &asking.Name, Note: optional(f.s.pendingText(ctx, "fixed_cost.note", map[string]string{"day": words.Day(language, day)})), At: homeMidnight(day),
				Target: appapi.PendingTarget{Screen: screenFixedCost, FixedCostId: &id, DueOn: &openapi_types.Date{Time: day}, Currency: &code, CurrencySymbol: &symbol}})
		}
	}
	slices.SortStableFunc(items, func(a, b appapi.PendingItem) int { return b.At.Compare(a.At) })
	return items[:min(len(items), limit)], nil
}

type fixedCostHints struct{ s *Server }

func (fixedCostHints) kind() string { return pendingFixedCostHint }

func (fixedCostHints) seenBy(accounts.Account) bool { return true }

func (f fixedCostHints) count(ctx context.Context, account accounts.Account) (int, error) {
	list, err := f.s.opts.FixedCosts.Habits(ctx, account.OwnerPerson)
	return len(list), err
}

func (f fixedCostHints) list(ctx context.Context, account accounts.Account, limit int) ([]appapi.PendingItem, error) {
	list, err := f.s.opts.FixedCosts.Habits(ctx, account.OwnerPerson)
	if err != nil {
		return nil, err
	}
	words, language := f.s.ledgerWords(), f.s.languageOf(ctx)
	var items []appapi.PendingItem
	for _, habit := range list[:min(len(list), limit)] {
		id := habit.ID
		items = append(items, appapi.PendingItem{PendingId: pendingFixedCostHint + ":" + id, Kind: pendingFixedCostHint, Title: f.s.pendingText(ctx, "fixed_cost_hint.title", nil), Detail: &habit.Name,
			Note: optional(words.HabitDays(language, habit)), At: homeMidnight(habit.Days[len(habit.Days)-1]), Target: appapi.PendingTarget{Screen: screenFixedCosts, HintId: &id}})
	}
	return items, nil
}
