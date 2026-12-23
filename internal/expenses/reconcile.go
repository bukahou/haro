package expenses

import (
	"math/big"
	"slices"

	"github.com/bukahou/haro/internal/money"
)

// 对账：模型只照图抄数字、不算（算错、漏行、几段拍重叠的行算了两次，它自己看不出来），算术交给代码。
// 只核对小票上本来就该成立的几条加法，不按税率算税（每家店进位的规矩不同）；对不上只标出来，照样能入账（服务费、小费这类票本来就对不上）。

// reconcile 核对草稿里的数：
//   - 明细加起来（折扣是负数行，一起加）要等于小计或合计；和小计对上、合计却不一样又没有税能解释时，标合计：明细不含税时看小计，含税时看合计，不知道时哪个对上（或者加上税对上）都算；
//   - 明细不含税、小计和税都有时，小计 + 税要等于合计（含税的票税是「其中」，不加）；不知道含不含税时，小计 = 合计也算对上。
//
// 返回对不上的地方，并把相应的字段（items、total）加进 Uncertain。数读不了（币种不对、写的不是数）的那条不核对。
func reconcile(draft Draft) Draft {
	read := figuresOf(draft)
	if !read.hasTotal {
		return draft
	}
	code, total, subtotal, tax := read.code, read.total, read.subtotal, read.tax
	hasSubtotal, hasTax, excluded, included := read.hasSubtotal, read.hasTax, read.excluded, read.included
	draft.Uncertain, draft.Mismatches = slices.Clone(draft.Uncertain), slices.Clone(draft.Mismatches) // 不改调用方手里那份

	if sum, ok := itemsSum(draft.Items, code); ok {
		matches := func(want money.Amount) bool { return sum.Micros == want.Micros }
		var check string
		var want money.Amount
		switch {
		case excluded && hasSubtotal:
			if !matches(subtotal) {
				check, want = MismatchItemsSubtotal, subtotal
			}
		case excluded && hasTax: // 不含税、没写小计：明细加上税要等于合计
			if withTax := sum.Micros + tax.Micros; withTax != total.Micros {
				draft = flag(draft, Mismatch{Check: MismatchSubtotalTax, Got: money.Amount{Micros: withTax, Currency: code}.Decimal(), Want: total.Decimal()}, "total")
			}
		case excluded: // 不含税，小计和税都没写：没有能比的
		case included:
			if !matches(total) && !(hasSubtotal && matches(subtotal)) {
				check, want = MismatchItemsTotal, total
			}
		default: // 看不出含不含税：加上另写着的税正好是合计，也算对上
			if !matches(total) && !(hasSubtotal && matches(subtotal)) && !(hasTax && sum.Micros+tax.Micros == total.Micros) {
				check, want = MismatchItemsTotal, total
				if hasSubtotal {
					check, want = MismatchItemsSubtotal, subtotal
				}
			}
		}
		if check != "" {
			draft = flag(draft, Mismatch{Check: check, Got: sum.Decimal(), Want: want.Decimal()}, "items")
		}
	}
	// 明细和小计对上了、合计却不一样，又没有税能解释（含税的票税是「其中」）：多半是合计读错了
	if hasSubtotal && subtotal.Micros != total.Micros && !excluded && (included || !hasTax) {
		if sum, ok := itemsSum(draft.Items, code); ok && sum.Micros == subtotal.Micros {
			draft = flag(draft, Mismatch{Check: MismatchItemsTotal, Got: sum.Decimal(), Want: total.Decimal()}, "total")
		}
	}
	if hasSubtotal && hasTax && !included {
		withTax := money.Amount{Micros: subtotal.Micros + tax.Micros, Currency: code}
		if withTax.Micros != total.Micros && (excluded || subtotal.Micros != total.Micros) {
			draft = flag(draft, Mismatch{Check: MismatchSubtotalTax, Got: withTax.Decimal(), Want: total.Decimal()}, "total")
		}
	}
	return draft
}

// figures 是草稿上读得出来的几个数。
type figures struct {
	code                          string // 币种；空 = 读不出来，下面的都没有
	total, subtotal, tax          money.Amount
	hasTotal, hasSubtotal, hasTax bool
	excluded, included            bool // 明细不含税、含税；都不是 = 看不出
}

func figuresOf(draft Draft) figures {
	code, err := money.ParseCurrency(draft.Currency)
	if err != nil {
		return figures{}
	}
	read := func(text string) (money.Amount, bool) {
		amount, err := money.ParseAmount(text, code)
		return amount, err == nil
	}
	out := figures{code: code, excluded: draft.ItemsIncludeTax != nil && !*draft.ItemsIncludeTax,
		included: draft.ItemsIncludeTax != nil && *draft.ItemsIncludeTax}
	out.total, out.hasTotal = read(draft.Total)
	out.subtotal, out.hasSubtotal = read(draft.Subtotal)
	out.tax, out.hasTax = read(draft.Tax)
	return out
}

// 对账的三种结果（Draft.Reconciliation）。
const (
	ReconciledMatched      = "matched"      // 明细（加上税）加起来正好是合计
	ReconciledMismatched   = "mismatched"   // 对不上（Mismatches 写着哪里差多少）
	ReconciledUnverifiable = "unverifiable" // 没法核对：缺了要用的数
)

// 没法核对的原因（接口按它们找说明的文字）。
const (
	UnverifiableCurrency = "currency" // 币种读不出来
	UnverifiableTotal    = "total"    // 没有合计
	UnverifiableItems    = "items"    // 没有明细，或者有的行金额没读出来
	UnverifiableTax      = "tax"      // 明细不含税，又没读到税：和合计比不了
	UnverifiableDerived  = "derived"  // 有一行是用合计倒推出来的：加起来当然是合计，说明不了什么
)

// Reconciliation 是这份草稿的对账结果；没法核对时 reason 写明缺什么。只有明细一路对到合计才算对上：没有对不上的地方，也可能只是没东西可比。
func (d Draft) Reconciliation() (result, reason string) {
	result, reason = d.addUp()
	if result == ReconciledMatched && slices.ContainsFunc(d.Items, func(item DraftItem) bool { return item.AmountDerived }) {
		return ReconciledUnverifiable, UnverifiableDerived
	}
	return result, reason
}

// addUp 只看数加起来对不对，不管哪一行是倒推的。
func (d Draft) addUp() (result, reason string) {
	if len(d.Mismatches) > 0 {
		return ReconciledMismatched, ""
	}
	read := figuresOf(d)
	switch {
	case read.code == "":
		return ReconciledUnverifiable, UnverifiableCurrency
	case !read.hasTotal:
		return ReconciledUnverifiable, UnverifiableTotal
	}
	sum, ok := itemsSum(d.Items, read.code)
	switch {
	case !ok:
		return ReconciledUnverifiable, UnverifiableItems
	case sum == read.total && read.excluded && !read.hasTax: // 明细不含税，合计却和明细一样：税没读到，或者把小计当成了合计
		return ReconciledUnverifiable, UnverifiableTax
	case sum == read.total, !read.included && read.hasTax && sum.Micros+read.tax.Micros == read.total.Micros:
		return ReconciledMatched, ""
	}
	return ReconciledUnverifiable, UnverifiableTax
}

// deriveAmount 在只有一行的金额读不出来、别的都清楚时，用合计减去别的行算出这一行，标明是算的（AmountDerived），等主人看过才入账。
// 算出来的要让整张对得上，正负也要对（商品是正数，写明折哪一样的折扣是负数）；看不出该和哪个数比、别的数也拿不准（可能重复、漏了行）时不算，
// 那一行空着。读不出来的金额一律写成空的，标成拿不准。
func deriveAmount(draft Draft) Draft {
	read := figuresOf(draft)
	if read.code == "" {
		return draft
	}
	draft.Items = slices.Clone(draft.Items) // 不改调用方手里那份
	unread, sum := []int{}, int64(0)
	sure := !slices.ContainsFunc(draft.Uncertain, func(field string) bool {
		return slices.Contains([]string{"currency", "items", "subtotal", "tax", "total"}, field)
	})
	for i, item := range draft.Items {
		amount, err := money.ParseAmount(item.Amount, read.code)
		if err != nil {
			unread = append(unread, i)
			draft.Items[i].Amount = ""
			if !slices.Contains(item.Uncertain, "amount") {
				draft.Items[i].Uncertain = append(slices.Clone(item.Uncertain), "amount")
			}
			continue
		}
		sum += amount.Micros
		sure = sure && !slices.Contains(item.Uncertain, "amount")
	}
	if len(unread) != 1 || !sure || !read.hasTotal {
		return draft
	}
	var all int64 // 明细全加起来应该是多少
	switch {
	case read.hasSubtotal && read.subtotal == read.total:
		all = read.total.Micros
	case read.included && !read.hasSubtotal:
		all = read.total.Micros
	case !read.included && read.hasSubtotal: // 不含税，或者看不出：小计 + 税是不是合计，下面再核对
		all = read.subtotal.Micros
	case read.excluded && read.hasTax:
		all = read.total.Micros - read.tax.Micros
	case !read.included && !read.excluded && !read.hasSubtotal && !read.hasTax:
		all = read.total.Micros
	default: // 看不出明细含不含税、税另写着，或者小计和合计不一样又说不清为什么
		return draft
	}
	row := draft.Items[unread[0]]
	amount := money.Amount{Micros: all - sum, Currency: read.code}
	if discount := row.DiscountOf != nil; amount.Micros == 0 || discount != (amount.Micros < 0) || !agrees(row, amount) {
		return draft
	}
	row.Amount, row.AmountDerived = amount.Decimal(), true
	filled := draft
	filled.Items = slices.Clone(draft.Items)
	filled.Items[unread[0]] = row
	if result, _ := reconcile(filled).addUp(); result != ReconciledMatched {
		return draft
	}
	return filled
}

// agrees 判断算出来的金额和这一行写着的数量、单价合不合；没写全的不看。
func agrees(row DraftItem, amount money.Amount) bool {
	quantity, errQuantity := money.ParseAmount(row.Quantity, amount.Currency)
	unit, errUnit := money.ParseAmount(row.UnitPrice, amount.Currency)
	if errQuantity != nil || errUnit != nil {
		return true
	}
	product := new(big.Int).Mul(big.NewInt(quantity.Micros), big.NewInt(unit.Micros))
	return product.Cmp(new(big.Int).Mul(big.NewInt(amount.Micros), big.NewInt(money.MicrosPerUnit))) == 0
}

// itemsSum 是明细的金额加起来；没有明细、或者有一行的金额读不了时不核对（false）。
func itemsSum(items []DraftItem, code string) (money.Amount, bool) {
	if len(items) == 0 {
		return money.Amount{}, false
	}
	sum := money.Amount{Currency: code}
	for _, item := range items {
		amount, err := money.ParseAmount(item.Amount, code)
		if err != nil {
			return money.Amount{}, false
		}
		sum.Micros += amount.Micros
	}
	return sum, true
}

// flag 记下一处对不上，把那个字段标成拿不准（已经标了的不重复）。
func flag(draft Draft, mismatch Mismatch, field string) Draft {
	draft.Mismatches = append(draft.Mismatches, mismatch)
	if !slices.Contains(draft.Uncertain, field) {
		draft.Uncertain = append(draft.Uncertain, field)
	}
	return draft
}
