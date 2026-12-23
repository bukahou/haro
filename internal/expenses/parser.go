package expenses

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// items_tax 的两种写法（只在这里定义一处；别的写法当成看不出）。
const (
	itemsTaxIncluded = "included"
	itemsTaxExcluded = "excluded"
)

// saveTool 是代理交回草稿用的工具（只在这里定义一处；正文里用 {{.SaveTool}} 引用）。
const saveTool = "save_receipt"

// PromptValues 是代理「记账」正文里引用的值。
func PromptValues() map[string]any { return map[string]any{"SaveTool": saveTool} }

type receiptInput struct {
	Readable bool          `json:"readable" jsonschema:"图里是不是看得清的小票、发票、收据、账单或订单页（几张图时合起来看）；不是或看不清时为 false，别的都不用填"`
	Merchant string        `json:"merchant,omitempty" jsonschema:"店名（订单页写卖家或平台）"`
	Bill     bool          `json:"bill,omitempty" jsonschema:"true = 是账单、检针单、付款通知、扣款通知这一类（水电煤、电话、房租、会费、信用卡……）；在店里买东西、吃饭当场付的小票不填"`
	SpentAt  string        `json:"spent_at,omitempty" jsonschema:"消费的时间（RFC 3339，带时区偏移，按店所在地；只知道日期时写那天 12:00）。账单这一类写扣款日、付款期限，都没有的写发行日，可以在今天以后"`
	Currency string        `json:"currency,omitempty" jsonschema:"币种（ISO 4217，例如 JPY、CNY、USD）"`
	Items    []receiptItem `json:"items,omitempty" jsonschema:"每一样商品，和折扣、优惠券、积分抵扣这类负数行（按小票上的顺序）"`
	Subtotal string        `json:"subtotal,omitempty" jsonschema:"小计（十进制数字，不带货币符号和千位分隔符）"`
	Tax      string        `json:"tax,omitempty" jsonschema:"税额（十进制数字）"`
	Total    string        `json:"total,omitempty" jsonschema:"合计、实付金额（十进制数字）"`
	// ItemsTax 用两个词而不是可空的布尔值：「看不出」（不填）和「不含税」要分得开，参数定义里也不出现可空的类型
	ItemsTax          string   `json:"items_tax,omitempty" jsonschema:"明细的金额含不含税：标着外税、每行是税前价、底下另加税的填 excluded；内税、每行是含税价的填 included；看不出不填"`
	TaxRate           string   `json:"tax_rate,omitempty" jsonschema:"整张只写了一个税率时：百分比（例如 8、10）；各行不一样的写在各行"`
	PaymentMethod     string   `json:"payment_method,omitempty" jsonschema:"付款方式（现金、信用卡、电子支付的名字等），小票上写了才填"`
	Category          string   `json:"category,omitempty" jsonschema:"从给的分类清单里选一个最合适的键；都不合适时不填"`
	SuggestedCategory string   `json:"suggested_category,omitempty" jsonschema:"分类清单里都不合适时：建议加的新分类名（用主人的语言，几个字）；清单里有合适的就不填"`
	Uncertain         []string `json:"uncertain,omitempty" jsonschema:"看不清、拿不准的字段名（merchant、spent_at、currency、subtotal、tax、total、payment_method）；明细整体有问题（可能漏了行、重复了行）写 items，只是某一行拿不准写在那一行的 uncertain"`
	Remarks           []string `json:"remarks,omitempty" jsonschema:"读出来的可能是错的、可能缺了的情况，主人不核对就会记错（例如有几行被手指挡住、几张图对不上、一张图里有两笔）。一条一句，用主人的语言。读得清楚、对得上的不要写在这里"`
	// Comments 只给模型一个放别的话的地方（不放在这里就会写进 Remarks，那里有话就要主人核对）：不存、不显示
	Comments []string `json:"comments,omitempty" jsonschema:"别的想说的，不影响记对的（找零多少、没印税额、税率的标记……），一条一句；没有就不填"`
}

type receiptItem struct {
	Name       string   `json:"name" jsonschema:"商品名（照小票上写的）"`
	PlainName  string   `json:"plain_name,omitempty" jsonschema:"这一样东西平常的写法：照小票本来的语言，把缩写、半角片假名展开成看得懂的名字（例如 ｷﾞｭｳﾊﾞﾗｷﾘｵﾄｼ 写成 牛バラ切り落とし）；和 name 一样就不填"`
	Quantity   string   `json:"quantity,omitempty" jsonschema:"数量（十进制数字），写了才填"`
	UnitPrice  string   `json:"unit_price,omitempty" jsonschema:"单价（十进制数字），写了才填"`
	Amount     string   `json:"amount,omitempty" jsonschema:"这一行的金额（十进制数字；折扣、优惠券、积分抵扣写负数）。完全读不出来（挡住了、糊成一片）时不填，不要猜、也不要用合计去减"`
	TaxRate    string   `json:"tax_rate,omitempty" jsonschema:"税率的百分比（例如 8、10），写了才填"`
	DiscountOf int      `json:"discount_of,omitempty" jsonschema:"折扣这类负数行是给哪一样商品的：那一样在 items 里是第几行（从 1 数）；折整笔的、不是折扣的不填"`
	Uncertain  []string `json:"uncertain,omitempty" jsonschema:"这一行看不清、拿不准的项（name、quantity、unit_price、amount、tax_rate）；都清楚就不填"`
}

var saveSpec = brain.ToolSpec{Name: saveTool, Parameters: brain.ParametersFor[receiptInput](),
	Description: "交回从图里读出的账目草稿。看完图一定要调用一次。"}

// Hint 是上传时主人给的：点的分类、写的一句说明，和主人用的语言（BCP 47，例如 zh、ja；模型写说明、建议的分类名用）。
type Hint struct{ Category, Note, Language string }

// Parser 看图解析一笔（AgentParser 实现）：几张图（按顺序，同一笔消费的几张单据）读成一份草稿；不是小票、看不清时返回 ErrUnreadable。
type Parser interface {
	Parse(ctx context.Context, photos []Photo, categories []Category, hint Hint) (Draft, error)
}

// Photo 是交给 Parser 看的一张图；TakenAt 是照片自带的拍摄时间（见 attachments.Picture.TakenAt），不知道时为空。
type Photo struct {
	JPEG    []byte
	TakenAt string
}

// caption 是一张图前面给模型看的一句：第几张，照片自带的时间（写明是照片的，不是单据上的）。
func (p Photo) caption(position int) string {
	if p.TakenAt == "" {
		return fmt.Sprintf("第 %d 张", position)
	}
	return fmt.Sprintf("第 %d 张（照片自带的拍摄时间：%s）", position, p.TakenAt)
}

// ErrUnreadable 是图里看不出是小票、或者看不清。
var ErrUnreadable = errors.New("看不出是小票、或者看不清")

// AgentParser 用代理「记账」解析。
type AgentParser struct{ Agent brain.Agent }

// Parse 实现 Parser：几张图按顺序交给代理（每张一条消息，前面标着第几张；适配层把它们并成同一轮），
// 它用 save_receipt 交回一份草稿；分类只认清单里的键。
func (p AgentParser) Parse(ctx context.Context, photos []Photo, categories []Category, hint Hint) (Draft, error) {
	keys := make([]string, 0, len(categories))
	shown := make([]string, 0, len(categories))
	for _, category := range categories {
		keys = append(keys, category.Key)
		if category.Builtin {
			shown = append(shown, category.Key)
		} else {
			shown = append(shown, category.Key+"（"+category.Name+"）")
		}
	}
	var request strings.Builder
	request.WriteString(fmt.Sprintf("这一笔有 %d 张图。\n", len(photos)))
	if hint.Language != "" {
		request.WriteString("主人的语言：" + hint.Language + "\n")
	}
	request.WriteString("可选的分类（键）：" + strings.Join(shown, "、") + "\n")
	if hint.Category != "" {
		request.WriteString("主人点的分类：" + hint.Category + "\n")
	}
	if hint.Note != "" {
		request.WriteString("主人写的说明：" + hint.Note + "\n")
	}
	messages := []brain.ChatMessage{{Role: brain.RoleSystem, Text: p.Agent.Instructions}, {Role: brain.RoleUser, Text: request.String()}}
	for i, photo := range photos {
		messages = append(messages, brain.ChatMessage{Role: brain.RoleUser, Text: photo.caption(i + 1), Images: [][]byte{photo.JPEG}})
	}
	input, err := brain.AskTool[receiptInput](ctx, p.Agent.Model, messages, saveSpec)
	if err != nil {
		return Draft{}, err
	}
	if !input.Readable {
		return Draft{}, ErrUnreadable
	}
	draft := draftOf(input, keys, hint)
	if takenFromPhoto(input.SpentAt, photos) && !slices.Contains(draft.Uncertain, "spent_at") {
		draft.Uncertain = append(draft.Uncertain, "spent_at")
	}
	return draft, nil
}

// takenFromPhoto 判断消费时间是不是照抄的照片拍摄时间（连秒都一样；按代理写的那个时区比）：单据上的时间不会正好一样，要主人看一眼。
func takenFromPhoto(spentAt string, photos []Photo) bool {
	spent, err := time.Parse(time.RFC3339, spentAt)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(photos, func(photo Photo) bool {
		if taken, err := time.Parse(time.RFC3339, photo.TakenAt); err == nil {
			return taken.Equal(spent)
		}
		return photo.TakenAt == spent.Format("2006-01-02T15:04:05") // 照片没写时差的
	})
}

// draftOf 把代理交回的整理成草稿：分类不在清单里的不要（用主人点的）；时间解不开的当成拿不准；折扣的行号换成下标
// （指着自己、超出范围的不要）；每一行拿不准的项只留 ItemFields 里有的。
func draftOf(input receiptInput, categories []string, hint Hint) Draft {
	draft := Draft{Merchant: input.Merchant, Currency: strings.ToUpper(strings.TrimSpace(input.Currency)), Subtotal: input.Subtotal,
		Tax: input.Tax, Total: input.Total, PaymentMethod: input.PaymentMethod, Note: hint.Note, Uncertain: input.Uncertain, Bill: input.Bill}
	switch included := input.ItemsTax == itemsTaxIncluded; input.ItemsTax {
	case itemsTaxIncluded, itemsTaxExcluded:
		draft.ItemsIncludeTax = &included
	}
	for _, remark := range input.Remarks {
		if remark = strings.TrimSpace(remark); remark != "" {
			draft.Remarks = append(draft.Remarks, remark)
		}
	}
	draft.SuggestedCategory = strings.TrimSpace(input.SuggestedCategory)
	if spent, err := time.Parse(time.RFC3339, input.SpentAt); err == nil {
		spent = spent.UTC()
		draft.SpentAt = &spent
	} else if !slices.Contains(draft.Uncertain, "spent_at") {
		draft.Uncertain = append(draft.Uncertain, "spent_at")
	}
	switch {
	case hint.Category != "":
		draft.Category = hint.Category
	case slices.Contains(categories, input.Category):
		draft.Category = input.Category
	}
	for i, item := range input.Items {
		row := DraftItem{Name: item.Name, Quantity: item.Quantity, UnitPrice: item.UnitPrice, Amount: item.Amount, TaxRate: cmp.Or(item.TaxRate, input.TaxRate)}
		if plain := strings.TrimSpace(item.PlainName); plain != strings.TrimSpace(item.Name) {
			row.PlainName = plain
		}
		if target := item.DiscountOf - 1; item.DiscountOf > 0 && target < len(input.Items) && target != i {
			row.DiscountOf = &target
		}
		for _, field := range item.Uncertain {
			if slices.Contains(ItemFields, field) && !slices.Contains(row.Uncertain, field) {
				row.Uncertain = append(row.Uncertain, field)
			}
		}
		draft.Items = append(draft.Items, row)
	}
	return draft
}
