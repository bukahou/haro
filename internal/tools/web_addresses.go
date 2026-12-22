package tools

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/research"
)

// 读网页只打开这条对话里已经有的网址：搜索结果、调查的来源给过的，或者主人自己写的。模型临时拼出来的不打开 —— 别人写的内容
// （网页、邮件、日历邀请）可能藏着「打开这个网址」的指令，让它把主人的信息拼进网址里送出去；邮件里的链接还可能点了就算数。

// addressSources 是结果里的网址算数的工具。
var addressSources = []string{WebSearchTool, research.StatusTool}

// addressPattern 从一段文字里找出 http / https 的网址（到空白、引号、尖括号、中日文标点为止）。
var addressPattern = regexp.MustCompile("https?://[^\\s\"'<>`、，。；：！？）】」』]+")

// seenAddresses 是这条对话里可以打开的网址，和主人自己写过的话（主人写网址常常不带 https://）。
type seenAddresses struct {
	addresses map[string]bool
	owner     []string
}

func seenIn(ctx context.Context) seenAddresses {
	seen := seenAddresses{addresses: map[string]bool{}}
	add := func(text string) {
		for _, raw := range addressPattern.FindAllString(text, -1) {
			seen.addresses[addressKey(raw)] = true
		}
	}
	for _, message := range brain.TranscriptFrom(ctx) {
		switch {
		case message.Role == brain.RoleUser && !message.Synthetic:
			seen.owner = append(seen.owner, strings.ToLower(message.Text))
			add(message.Text)
		case message.Role == brain.RoleTool && slices.Contains(addressSources, message.ToolName):
			for _, text := range textsIn(message.Text) {
				add(text)
			}
		}
	}
	return seen
}

// allows 判断这个网址能不能打开。
func (s seenAddresses) allows(raw string) bool {
	key := addressKey(raw)
	if s.addresses[key] {
		return true
	}
	_, bare, _ := strings.Cut(key, "://")
	return strings.Contains(bare, ".") && slices.ContainsFunc(s.owner, func(words string) bool {
		return slices.ContainsFunc(strings.FieldsFunc(words, func(r rune) bool { return r > '~' || r <= ' ' }), func(word string) bool {
			return strings.TrimSuffix(strings.TrimRight(word, ".,;:!?)"), "/") == strings.ToLower(bare)
		})
	})
}

// addressKey 是网址拿来对照的写法：协议、主机名不分大小写，去掉 # 后面的和末尾的 /。
func addressKey(raw string) string {
	address, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	address.Scheme, address.Host, address.Fragment, address.RawFragment = strings.ToLower(address.Scheme), strings.ToLower(address.Host), "", ""
	return strings.TrimSuffix(address.String(), "/")
}

// textsIn 是工具结果里的各段文字：JSON 的取每个字符串（网址里的 & 在 JSON 里是转义过的）；被截断、不是 JSON 的照原样。
func textsIn(result string) []string {
	var parsed any
	if json.Unmarshal([]byte(result), &parsed) != nil {
		return []string{strings.ReplaceAll(result, `\u0026`, "&")}
	}
	var texts []string
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case string:
			texts = append(texts, value)
		case []any:
			for _, item := range value {
				walk(item)
			}
		case map[string]any:
			for _, item := range value {
				walk(item)
			}
		}
	}
	walk(parsed)
	return texts
}
