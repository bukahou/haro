package expenses

import (
	"slices"
	"strings"

	"github.com/bukahou/haro/internal/money"
)

// 对账：模型只照图抄数字、不算（算错、漏行、几段拍重叠的行算了两次，它自己看不出来），算术交给代码。
// 只核对小票上本来就该成立的几条加法，不按税率算税（每家店进位的规矩不同）；对不上只标出来，照样能入账（服务费、小费这类票本来就对不上）。

// reconcile 核对草稿里的数：
//   - 明细加起来（折扣是负数行，一起加）要等于小计或合计；和小计对上、合计却不一样又没有税能解释时，标合计：明细不含税时看小计，含税时看合计，不知道时哪个对上都算；
//   - 明细不含税、小计和税都有时，小计 + 税要等于合计（含税的票税是「其中」，不加）；不知道含不含税时，小计 = 合计也算对上。
//
// 返回对不上的地方，并把相应的字段（items、total）加进 Uncertain。数读不了（币种不对、写的不是数）的那条不核对。
func reconcile(draft Draft) Draft {
	code, err := money.ParseCurrency(draft.Currency)
	if err != nil {
		return draft
	}
	parse := func(text string) (money.Amount, bool) {
		if strings.TrimSpace(text) == "" {
			return money.Amount{}, false
		}
		amount, err := money.ParseAmount(text, code)
		return amount, err == nil
	}
	draft.Uncertain, draft.Mismatches = slices.Clone(draft.Uncertain), slices.Clone(draft.Mismatches) // 不改调用方手里那份
	total, hasTotal := parse(draft.Total)
	if !hasTotal {
		return draft
	}
	subtotal, hasSubtotal := parse(draft.Subtotal)
	tax, hasTax := parse(draft.Tax)
	excluded := draft.ItemsIncludeTax != nil && !*draft.ItemsIncludeTax
	included := draft.ItemsIncludeTax != nil && *draft.ItemsIncludeTax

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
		default:
			if !matches(total) && !(hasSubtotal && matches(subtotal)) {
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
