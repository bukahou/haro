package watches

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/currency"
)

// 告诉他的那句里带着网页上的字，平常要算看过别人写的内容（之后让 haro 改东西都先问主人）。只有一个数的（「11,800円」「£51.77」）写不成给模型的要求，
// 不算：一个价格变了，不该让他之后说什么都要多点一次确认。
//
// 怎么认是允许名单，不在里面的一律照旧算看过：整段只能是「币种符号或代码 + 数字 + 单位」，最多 maxAmountRunes 个字。数字里只有数字和分隔用的几个符号；
// 单位只有下面写明的几个，一段最多一个，紧跟在数字后面 —— 拼不出一个词，更拼不出一句话。

// maxAmountRunes：最多几个字。定值：上亿的价格带上分隔、币种也不到
const maxAmountRunes = 16

// amountPattern：前面的正负号、币种符号（Unicode 的 Sc 类）或三个字母的代码，中间的数，后面的币种符号、代码或单位。
var amountPattern = regexp.MustCompile(`^[+\-−]?(?:\p{Sc}|([A-Z]{3}))? ?[0-9][0-9.,: /]{0,12}(?: ?(?:\p{Sc}|%|℃|°C|°F|円|元|圆|원|点|件|枚|個|个|([A-Z]{3})))?$`)

// onlyAmount 判断 text 是不是只有一个数。
func onlyAmount(text string) bool {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > maxAmountRunes {
		return false
	}
	matched := amountPattern.FindStringSubmatch(text)
	if matched == nil {
		return false
	}
	for _, code := range matched[1:] { // 三个大写字母的要真的是币种
		if _, err := currency.ParseISO(code); code != "" && err != nil {
			return false
		}
	}
	return true
}
