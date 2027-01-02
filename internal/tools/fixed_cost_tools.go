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
	SetMonthlyTotalTool = "set_monthly_total"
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
	AnswerFixed(ctx context.Context, person, id string, dueOn time.Time, amount, currency string) (expenses.Answered, error)
	SkipFixed(ctx context.Context, person, id string, dueOn time.Time) (expenses.Answered, error)
	SettleWith(ctx context.Context, person, id, expenseID string, dueOn time.Time) (expenses.FixedCost, error)
	JustRecorded(ctx context.Context, f expenses.FixedCost) (*expenses.Expense, error)
	SameNamed(ctx context.Context, f expenses.FixedCost) ([]expenses.FixedCost, error)
	MonthlyFixed(ctx context.Context, person, currency string, converter money.Converter) (expenses.MonthlyFixed, error)
	MonthlyTotal(ctx context.Context, person string) (*money.Amount, error)
	SetMonthlyTotal(ctx context.Context, person string, total *money.Amount) error
	BudgetOf(ctx context.Context, person string, month time.Time, converter money.Converter) (*expenses.Budget, error)
}

// FixedCostTools 是固定支出的四个工具：加、查、改（停、重开、删、认成同一笔也是它）、说这次多少，和每月总额的一个。now 是现在几点（看这个月用了多少）；changed 在加了、改了以后调用（今天就到日子的马上记）。
func FixedCostTools(book FixedCostBook, cash ExpenseMoney, location *time.Location, now func() time.Time, changed func(), logger *slog.Logger) Builtin {
	desk := fixedCostDesk{expenseDesk: expenseDesk{book: book, cash: cash, location: location, logger: logger.With("tool", "fixed_costs")}, fixed: book, now: now, changed: changed}
	keys := strings.Join(expenses.BuiltinCategories, "、")
	return func(server *mcp.Server) {
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: AddFixedCostTool, Annotations: Changes,
			Description: "加一条固定支出：每个月（每周、每年……）都要付的，房租、水电、订阅、会费。主人说「房租每月 27 号 8 万」「以后 Netflix 每月自动记」时用。" +
				"金额固定的，到那天自动记一笔账；每次不一样的（水电），amount 不填，到那天问他。只花一次的用 " + AddExpenseTool + "。从今天起记，以前的不补。" +
				"start 是下一次付款的日子（今天就是那天的填今天），没说是哪天的问他。加好后一句话复述：是什么、多少、哪天。结果里 already_exists 为 true 的没有加：告诉他已经有这一条了；" +
				"有 same_name 的加好了，顺便说一句还有同名的哪几条（是要改原来那条的话，删掉新的、用 " + ChangeFixedCostTool + " 改）。分类从这些键里选：" + keys + "；拿不准不填。"}),
			desk.create)
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListFixedCostsTool, Annotations: ReadOnly,
			Description: "看主人有哪些固定支出、下一次是哪天、哪几次在等他说多少（asking）。他问「每个月固定要付多少」时说 monthly 里的（每年、每周的已经摊到每个月，不要自己另算），或者要改、停、删某一条而不知道编号时用。"}),
			desk.list)
		AddChangeOrRemovalTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ChangeFixedCostTool,
			Description: "改、停、重开、删一条固定支出：只管以后的，记过的账不动。「房租涨到 85000」改 amount；「电费不用自动记了，到时候问我」填 varies。退订了、不用付了用 stop；明说删掉才用 delete（能找回）。" +
				"主人说刚记的一笔就是某条固定支出的这一次时，用 same_as 加上 expense_id：不会记两遍，自动记过的那笔跟着拿掉；他说了是哪一次的填 due_on。"}),
			changeFixedCostInput.askRule,
			desk.describe, desk.change)
		AddAskedChangeTool(server, &mcp.Tool{Name: RecordFixedCostTool, // 「这次没有」没有改动记录、撤不了：看过别人写的内容以后先问
			Description: "每次金额不一样的固定支出，主人说了这次多少时用它记（「电费 8123」），不要用 " + AddExpenseTool + " 另记一笔。id 在情况说明、" + ListFixedCostsTool + " 里。" +
				"他说这次没有的，skip 填 true。说了是哪个月、哪天的填 due_on（asking 里的一个，或者下一次）；没说、又有几次在等的（asking 不止一个），先问一句是哪次。" +
				"还没到日子就说了的也用它：先记着这个数，到那天照它记，现在不记账。照结果里的 due_on 说清是哪天那次的。"},
			desk.describeThisTime, desk.record)
		AddAskedChangeTool(server, &mcp.Tool{Name: SetMonthlyTotalTool,
			Description: "主人给自己定的每月总额（一个月一共不超过多少，固定支出也算在里面），和这个月现在用了多少。「以后每个月别超过 20 万，快到了提醒我」填 amount；" +
				"「不用管总额了」填 remove；只是问定了多少、用了多少的什么都不填。定了以后用到八成、用完各在 App 里告诉他一次，不用另外定提醒。" +
				"改完按结果里的 now 简短告诉他；他要改回来，照 before 再调用一次。"},
			desk.describeMonthlyTotal, desk.setMonthlyTotal)
	}
}

type fixedCostDesk struct {
	expenseDesk
	fixed   FixedCostBook
	now     func() time.Time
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
	Next     string `json:"next,omitempty"` // 下一次是哪天
	// NextAmount 是主人先说好了的下一次多少
	NextAmount string   `json:"next_amount,omitempty"`
	Last       string   `json:"last,omitempty"`   // 最近轮到的是哪天
	Asking     []string `json:"asking,omitempty"` // 在等主人说多少的是哪天的几次，最近的在前
	State      string   `json:"state,omitempty"`  // paused 停了、ended 到头了；空 = 在用
}

func (d fixedCostDesk) see(ctx context.Context, f expenses.FixedCost) fixedCostView {
	noteFromOutside(ctx, f.FromOutside)
	view := fixedCostView{ID: f.ID, Name: f.Name, Varies: f.Amount == nil, Category: f.Category, RRule: f.Rule, Next: day(f.Next), Last: day(f.Last)}
	if f.Amount != nil {
		view.Amount = f.Amount.String()
	}
	if f.Said != nil {
		view.NextAmount = f.Said.String()
	}
	for _, ask := range slices.Backward(f.Asks) {
		view.Asking = append(view.Asking, day(ask))
	}
	switch {
	case f.Paused:
		view.State, view.Next, view.NextAmount, view.Asking = "paused", "", "", nil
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
	Expense   *expenseView  `json:"expense,omitempty"` // 刚记的那一笔；already_recorded 时是早就记过的那笔
	DueOn     string        `json:"due_on,omitempty"`  // 说的是哪天那次
	Note      string        `json:"note,omitempty"`
	// AlreadyRecorded：这次什么都没记：没说是哪次，而最近那次已经记过了（expense）
	AlreadyRecorded bool `json:"already_recorded,omitempty"`
	// AlreadyExists：没有加，已经有一样的（fixed_cost 就是它）；SameName：加好了，另外还有同名的这几条
	AlreadyExists bool            `json:"already_exists,omitempty"`
	SameName      []fixedCostView `json:"same_name,omitempty"`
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
	if have, already := expenses.AlreadyFixed(err); already {
		return fixedCostOutput{FixedCost: d.see(ctx, have), AlreadyExists: true}, nil
	}
	if err != nil {
		return fixedCostOutput{}, d.failure(err)
	}
	d.changed()
	out := fixedCostOutput{FixedCost: d.see(ctx, f)}
	named, err := d.fixed.SameNamed(ctx, f)
	if err != nil {
		d.logger.Warn("没查到有没有同名的固定支出：这次不提", "err", err)
	}
	for _, other := range named {
		out.SameName = append(out.SameName, d.see(ctx, other))
	}
	return out, nil
}

type listFixedCostsOutput struct {
	FixedCosts []fixedCostView `json:"fixed_costs"`
	Monthly    *monthlyFixed   `json:"monthly,omitempty"` // 一个月合计大约多少；一条在记的都没有时没有
}

// monthlyFixed 是交给模型的一个月合计（expenses.MonthlyFixed）。
type monthlyFixed struct {
	Total      string   `json:"total"`
	Varying    int      `json:"varying,omitempty"`     // 另有几项每次不一样，没算进来
	NotCounted []string `json:"not_counted,omitempty"` // 没有汇率、没算进来的币种
}

func (d fixedCostDesk) list(ctx context.Context, _ struct{}) (listFixedCostsOutput, error) {
	out := listFixedCostsOutput{FixedCosts: []fixedCostView{}}
	person := brain.SpeakerFrom(ctx)
	list, err := d.fixed.FixedCosts(ctx, person)
	if err != nil {
		return out, err
	}
	for _, f := range list {
		out.FixedCosts = append(out.FixedCosts, d.see(ctx, f))
	}
	monthly, err := d.fixed.MonthlyFixed(ctx, person, d.currency(ctx, person, ""), d.cash.Rates)
	if err == nil && monthly.Counted+monthly.Varying > 0 {
		out.Monthly = &monthlyFixed{Total: monthly.Total.Amount.String(), Varying: monthly.Varying, NotCounted: monthly.Total.Missing}
	}
	return out, err
}

type changeFixedCostInput struct {
	ID            string `json:"id" jsonschema:"哪一条的编号"`
	Action        string `json:"action,omitempty" jsonschema:"stop 停下、resume 重开、delete 删掉（主人明说删掉才用）、same_as 就是 expense_id 那一笔；不填 = 改下面填了的几项"`
	ExpenseID     string `json:"expense_id,omitempty" jsonschema:"same_as 时：哪一笔账"`
	DueOn         string `json:"due_on,omitempty" jsonschema:"same_as 时：是哪天那次，YYYY-MM-DD；主人说了才填，不填 = 日子最近的那次"`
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

// askRule：删、和已经记的那一笔对上（自动记的那笔跟着拿掉）照删的规矩；改、停、重开照改的。
func (in changeFixedCostInput) askRule() askRule {
	if in.Action == fixedActionDelete || in.Action == fixedActionSameAs {
		return askAsRemoval
	}
	return askAsChange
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
	dueOn, err := parseDueOn(in.DueOn)
	if err != nil {
		return out, err
	}
	var f expenses.FixedCost
	switch in.Action {
	case fixedActionDelete:
		f, err = d.fixed.DeleteFixed(ctx, person, in.ID)
		out.Deleted = err == nil
	case fixedActionSameAs:
		f, err = d.fixed.SettleWith(ctx, person, in.ID, in.ExpenseID, dueOn)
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
	DueOn    string `json:"due_on,omitempty" jsonschema:"是哪天那次，YYYY-MM-DD（asking 里的一个，或者 next）；不填 = 最近在等的那次，没有在等的是下一次"`
}

// parseDueOn 是哪天那次；没填的是零值。
func parseDueOn(text string) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}
	return parseDate("due_on", text)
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
	dueOn, err := parseDueOn(in.DueOn)
	if err != nil {
		return fixedCostOutput{}, err
	}
	if dueOn.IsZero() {
		if out, done, err := d.recordedAlready(ctx, person, in.ID); done || err != nil {
			return out, err
		}
	}
	var answered expenses.Answered
	if in.Skip {
		answered, err = d.fixed.SkipFixed(ctx, person, in.ID, dueOn)
	} else {
		answered, err = d.fixed.AnswerFixed(ctx, person, in.ID, dueOn, in.Amount, strings.ToUpper(strings.TrimSpace(in.Currency)))
	}
	if err != nil {
		return fixedCostOutput{}, d.failure(err)
	}
	out := fixedCostOutput{FixedCost: d.see(ctx, answered.Fixed), DueOn: day(answered.Day)}
	if answered.Expense != nil {
		view, err := d.view(ctx, person, *answered.Expense)
		if err != nil {
			return out, err
		}
		out.Expense = &view
	} else if !in.Skip {
		out.Note = "还没到日子：先记着这个数，到 " + out.DueOn + " 那天照它记一笔，现在没有记账。"
	}
	if len(out.FixedCost.Asking) > 0 {
		out.Note += "还有别的几次在等他说多少（asking），顺便提一句。"
	}
	return out, nil
}

// recordedAlready 看没说是哪次的，是不是最近那次、已经记过了（先拍了账单，又说了一遍多少）：是的话 done，什么都不记，告诉模型是哪一笔。
func (d fixedCostDesk) recordedAlready(ctx context.Context, person, id string) (out fixedCostOutput, done bool, err error) {
	f, err := d.fixed.FixedCost(ctx, person, id)
	if err != nil {
		return out, false, d.failure(err)
	}
	recorded, err := d.fixed.JustRecorded(ctx, f)
	if err != nil || recorded == nil {
		return out, false, err
	}
	view, err := d.view(ctx, person, *recorded)
	if err != nil {
		return out, false, err
	}
	return fixedCostOutput{FixedCost: d.see(ctx, f), DueOn: day(f.Last), Expense: &view, AlreadyRecorded: true, Note: "这次没有记：" + day(f.Last) + " 那次已经记过了（expense）。他说的就是那次：数一样就告诉他已经记过，不一样的问他要不要改成新的数，改用 " +
		UpdateExpenseTool + "；他说的是下一次（next）的，due_on 填那天再调用。"}, true, nil
}

type setMonthlyTotalInput struct {
	Amount   string `json:"amount,omitempty" jsonschema:"每月最多多少（十进制数字）"`
	Currency string `json:"currency,omitempty" jsonschema:"币种（ISO 4217）：主人说了才填；只能是他的默认货币"`
	Remove   bool   `json:"remove,omitempty" jsonschema:"true = 不定总额了"`
}

type monthlyTotalView struct {
	MonthlyTotal string   `json:"monthly_total,omitempty"` // 空 = 没定
	Spent        string   `json:"spent,omitempty"`         // 这个月到现在花了多少（固定支出也算）
	NotCounted   []string `json:"not_counted,omitempty"`   // 没有汇率、没算进来的币种
}

type setMonthlyTotalOutput struct {
	Now    monthlyTotalView  `json:"now"`
	Before *monthlyTotalView `json:"before,omitempty"` // 改之前定的
}

// monthlyTotal 是要改成多少；changing 为 false 是只看现在的。
func (d fixedCostDesk) monthlyTotal(ctx context.Context, person string, in setMonthlyTotalInput) (total *money.Amount, changing bool, err error) {
	if in.Amount == "" {
		return nil, in.Remove, nil
	}
	if in.Remove {
		return nil, false, brain.InvalidArguments(errors.New("amount 和 remove 只能填一个"))
	}
	said, own := strings.TrimSpace(in.Currency), d.currency(ctx, person, "")
	if said != "" && own != "" && !strings.EqualFold(said, own) {
		return nil, false, brain.InvalidArguments(fmt.Errorf("总额只能用他的默认货币 %s：先按现在的汇率说大约是多少，问他定多少", own))
	}
	amount, err := money.ParseAmount(in.Amount, cmp.Or(own, strings.ToUpper(said)))
	if err == nil && amount.Micros <= 0 {
		err = errors.New("每月总额要大于 0")
	}
	if err != nil {
		return nil, false, brain.InvalidArguments(err)
	}
	return &amount, true, nil
}

func (d fixedCostDesk) describeMonthlyTotal(ctx context.Context, in setMonthlyTotalInput) ([]brain.ActionItem, error) {
	person := brain.SpeakerFrom(ctx)
	after, changing, err := d.monthlyTotal(ctx, person, in)
	if err != nil || !changing { // 只是看现在的：不用问
		return nil, err
	}
	before, err := d.fixed.MonthlyTotal(ctx, person)
	return changeview.MonthlyTotalFields(before, after), err
}

func (d fixedCostDesk) setMonthlyTotal(ctx context.Context, in setMonthlyTotalInput) (out setMonthlyTotalOutput, err error) {
	person := brain.SpeakerFrom(ctx)
	total, changing, err := d.monthlyTotal(ctx, person, in)
	if err != nil {
		return out, err
	}
	if changing {
		before, err := d.fixed.MonthlyTotal(ctx, person)
		if err != nil {
			return out, err
		}
		out.Before = &monthlyTotalView{}
		if before != nil {
			out.Before.MonthlyTotal = before.String()
		}
		err = d.fixed.SetMonthlyTotal(ctx, person, total)
		d.logger.Info("改每月总额", "removed", total == nil, "err", err)
		if err != nil {
			return out, cmp.Or(expenseFailure(err), err)
		}
	}
	now := d.now().In(d.location)
	budget, err := d.fixed.BudgetOf(ctx, person, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, d.location), d.cash.Rates)
	if err != nil || budget == nil {
		return out, err
	}
	out.Now = monthlyTotalView{MonthlyTotal: budget.Limit.String(), Spent: budget.Spent.String(), NotCounted: budget.Missing}
	return out, nil
}

// failure 把固定支出的错误换成交给模型的。
func (d fixedCostDesk) failure(err error) error {
	switch {
	case errors.Is(err, expenses.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的：先用 " + ListFixedCostsTool + " 找到 id"))
	case errors.Is(err, expenses.ErrState):
		return brain.NoRetry(errors.New("这一条现在没有要记的那次（停了、到头了，或者这次已经记过了）"))
	case errors.Is(err, expenses.ErrNotDue):
		return brain.InvalidArguments(errors.New("due_on 那一次没有在等：已经答过了，或者没有那一次。看 " + ListFixedCostsTool + " 的 asking、next"))
	case errors.Is(err, expenses.ErrNotThisOne), errors.Is(err, expenses.ErrFixedCostsFull):
		return brain.NoRetry(err)
	}
	return cmp.Or(expenseFailure(err), err)
}
