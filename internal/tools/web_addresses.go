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

// seenIn 收集这条对话里可以打开的网址；also 不为 nil 时，它认可的工具的结果里的也算。
func seenIn(ctx context.Context, also func(tool string) bool) seenAddresses {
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
		case message.Role == brain.RoleTool && (slices.Contains(addressSources, message.ToolName) || (also != nil && also(message.ToolName))):
			for _, text := range textsIn(message.Text) {
				add(text)
			}
		}
	}
	return seen
}

// UnseenAddress 找参数里模型临时拼出来的网址（搜索结果没给过、主人没写过、同一个服务的结果里也没有），返回找到的第一个。
// 连接器的只读工具不问主人就执行，里面可能有「按网址抓内容」：不核对的话，外面的内容能让模型把主人的信息拼进网址里送出去。
// sameService 判断一个工具是不是这个服务的（它自己搜出来的网址，接着拿去读是平常的用法）。
func UnseenAddress(ctx context.Context, arguments map[string]any, sameService func(tool string) bool) (address string, found bool) {
	var seen *seenAddresses
	var check func(value any) bool
	check = func(value any) bool {
		switch value := value.(type) {
		case string:
			for _, raw := range addressPattern.FindAllString(value, -1) {
				if seen == nil { // 参数里没有网址的（大多数）不用翻一遍对话
					collected := seenIn(ctx, sameService)
					seen = &collected
				}
				if !seen.allows(raw) {
					address = raw
					return true
				}
			}
		case []any:
			return slices.ContainsFunc(value, check)
		case map[string]any:
			for _, item := range value {
				if check(item) {
					return true
				}
			}
		}
		return false
	}
	found = check(arguments) // 先查完再交回 address：写在同一个 return 里时，谁先谁后没有规定
	return address, found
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
