package toolschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// 代价怎么算：校验器对一个值，把一份定义连同同一个值上一起套用的（$ref、allOf、anyOf……）各走一遍；对象的属性、数组的各项是另外的值，
// 各按自己的定义再走。同一份定义被指几次就走几次，所以「一份定义 × 一个值」算一次、记下来，用到几次加几次。没过的每一层都把里层的说明
// 再抄一遍，抄的也算。

const (
	textPerStep     = 256 // 一步里每比对、每写进说明这么多字节的文字，另算一步
	matchingPerStep = 64  // 正则的指令数 × 文字的字节数，每这么多算一步（最坏约 10 纳秒一次）；和别的分开数，见 maxMatchingCost
	entrySize       = 16  // 属性、必填、枚举……每多一个，按多这么多字节的文字算（要查一次表）
)

// definitions 是一份参数定义里的每一处。
type definitions struct {
	nodes    []*jsonschema.Schema
	own      map[*jsonschema.Schema]ownCost
	byPath   map[string]*jsonschema.Schema             // 从头数的位置（JSON Pointer）→ 那一处
	embedded map[*jsonschema.Schema]bool               // 外面套着带 $id 的一份：里面的 $ref 从那一份数起，不从头数
	targets  map[*jsonschema.Schema]*jsonschema.Schema // 写着 $ref 的那一处 → 它指着的那一处
	patterns int
}

// ownCost 是一处定义自己的（不算里面的、指着的）：要比对、要写进说明的文字多少字节，正则多少条指令。
type ownCost struct{ text, patterns int }

// measure 记下 root 里的每一处、每个 $ref 指着哪一处，核对校验一个值的代价。自己套着自己的、太贵的、$ref 认不出的报错。
func measure(root *jsonschema.Schema) (*definitions, error) {
	all := &definitions{own: map[*jsonschema.Schema]ownCost{}, byPath: map[string]*jsonschema.Schema{},
		embedded: map[*jsonschema.Schema]bool{}, targets: map[*jsonschema.Schema]*jsonschema.Schema{}}
	if err := all.collect(root, "", false); err != nil {
		return nil, err
	}
	for _, node := range all.nodes {
		if node.DynamicRef != "" {
			return nil, errors.New("参数定义里有 $dynamicRef：不认")
		}
		if node.Ref == "" {
			continue
		}
		if all.targets[node] = all.referenced(node); all.targets[node] == nil {
			return nil, fmt.Errorf("参数定义里的 $ref %.100q 不认：只认同一份里的位置", node.Ref)
		}
	}
	blank := &instance{size: entrySize}
	counter := newCounter(all, maxValueCost)
	for _, node := range all.nodes {
		counter.cost(node, blank)
		if counter.endless {
			return nil, fmt.Errorf("参数定义自己套着自己：%w", ErrTooCostly)
		}
		if counter.exceeded {
			return nil, fmt.Errorf("参数定义展开以后超过 %d 步：%w", maxValueCost, ErrTooCostly)
		}
	}
	return all, nil
}

// collect 记下 node 和它里面的每一处；path 是它的位置。
func (d *definitions) collect(node *jsonschema.Schema, path string, embedded bool) error {
	size := 0
	for _, pattern := range patternsOf(node) {
		parsed, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			return fmt.Errorf("参数定义里的正则 %.100q 不认", pattern)
		}
		size += compiledSize(parsed)
	}
	if d.patterns += size; d.patterns > maxPatternSize {
		return fmt.Errorf("参数定义里的正则太大：%w", ErrTooCostly)
	}
	d.nodes = append(d.nodes, node)
	d.own[node] = ownCost{text: len(path) + ownText(node), patterns: size}
	d.byPath[path] = node
	d.embedded[node] = embedded || path != "" && node.ID != ""
	for _, inner := range subschemas(node) {
		if inner.schema == nil { // 解析时会报错
			continue
		}
		if err := d.collect(inner.schema, path+inner.path, d.embedded[node]); err != nil {
			return err
		}
	}
	return nil
}

// referenced 是 node 的 $ref 指着的那一处；认不出时为 nil。
func (d *definitions) referenced(node *jsonschema.Schema) *jsonschema.Schema {
	ref, err := url.Parse(node.Ref)
	if err != nil || d.embedded[node] || !strings.HasPrefix(node.Ref, "#") || ref.Fragment != "" && ref.Fragment[0] != '/' {
		return nil
	}
	return d.byPath[ref.Fragment]
}

// subschema 是一份定义里面的一份，path 是它在外面那份里的位置。
type subschema struct {
	path   string
	schema *jsonschema.Schema
}

var pointerEscapes = strings.NewReplacer("~", "~0", "/", "~1")

// subschemas 是写在 node 里面的每一份定义。
func subschemas(node *jsonschema.Schema) []subschema {
	var found []subschema
	for _, group := range []struct {
		key  string
		byID map[string]*jsonschema.Schema
	}{{"$defs", node.Defs}, {"definitions", node.Definitions}, {"dependencies", node.DependencySchemas}, {"properties", node.Properties},
		{"patternProperties", node.PatternProperties}, {"dependentSchemas", node.DependentSchemas}} {
		for name, schema := range group.byID {
			found = append(found, subschema{"/" + group.key + "/" + pointerEscapes.Replace(name), schema})
		}
	}
	for _, group := range []struct {
		key  string
		list []*jsonschema.Schema
	}{{"prefixItems", node.PrefixItems}, {"items", node.ItemsArray}, {"allOf", node.AllOf}, {"anyOf", node.AnyOf}, {"oneOf", node.OneOf}} {
		for i, schema := range group.list {
			found = append(found, subschema{"/" + group.key + "/" + strconv.Itoa(i), schema})
		}
	}
	for _, one := range []subschema{{"/items", node.Items}, {"/additionalItems", node.AdditionalItems}, {"/contains", node.Contains},
		{"/unevaluatedItems", node.UnevaluatedItems}, {"/additionalProperties", node.AdditionalProperties}, {"/propertyNames", node.PropertyNames},
		{"/unevaluatedProperties", node.UnevaluatedProperties}, {"/not", node.Not}, {"/if", node.If}, {"/then", node.Then}, {"/else", node.Else},
		{"/contentSchema", node.ContentSchema}} {
		if one.schema != nil {
			found = append(found, one)
		}
	}
	return found
}

// ownText 是校验 node 自己这一步要比对、没过时要写进说明的文字大约多少字节。
func ownText(node *jsonschema.Schema) int {
	size := len(node.ID) + len(node.Pattern) + entrySize*(len(node.Properties)+len(node.PatternProperties)+len(node.DependentSchemas)+len(node.DependencySchemas))
	for _, names := range append([][]string{node.Types, node.Required}, listsOf(node.DependentRequired, node.DependencyStrings)...) {
		for _, name := range names {
			size += entrySize + len(name)
		}
	}
	for _, choice := range slices.Concat(node.AnyOf, node.OneOf, []*jsonschema.Schema{node.Not}) { // 说明里写着每一种的名字
		if choice != nil {
			size += 2*entrySize + len(choice.ID) + len(choice.Anchor) + len(choice.DynamicAnchor)
		}
	}
	if len(node.Enum) > 0 || node.Const != nil {
		values, _ := json.Marshal([]any{node.Enum, node.Const})
		size += entrySize*len(node.Enum) + len(values)
	}
	return size
}

func listsOf(groups ...map[string][]string) [][]string {
	var lists [][]string
	for _, group := range groups {
		for name, names := range group {
			lists = append(lists, names, []string{name})
		}
	}
	return lists
}

func patternsOf(node *jsonschema.Schema) []string {
	var patterns []string
	if node.Pattern != "" {
		patterns = append(patterns, node.Pattern)
	}
	for pattern := range node.PatternProperties {
		patterns = append(patterns, pattern)
	}
	return patterns
}

// compiledSize 是一个正则编译出来大约多少条指令：{1,1000} 这样的重复会一遍遍展开。
func compiledSize(expression *syntax.Regexp) int {
	size := 1 + len(expression.Rune)/10 // 一条指令约 40 字节；一类字（\pL）的范围有几千字节
	if expression.Op == syntax.OpLiteral {
		size = len(expression.Rune)
	}
	for _, inner := range expression.Sub {
		size += 1 + compiledSize(inner)
	}
	if expression.Op == syntax.OpRepeat {
		size *= max(expression.Max, expression.Min+1)
	}
	return size
}

// --- 一份定义 × 一个值

// instance 是一个要校验的值。
type instance struct {
	kind   string // object、array、string；别的（数字、true……）为空
	size   int    // 写成文字大约多少字节
	length int    // 文字有几个字节；不是文字的为 0（正则只看文字）
	fields []field
	items  []*instance
}

type field struct {
	name, value *instance
	text        string
}

func instanceOf(value any) *instance {
	made := &instance{size: entrySize}
	switch value := value.(type) {
	case string:
		made.kind, made.size, made.length = "string", entrySize+len(value), len(value)
	case map[string]any:
		made.kind = "object"
		for name, inner := range value {
			one := field{name: instanceOf(name), value: instanceOf(inner), text: name}
			made.size += one.name.size + one.value.size
			made.fields = append(made.fields, one)
		}
	case []any:
		made.kind = "array"
		for _, inner := range value {
			item := instanceOf(inner)
			made.size += item.size
			made.items = append(made.items, item)
		}
	}
	return made
}

// comparedWith 判断按 schema 校验时要不要把整个值拿来比、写进说明：类型对不上的，写了枚举、长短、正则、contains 的。
func (i *instance) comparedWith(schema *jsonschema.Schema) bool {
	switch {
	case i.kind == "", len(schema.Enum) > 0, schema.Const != nil:
		return true
	case i.kind == "string" && (schema.Pattern != "" || schema.MinLength != nil || schema.MaxLength != nil), i.kind == "array" && (schema.Contains != nil || schema.UniqueItems):
		return true
	}
	return schema.Type != "" && schema.Type != i.kind || len(schema.Types) > 0 && !slices.Contains(schema.Types, i.kind)
}

type check struct {
	schema *jsonschema.Schema
	value  *instance
}

// checkCost 是一次校验的代价：几步；没过时的说明最多多少字节（外面一层要再抄一遍）；对正则另算的几步（maxMatchingCost）。
type checkCost struct{ steps, message, matching int }

// counter 数校验要几步，数过 limit 就停（exceeded），对正则太费的另标（unmatchable）；同一个值上又碰到正在数的那一份 = 没有尽头（endless）。
type counter struct {
	*definitions
	limit             int
	counted           map[check]checkCost
	counting          map[check]bool
	exceeded, endless bool
	unmatchable       bool
}

func newCounter(all *definitions, limit int) *counter {
	return &counter{definitions: all, limit: limit, counted: map[check]checkCost{}, counting: map[check]bool{}}
}

func (c *counter) cost(schema *jsonschema.Schema, value *instance) checkCost {
	this := check{schema, value}
	if done, ok := c.counted[this]; ok || schema == nil || c.exceeded || c.endless || c.unmatchable {
		return done
	}
	if c.counting[this] {
		c.endless = true
		return checkCost{}
	}
	c.counting[this] = true
	own := c.own[schema]
	total := checkCost{message: own.text}
	if value.comparedWith(schema) {
		total.message += value.size
	}
	total.steps = 1 + total.message/textPerStep
	total.matching = own.patterns * value.length / matchingPerStep
	count := func(inner *jsonschema.Schema, value *instance) (message int) {
		cost := c.cost(inner, value)
		total.steps += cost.steps
		total.matching += cost.matching
		c.exceeded = c.exceeded || total.steps > c.limit
		c.unmatchable = c.unmatchable || total.matching > maxMatchingCost
		return cost.message
	}
	for _, choice := range schema.AnyOf { // 都没过时，每一种的说明都写
		total.message += count(choice, value)
	}
	longest := 0 // 别的只写第一个没过的
	add := func(inner *jsonschema.Schema, value *instance) { longest = max(longest, count(inner, value)) }
	for _, inner := range slices.Concat(schema.AllOf, schema.OneOf, []*jsonschema.Schema{c.targets[schema], schema.Not, schema.If, schema.Then, schema.Else}) {
		add(inner, value)
	}
	for _, group := range []map[string]*jsonschema.Schema{schema.DependentSchemas, schema.DependencySchemas} {
		for _, inner := range group {
			add(inner, value)
		}
	}
	for _, field := range value.fields {
		if declared, ok := schema.Properties[field.text]; ok {
			add(declared, field.value)
		} else {
			add(schema.AdditionalProperties, field.value)
		}
		total.matching += own.patterns * field.name.length / matchingPerStep
		for _, inner := range schema.PatternProperties { // 不看名字配不配得上：只会多算
			add(inner, field.value)
		}
		add(schema.UnevaluatedProperties, field.value)
		add(schema.PropertyNames, field.name)
	}
	for i, item := range value.items {
		for _, fixed := range [][]*jsonschema.Schema{schema.PrefixItems, schema.ItemsArray} {
			if i < len(fixed) {
				add(fixed[i], item)
			}
		}
		for _, inner := range []*jsonschema.Schema{schema.Items, schema.AdditionalItems, schema.Contains, schema.UnevaluatedItems} {
			add(inner, item)
		}
	}
	total.message += longest
	total.steps += total.message / textPerStep
	c.exceeded = c.exceeded || total.steps > c.limit || len(c.counted) > maxCheckCost
	c.unmatchable = c.unmatchable || total.matching > maxMatchingCost
	delete(c.counting, this)
	c.counted[this] = total
	return total
}
