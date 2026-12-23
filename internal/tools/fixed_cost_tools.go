package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

// 固定支出的工具名（只在这里定义一处）。
const (
	AddFixedCostTool    = "add_fixed_cost"
	ListFixedCostsTool  = "list_fixed_costs"
	ChangeFixedCostTool = "change_fixed_cost"
	RecordFixedCostTool = "record_fixed_cost"
)

// 对一条固定支出做什么。
const (
	fixedActionChange = "change"
	fixedActionStop   = "stop"
	fixedActionResume = "resume"
	fixedActionDelete = "delete"
	fixedActionSameAs = "same_as"
)

// FixedCostBook 是固定支出的工具用到的（expenses.Service 实现）。
type FixedCostBook interface {
	ExpenseBook
	CreateFixed(ctx context.Context, person string, input expenses.FixedInput) (expenses.FixedCost, error)
	FixedCosts(ctx context.Context, person string) ([]expenses.FixedCost, error)
	FixedCost(ctx context.Context, person, id string) (expenses.FixedCost, error)
	PreviewFixed(ctx context.Context, person, id string, patch expenses.FixedPatch) (before, after expenses.FixedCost, err error)
	AmendFixed(ctx context.Context, person, id string, patch expenses.FixedPatch) (expenses.FixedCost, error)
	DeleteFixed(ctx context.Context, person, id string) (expenses.FixedCost, error)
	AnswerFixed(ctx context.Context, person, id, amount, currency string) (expenses.Expense, error)
	SkipFixed(ctx context.Context, person, id string) (expenses.FixedCost, error)
	SettleWith(ctx context.Context, person, id, expenseID string) (expenses.FixedCost, error)
}

// FixedCostTools 是固定支出的四个工具：加、查、改（停、重开、删、认成同一笔也是它）、说这次多少。changed 在加了、改了以后调用（今天就到日子的马上记）。
func FixedCostTools(book FixedCostBook, cash ExpenseMoney, location *time.Location, changed func(), logger *slog.Logger) Builtin {
	desk := fixedCostDesk{expenseDesk: expenseDesk{book: book, cash: cash, location: location, logger: logger.With("tool", "fixed_costs")}, fixed: book, changed: changed}
	keys := strings.Join(expenses.BuiltinCategories, "、")
	return func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: AddFixedCostTool, Annotations: Changes,
			Description: "加一条固定支出：每个月（每周、每年……）都要付的，房租、水电、订阅、会费。主人说「房租每月 27 号 8 万」「以后 Netflix 每月自动记」时用。" +
				"金额固定的，到那天自动记一笔账；每次不一样的（水电），amount 不填，到那天问他。只花一次的用 " + AddExpenseTool + "。从今天起记，以前的不补。" +
				"start 是下一次付款的日子（今天就是那天的填今天），没说是哪天的问他。加好后一句话复述：是什么、多少、哪天。分类从这些键里选：" + keys + "；拿不准不填。"},
			desk.create)
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListFixedCostsTool, Annotations: ReadOnly,
			Description: "看主人有哪些固定支出、下一次是哪天、哪几条在等他说这次多少（asking）。他问「每个月固定要付多少」，或者要改、停、删某一条而不知道编号时用。"}),
			desk.list)
		AddChangeOrRemovalTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ChangeFixedCostTool,
			Description: "改、停、重开、删一条固定支出：只管以后的，记过的账不动。「房租涨到 85000」改 amount；「电费不用自动记了，到时候问我」填 varies。退订了、不用付了用 stop；明说删掉才用 delete（能找回）。" +
				"主人说刚记的一笔就是某条固定支出的这一次时，用 same_as 加上 expense_id：不会记两遍，自动记过的那笔跟着拿掉。"}),
			func(in changeFixedCostInput) bool {
				return in.Action == fixedActionDelete || in.Action == fixedActionSameAs
			},
			desk.describe, desk.change)
		AddAskedChangeTool(server, &mcp.Tool{Name: RecordFixedCostTool, // 「这次没有」没有改动记录、撤不了：看过别人写的内容以后先问
			Description: "每次金额不一样的固定支出，主人说了这次多少时用它记（「电费 8123」），不要用 " + AddExpenseTool + " 另记一笔。id 在情况说明、" + ListFixedCostsTool + " 里。" +
				"他说这次没有的，skip 填 true。还没到日子就说了的也用它，到了那天不再问。"},
			desk.describeThisTime, desk.record)
	}
}

type fixedCostDesk struct {
	expenseDesk
	fixed   FixedCostBook
	changed func()
}

type addFixedCostInput struct {
	Name          string `json:"name" jsonschema:"是什么（「房租」「电费」「Netflix」），用主人的话"`
	Amount        string `json:"amount,omitempty" jsonschema:"每次多少（十进制数字）；每次不一样的不填"`
	Currency      string `json:"currency,omitempty" jsonschema:"币种（ISO 4217）：主人说了才填"`
	Start         string `json:"start" jsonschema:"下一次付款是哪天，YYYY-MM-DD，要是规则里的一次"`
	RRule         string `json:"rrule" jsonschema:"多久一次：RFC 5545 一行。每月 FREQ=MONTHLY（没有那一天的月份会跳过）；每月最后一天 FREQ=MONTHLY;BYMONTHDAY=-1；每两个月 FREQ=MONTHLY;INTERVAL=2；每年 FREQ=YEARLY；每周 FREQ=WEEKLY"`
	Category      string `json:"category,omitempty" jsonschema:"分类的键；拿不准不填"`
	PaymentMethod string `json:"payment_method,omitempty" jsonschema:"付款方式（主人说了才填）"`
	Note          string `json:"note,omitempty" jsonschema:"主人要记的别的细节"`
}

// fixedCostView 是交给模型的一条固定支出。
type fixedCostView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Amount   string `json:"amount,omitempty"` // 空 = 每次不一样，到日子问
	Varies   bool   `json:"varies,omitempty"`
	Category string `json:"category,omitempty"`
	RRule    string `json:"rrule"`
	Next     string `json:"next,omitempty"`   // 下一次是哪天
	Last     string `json:"last,omitempty"`   // 最近轮到的是哪天
	Asking   string `json:"asking,omitempty"` // 在等主人说哪天那次多少
	State    string `json:"state,omitempty"`  // paused 停了、ended 到头了；空 = 在用
}

func (d fixedCostDesk) see(ctx context.Context, f expenses.FixedCost) fixedCostView {
	noteFromOutside(ctx, f.FromOutside)
	view := fixedCostView{ID: f.ID, Name: f.Name, Varies: f.Amount == nil, Category: f.Category, RRule: f.Rule, Next: day(f.Next), Last: day(f.Last), Asking: day(f.Asking)}
	if f.Amount != nil {
		view.Amount = f.Amount.String()
	}
	switch {
	case f.Paused:
		view.State, view.Next = "paused", ""
	case f.Ended():
		view.State = "ended"
	}
	return view
}

func day(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.DateOnly)
}

type fixedCostOutput struct {
	FixedCost fixedCostView `json:"fixed_cost"`
	Deleted   bool          `json:"deleted,omitempty"`
	Expense   *expenseView  `json:"expense,omitempty"` // 刚记的那一笔
}

func parseDate(name, text string) (time.Time, error) {
	at, err := time.Parse(time.DateOnly, text)
	if err != nil {
		return at, brain.InvalidArguments(fmt.Errorf("%s 要写成 YYYY-MM-DD", name))
	}
	return at, nil
}

func (d fixedCostDesk) create(ctx context.Context, in addFixedCostInput) (fixedCostOutput, error) {
	person := brain.SpeakerFrom(ctx)
	start, err := parseDate("start", in.Start)
	if err != nil {
		return fixedCostOutput{}, err
	}
	category, _, err := d.category(ctx, person, in.Category, in.Name)
	if err != nil {
		return fixedCostOutput{}, err
	}
	f, err := d.fixed.CreateFixed(ctx, person, expenses.FixedInput{Name: in.Name, Amount: in.Amount, Currency: d.currency(ctx, person, in.Currency), Rule: in.RRule, Start: start,
		Category: category, PaymentMethod: in.PaymentMethod, Note: in.Note, Source: expenses.SourceChat, Language: brain.LanguageFrom(ctx), FromOutside: brain.SeesOutsideContent(ctx)})
	d.logger.Info("加固定支出", "id", f.ID, "err", err)
	if err != nil {
		return fixedCostOutput{}, d.failure(err)
	}
	d.changed()
	return fixedCostOutput{FixedCost: d.see(ctx, f)}, nil
}

type listFixedCostsOutput struct {
	FixedCosts []fixedCostView `json:"fixed_costs"`
}

func (d fixedCostDesk) list(ctx context.Context, _ struct{}) (listFixedCostsOutput, error) {
	out := listFixedCostsOutput{FixedCosts: []fixedCostView{}}
	list, err := d.fixed.FixedCosts(ctx, brain.SpeakerFrom(ctx))
	for _, f := range list {
		out.FixedCosts = append(out.FixedCosts, d.see(ctx, f))
	}
	return out, err
}

type changeFixedCostInput struct {
	ID            string `json:"id" jsonschema:"哪一条的编号"`
	Action        string `json:"action,omitempty" jsonschema:"stop 停下、resume 重开、delete 删掉（主人明说删掉才用）、same_as 就是 expense_id 那一笔；不填 = 改下面填了的几项"`
	ExpenseID     string `json:"expense_id,omitempty" jsonschema:"same_as 时：哪一笔账"`
	Name          string `json:"name,omitempty"`
	Amount        string `json:"amount,omitempty" jsonschema:"以后每次多少"`
	Varies        bool   `json:"varies,omitempty" jsonschema:"true = 改成每次不一样，到日子问"`
	Currency      string `json:"currency,omitempty"`
	Start         string `json:"start,omitempty" jsonschema:"换了日子的：下一次是哪天，YYYY-MM-DD"`
	RRule         string `json:"rrule,omitempty" jsonschema:"换了多久一次的，连同 start 一起填"`
	Category      string `json:"category,omitempty" jsonschema:"分类的键"`
	PaymentMethod string `json:"payment_method,omitempty"`
	Note          string `json:"note,omitempty"`
}

func (d fixedCostDesk) patch(ctx context.Context, in changeFixedCostInput) (expenses.FixedPatch, error) {
	patch := expenses.FixedPatch{FromOutside: brain.SeesOutsideContent(ctx)}
	switch in.Action {
	case "", fixedActionChange:
	case fixedActionStop:
		patch.Paused = new(true)
	case fixedActionResume:
		patch.Paused = new(false)
	default:
		return patch, brain.InvalidArguments(errors.New("action 只能是 stop、resume、delete、same_as，改别的不填"))
	}
	given := patch.Paused != nil
	for _, field := range []struct {
		text string
		into **string
	}{{in.Name, &patch.Name}, {in.Amount, &patch.Amount}, {strings.ToUpper(in.Currency), &patch.Currency}, {in.RRule, &patch.Rule}, {in.Category, &patch.Category},
		{in.PaymentMethod, &patch.PaymentMethod}, {in.Note, &patch.Note}} {
		if text := strings.TrimSpace(field.text); text != "" {
			*field.into, given = &text, true
		}
	}
	if in.Varies {
		if in.Amount != "" {
			return patch, brain.InvalidArguments(errors.New("amount 和 varies 只能填一个"))
		}
		patch.Amount, given = new(""), true
	}
	if in.Start != "" {
		start, err := parseDate("start", in.Start)
		if err != nil {
			return patch, err
		}
		patch.Start, given = &start, true
	}
	if !given {
		return patch, brain.InvalidArguments(errors.New("要改什么没有填"))
	}
	return patch, nil
}

// describe 是要动的那一条，改的写明哪几项改成什么；认成同一笔的写明是哪一笔。
func (d fixedCostDesk) describe(ctx context.Context, in changeFixedCostInput) ([]brain.ActionItem, error) {
	person := brain.SpeakerFrom(ctx)
	names, err := d.categoryNames(ctx, person)
	if err != nil {
		return nil, err
	}
	switch in.Action {
	case fixedActionDelete, fixedActionSameAs:
		f, err := d.fixed.FixedCost(ctx, person, in.ID)
		if err != nil {
			return nil, d.failure(err)
		}
		items := []brain.ActionItem{changeview.FixedCostItem(f)}
		if in.Action == fixedActionSameAs {
			expense, err := d.book.Expense(ctx, person, in.ExpenseID)
			if err != nil {
				return nil, expenseFailure(err)
			}
			items = append(items, changeview.ExpenseItem(expense))
		}
		return items, nil
	}
	patch, err := d.patch(ctx, in)
	if err != nil {
		return nil, err
	}
	before, after, err := d.fixed.PreviewFixed(ctx, person, in.ID, patch)
	if err != nil {
		return nil, d.failure(err)
	}
	return append([]brain.ActionItem{changeview.FixedCostItem(before)}, changeview.FixedCostFields(before, after,
		func(key string) brain.ItemValue { return changeview.CategoryValue(key, names) })...), nil
}

func (d fixedCostDesk) change(ctx context.Context, in changeFixedCostInput) (out fixedCostOutput, err error) {
	person := brain.SpeakerFrom(ctx)
	var f expenses.FixedCost
	switch in.Action {
	case fixedActionDelete:
		f, err = d.fixed.DeleteFixed(ctx, person, in.ID)
		out.Deleted = err == nil
	case fixedActionSameAs:
		f, err = d.fixed.SettleWith(ctx, person, in.ID, in.ExpenseID)
	default:
		var patch expenses.FixedPatch
		if patch, err = d.patch(ctx, in); err != nil {
			return out, err
		}
		f, err = d.fixed.AmendFixed(ctx, person, in.ID, patch)
	}
	d.logger.Info("改固定支出", "id", in.ID, "action", in.Action, "err", err)
	if err != nil {
		return out, d.failure(err)
	}
	d.changed()
	out.FixedCost = d.see(ctx, f)
	return out, nil
}

type recordFixedCostInput struct {
	ID       string `json:"id" jsonschema:"哪一条的编号"`
	Amount   string `json:"amount,omitempty" jsonschema:"这次多少（十进制数字）"`
	Currency string `json:"currency,omitempty" jsonschema:"币种（ISO 4217）：和平常不一样时才填"`
	Skip     bool   `json:"skip,omitempty" jsonschema:"true = 这次没有"`
}

// describeThisTime 是哪一条、这次多少（或者这次没有）。
func (d fixedCostDesk) describeThisTime(ctx context.Context, in recordFixedCostInput) ([]brain.ActionItem, error) {
	if in.Skip == (in.Amount != "") {
		return nil, brain.InvalidArguments(errors.New("amount 和 skip 正好填一个"))
	}
	f, err := d.fixed.FixedCost(ctx, brain.SpeakerFrom(ctx), in.ID)
	if err != nil {
		return nil, d.failure(err)
	}
	this := brain.ActionItem{Kind: brain.ItemField, Label: brain.FieldFixedThis, Now: brain.ItemValue{Phrase: brain.PhraseFixedNone}}
	if !in.Skip {
		amount, err := money.ParseAmount(in.Amount, cmp.Or(strings.ToUpper(strings.TrimSpace(in.Currency)), f.Currency))
		if err != nil {
			return nil, brain.InvalidArguments(err)
		}
		this.Now = brain.ItemValue{Amount: amount}
	}
	return []brain.ActionItem{changeview.FixedCostItem(f), this}, nil
}

func (d fixedCostDesk) record(ctx context.Context, in recordFixedCostInput) (fixedCostOutput, error) {
	person := brain.SpeakerFrom(ctx)
	out := fixedCostOutput{}
	if in.Skip {
		if _, err := d.fixed.SkipFixed(ctx, person, in.ID); err != nil {
			return out, d.failure(err)
		}
	} else {
		expense, err := d.fixed.AnswerFixed(ctx, person, in.ID, in.Amount, strings.ToUpper(strings.TrimSpace(in.Currency)))
		if err != nil {
			return out, d.failure(err)
		}
		view, err := d.view(ctx, person, expense)
		if err != nil {
			return out, err
		}
		out.Expense = &view
	}
	f, err := d.fixed.FixedCost(ctx, person, in.ID)
	out.FixedCost = d.see(ctx, f)
	return out, err
}

// failure 把固定支出的错误换成交给模型的。
func (d fixedCostDesk) failure(err error) error {
	switch {
	case errors.Is(err, expenses.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的：先用 " + ListFixedCostsTool + " 找到 id"))
	case errors.Is(err, expenses.ErrState):
		return brain.NoRetry(errors.New("这一条现在没有要记的那次（停了、到头了，或者这次已经记过了）"))
	case errors.Is(err, expenses.ErrNotThisOne), errors.Is(err, expenses.ErrFixedCostsFull):
		return brain.NoRetry(err)
	}
	return cmp.Or(expenseFailure(err), err)
}
