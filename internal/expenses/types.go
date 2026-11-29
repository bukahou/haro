// Package expenses 是记账（第 19 段）：拍小票 / 截图 → 模型看图解析成草稿（看不清的标出来）→ 主人确认（可以改任何一项）才入账；
// 账目按月、按分类、按店汇总，换成默认货币并附换算提示（第 14 段的规则）。和 haro 自己的花费账本（模型、搜索的费用）分开存、分开显示。
package expenses

import (
	"errors"
	"time"

	"github.com/bukahou/haro/internal/money"
)

// 小票的状态。
const (
	StatusParsing   = "parsing"   // 正在解析
	StatusReady     = "ready"     // 解析好了，等主人确认
	StatusFailed    = "failed"    // 解析失败（Failure 是原因）
	StatusConfirmed = "confirmed" // 主人确认了，已经入账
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
	parseConcurrency = 2  // 同时解析几张（所有人一起）
	MaxPending       = 10 // 一个人同时在解析的小票最多几张
	// MaxImages：一笔最多几张图（一张长小票分几段拍、小票加刷卡单、订单页……）。模型一次看的图越多越慢越贵；
	// App 经 client-config 拿到它。来历：用户 2026-11-29「照推荐」（5 张）
	MaxImages    = 5
	SearchLimit  = 50 // 搜账目一次最多给几笔
	parseTimeout = 2 * time.Minute
	// ReceiptRetention：交上来以后这么久还没确认的小票连原图一起删；确认过的小票记录也删（原图跟着账目走，留着）。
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
)

// Item 是一行明细。金额是原始币种；数量、税率可以没有（零值）。
type Item struct {
	Name      string
	Quantity  string // 十进制写法；空 = 没写
	UnitPrice money.Amount
	Amount    money.Amount
	TaxRate   string // 百分比的十进制写法（例如 "8"、"10"）；空 = 没写
}

// Draft 是解析出的（或者主人改过的）草稿：金额都是十进制写法，入账时再校验。Uncertain 是看不清、拿不准的字段名。
type Draft struct {
	Merchant      string      `json:"merchant"`
	SpentAt       *time.Time  `json:"spent_at,omitempty"`
	Currency      string      `json:"currency"`
	Items         []DraftItem `json:"items"`
	Subtotal      string      `json:"subtotal,omitempty"`
	Tax           string      `json:"tax,omitempty"`
	Total         string      `json:"total"`
	PaymentMethod string      `json:"payment_method,omitempty"`
	Category      string      `json:"category,omitempty"`
	Note          string      `json:"note,omitempty"`
	Uncertain     []string    `json:"uncertain,omitempty"`
}

// DraftItem 是草稿里的一行明细（十进制写法）。
type DraftItem struct {
	Name      string `json:"name"`
	Quantity  string `json:"quantity,omitempty"`
	UnitPrice string `json:"unit_price,omitempty"`
	Amount    string `json:"amount"`
	TaxRate   string `json:"tax_rate,omitempty"`
}

// Receipt 是交上来的一笔：一张或几张图（按顺序）读成一份草稿。入账后图跟着账目走（Images 变空）。
type Receipt struct {
	ID, Person             string
	Images                 []string // 原图的编号（按顺序）
	CategoryHint, NoteHint string
	Status                 string
	Draft                  *Draft
	Failure                string
	ExpenseID              string
	// Revision：图每改一次加一。后台解析带着开始时的号，存结果时号不对（中途又改了图）就不存：只按最后一次的图读
	Revision             int64
	CreatedAt, UpdatedAt time.Time
}

// AwaitsOwner 表示这张小票在等主人处理：解析好了等确认，或者没解析成、要重拍或重交（还在解析的不算）。
func (r Receipt) AwaitsOwner() bool {
	return r.Status == StatusReady || r.Status == StatusFailed
}

// Expense 是一笔账。
type Expense struct {
	ID, Person           string
	Merchant             string
	SpentAt              time.Time
	Total                money.Amount
	Subtotal, Tax        *money.Amount
	PaymentMethod        string
	Category, Note       string
	Items                []Item
	Images               []string // 原图的编号（按顺序）；手记的可以没有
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
