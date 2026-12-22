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

// 能打开的网址只有三种：搜索结果的 url 字段、调查的来源给的，和主人自己写的。别的文字里的都不算 —— 别人写的内容（网页、邮件、
// 日历邀请）可能要模型把主人的信息拼进网址里打开；模型写进工具参数里的话，之后会在工具的结果里再出现一遍（查的词、调查的问题、
// 日程的备注、报错的说明）。

// addressPattern 从一段文字里找出写明 http / https 的网址（到空白、双引号、尖括号、中日文标点为止）。
var addressPattern = regexp.MustCompile("(?i)https?://[^\\s\"<>`、，。；：！？）】」』]+")

// seenAddresses 是这条对话里给过的网址（对照的写法，见 addressKey），和主人自己写的、没带 https:// 的（去掉协议的对照写法）。
type seenAddresses struct {
	addresses map[string]bool
	owner     map[string]bool
	// written 是模型写进工具参数里的话（小写；那时就能打开的网址去掉了）：外部服务会把参数原样写回结果里（见 wroteAddressOf）
	written []string
	// names 是外部服务的结果里写着的、只有主机名（或者文件名）的一段：a.b.example、my.notes.md
	names map[string]bool
}

// ServiceAnswers 说明哪些话是一个外部服务自己给的：From 判断一个工具是不是这个服务的；WroteBefore 判断这个网站是不是模型以前（别的
// 对话里、已经不在历史里的）写给过它（服务自己记着的「最近搜过」会再把它们交出来，不算服务给的）。
type ServiceAnswers struct {
	From        func(tool string) bool
	WroteBefore func(host string) bool
}

// seenIn 收集这条对话里给过的网址。service 不为 nil 时，这个外部服务的结果里写的也算 —— 除非那个网站是模型先写给工具的。
func seenIn(ctx context.Context, service *ServiceAnswers) *seenAddresses {
	seen := &seenAddresses{addresses: map[string]bool{}, owner: map[string]bool{}, names: map[string]bool{}}
	for _, message := range brain.TranscriptFrom(ctx) {
		switch {
		case message.Role == brain.RoleUser && !message.Synthetic:
			seen.add(addressesIn(message.Text)...)
			seen.addOwnerWords(message.Text)
		case message.Role == brain.RoleAssistant && service != nil:
			for _, call := range message.ToolCalls {
				seen.noteWritten(call.Arguments)
			}
		case message.Role == brain.RoleTool && service != nil && service.From(message.ToolName):
			for _, text := range textsIn(message.Text) {
				for _, address := range addressesIn(text) {
					if _, host, ok := addressKey(address); ok && !seen.wroteAddressOf(address) && !service.WroteBefore(host) {
						seen.add(address)
					}
				}
				for _, name := range hostToken.FindAllString(strings.ToLower(text), -1) {
					if !slices.ContainsFunc(seen.written, func(text string) bool { return strings.Contains(text, name) }) {
						seen.names[name] = true
					}
				}
			}
		case message.Role == brain.RoleTool:
			seen.add(givenAddresses(message.ToolName, message.Text)...)
		}
	}
	return seen
}

// givenAddresses 是工具结果里专门放网址的字段里的网址，整个取：搜索结果的 url、调查的来源。别的工具、别的字段一律没有；
// 结果不是完整的 JSON（报错、被截断）时也没有。
func givenAddresses(tool, result string) []string {
	var addresses []string
	switch tool {
	case WebSearchTool:
		var found quickSearchOutput
		if json.Unmarshal([]byte(result), &found) != nil {
			return nil
		}
		for _, item := range found.Results {
			addresses = append(addresses, item.URL)
		}
	case research.StatusTool:
		var report research.StatusReport
		if json.Unmarshal([]byte(result), &report) != nil {
			return nil
		}
		for _, task := range report.Tasks {
			addresses = append(addresses, task.Sources...)
		}
	}
	return addresses
}

// add 记下给过的网址（不是 http / https 网址的跳过）；带 # 的，去掉 # 以后的也算给过。
func (s *seenAddresses) add(addresses ...string) {
	for _, raw := range addresses {
		if key, _, ok := addressKey(raw); ok {
			s.addresses[key] = true
			whole, _, _ := strings.Cut(key, "#")
			s.addresses[strings.TrimSuffix(whole, "/")] = true
		}
	}
}

// allows 判断这个网址能不能打开：给过一模一样的（# 后面的也算），或者主人写过。
func (s *seenAddresses) allows(raw string) bool {
	key, _, ok := addressKey(raw)
	if !ok {
		return false
	}
	if s.addresses[key] {
		return true
	}
	_, bare, _ := strings.Cut(key, "://")
	return s.owner[bare]
}

// addOwnerWords 记下主人写的、没带协议的网址（看看 docs.example.org/guide）：一段连着的英文、中间有点的都记，不是网址的记了也没用。
func (s *seenAddresses) addOwnerWords(text string) {
	for word := range strings.FieldsFuncSeq(text, func(r rune) bool { return r > '~' || r <= ' ' }) {
		if key, _, ok := addressKey("https://" + strings.TrimRight(word, ".,;:!?)")); ok && strings.Contains(word, ".") {
			s.owner[strings.TrimPrefix(key, "https://")] = true
		}
	}
}

// allowsHost 判断一段只有主机名的话能不能交给外部服务：主人写过，给过的网址就在这个网站（或者它下面的网站）上。
func (s *seenAddresses) allowsHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	under := func(address string) bool {
		_, known, ok := addressKey(address)
		return ok && (known == host || strings.HasSuffix(known, "."+host))
	}
	for address := range s.addresses {
		if under(address) {
			return true
		}
	}
	for address := range s.owner {
		if under("https://" + address) {
			return true
		}
	}
	return false
}

// openable 是这个网址能打开时真正去打开的写法：给过的照原样；只是多了 # 后面一截的，去掉那一截（页面里的脚本读得到它）。
func (s *seenAddresses) openable(raw string) (address string, ok bool) {
	raw = strings.TrimSpace(raw)
	if s.allows(raw) {
		return raw, true
	}
	address, _, _ = strings.Cut(raw, "#")
	return address, s.allows(address)
}

// noteWritten 记下模型写进参数里的话。
func (s *seenAddresses) noteWritten(arguments map[string]any) {
	for _, text := range stringsIn(arguments) {
		if whole, ok := wholeAddress(text, false); ok && slices.ContainsFunc(whole, s.allows) {
			continue
		}
		text = strings.ToLower(writtenAddress.ReplaceAllStringFunc(text, func(written string) string {
			if candidates, ok := addressOf(written); ok && slices.ContainsFunc(withTrimmed(candidates), s.allows) {
				return " "
			}
			return written
		}))
		s.written = append(s.written, text)
		if decoded, err := url.PathUnescape(text); err == nil && decoded != text { // 写成 %2F 的，服务写回来时可能是还原过的
			s.written = append(s.written, decoded)
		}
	}
}

// wroteAddressOf 判断模型之前有没有自己写过这个网站的网址（只提到网站的名字不算）：写过的，结果里再出现这个网站的网址，
// 分不清是服务给的还是把模型写的（换了参数顺序、截短了）写回来。
func (s *seenAddresses) wroteAddressOf(address string) bool {
	_, host, ok := addressKey(address)
	return !ok || slices.ContainsFunc(s.written, func(text string) bool {
		for rest := text; ; {
			before, after, found := strings.Cut(rest, host)
			if !found {
				return false
			}
			if !mentionsOnly(before, after) {
				return true
			}
			rest = after
		}
	})
}

// mentionsOnly 判断一段话里提到网站的地方是不是只有名字（例如搜 site:docs.example.org）：前后是空白、标点或者别的文字，不是网址的
// 一部分。
func mentionsOnly(before, after string) bool {
	const around = " \t\r\n\"'`()[]<>,;:"
	if strings.HasSuffix(before, "http:") || strings.HasSuffix(before, "https:") || strings.HasPrefix(after, ":") {
		return false
	}
	after = strings.TrimPrefix(after, ".")
	return (before == "" || strings.ContainsRune(around, rune(before[len(before)-1])) || before[len(before)-1] >= 0x80) &&
		(after == "" || strings.ContainsRune(around, rune(after[0])) || after[0] >= 0x80)
}

// addressKey 是网址拿来对照的写法：协议、主机名不分大小写，去掉末尾的 /（带 # 的留着）；host 是主机名。不是 http / https 的网址时
// ok 为 false。
func addressKey(raw string) (key, host string, ok bool) {
	address, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || address.Hostname() == "" {
		return "", "", false
	}
	address.Scheme, address.Host = strings.ToLower(address.Scheme), strings.ToLower(address.Host)
	if address.Scheme != "http" && address.Scheme != "https" {
		return "", "", false
	}
	return strings.TrimSuffix(address.String(), "/"), address.Hostname(), true
}

// trailingMarks 是一段话里写在网址后面、多半不属于网址的标点。
const trailingMarks = ".,;:!?'*_)]}"

// addressesIn 找出一段文字里写着的网址。网址后面紧跟着括号、撇号时分不清到哪为止：几种都给（多出来的只会更短）。
func addressesIn(text string) []string {
	var addresses []string
	for _, found := range addressPattern.FindAllString(text, -1) {
		addresses = append(addresses, found, strings.TrimRight(found, trailingMarks))
		for i, r := range found {
			if strings.ContainsRune(`'()[]{}|\`, r) {
				addresses = append(addresses, found[:i], strings.TrimRight(found[:i], trailingMarks))
			}
		}
	}
	return addresses
}

// textsIn 是工具结果里的各段文字：JSON 的取每个字符串（网址里的 & 在 JSON 里是转义过的）；被截断、不是 JSON 的照原样。
func textsIn(result string) []string {
	var parsed any
	if json.Unmarshal([]byte(result), &parsed) != nil {
		return []string{strings.ReplaceAll(result, `\u0026`, "&")}
	}
	return stringsIn(parsed)
}

// stringsIn 是一个 JSON 值里的全部字符串（对象的键也算）。
func stringsIn(value any) []string {
	switch value := value.(type) {
	case string:
		return []string{value}
	case []any:
		var texts []string
		for _, item := range value {
			texts = append(texts, stringsIn(item)...)
		}
		return texts
	case map[string]any:
		var texts []string
		for key, item := range value {
			texts = append(append(texts, key), stringsIn(item)...)
		}
		return texts
	}
	return nil
}
