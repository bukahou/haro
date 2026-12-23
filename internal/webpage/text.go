package webpage

import (
	"bufio"
	"io"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// 从抄过一遍的网页（slim.go）里取看得见的字：脚本、样式、写明藏起来的去掉，其余按块取成一行一行（一段、一个标题、表格的一行、清单的一条）。
// 样式表里藏起来的看不出来：那要在浏览器里排版才知道。

// 取多少（定值）：再长的页面后面的不要，一行再长的截断。
const (
	maxLines     = 5000
	maxLineRunes = 1000
)

// Line 是页面上的一行字。Path 是它在页面结构里的位置：从外到里每一层的标签、编号、类名（格式标签不算一层）；是第几个不写在里面，所以清单里的各条是一样的。
type Line struct{ Text, Path string }

// skipped 是里面的字不显示的几种（另外几种抄的时候就没有抄，见 dropped）。
var skipped = map[atom.Atom]bool{atom.Template: true, atom.Svg: true, atom.Object: true, atom.Canvas: true, atom.Audio: true, atom.Video: true,
	atom.Datalist: true, atom.Head: true}

// inline 是不另起一行的几种（formatting 里的抄的时候就没有抄），别的都算一块。
var inline = map[atom.Atom]bool{atom.Abbr: true, atom.Bdi: true, atom.Bdo: true, atom.Cite: true, atom.Data: true, atom.Del: true, atom.Dfn: true, atom.Ins: true,
	atom.Kbd: true, atom.Label: true, atom.Mark: true, atom.Q: true, atom.Ruby: true, atom.Rb: true, atom.Samp: true, atom.Span: true, atom.Sub: true, atom.Sup: true,
	atom.Td: true, atom.Th: true, atom.Time: true, atom.Var: true, atom.Wbr: true}

// textOf 是一页看得见的字。
func textOf(document *html.Node) Page {
	collector := &collector{}
	collector.walk(document, "")
	collector.endLine()
	return Page{Title: titleOf(document), Lines: collector.lines}
}

type collector struct {
	lines   []Line
	current strings.Builder
	path    string // 这一行第一个字在哪
}

func (c *collector) walk(node *html.Node, path string) {
	switch node.Type {
	case html.TextNode:
		if c.current.Len() == 0 && strings.TrimSpace(node.Data) != "" {
			c.path = path
		}
		c.current.WriteString(node.Data)
		return
	case html.ElementNode:
		name, hidden := marks(node)
		if skipped[node.DataAtom] || hidden {
			return
		}
		if step := pathSeparator + node.Data + name; len(path)+len(step) <= maxPathBytes { // 再往里的都算在这一层
			path += step
		}
	case html.DocumentNode:
	default: // 注释、声明
		return
	}
	block := node.Type == html.ElementNode && !inline[node.DataAtom]
	if block {
		c.endLine()
	}
	for child := node.FirstChild; child != nil && len(c.lines) < maxLines; child = child.NextSibling {
		c.walk(child, path)
	}
	switch {
	case block:
		c.endLine()
	case node.DataAtom == atom.Td, node.DataAtom == atom.Th: // 表格的一行里，格子和格子分开
		c.current.WriteByte(' ')
	}
}

func (c *collector) endLine() {
	text := tidy(c.current.String())
	c.current.Reset()
	if text != "" && len(c.lines) < maxLines {
		c.lines = append(c.lines, Line{Text: text, Path: c.path})
	}
}

// tidy 把连着的空白并成一个，太长的截断。
func tidy(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > maxLineRunes {
		return string(runes[:maxLineRunes])
	}
	return text
}

// marks 是抄的时候写在这一层上的：是谁、藏没藏起来。
func marks(node *html.Node) (name string, hidden bool) {
	for _, given := range node.Attr {
		switch given.Key {
		case markAttribute:
			name = given.Val
		case hiddenAttribute:
			hidden = true
		}
	}
	return name, hidden
}

// pathSeparator 隔开 Line.Path 的每一层（标签名、类名里不会有空格）。
const pathSeparator = " "

// Container 是几行共同在的那一块（最里面的一层）：它们的 Path 从外面数起一样的部分；只有一行时是它的外面一层。没有共同的为空。
func Container(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	shared := strings.Split(paths[0], pathSeparator)
	if len(paths) == 1 {
		shared = shared[:len(shared)-1]
	}
	for _, path := range paths[1:] {
		steps := strings.Split(path, pathSeparator)
		same := 0
		for same < min(len(shared), len(steps)) && shared[same] == steps[same] {
			same++
		}
		shared = shared[:same]
	}
	return strings.Join(shared, pathSeparator)
}

// Shape 是一个位置（Line.Path、Container 的）去掉编号、类名，只剩一层层的标签：有的网站每次打开编号、类名都不一样，这个还一样。
func Shape(path string) string {
	steps := strings.Split(path, pathSeparator)
	for i, step := range steps {
		if end := strings.IndexAny(step, "#.~"); end >= 0 {
			steps[i] = step[:end]
		}
	}
	return strings.Join(steps, pathSeparator)
}

// Outer 是这一行所在的、从最外面数起 depth 层的那一块；没有那么深的 ok 为 false。depth 见 Depth。
func (l Line) Outer(depth int) (container string, ok bool) {
	steps := strings.SplitN(l.Path, pathSeparator, depth+2)
	if len(steps) < depth+1 {
		return "", false
	}
	return strings.Join(steps[:depth+1], pathSeparator), true
}

// Depth 是一个位置有几层。
func Depth(path string) int { return strings.Count(path, pathSeparator) }

// Within 判断这一行在不在 container 那一块里。
func (l Line) Within(container string) bool {
	return l.Path == container || strings.HasPrefix(l.Path, container+pathSeparator)
}

// titleOf 是网页的标题。
func titleOf(node *html.Node) string {
	if node.Type == html.ElementNode && node.DataAtom == atom.Title && node.Namespace == "" {
		if node.FirstChild == nil {
			return ""
		}
		return tidy(node.FirstChild.Data)
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if title := titleOf(child); title != "" {
			return title
		}
	}
	return ""
}

// plainLines 是纯文字的一行一行。
func plainLines(text io.Reader) ([]Line, error) {
	var lines []Line
	scanner := bufio.NewScanner(text)
	scanner.Buffer(nil, maxBytes+1)
	for scanner.Scan() && len(lines) < maxLines {
		if line := tidy(scanner.Text()); line != "" {
			lines = append(lines, Line{Text: line})
		}
	}
	return lines, scanner.Err()
}
