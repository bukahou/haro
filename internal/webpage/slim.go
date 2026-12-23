package webpage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// 交给解析器之前先抄一遍，只留下取字用得着的：看得见的字、分块的标签、一层是谁（编号、类名）、写没写明藏起来。
//
// 解开以后占多少内存由网页怎么写定，不由下载多大定：没关上的格式标签（<b>、<font>……），解析器会给之后的每一段各补一份，连同它的全部属性，
// 几百 KB 的网页解开能有几 GB。格式标签不另起一行，对取字没有用，这里整个不抄 —— 之后解开有多大只看抄了几个标签，数得出上限。

// maxPieces 是最多抄多少个标签、多少段字。定值：平常的网页几千到几万个；一个解开以后最多四五百字节（表格里的一格，解析器会补上几层）
const maxPieces = 300_000

// 一层、整个位置最多记多长（每一行各有一份位置）。平常的一层几十个字节、整个几百。定值
const (
	maxNameBytes = 32
	maxStepBytes = 64
	maxPathBytes = 2048
)

// markAttribute 是抄的时候写上去的那一层是谁（mark 的结果）；hiddenAttribute 是写明了藏起来的。
const (
	markAttribute   = "m"
	hiddenAttribute = "hidden"
)

// formatting 是没关上时会给之后每一段各补一份的几种标签（HTML 标准的 active formatting elements）。都不另起一行。
var formatting = map[atom.Atom]bool{atom.A: true, atom.B: true, atom.Big: true, atom.Code: true, atom.Em: true, atom.Font: true, atom.I: true, atom.Nobr: true,
	atom.S: true, atom.Small: true, atom.Strike: true, atom.Strong: true, atom.Tt: true, atom.U: true}

// dropped 是连里面的字一起不抄的几种：脚本、样式、不显示的，里面的尖括号不是标签。
var dropped = map[atom.Atom]bool{atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Iframe: true, atom.Noembed: true, atom.Noframes: true, atom.Textarea: true}

// errTooManyPieces：标签太多，解开以后太大。
var errTooManyPieces = errors.New("标签太多")

// slimmed 抄一遍。字、属性都重新写过（尖括号换成写法），抄出来的里面不会多出没数过的标签。
func slimmed(page io.Reader) ([]byte, error) {
	tokens, pieces := html.NewTokenizer(page), 0
	var out bytes.Buffer
	var inside atom.Atom // 正在 dropped 的哪一种里面
	for {
		kind := tokens.Next()
		switch kind {
		case html.ErrorToken:
			if err := tokens.Err(); !errors.Is(err, io.EOF) {
				return nil, err
			}
			return out.Bytes(), nil
		case html.DoctypeToken: // 影响表格怎么排（quirks）
			if raw := tokens.Raw(); len(raw) <= maxPathBytes {
				out.Write(raw)
			}
			continue
		case html.TextToken:
			if inside != 0 {
				continue
			}
			writeText(&out, tokens.Text())
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			name, attributes := tokens.TagName()
			known := atom.Lookup(name)
			switch {
			case dropped[known]:
				inside = known
				if kind == html.EndTagToken {
					inside = 0
				}
				continue
			case formatting[known]:
				continue
			case known == atom.Xmp || known == atom.Plaintext: // 里面的尖括号当字显示；字已经重新写过
				name = []byte("pre")
			}
			if len(name) > maxNameBytes {
				name = name[:maxNameBytes]
			}
			out.WriteByte('<')
			if kind == html.EndTagToken {
				out.WriteByte('/')
			}
			out.Write(name)
			if kind != html.EndTagToken && attributes {
				writeMark(&out, tokens)
			}
			out.WriteByte('>')
		default: // 注释
			continue
		}
		if pieces++; pieces > maxPieces {
			return nil, errTooManyPieces
		}
	}
}

// writeText 写一段字；全是空白的写一个空格。
func writeText(out *bytes.Buffer, text []byte) {
	if len(bytes.TrimSpace(text)) == 0 {
		out.WriteByte(' ')
		return
	}
	for len(text) > 0 {
		at := bytes.IndexAny(text, "&<")
		if at < 0 {
			out.Write(text)
			return
		}
		out.Write(text[:at])
		if text[at] == '&' {
			out.WriteString("&amp;")
		} else {
			out.WriteString("&lt;")
		}
		text = text[at+1:]
	}
}

// writeMark 写上这一层是谁、藏没藏起来；别的属性不抄。
func writeMark(out *bytes.Buffer, tokens *html.Tokenizer) {
	var id, class string
	hidden := false
	for more := true; more; {
		var key, value []byte
		switch key, value, more = tokens.TagAttr(); string(key) {
		case "id":
			id = string(value)
		case "class":
			class = string(value)
		case "style":
			hidden = hidden || hides(string(value))
		case hiddenAttribute:
			hidden = true
		}
	}
	if hidden {
		out.WriteString(" " + hiddenAttribute)
	}
	if step := mark(id, class); step != "" {
		out.WriteString(" " + markAttribute + `="` + html.EscapeString(step) + `"`)
	}
}

// mark 是这一层是谁：编号、类名（按字母排：同样几个类名换了先后还是同一处）；太长的只留摘要。
func mark(id, class string) string {
	step := ""
	if id = strings.Join(strings.Fields(id), "_"); id != "" { // 空格是隔开每一层的（pathSeparator）
		step = "#" + id
	}
	classes := strings.Fields(class)
	slices.Sort(classes)
	for _, name := range classes {
		step += "." + name
		if len(step) > maxStepBytes {
			break
		}
	}
	if len(step) > maxStepBytes {
		sum := sha256.Sum256([]byte(id + " " + strings.Join(classes, " ")))
		return "~" + hex.EncodeToString(sum[:6])
	}
	return step
}

// hides 判断一段 style 写明了不显示：display: none、visibility: hidden。
func hides(style string) bool {
	for declaration := range strings.SplitSeq(style, ";") {
		property, value, _ := strings.Cut(declaration, ":")
		property, value = strings.ToLower(strings.TrimSpace(property)), strings.ToLower(strings.TrimSpace(value))
		value = strings.TrimSpace(strings.TrimSuffix(value, "!important"))
		if property == "display" && value == "none" || property == "visibility" && value == "hidden" {
			return true
		}
	}
	return false
}
