package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

// 记账的工具名（只在这里定义一处）。
const (
	AddExpenseTool    = "add_expense"
	FindExpensesTool  = "find_expenses"
	UpdateExpenseTool = "update_expense"
	DeleteExpenseTool = "delete_expense"
)

// 记账工具的定值：查一次最长查多长一段、结果里列几笔（多的只报个数：模型念不完）。
const (
	maxExpenseSpan = 366 * 24 * time.Hour
	listedExpenses = 20
)

// ExpenseBook 是记账的工具用到的（expenses.Service 实现）。
type ExpenseBook interface {
	File(ctx context.Context, person string, pictures []attachments.Picture, hint expenses.Hint) (receipt expenses.Receipt, again bool, err error)
	Create(ctx context.Context, person string, draft expenses.Draft) (expenses.Expense, error)
	Expense(ctx context.Context, person, id string) (expenses.Expense, error)
	Expenses(ctx context.Context, person string, filter expenses.Filter) ([]expenses.Expense, error)
	Find(ctx context.Context, person, text string, filter expenses.Filter) (matched, related []expenses.Expense, err error)
	Amend(ctx context.Context, person, id string, change func(current *expenses.Draft)) (expenses.Expense, error)
	Preview(ctx context.Context, person, id string, change func(current *expenses.Draft)) (before, after expenses.Expense, err error)
	Delete(ctx context.Context, person, id string) error
	Categories(ctx context.Context, person string) ([]expenses.Category, error)
	CategoryUsed(ctx context.Context, person, key, except string) (bool, error)
	CategoryOfMerchant(ctx context.Context, person, merchant string) (string, error)
	MaybeFixed(ctx context.Context, person string, expense expenses.Expense) (likely expenses.Likely, ok bool, err error)
	KeepDeleted() time.Duration
}

// ExpenseMoney 是记账的工具算钱用的：这个人的默认货币（没说币种时用、汇总换成它），换算的汇率。
type ExpenseMoney struct {
	CurrencyOf func(ctx context.Context, person string) string
	Rates      money.Converter
}

// ExpenseTools 是记账的工具：交小票（pictures 不为 nil 时有：能取到对话里发的图），记一笔（直接记，复述）、查（按时间段、分类汇总，或按内容找）、改（直接改，复述）、
// 删（能找回，有时要先问主人，见 AddRemovalTool）。分类的键写在说明里（固定的几类）；这个人自己加的分类由 ExpenseCategoryNote 按人补进说明。
func ExpenseTools(book ExpenseBook, pictures ConversationPictures, cash ExpenseMoney, location *time.Location, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "expenses")
	desk := expenseDesk{book: book, pictures: pictures, cash: cash, location: location, logger: logger}
	keys := strings.Join(expenses.BuiltinCategories, "、")
	withReceipt := "拍了小票的不用这个：让主人在 App 里交小票。"
	if pictures != nil {
		withReceipt = "主人在对话里发了小票的图，不用这个，用 " + FileReceiptTool + "；他说要记一张小票、又没有发图时，请他在 App 或网页的对话里发图，或者在记账页交。"
	}
	return func(server *mcp.Server) {
		if pictures != nil {
			desk.addReceiptTool(server, keys)
		}
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: AddExpenseTool, Annotations: Changes,
			Description: "给主人记一笔花销（App 的账本里看得到）。主人说「午饭 1200」「昨天在全家买咖啡花了 300」「记一下电费 8000 日元」这类时用：" +
				"不用先问，直接记，记好后一句话复述记了什么、多少钱、哪个分类（错了主人会让你改）。没说币种不填（用主人的默认货币），没说哪天不填（就是现在）。" +
				"分类从这些键里选：" + keys + "；拿不准不填（会按这家店以前记的分类补）。都不合适时 category 不填，suggested_category 写建议的新分类名，" +
				"复述时告诉主人可以在 App 里加这个分类。结果里 first_use_of_category 为 true 时顺带说一句这是第一次用这个分类；有 maybe_fixed_cost 时问主人是不是那条固定支出的这一次，是的话用 " + ChangeFixedCostTool + " 的 same_as 认成同一笔。" +
				withReceipt + "连金额都没说时才问主人。"}),
			desk.add)
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: FindExpensesTool, Annotations: ReadOnly,
			Description: "查主人的账：按时间段汇总（from、to，可以只看一个分类）、或按内容找（query，例如「咖啡」「牛肉」「亚马逊」，不限时间、意思相近的也找得到）。" +
				"主人问「这个月花了多少」「上周吃饭花了多少」「上次买牛肉多少钱」时用；要改、删某一笔时先用它找到 id。合计已换成主人的默认货币，" +
				"只算写着这几个字的；related_not_counted 是意思可能相近、没算进合计的几笔，你判断是不是主人问的：是的话自己加上并说明，不是就不提。" +
				"有没换算进去的币种会单独列出。时间按情况说明里现在的日期和时间算；说给主人听时挑重点，不要逐笔念。分类的键：" + keys + "。"}),
			desk.find)
		AddAskedChangeTool(server, &mcp.Tool{Name: UpdateExpenseTool,
			Description: "改主人的一笔账：只填要改的几项（金额、币种、店或内容、分类、时间、付款方式、说明）。主人说「刚才那笔改成 1500」「那笔算交通」时用，" +
				"id 用记账、查账结果里的。改好后一句话复述改成了什么。分类的键：" + keys + "。"},
			desk.toAmend, desk.update)
		AddRemovalTool(server, &mcp.Tool{Name: DeleteExpenseTool,
			Description: "删主人的一笔账（连原图一起）。id 用记账、查账结果里的；" + desk.restorableNote()},
			desk.toRemove, desk.remove)
	}
}

// ExpenseCategoryNote 是记账工具说明里按人补的一段：这个人自己加的分类（键和名字）。没加过时不补（说明和大家共用的一样，不影响缓存）。
func ExpenseCategoryNote(book ExpenseBook) Personalizer {
	return func(ctx context.Context, person string) (string, error) {
		categories, err := book.Categories(ctx, person)
		if err != nil {
			return "", err
		}
		var custom []string
		for _, category := range categories {
			if !category.Builtin {
				custom = append(custom, category.Key+"（"+category.Name+"）")
			}
		}
		if len(custom) == 0 {
			return "", nil
		}
		return "主人自己加的分类（键（名字））：" + strings.Join(custom, "、") + "。", nil
	}
}

type expenseDesk struct {
	book     ExpenseBook
	pictures ConversationPictures
	cash     ExpenseMoney
	location *time.Location
	logger   *slog.Logger
}

type addExpenseInput struct {
	Amount            string `json:"amount" jsonschema:"金额（十进制数字，例如 1200、3.5）"`
	Currency          string `json:"currency,omitempty" jsonschema:"币种（ISO 4217，例如 JPY、USD）：主人说了才填"`
	What              string `json:"what" jsonschema:"花在什么上（简短，用主人的话，例如「午饭」「咖啡」「电费」）"`
	Merchant          string `json:"merchant,omitempty" jsonschema:"店或商家（主人说了才填，例如「全家」「亚马逊」）"`
	Category          string `json:"category,omitempty" jsonschema:"分类的键；拿不准不填"`
	SuggestedCategory string `json:"suggested_category,omitempty" jsonschema:"分类都不合适时：建议的新分类名（用主人的语言）"`
	SpentAt           string `json:"spent_at,omitempty" jsonschema:"什么时候花的（RFC 3339，带时区偏移）；没说不填 = 现在"`
	PaymentMethod     string `json:"payment_method,omitempty" jsonschema:"付款方式（主人说了才填）"`
	Note              string `json:"note,omitempty" jsonschema:"主人要记的别的细节"`
}

// expenseView 是交给模型看的一笔账（金额是「数值 币种」，时间是当地时间）。
type expenseView struct {
	ID            string   `json:"id"`
	SpentAt       string   `json:"spent_at"`
	Merchant      string   `json:"merchant"`
	Items         []string `json:"items,omitempty"` // 明细的名称（有通俗名用通俗名），最多几样
	Total         string   `json:"total"`
	Category      string   `json:"category,omitempty"` // 键
	CategoryName  string   `json:"category_name,omitempty"`
	PaymentMethod string   `json:"payment_method,omitempty"`
	Note          string   `json:"note,omitempty"`
	FromReceipt   bool     `json:"from_receipt,omitempty"` // 有小票的原图
}

type addExpenseOutput struct {
	Expense expenseView `json:"expense"`
	// CategoryFromMerchant：分类是按这家店以前记的补上的
	CategoryFromMerchant bool   `json:"category_from_merchant,omitempty"`
	FirstUseOfCategory   bool   `json:"first_use_of_category,omitempty"`
	SuggestedCategory    string `json:"suggested_category,omitempty"`
	// MaybeFixedCost：像是哪条固定支出的这一次，要问主人
	MaybeFixedCost *maybeFixedCost `json:"maybe_fixed_cost,omitempty"`
}

type maybeFixedCost struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Day             string `json:"day"`                        // 那条固定支出的哪天那次
	AlreadyRecorded bool   `json:"already_recorded,omitempty"` // 那次已经自动记过了：是同一笔的话现在记了两遍
}

// add 记一笔：店名没说时用「花在什么上」；说了店名时「花在什么上」记成一行明细。分类认不出、没填时按这家店以前记的补。
func (d expenseDesk) add(ctx context.Context, in addExpenseInput) (addExpenseOutput, error) {
	person := brain.SpeakerFrom(ctx)
	what, merchant := strings.TrimSpace(in.What), strings.TrimSpace(in.Merchant)
	spent, err := d.spentAt(in.SpentAt)
	if err != nil {
		return addExpenseOutput{}, brain.InvalidArguments(err)
	}
	draft := expenses.Draft{Merchant: cmp.Or(merchant, what), SpentAt: &spent, Currency: d.currency(ctx, person, in.Currency),
		Total: strings.TrimSpace(in.Amount), PaymentMethod: in.PaymentMethod, Note: in.Note, FromOutside: brain.SeesOutsideContent(ctx)}
	if merchant != "" && what != "" {
		draft.Items = []expenses.DraftItem{{Name: what, Amount: draft.Total}}
	}
	out := addExpenseOutput{SuggestedCategory: strings.TrimSpace(in.SuggestedCategory)}
	if draft.Category, out.CategoryFromMerchant, err = d.category(ctx, person, in.Category, draft.Merchant); err != nil {
		return addExpenseOutput{}, err
	}
	if draft.Category != "" {
		used, err := d.book.CategoryUsed(ctx, person, draft.Category, "")
		if err != nil {
			return addExpenseOutput{}, err
		}
		out.FirstUseOfCategory = !used
	}
	expense, err := d.book.Create(ctx, person, draft)
	d.logger.Info("语音记账", "id", expense.ID, "category", draft.Category, "from_merchant", out.CategoryFromMerchant, "err", err)
	if errors.Is(err, expenses.ErrInvalid) {
		return addExpenseOutput{}, brain.InvalidArguments(err)
	}
	if err != nil {
		return addExpenseOutput{}, err
	}
	if likely, ok, err := d.book.MaybeFixed(ctx, person, expense); err != nil {
		d.logger.Warn("没看成像不像固定支出：不提", "err", err)
	} else if ok {
		noteFromOutside(ctx, likely.Fixed.FromOutside)
		out.MaybeFixedCost = &maybeFixedCost{ID: likely.Fixed.ID, Name: likely.Fixed.Name, Day: day(likely.Day), AlreadyRecorded: likely.Recorded}
	}
	out.Expense, err = d.view(ctx, person, expense)
	return out, err
}

// category 是记账用的分类：认得的键照用；没填、认不出时按这家店最近一笔的分类（fromMerchant），都没有时不分类。
func (d expenseDesk) category(ctx context.Context, person, key, merchant string) (category string, fromMerchant bool, err error) {
	if key = strings.TrimSpace(key); key != "" {
		categories, err := d.book.Categories(ctx, person)
		if err != nil {
			return "", false, err
		}
		if slices.ContainsFunc(categories, func(category expenses.Category) bool { return category.Key == key }) {
			return key, false, nil
		}
	}
	previous, err := d.book.CategoryOfMerchant(ctx, person, merchant)
	return previous, previous != "", err
}

type findExpensesInput struct {
	From     string `json:"from,omitempty" jsonschema:"按时间段查：从什么时候起（RFC 3339，带时区偏移）"`
	To       string `json:"to,omitempty" jsonschema:"按时间段查：到什么时候为止（不含；RFC 3339，带时区偏移）"`
	Category string `json:"category,omitempty" jsonschema:"只看这个分类（键）"`
	Query    string `json:"query,omitempty" jsonschema:"按内容找：店名、买的东西（不限时间；和 from、to 一起填时只看那段时间里的）"`
	ID       string `json:"id,omitempty" jsonschema:"知道编号时只看这一笔（别的都不用填）"`
}

type categoryTotal struct {
	Category string `json:"category,omitempty"` // 键；没分类的为空
	Name     string `json:"name,omitempty"`     // 自己加的分类的名字
	Total    string `json:"total"`
	Count    int    `json:"count"`
}

type findExpensesOutput struct {
	Count int `json:"count"`
	// Total 换成默认货币的合计；NotCounted 是没有汇率、没算进合计的币种（这几种的原始金额在 ByCurrency）
	Total      string          `json:"total"`
	ByCurrency []string        `json:"by_currency,omitempty"`
	NotCounted []string        `json:"not_counted_currencies,omitempty"`
	ByCategory []categoryTotal `json:"by_category,omitempty"`
	Expenses   []expenseView   `json:"expenses"` // 新的在前，最多 listedExpenses 笔
	More       int             `json:"more,omitempty"`
	// Related：文字上没有 query、意思相近的几笔，没算进上面的合计和笔数
	Related []expenseView `json:"related_not_counted,omitempty"`
}

// find 查账：from、to 和 query 至少给一样；按时间段时最长 maxExpenseSpan。
func (d expenseDesk) find(ctx context.Context, in findExpensesInput) (findExpensesOutput, error) {
	person, query := brain.SpeakerFrom(ctx), strings.TrimSpace(in.Query)
	if in.ID != "" {
		one, err := d.book.Expense(ctx, person, in.ID)
		if errors.Is(err, expenses.ErrNotFound) {
			return findExpensesOutput{}, brain.NoRetry(errors.New("没有这笔账了（删掉了）：照实告诉主人"))
		} else if err != nil {
			return findExpensesOutput{}, err
		}
		return d.summary(ctx, person, []expenses.Expense{one}, nil)
	}
	var from, to time.Time
	if in.From != "" || in.To != "" {
		var errFrom, errTo error
		from, errFrom = time.Parse(time.RFC3339, in.From)
		to, errTo = time.Parse(time.RFC3339, in.To)
		switch {
		case errFrom != nil || errTo != nil:
			return findExpensesOutput{}, brain.InvalidArguments(errors.New("from、to 要一起填，是 RFC 3339 的时间、带时区偏移"))
		case !to.After(from):
			return findExpensesOutput{}, brain.InvalidArguments(errors.New("to 要晚于 from"))
		case to.Sub(from) > maxExpenseSpan:
			return findExpensesOutput{}, brain.InvalidArguments(errors.New("一次最多查一年：分几段查"))
		}
	} else if query == "" {
		return findExpensesOutput{}, brain.InvalidArguments(errors.New("from、to（按时间段）和 query（按内容）至少填一样"))
	}
	var found, related []expenses.Expense
	var err error
	filter := expenses.Filter{From: from, To: to, Category: in.Category}
	if query != "" {
		found, related, err = d.book.Find(ctx, person, query, filter)
	} else {
		found, err = d.book.Expenses(ctx, person, filter)
	}
	d.logger.Info("查账", "from", in.From, "to", in.To, "category", in.Category, "query", query != "", "found", len(found), "err", err)
	if err != nil {
		return findExpensesOutput{}, err
	}
	return d.summary(ctx, person, found, related)
}

// summary 汇总查到的账：合计换成这个人的默认货币，按分类分组（大的在前），列出最新的几笔。
func (d expenseDesk) summary(ctx context.Context, person string, found, related []expenses.Expense) (findExpensesOutput, error) {
	names, err := d.categoryNames(ctx, person)
	if err != nil {
		return findExpensesOutput{}, err
	}
	target := d.currency(ctx, person, "")
	all, byCategory := money.Sum{}, map[string]money.Sum{}
	counts := map[string]int{}
	for _, expense := range found {
		all.Add(expense.Total)
		if byCategory[expense.Category] == nil {
			byCategory[expense.Category] = money.Sum{}
		}
		byCategory[expense.Category].Add(expense.Total)
		counts[expense.Category]++
	}
	total, err := money.ConvertWhatCan(d.cash.Rates, all, target)
	if err != nil {
		return findExpensesOutput{}, err
	}
	out := findExpensesOutput{Count: len(found), Total: total.Amount.String(), NotCounted: total.Missing, Expenses: []expenseView{}}
	if len(all.Currencies()) > 1 || len(total.Missing) > 0 {
		for _, code := range all.Currencies() {
			out.ByCurrency = append(out.ByCurrency, all.Amount(code).String())
		}
	}
	var micros = map[string]int64{}
	for key, sum := range byCategory {
		converted, err := money.ConvertWhatCan(d.cash.Rates, sum, target)
		if err != nil {
			return findExpensesOutput{}, err
		}
		micros[key] = converted.Amount.Micros
		out.ByCategory = append(out.ByCategory, categoryTotal{Category: key, Name: names[key], Total: converted.Amount.String(), Count: counts[key]})
	}
	slices.SortFunc(out.ByCategory, func(a, b categoryTotal) int {
		return cmp.Or(cmp.Compare(micros[b.Category], micros[a.Category]), strings.Compare(a.Category, b.Category))
	})
	for _, expense := range found[:min(len(found), listedExpenses)] {
		out.Expenses = append(out.Expenses, d.viewNamed(ctx, expense, names))
	}
	out.More = max(len(found)-listedExpenses, 0)
	for _, expense := range related {
		out.Related = append(out.Related, d.viewNamed(ctx, expense, names))
	}
	return out, nil
}

type updateExpenseInput struct {
	ID            string `json:"id" jsonschema:"账的编号（记账、查账结果里的 id）"`
	Amount        string `json:"amount,omitempty" jsonschema:"新的金额（十进制数字）"`
	Currency      string `json:"currency,omitempty" jsonschema:"新的币种（ISO 4217）"`
	Merchant      string `json:"merchant,omitempty" jsonschema:"新的店或内容"`
	Category      string `json:"category,omitempty" jsonschema:"新的分类（键）"`
	SpentAt       string `json:"spent_at,omitempty" jsonschema:"新的时间（RFC 3339，带时区偏移）"`
	PaymentMethod string `json:"payment_method,omitempty" jsonschema:"新的付款方式"`
	Note          string `json:"note,omitempty" jsonschema:"新的说明"`
}

type expenseOutput struct {
	Expense expenseView `json:"expense"`
}

// edit 把参数换成怎么改（只改给了的几项）；改金额时，只有一行明细、而且它就是原来的合计（语音记的那种）时这一行跟着改，小票的明细不动。
func (d expenseDesk) edit(ctx context.Context, person string, in updateExpenseInput) (func(current *expenses.Draft), error) {
	category := strings.TrimSpace(in.Category)
	if category != "" {
		known, _, err := d.category(ctx, person, category, "")
		if err != nil {
			return nil, err
		}
		if known != category {
			return nil, brain.InvalidArguments(errors.New("没有这个分类：用说明里列的键"))
		}
	}
	var spent *time.Time
	if in.SpentAt != "" {
		at, err := d.spentAt(in.SpentAt)
		if err != nil {
			return nil, brain.InvalidArguments(err)
		}
		spent = &at
	}
	outside := brain.SeesOutsideContent(ctx)
	return func(current *expenses.Draft) {
		current.FromOutside = current.FromOutside || outside
		if amount := strings.TrimSpace(in.Amount); amount != "" {
			if len(current.Items) == 1 && current.Items[0].Amount == current.Total {
				current.Items[0].Amount = amount
			}
			current.Total = amount
		}
		current.SpentAt = cmp.Or(spent, current.SpentAt)
		current.Category = cmp.Or(category, current.Category)
		current.Currency = cmp.Or(strings.TrimSpace(in.Currency), current.Currency)
		current.Merchant = cmp.Or(strings.TrimSpace(in.Merchant), current.Merchant)
		current.PaymentMethod = cmp.Or(strings.TrimSpace(in.PaymentMethod), current.PaymentMethod)
		current.Note = cmp.Or(strings.TrimSpace(in.Note), current.Note)
	}, nil
}

// toAmend 是给主人看的一次改账：动的是哪一笔，每一项改成什么。
func (d expenseDesk) toAmend(ctx context.Context, in updateExpenseInput) ([]brain.ActionItem, error) {
	person := brain.SpeakerFrom(ctx)
	edit, err := d.edit(ctx, person, in)
	if err != nil {
		return nil, err
	}
	before, after, err := d.book.Preview(ctx, person, in.ID, edit)
	if err != nil {
		return nil, expenseFailure(err)
	}
	names, err := d.categoryNames(ctx, person)
	if err != nil {
		return nil, err
	}
	return append([]brain.ActionItem{changeview.ExpenseItem(before)}, changeview.ExpenseFields(before, after,
		func(key string) brain.ItemValue { return changeview.CategoryValue(key, names) })...), nil
}

func (d expenseDesk) update(ctx context.Context, in updateExpenseInput) (expenseOutput, error) {
	person := brain.SpeakerFrom(ctx)
	edit, err := d.edit(ctx, person, in)
	if err != nil {
		return expenseOutput{}, err
	}
	updated, err := d.book.Amend(ctx, person, in.ID, edit)
	d.logger.Info("语音改账", "id", in.ID, "err", err)
	if err != nil {
		return expenseOutput{}, expenseFailure(err)
	}
	view, err := d.view(ctx, person, updated)
	return expenseOutput{Expense: view}, err
}

// expenseFailure 把记账的错误换成交给模型的：编号不对的叫它先查，内容不合规的叫它改。
func expenseFailure(err error) error {
	switch {
	case errors.Is(err, expenses.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的账：先用 " + FindExpensesTool + " 找到 id"))
	case errors.Is(err, expenses.ErrInvalid):
		return brain.InvalidArguments(err)
	}
	return err
}

// restorableNote 写明删了多久以内找得回来（部署的设置）。
func (d expenseDesk) restorableNote() string {
	if days := int(d.book.KeepDeleted() / (24 * time.Hour)); days > 0 {
		return fmt.Sprintf("删了 %d 天内找得回来。", days)
	}
	return "删了找得回来。"
}

type deleteExpenseInput struct {
	ID string `json:"id" jsonschema:"账的编号（记账、查账结果里的 id）"`
}

type deleteExpenseOutput struct {
	Deleted expenseView `json:"deleted"`
}

// toRemove 是要删的那一笔（给主人看的）；没有这个编号时叫模型先查。
func (d expenseDesk) toRemove(ctx context.Context, in deleteExpenseInput) ([]brain.ActionItem, error) {
	expense, err := d.book.Expense(ctx, brain.SpeakerFrom(ctx), in.ID)
	if err != nil {
		return nil, expenseFailure(err)
	}
	return []brain.ActionItem{changeview.ExpenseItem(expense)}, nil
}

func (d expenseDesk) remove(ctx context.Context, in deleteExpenseInput) (deleteExpenseOutput, error) {
	person := brain.SpeakerFrom(ctx)
	expense, err := d.book.Expense(ctx, person, in.ID)
	if errors.Is(err, expenses.ErrNotFound) {
		return deleteExpenseOutput{}, brain.InvalidArguments(errors.New("没有这个编号的账：先用 " + FindExpensesTool + " 找到 id"))
	}
	if err != nil {
		return deleteExpenseOutput{}, err
	}
	view, err := d.view(ctx, person, expense)
	if err != nil {
		return deleteExpenseOutput{}, err
	}
	err = d.book.Delete(ctx, person, in.ID)
	d.logger.Info("语音删账", "id", in.ID, "err", err)
	if err != nil {
		return deleteExpenseOutput{}, err
	}
	return deleteExpenseOutput{Deleted: view}, nil
}

// spentAt 是花销的时间：没说是现在。
func (d expenseDesk) spentAt(text string) (time.Time, error) {
	if strings.TrimSpace(text) == "" {
		return time.Now(), nil
	}
	spent, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, errors.New("spent_at 要是 RFC 3339 的时间、带时区偏移")
	}
	return spent, nil
}

// currency 是这一笔的币种：说了照用，没说用这个人的默认货币。
func (d expenseDesk) currency(ctx context.Context, person, said string) string {
	if said = strings.TrimSpace(said); said != "" {
		return strings.ToUpper(said)
	}
	return d.cash.CurrencyOf(ctx, person)
}

// categoryNames 是这个人自己加的分类的名字（键 → 名字）；固定的几类模型认得键，不另给名字。
func (d expenseDesk) categoryNames(ctx context.Context, person string) (map[string]string, error) {
	categories, err := d.book.Categories(ctx, person)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, category := range categories {
		if !category.Builtin {
			names[category.Key] = category.Name
		}
	}
	return names, nil
}

func (d expenseDesk) view(ctx context.Context, person string, expense expenses.Expense) (expenseView, error) {
	names, err := d.categoryNames(ctx, person)
	if err != nil {
		return expenseView{}, err
	}
	return d.viewNamed(ctx, expense, names), nil
}

// viewItems 是交给模型看的明细名称最多几样（小票上百行时只给开头几样，模型说个大概）。
const viewItems = 5

// viewNamed 是交给模型的一笔账；上面的字是别人写的，这一轮就算看过。
func (d expenseDesk) viewNamed(ctx context.Context, expense expenses.Expense, names map[string]string) expenseView {
	noteFromOutside(ctx, expense.FromOutside)
	view := expenseView{ID: expense.ID, SpentAt: expense.SpentAt.In(d.location).Format(time.RFC3339), Merchant: expense.Merchant,
		Total: expense.Total.String(), Category: expense.Category, CategoryName: names[expense.Category], PaymentMethod: expense.PaymentMethod,
		Note: expense.Note, FromReceipt: len(expense.Images) > 0}
	for _, item := range expense.Items[:min(len(expense.Items), viewItems)] {
		view.Items = append(view.Items, cmp.Or(item.PlainName, item.Name))
	}
	return view
}
