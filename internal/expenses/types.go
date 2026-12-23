// Package expenses 是记账（第 19 段）：拍小票 / 截图 → 模型看图解析成草稿（看不清的标出来）→ 主人确认（可以改任何一项）才入账；
// 账目按月、按分类、按店汇总，换成默认货币并附换算提示（第 14 段的规则）。和 haro 自己的花费账本（模型、搜索的费用）分开存、分开显示。
package expenses

import (
	"errors"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/money"
)

// 小票的状态。
const (
	StatusParsing   = "parsing"   // 正在解析
	StatusReady     = "ready"     // 解析好了，等主人确认
	StatusFailed    = "failed"    // 解析失败（Failure 是原因）
	StatusConfirmed = "confirmed" // 已经入账（主人确认的，或者读得准直接入的，见 Receipt.FiledBy）
)

// 小票是怎么入账的（Receipt.FiledBy）。
const (
	FiledByOwner = "owner" // 主人确认的
	FiledAuto    = "auto"  // 读得准，直接入的（见 HeldBecause）
)

// 解析失败的原因（错误码，App 按它显示说明）。
const (
	FailureUnreadable  = "unreadable"  // 看不出是小票、或者看不清
	FailureUnavailable = "unavailable" // 模型用不了（连不上、额度用完）
)

// 上限（定值）。
const (
	MaxItems         = 200
	MaxTextRunes     = 200 // 店名、名称、付款方式、分类
	MaxNoteRunes     = 1000
	parseConcurrency = 2 // 同时解析几张（所有人一起）
	// matchDays、maxMatches：小票读好以后，找金额一样的账目往前往后各看几天、最多几笔。隔一天：口头说的「昨天」「刚才」记的日子常差一天
	// （过了零点才说、在别的时区买的）；再多几天，同样金额的午饭、车票就多了。5 笔：同样金额的在三天里超过这么多，看不出是哪一笔，留给主人
	matchDays    = 1
	maxMatches   = 5
	matchTimeout = 30 * time.Second // 让模型认一次最多等多久
	// futureSlack：读出来的消费时间比现在晚这么多，一定是读错了（留出时区和两边钟表的差）
	futureSlack = 24 * time.Hour
	// billAhead：账单的扣款日、付款期限最晚在多久以后；再远多半是年份读错了。水电煤、信用卡一个月上下，留一倍
	billAhead = 62 * 24 * time.Hour
	// oldestUnasked：比这更早的消费不直接入账（多半是年份读错了，入了账在月账里看不到），留给主人看
	oldestUnasked = 366 * 24 * time.Hour
	MaxPending    = 10 // 一个人同时在解析的小票最多几张
	// MaxImages：一笔最多几张图（一张长小票分几段拍、小票加刷卡单、订单页……）。模型一次看的图越多越慢越贵；
	// App 经 client-config 拿到它。来历：用户 2026-11-29「照推荐」（5 张）
	MaxImages    = 5
	SearchLimit  = 50 // 搜账目一次最多给几笔
	parseTimeout = 2 * time.Minute
	// ReceiptRetention：交上来以后这么久还没入账的小票连原图一起删；入了账的跟着账目留着。
	// App 经 client-config 拿到它（按天）
	ReceiptRetention = 30 * 24 * time.Hour
	pruneEvery       = 24 * time.Hour
)

// 错误。
var (
	ErrNotFound = errors.New("没有这笔账 / 这张小票")
	ErrInvalid  = errors.New("账目不合规")
	ErrState    = errors.New("这张小票现在不能这样做（还在解析、已经入账、或者解析失败了）")
	ErrTooMany  = errors.New("在解析的小票太多了，等解析完再交")
	// ErrImageLimit：这一笔的图已经到了 MaxImages 张；ErrLastImage：小票至少要留一张图（全不要了就作废这张小票）
	ErrImageLimit = errors.New("这一笔的图已经够多了")
	ErrLastImage  = errors.New("小票至少要留一张图")
	// ErrStaleDraft：交回来的草稿是按以前的图读的（之后又改过图、重新读过）；ErrHasReceipt：要合进去的那笔账已经有小票了
	ErrStaleDraft = errors.New("这份草稿是旧的：之后又改过图、重新读过了")
	ErrHasReceipt = errors.New("那笔账已经有小票了，不能再合进去")
)

// Item 是一行明细。金额是原始币种；数量、税率可以没有（零值）。
type Item struct {
	Name      string
	PlainName string // 通俗名：照小票本来的语言写成的正常写法（缩写展开）；空 = 和 Name 一样
	Quantity  string // 十进制写法；空 = 没写
	UnitPrice money.Amount
	Amount    money.Amount
	TaxRate   string // 百分比的十进制写法（例如 "8"、"10"）；空 = 没写
	// DiscountOf：这一行是折扣（优惠券、积分抵扣……，金额是负数）时，折的是第几行（Items 的下标，从 0 数）；nil = 不是给某一行的折扣
	DiscountOf *int
}

// Draft 是解析出的（或者主人改过的）草稿：金额都是十进制写法，入账时再校验。Uncertain 是看不清、拿不准的字段名
// （items 是明细整体对不上：可能漏了、重复了行；某一行拿不准的在那一行的 Uncertain）。
// Remarks、SuggestedCategory、Mismatches 只在解析出的草稿里有：给主人核对时看（接口按语言写进说明），入账时不存。
type Draft struct {
	Merchant string      `json:"merchant"`
	SpentAt  *time.Time  `json:"spent_at,omitempty"`
	Currency string      `json:"currency"`
	Items    []DraftItem `json:"items"`
	Subtotal string      `json:"subtotal,omitempty"`
	Tax      string      `json:"tax,omitempty"`
	Total    string      `json:"total"`
	// ItemsIncludeTax：明细的金额含不含税（外税的小票每行是税前价）；nil = 不知道
	ItemsIncludeTax *bool    `json:"items_include_tax,omitempty"`
	PaymentMethod   string   `json:"payment_method,omitempty"`
	Category        string   `json:"category,omitempty"`
	Note            string   `json:"note,omitempty"`
	Uncertain       []string `json:"uncertain,omitempty"`
	// Bill：是账单、付款通知这类，时间写的是扣款日、付款期限或者发行日：可以在今天以后，和真的付款差得也远
	Bill bool `json:"bill,omitempty"`
	// Remarks：模型写的、主人核对时要留意的情况（按主人的语言，一条一句）
	Remarks []string `json:"remarks,omitempty"`
	// SuggestedCategory：分类清单里都不合适时模型建议的新分类名（不自动建）
	SuggestedCategory string `json:"suggested_category,omitempty"`
	// Mismatches：服务端对账对不上的地方（reconcile）
	Mismatches []Mismatch `json:"mismatches,omitempty"`
	// FromOutside：这次写的字可能来自别人写的内容（见 Expense.FromOutside）。改账时字没变的，照原来的（见 Service.amended）
	FromOutside bool `json:"-"`
}

// Unsure 判断草稿里有没有看不清、拿不准、对不上账的地方（主人核对时要留意）。
func (d Draft) Unsure() bool {
	return len(d.Uncertain)+len(d.Mismatches) > 0 || slices.ContainsFunc(d.Items, func(item DraftItem) bool { return len(item.Uncertain) > 0 })
}

// DraftItem 是草稿里的一行明细（十进制写法）。Uncertain 是这一行看不清、拿不准的项（ItemFields 里的名字）。
type DraftItem struct {
	Name       string   `json:"name"`
	PlainName  string   `json:"plain_name,omitempty"`
	Quantity   string   `json:"quantity,omitempty"`
	UnitPrice  string   `json:"unit_price,omitempty"`
	Amount     string   `json:"amount"`
	TaxRate    string   `json:"tax_rate,omitempty"`
	DiscountOf *int     `json:"discount_of,omitempty"`
	Uncertain  []string `json:"uncertain,omitempty"`
	// AmountDerived：金额在图上读不出，是用合计减去别的行算出来的（deriveAmount）；这时 Uncertain 里也有 amount
	AmountDerived bool `json:"amount_derived,omitempty"`
}

// ItemFields 是明细一行里能标「拿不准」的项（名字只在这里定义一处；契约 ReceiptItemField 同名）。
var ItemFields = []string{"name", "quantity", "unit_price", "amount", "tax_rate"}

// Mismatch 是对账对不上的一处：算出来的 Got 和小票上写着的 Want（十进制写法，草稿的币种）。
type Mismatch struct {
	Check string `json:"check"` // MismatchItemsSubtotal / MismatchItemsTotal / MismatchSubtotalTax
	Got   string `json:"got"`
	Want  string `json:"want"`
}

// 对账的几种核对（键只在这里定义一处；接口按它们找说明的文字）。
const (
	MismatchItemsSubtotal = "items_subtotal" // 明细加起来 ≠ 小计
	MismatchItemsTotal    = "items_total"    // 明细加起来 ≠ 合计
	MismatchSubtotalTax   = "subtotal_tax"   // 小计 + 税 ≠ 合计（明细不含税的票）
)

// Receipt 是交上来的一笔：一张或几张图（按顺序）读成一份草稿。入账后图跟着账目走（Images 变空）。
type Receipt struct {
	ID, Person             string
	Images                 []string          // 原图的编号（按顺序）
	PhotoTimes             map[string]string // 原图编号 → 照片自带的拍摄时间（见 attachments.Picture.TakenAt）；没有的不在里面
	PhotoDigests           map[string]string // 原图编号 → 内容的摘要：同一张图再交一次时认得出来；入账以后也留着
	CategoryHint, NoteHint string
	Language               string // 交的时候主人用的语言（模型写说明、建议的分类名用）；空 = 不知道
	Status                 string
	Draft                  *Draft
	Failure                string
	ExpenseID              string
	// Revision：图每改一次加一。后台解析带着开始时的号，存结果时号不对（中途又改了图）就不存：只按最后一次的图读
	Revision int64
	// FiledBy、Merged、ChangeID：入了账的是怎么入的（FiledByOwner、FiledAuto；空 = 开始记之前入的）、是不是合进了先前记过的一笔、
	// 是哪一次改动（撤销它就退回来；空 = 开始记之前入的）
	FiledBy  string
	Merged   bool
	ChangeID string
	// Returned：主人撤销过入账、退回来的：他要自己看，再读得准也不直接入账
	Returned bool
	Matching Matching
	// CreatedAt 是交上来的时间；撤销入账退回来的，是退回来的时间（等主人处理的天数从那时重新算）
	CreatedAt, UpdatedAt time.Time
}

// Matching 是小票读好以后，模型看过几笔金额一样的账目怎么说（见 Service.settle）。都空 = 没有这样的账目，或者模型拿不准。
type Matching struct {
	Same     string   `json:"same,omitempty"`      // 和哪一笔是同一次消费
	RuledOut []string `json:"ruled_out,omitempty"` // 看过、说不是同一次的
}

// AwaitsOwner 表示这张小票在等主人处理：解析好了等确认，或者没解析成、要重拍或重交（还在解析的不算）。
func (r Receipt) AwaitsOwner() bool {
	return r.Status == StatusReady || r.Status == StatusFailed
}

// Expense 是一笔账。
type Expense struct {
	ID, Person      string
	Merchant        string
	SpentAt         time.Time
	Total           money.Amount
	Subtotal, Tax   *money.Amount
	ItemsIncludeTax *bool // 明细的金额含不含税；nil = 不知道
	PaymentMethod   string
	Category, Note  string
	Items           []Item
	Images          []string // 原图的编号（按顺序）；手记的可以没有
	ReceiptID       string   // 来自哪张小票；空 = 手记的（或者不知道）
	// FixedCostID、FixedDay：是哪条固定支出、哪天的那次（YYYY-MM-DD）；空 = 不是。不进改动记录（见 linkFixed）
	FixedCostID, FixedDay string
	// FixedAuto：是到日子自动记的（不是主人说了多少、交了单据才记的）
	FixedAuto            bool
	FromOutside          bool // 店名、明细、说明是模型看得到别人写的内容（网页、邮件……）时写下的：交给模型时照样当成别人写的。小票入账的不标
	CreatedAt, UpdatedAt time.Time
}

// Category 是一个分类：固定的几类 Builtin 为 true（名字按语言给），主人加的名字照原样。
type Category struct {
	Key     string
	Name    string
	Builtin bool
}

// BuiltinCategories 是固定的几类（键只在这里定义一处；名字在 App 的文字里，每种语言一份）。
var BuiltinCategories = []string{"groceries", "dining", "daily", "transport", "housing", "utilities", "medical", "education",
	"entertainment", "shopping", "travel", "other"}

// DraftOf 把一笔账写回草稿的样子（十进制写法），改其中几项后交给 Update（例如语音改账只改金额或分类）。
func DraftOf(expense Expense) Draft {
	spent := expense.SpentAt
	draft := Draft{Merchant: expense.Merchant, SpentAt: &spent, Currency: expense.Total.Currency, Total: expense.Total.Decimal(),
		ItemsIncludeTax: expense.ItemsIncludeTax, PaymentMethod: expense.PaymentMethod, Category: expense.Category, Note: expense.Note,
		Items: []DraftItem{}, FromOutside: expense.FromOutside}
	if expense.Subtotal != nil {
		draft.Subtotal = expense.Subtotal.Decimal()
	}
	if expense.Tax != nil {
		draft.Tax = expense.Tax.Decimal()
	}
	for _, item := range expense.Items {
		row := DraftItem{Name: item.Name, PlainName: item.PlainName, Quantity: item.Quantity, Amount: item.Amount.Decimal(), TaxRate: item.TaxRate,
			DiscountOf: item.DiscountOf}
		if item.UnitPrice.Currency != "" {
			row.UnitPrice = item.UnitPrice.Decimal()
		}
		draft.Items = append(draft.Items, row)
	}
	return draft
}
