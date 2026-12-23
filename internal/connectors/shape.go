package connectors

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/toolschema"
)

// 别人的服务报的工具换成模型接口认的样子：名字、参数名、参数定义的写法、个数和长短。换不了的不提供，写明为什么（ToolIssue）；换过、截短的
// 也写明（ToolChange）。库里存的是服务报的原样，每次读出来按这里的规则算，规则改了不用重新接入。

// 上限都在这里。模型接口的文档（platform.claude.com，2026-12-23 查）：工具名 ^[a-zA-Z0-9_-]{1,128}$；工具超过 30–50 个时选得不准
// （tool-search-tool）；说明、参数定义没写上限，按花费定：它们每一轮都带给模型。常用服务是 haro 自己挑的，不受后面几个限制。
const (
	// maxToolName 是交给模型的工具名最长多少（OpenAI 兼容的接口是 64，各家里最小的）
	maxToolName = 64
	// maxServiceToolName 是服务那边的工具名最长多少（MCP 规范 2025-11-25：1–128；契约 ConnectorToolChange.name 也是）
	maxServiceToolName = 128
	// maxListedTools 是一个服务最多列出多少个工具（契约里一次最多改 200 个开关）
	maxListedTools = 200
	// maxListedBytes 是一个服务列出来的工具，参数定义一共最多多大：平常的服务几十到两百 KB，能给模型的一共才 maxOfferedBytes。
	// 每次打开连接器页、清掉缓存以后的下一句话都要把它们解析一遍（写到上限的约半秒）
	maxListedBytes = 512 << 10
	// maxOfferedTools、maxOfferedBytes 是一个人自己填地址接的服务，一共最多给模型多少个工具、定义一共多大（约 2 万 token）
	maxOfferedTools = 40
	maxOfferedBytes = 64 << 10
	// defaultOnTools 是自己填地址的服务接好时，默认最多开几个（只读的里面排在前面的）：留出地方给别的服务
	defaultOnTools = 20
	// maxDescriptionRunes 是一个工具的说明最长多少字，长的只取开头；maxParameterBytes 是参数定义最大多少，再大的不提供（截短了就错了）
	maxDescriptionRunes = 2000
	maxParameterBytes   = 16 << 10
)

// ToolIssue 是这个工具为什么没给 haro 用（空 = 没问题；和文案 connector.tool_issue.* 对应）。
type ToolIssue string

const (
	IssueName        ToolIssue = "name"                 // 名字是空的、太长，或者和别的工具撞了
	IssueParameters  ToolIssue = "parameters"           // 参数定义的写法 haro 或者模型不认
	IssueTooLarge    ToolIssue = "parameters_too_large" // 参数定义太大
	IssueTooMany     ToolIssue = "too_many"             // 开着的工具太多，超出的
	IssueNotAccepted ToolIssue = "not_accepted"         // 模型服务不收带着这些工具的请求
)

// ToolIssues 是全部原因（文案要齐）。
var ToolIssues = []ToolIssue{IssueName, IssueParameters, IssueTooLarge, IssueTooMany, IssueNotAccepted}

// ToolChange 是给模型之前改了什么（和文案 connector.tool_change.* 对应）。
type ToolChange string

const (
	ChangeDescriptionCut ToolChange = "description_cut" // 说明太长，只取了开头
	ChangeParameters     ToolChange = "parameters"      // 参数定义换了写法
)

// ToolChanges 是全部改法（文案要齐）。
var ToolChanges = []ToolChange{ChangeDescriptionCut, ChangeParameters}

// modelTool 是一个工具交给模型的样子。
type modelTool struct {
	name        string
	description string // 服务自己写的说明
	parameters  json.RawMessage
	renamed     map[string]string      // 换过名字的参数：模型那边的 → 服务的
	schema      *toolschema.Parameters // 服务原来的定义：问主人之前、执行前按它校验
}

// toolLimits 是一个人还能给模型几个工具、多少字节（只算自己填地址的服务的）。
type toolLimits struct{ tools, bytes int }

// shapeConnectors 给这个人每个连接器的每个工具算好交给模型的样子、用不了的原因。notAccepted：模型服务不收他自己填地址的服务的工具。
func (s *Service) shapeConnectors(connectors []Connector, notAccepted bool) {
	left := toolLimits{tools: maxOfferedTools, bytes: maxOfferedBytes}
	taken := maps.Clone(s.reserved)
	for i := range connectors {
		_, listed := PresetOf(connectors[i].Preset)
		// 名字不用换的先占：换过的名字撞上时让开的是换过的那个
		for _, plain := range []bool{true, false} {
			for j := range connectors[i].Tools {
				tool := &connectors[i].Tools[j]
				if (modelToolName(connectors[i].prefix, tool.Name, s.reserved) == connectors[i].prefix+"_"+tool.Name) == plain {
					tool.shape(connectors[i].prefix, s.reserved, taken, listed)
				}
			}
		}
		for j := range connectors[i].Tools {
			tool := &connectors[i].Tools[j]
			if listed || !tool.Enabled || tool.Issue != "" || !offeredStatus(connectors[i].Status) {
				continue
			}
			size := len(tool.model.name) + len(tool.model.description) + len(tool.model.parameters)
			switch {
			case notAccepted:
				tool.Issue = IssueNotAccepted
			case left.tools == 0 || left.bytes < size:
				tool.Issue = IssueTooMany
			default:
				left.tools, left.bytes = left.tools-1, left.bytes-size
			}
		}
	}
}

// shape 算出这个工具交给模型的样子；用不了的写明原因。listed：常用服务的（不限长短）。
func (t *Tool) shape(prefix string, reserved, taken map[string]bool, listed bool) {
	t.Issue, t.Changes, t.model = "", nil, modelTool{description: strings.TrimSpace(t.Description)}
	name := modelToolName(prefix, t.Name, reserved)
	if t.Name == "" || utf8.RuneCountInString(t.Name) > maxServiceToolName || taken[name] {
		t.Issue = IssueName
		return
	}
	if len(t.Parameters) == 0 || !listed && len(t.Parameters) > maxParameterBytes { // 空的 = 太大、没有存（见 listTools）
		t.Issue = IssueTooLarge
		return
	}
	schema, err := toolschema.ParseParameters(t.Parameters) // 展开以后太大的、自己套着自己的在这里就挡住，下面不展开
	if err != nil {
		t.Issue = IssueParameters
		return
	}
	parameters, renamed, note, err := modelParameters(t.Parameters)
	if err != nil {
		t.Issue = IssueParameters
		return
	}
	if !listed && len(parameters) > maxParameterBytes {
		t.Issue = IssueTooLarge
		return
	}
	if !bytes.Equal(parameters, t.Parameters) {
		t.Changes = append(t.Changes, ChangeParameters)
	}
	if !listed && utf8.RuneCountInString(t.model.description) > maxDescriptionRunes {
		t.model.description = string([]rune(t.model.description)[:maxDescriptionRunes]) + "……（说明太长，后面的没有给）"
		t.Changes = append(t.Changes, ChangeDescriptionCut)
	}
	if note != "" {
		t.model.description = strings.TrimSpace(t.model.description + "\n" + note)
	}
	taken[name] = true
	t.model.name, t.model.parameters, t.model.renamed, t.model.schema = name, parameters, renamed, schema
}

// toolNamePattern 是各家模型都认的工具名写法。
var toolNamePattern = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9_-]{1,%d}$`, maxToolName))

var notInToolName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// modelToolName 是交给模型的工具名：前缀_服务的工具名。模型不认的写法（带点、带斜杠、太长……）、和自带工具撞名的，换成认的字，后面接上
// 原名的摘要：同一个工具每次算出来都一样，以前存着的确认、记录都还对得上；写法相近的几个（a.b、a/b）也不会撞。
func modelToolName(prefix, tool string, reserved map[string]bool) string {
	name := prefix + "_" + tool
	if toolNamePattern.MatchString(name) && !reserved[name] {
		return name
	}
	suffix := "_" + shortDigest(tool)
	readable := prefix + "_" + strings.Trim(notInToolName.ReplaceAllString(tool, "_"), "_")
	return strings.TrimRight(readable[:min(len(readable), maxToolName-len(suffix))], "_") + suffix
}

// shortDigest 是一段文字的摘要（SHA-256 的前 8 位）。
func shortDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:4])
}

// --- 参数定义

// propertyNamePattern 是 Claude 的接口认的参数名（文档没写，是它报错时说的）。
var propertyNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

var notInPropertyName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// errNotAnObject 是参数定义说参数不是一个对象：没法调用。
var errNotAnObject = errors.New("参数不是一个对象")

// combinators 是最外层不能有的写法（Claude 的接口回 400：input_schema does not support oneOf, allOf, or anyOf at the top level）；
// $ref 也展开：里面可能就是它们。
var combinators = []string{"anyOf", "oneOf", "allOf", "$ref"}

// modelParameters 把参数定义换成模型接口认的：最外层的 anyOf / oneOf / allOf / $ref 展开成一份参数清单（哪几种给法写进 note，接在说明后面），
// 不认的参数名换掉（renamed：模型那边的 → 服务的）。本来就认的原样返回。换过的只给模型看：执行前仍按服务原来的定义校验。
func modelParameters(raw json.RawMessage) (parameters json.RawMessage, renamed map[string]string, note string, err error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var schema map[string]any
	if err := decoder.Decode(&schema); err != nil {
		return nil, nil, "", errNotAnObject // true / false 这类
	}
	if kind, given := schema["type"]; given && kind != "object" {
		if kinds, _ := kind.([]any); !slices.Contains(kinds, any("object")) {
			return nil, nil, "", errNotAnObject
		}
	}
	flatten := slices.ContainsFunc(combinators, func(key string) bool { return schema[key] != nil })
	properties, _ := schema["properties"].(map[string]any)
	odd := func(name string) bool { return !propertyNamePattern.MatchString(name) }
	if !flatten && !slices.ContainsFunc(slices.Collect(maps.Keys(properties)), odd) {
		return raw, nil, "", nil
	}
	if flatten {
		merged := &mergedParameters{root: schema, properties: map[string]any{}, required: map[string]bool{}, added: map[addedDefinition]bool{}}
		merged.add(schema, true)
		properties, note = merged.properties, merged.note()
		schema = map[string]any{"type": "object", "$defs": schema["$defs"], "definitions": schema["definitions"], "description": schema["description"],
			"required": slices.Sorted(maps.Keys(merged.required))}
		maps.DeleteFunc(schema, func(_ string, value any) bool { return value == nil })
	}
	names := map[string]string{} // 服务的 → 模型那边的
	renamed = map[string]string{}
	kept := map[string]any{}
	for name, definition := range properties {
		if !odd(name) {
			kept[name] = definition
		}
	}
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		if !odd(name) {
			continue
		}
		readable := strings.Trim(notInPropertyName.ReplaceAllString(name, "_"), "_.-")
		alias := readable
		if _, used := kept[alias]; used || !propertyNamePattern.MatchString(alias) {
			alias = strings.TrimLeft(readable[:min(len(readable), 48)]+"_"+shortDigest(name), "_")
		}
		if _, used := kept[alias]; used {
			return nil, nil, "", fmt.Errorf("参数 %q 换不成认得的名字", name)
		}
		kept[alias], names[name], renamed[alias] = properties[name], alias, name
	}
	schema["properties"] = kept
	if required, ok := schema["required"].([]any); ok && len(renamed) > 0 {
		for i, name := range required {
			if text, _ := name.(string); names[text] != "" {
				required[i] = names[text]
			}
		}
	} else if required, ok := schema["required"].([]string); ok {
		for i, name := range required {
			required[i] = cmp.Or(names[name], name)
		}
	}
	for from, to := range names {
		note = strings.ReplaceAll(note, "`"+from+"`", "`"+to+"`")
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return nil, nil, "", err
	}
	if _, err := toolschema.ParseParameters(encoded); err != nil { // 例如里面用 $ref 指着换了名字的参数
		return nil, nil, "", err
	}
	return encoded, renamed, note, nil
}

// mergedParameters 收最外层各种给法里的参数。
type mergedParameters struct {
	root       map[string]any
	properties map[string]any
	required   map[string]bool // 不管哪种给法都要给的
	choices    []string        // 每种给法要给哪几个
	added      map[addedDefinition]bool
}

// addedDefinition 是收过的一份定义；同一份从几处指过来，收一次就够。
type addedDefinition struct {
	schema uintptr
	always bool
}

// add 收一份定义里的参数；always：这份一定要满足（不是几种给法里的一种）。
func (m *mergedParameters) add(schema map[string]any, always bool) {
	this := addedDefinition{reflect.ValueOf(schema).Pointer(), always}
	if m.added[this] {
		return
	}
	m.added[this] = true
	properties, _ := schema["properties"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		m.property(name, properties[name])
	}
	if always {
		for _, name := range requiredNames(schema) {
			m.required[name] = true
		}
	}
	if target := m.referenced(schema["$ref"]); target != nil {
		m.add(target, always)
	}
	for _, branch := range branches(schema, "allOf") {
		m.add(branch, always)
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		for _, branch := range branches(schema, key) {
			if target := m.referenced(branch["$ref"]); target != nil {
				branch = target
			}
			m.add(branch, false)
			if names := requiredNames(branch); len(names) > 0 {
				if choice := "`" + strings.Join(names, "`、`") + "`"; !slices.Contains(m.choices, choice) {
					m.choices = append(m.choices, choice)
				}
			}
		}
	}
}

// property 收一个参数；几种给法里定义不一样的，哪种都行。
func (m *mergedParameters) property(name string, definition any) {
	existing, found := m.properties[name]
	switch {
	case !found:
		m.properties[name] = definition
	case reflect.DeepEqual(existing, definition):
	default:
		if either, ok := existing.(anyOfDefinitions); ok {
			if !slices.ContainsFunc(either.AnyOf, func(one any) bool { return reflect.DeepEqual(one, definition) }) {
				m.properties[name] = anyOfDefinitions{AnyOf: append(either.AnyOf, definition)}
			}
			return
		}
		m.properties[name] = anyOfDefinitions{AnyOf: []any{existing, definition}}
	}
}

type anyOfDefinitions struct {
	AnyOf []any `json:"anyOf"`
}

// note 是写给模型的：有几种给法、每种要给哪几个。
func (m *mergedParameters) note() string {
	if len(m.choices) < 2 {
		return ""
	}
	return "（参数有几种给法，选一种，那一种要给全：" + strings.Join(m.choices, "；或者 ") + "。）"
}

// referenced 是 $ref 指着的那份定义（只认同一份里的 #/$defs/…、#/definitions/…）。
func (m *mergedParameters) referenced(ref any) map[string]any {
	text, _ := ref.(string)
	for _, group := range []string{"$defs", "definitions"} {
		if name, ok := strings.CutPrefix(text, "#/"+group+"/"); ok {
			definitions, _ := m.root[group].(map[string]any)
			target, _ := definitions[name].(map[string]any)
			return target
		}
	}
	return nil
}

func branches(schema map[string]any, key string) []map[string]any {
	list, _ := schema[key].([]any)
	var found []map[string]any
	for _, item := range list {
		if branch, ok := item.(map[string]any); ok {
			found = append(found, branch)
		}
	}
	return found
}

func requiredNames(schema map[string]any) []string {
	list, _ := schema["required"].([]any)
	var names []string
	for _, item := range list {
		if name, ok := item.(string); ok {
			names = append(names, name)
		}
	}
	return names
}

// checkArguments 按服务原来的定义核对模型给的参数（给模型的那份换过写法，可能松一些）。
func (m modelTool) checkArguments(arguments map[string]any) error {
	return m.schema.CheckArguments(m.serviceArguments(arguments))
}

// serviceArguments 把模型给的参数换回服务的名字。
func (m modelTool) serviceArguments(arguments map[string]any) map[string]any {
	if len(m.renamed) == 0 {
		return arguments
	}
	restored := make(map[string]any, len(arguments))
	for name, value := range arguments {
		restored[cmp.Or(m.renamed[name], name)] = value
	}
	return restored
}
