package mailbox

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// hasPhrase 判断字里有没有这几个词中的一个；没写词的算有。照邮箱搜引号里的词那样看：大小写、全角半角、标点不论；
// 字母、数字写的要是整个的词（a@example.com 不算在 ana@example.com 里），汉字、假名没有词的界线，挨着别的字也算。
func hasPhrase(text string, phrases []string) bool {
	text = foldText(text)
	return len(phrases) == 0 || slices.ContainsFunc(phrases, func(phrase string) bool {
		phrase = foldText(phrase)
		for from := 0; phrase != ""; {
			at := strings.Index(text[from:], phrase)
			if at < 0 {
				break
			}
			start, end := from+at, from+at+len(phrase)
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			first, size := utf8.DecodeRuneInString(phrase)
			last, _ := utf8.DecodeLastRuneInString(phrase)
			after, _ := utf8.DecodeRuneInString(text[end:])
			if !sameWord(before, first) && !sameWord(last, after) {
				return true
			}
			from = start + size
		}
		return false
	})
}

// foldText 把字换成比较用的写法：全角换半角、小写，标点、空白都当成一个空格。
func foldText(text string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(norm.NFKC.String(text)), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) }), " ")
}

// sameWord 判断挨着的两个字是不是同一个词里的。
func sameWord(a, b rune) bool { return spelled(a) && spelled(b) }

// spelled 判断是不是写的时候词和词分开的字（字母、数字）。
func spelled(r rune) bool {
	return (unicode.IsLetter(r) || unicode.IsDigit(r)) && !unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai)
}
