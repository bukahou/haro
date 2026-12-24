package outgoingmail

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// lineBreaks 把别的换行写成 \n。
var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n")

// visible 去掉看不见的字（控制字、零宽的、标签字、让字倒着排的）：发出去的只有主人看得到的。换行、制表符留着；表情里连着两个的那个零宽字、
// 跟在一个字后面选写法的（漢字的异体、彩色的表情）留着，只留一个。
func visible(text string) string {
	var out strings.Builder
	var last rune // 上一个留下的
	for _, r := range lineBreaks.Replace(text) {
		selector := unicode.Is(unicode.Variation_Selector, r)
		switch {
		case r == '\n' || r == '\t':
		case r == zeroWidthJoiner && !pictured(last), selector && (last == 0 || unicode.IsSpace(last) || unicode.Is(unicode.Variation_Selector, last)):
			continue
		case r == zeroWidthJoiner || selector:
		case unicode.In(r, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point), r == braillePatternBlank:
			continue
		}
		out.WriteRune(r)
		last = r
	}
	return strings.TrimSuffix(out.String(), string(zeroWidthJoiner))
}

const (
	zeroWidthJoiner     = '\u200d'
	braillePatternBlank = '\u2800' // 点字的空白：不算空白字符，看着什么都没有
)

// pictured 判断是不是表情的一部分：后面可以接 zeroWidthJoiner。
func pictured(r rune) bool {
	return unicode.In(r, unicode.So, unicode.Sk, unicode.Variation_Selector)
}

// displayName 是给主人看的名字：只占一行；写着 @ 的不要 —— 别人能把自己的名字起成另一个地址，看着像发给了那个地址。
func displayName(name string) string {
	name = strings.Join(strings.Fields(visible(name)), " ")
	if strings.ContainsRune(norm.NFKC.String(name), '@') { // 全角、小号的 @ 也算
		return ""
	}
	return name
}

// shown 是一个地址给主人看的样子：地址照原样，名字见 displayName。
func (a Address) shown() Address { return Address{Address: a.Address, Name: displayName(a.Name)} }
