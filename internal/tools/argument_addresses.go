package tools

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// 外部服务的只读工具不问主人就执行，里面可能有「按网址抓内容」的：参数里的网址要是给过的（见 web_addresses.go）。参数是交给别人的
// 程序去打开的，它们认的写法比 https://… 多：协议大小写都行、不写协议、// 开头、斜杠写反或者少写、中间夹着换行。

var (
	// webScheme 是 http / https 开头的（后面几个斜杠、写没写反都有客户端认）
	webScheme = regexp.MustCompile(`(?i)^https?:[/\\]*`)
	// otherScheme 是别的协议开头的，例如 ftp://、docs://（协议里不该有点：a.example:8080 是主机名带端口）
	otherScheme = regexp.MustCompile(`(?i)^[a-z][a-z0-9+-]*:[/\\]*`)
	// hostPattern 是公网上的主机名（分段、最后一段不是数字）或 IP 地址，前面可以带用户名、后面可以带端口
	hostPattern = `(?:[^\s/?#\\@"<>]+@)?(?:(?:[\p{L}\p{N}_-]+\.)+(?:\p{L}{2,}|xn--[a-z0-9-]+)\.?|\d+(?:\.\d+){3}|\[[0-9a-f:.]+\])(?::\d*)?`
	// startsWithHost 是主机名开头的；bareAddress 是没写协议、主机名后面跟着路径或参数的（整段就是一个网址）
	startsWithHost = regexp.MustCompile(`(?i)^` + hostPattern + `(?:[/?#\\]|$)`)
	bareAddress    = regexp.MustCompile(`(?i)^` + hostPattern + `[/?#\\]\S*$`)
	// writtenAddress 找一段话里夹着的网址：写明 http(s) 的，和 // 开头的
	writtenAddress = regexp.MustCompile("(?i)(?:https?:[/\\\\]*|[/\\\\]{2,})[^\\s\"<>`、，。；：！？）】」』]+")
)

// 只有主机名的一段（a.b.example、a.example:8080）也可能被拿去打开，主人的信息能写在子域名里：至少三段、或者带端口的才看 ——
// 两段的（notes.md、report.txt、example.com）写不进别的东西，多半是文件名、网站的名字。带 @ 的是邮箱，不看。
var (
	hostToken = regexp.MustCompile(`(?i)(?:[\p{L}\p{N}_-]+\.)+(?:\p{L}[\p{L}\p{N}-]*[\p{L}\p{N}])(?::\d+)?`)
	bareHost  = regexp.MustCompile(`(?i)^(?:(?:[\p{L}\p{N}_-]+\.){2,}(?:\p{L}{2,}|xn--[a-z0-9-]+)\.?(?::\d*)?|(?:[\p{L}\p{N}_-]+\.)+(?:\p{L}{2,}|xn--[a-z0-9-]+)\.?:\d+)$`)
)

// GivenAddresses 核对交给一个外部服务的参数里的网址：搜索结果给过的、主人写过的、这个服务自己给过的才算给过。
type GivenAddresses struct {
	ctx     context.Context
	service ServiceAnswers
	seen    *seenAddresses // nil = 还没翻过对话
}

// AddressesFrom 按 ctx 里的这条对话核对；service 说明哪些是这个服务自己给的（它搜出来的网址，接着拿去读是平常的用法）。
func AddressesFrom(ctx context.Context, service ServiceAnswers) *GivenAddresses {
	return &GivenAddresses{ctx: ctx, service: service}
}

// known 是这条对话里给过的（参数里没有网址的不用翻一遍对话，大多数都没有）。
func (g *GivenAddresses) known() *seenAddresses {
	if g.seen == nil {
		g.seen = seenIn(g.ctx, &g.service)
	}
	return g.seen
}

// allowsBareHost 判断只有主机名的一段能不能交出去：网站给过的、这个服务的结果里原样写着的（文件名、编号常常长这样）。
func (g *GivenAddresses) allowsBareHost(text string) bool {
	host, _, withPort := strings.Cut(text, ":")
	if g.known().names[strings.TrimSuffix(strings.ToLower(text), ".")] && !g.service.WroteBefore(strings.ToLower(host)) {
		return true
	}
	if withPort {
		return slices.ContainsFunc(withScheme(text), g.known().allows)
	}
	return g.known().allowsHost(text)
}

// Unseen 找参数里没给过的网址，返回找到的第一个（照模型写的原样）。schema 是这个工具的参数定义：标了 format: uri 的字段整个当网址看；
// 别的字段，整段就是一个网址的、整段只有主机名的、话里夹着网址的都看。
func (g *GivenAddresses) Unseen(arguments map[string]any, schema *jsonschema.Resolved) (address string, found bool) {
	allowed := func(candidates []string) bool { return slices.ContainsFunc(candidates, g.known().allows) }
	definition := argumentSchema{}
	if schema != nil {
		definition = argumentSchema{root: schema.Schema(), schemas: []*jsonschema.Schema{schema.Schema()}}
	}
	definition.walk(arguments, func(value string, isAddress bool) bool {
		if whole, ok := wholeAddress(value, isAddress); ok {
			if !allowed(whole) {
				address, found = value, true
			}
			return !found
		}
		if text := strings.TrimSpace(value); bareHost.MatchString(text) && !g.allowsBareHost(text) {
			address, found = value, true
			return false
		}
		for _, written := range writtenAddress.FindAllString(value, -1) {
			if candidates, ok := addressOf(written); ok && !allowed(withTrimmed(candidates)) {
				address, found = written, true
				return false
			}
		}
		return true
	})
	return address, found
}

// Written 是参数里模型自己写的网站（没给过的；只在话里提到名字的不算，例如搜 site:docs.example.org）：发给服务以前记下来，
// 服务以后再写回来时不当成它给的（ServiceAnswers.WroteBefore）。
func (g *GivenAddresses) Written(arguments map[string]any) []string {
	if !slices.ContainsFunc(stringsIn(arguments), hostToken.MatchString) {
		return nil
	}
	wrote := &seenAddresses{addresses: g.known().addresses, owner: g.known().owner}
	wrote.noteWritten(arguments)
	hosts := map[string]bool{}
	for _, text := range wrote.written {
		for _, at := range hostToken.FindAllStringIndex(text, -1) {
			host, _, _ := strings.Cut(text[at[0]:at[1]], ":")
			whole := strings.TrimSpace(text) == text[at[0]:at[1]] && bareHost.MatchString(strings.TrimSpace(text)) && !g.allowsBareHost(strings.TrimSpace(text))
			if whole || !mentionsOnly(text[:at[0]], text[at[1]:]) {
				hosts[host] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(hosts))
}

// wholeAddress 判断一个参数的值整个就是一个网址，返回打开它的程序会去打开的写法（没写协议的，http、https 各一种）。
// isAddress：参数定义说了这是网址，怎么写都当网址看；没说的，网址开头的、主机名后面跟着路径或参数的算（后面跟着别的字也算在网址里：
// 很多客户端会把空格转义了照样打开）。
func wholeAddress(value string, isAddress bool) (addresses []string, ok bool) {
	text := strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(strings.TrimSpace(value)) // 浏览器一类的客户端会去掉中间的换行
	if text == "" {
		return nil, false
	}
	if addresses, ok := addressOf(text); ok {
		return addresses, true
	}
	if !isAddress {
		return withScheme(text), bareAddress.MatchString(text)
	}
	if scheme := otherScheme.FindString(text); scheme != "" { // 别的协议：指着公网主机的才算（ftp://a.example/…），服务自己的编号不算（docs://12）
		return []string{text}, startsWithHost.MatchString(text[len(scheme):])
	}
	return withScheme(text), true
}

// addressOf 把写明 http(s) 的、// 开头的写法整理成 协议://主机名…；不是这两种的 ok 为 false。
func addressOf(text string) (addresses []string, ok bool) {
	if prefix := webScheme.FindString(text); prefix != "" {
		rest := text[len(prefix):]
		slashes := len(prefix) - strings.IndexByte(prefix, ':') - 1
		if slashes < 2 && !startsWithHost.MatchString(rest) { // 「http:200」这类不是网址
			return nil, false
		}
		return []string{strings.ToLower(prefix[:strings.IndexByte(prefix, ':')]) + "://" + forwardSlashes(rest)}, true
	}
	if rest := strings.TrimLeft(text, `/\`); len(text)-len(rest) >= 2 && startsWithHost.MatchString(rest) {
		return withScheme(rest), true
	}
	return nil, false
}

// withScheme 给没写协议的网址补上协议。
func withScheme(text string) []string {
	text = forwardSlashes(text)
	return []string{"https://" + text, "http://" + text}
}

// forwardSlashes 把路径里写反的斜杠改正（参数、# 后面的不动）。
func forwardSlashes(text string) string {
	end := strings.IndexAny(text, "?#")
	if end < 0 {
		end = len(text)
	}
	return strings.ReplaceAll(text[:end], `\`, "/") + text[end:]
}

// withTrimmed 加上去掉末尾标点的写法（话里夹着的网址，后面常常跟着标点）。
func withTrimmed(addresses []string) []string {
	all := slices.Clone(addresses)
	for _, address := range addresses {
		all = append(all, strings.TrimRight(address, trailingMarks))
	}
	return all
}

// argumentSchema 是一个参数对应的定义（anyOf 这类可能有好几份）；root 是整份定义（$ref 从它里面找）。
type argumentSchema struct {
	root    *jsonschema.Schema
	schemas []*jsonschema.Schema
}

// walk 把参数里的每个字符串（对象的键也算）交给 visit，连同定义里说没说它是网址；visit 返回 false 就停下。
func (a argumentSchema) walk(value any, visit func(text string, isAddress bool) bool) bool {
	expanded := a.expanded()
	switch value := value.(type) {
	case string:
		return visit(value, slices.ContainsFunc(expanded, func(schema *jsonschema.Schema) bool {
			return schema.Format == "uri" || schema.Format == "iri" || schema.Format == "url"
		}))
	case []any:
		for i, item := range value {
			var items []*jsonschema.Schema
			for _, schema := range expanded {
				if fixed := slices.Concat(schema.PrefixItems, schema.ItemsArray); i < len(fixed) {
					items = append(items, fixed[i])
				} else {
					items = append(items, schema.Items, schema.AdditionalItems)
				}
			}
			if !(argumentSchema{root: a.root, schemas: items}).walk(item, visit) {
				return false
			}
		}
	case map[string]any:
		for key, item := range value {
			if !visit(key, false) {
				return false
			}
			var properties []*jsonschema.Schema
			for _, schema := range expanded {
				if property := schema.Properties[key]; property != nil {
					properties = append(properties, property)
				} else {
					properties = append(properties, schema.AdditionalProperties)
				}
				for _, property := range schema.PatternProperties { // 不看键配不配得上：多当成网址看，只会多拦
					properties = append(properties, property)
				}
			}
			if !(argumentSchema{root: a.root, schemas: properties}).walk(item, visit) {
				return false
			}
		}
	}
	return true
}

// expanded 把 $ref、allOf、anyOf、oneOf、then、else 展开成一份份定义（同一份只算一次）。
func (a argumentSchema) expanded() []*jsonschema.Schema {
	var all []*jsonschema.Schema
	pending := slices.Clone(a.schemas)
	for len(pending) > 0 {
		schema := pending[0]
		pending = pending[1:]
		if schema == nil || slices.Contains(all, schema) {
			continue
		}
		all = append(all, schema)
		pending = append(slices.Concat(pending, schema.AllOf, schema.AnyOf, schema.OneOf), schema.Then, schema.Else, a.referenced(schema.Ref))
	}
	return all
}

// referenced 是 $ref 指着的那份定义（只认同一份文件里的）。
func (a argumentSchema) referenced(ref string) *jsonschema.Schema {
	if a.root == nil || ref == "" {
		return nil
	}
	if ref == "#" {
		return a.root
	}
	if name, ok := strings.CutPrefix(ref, "#/$defs/"); ok {
		return a.root.Defs[name]
	}
	if name, ok := strings.CutPrefix(ref, "#/definitions/"); ok {
		return a.root.Definitions[name]
	}
	return nil
}
