// Package toolschema 解析工具的参数定义（JSON Schema）、按它校验参数。定义可能是别人的服务给的：$ref、allOf、anyOf 能互相指来指去，
// 几百字节就能展开出几亿步，或者自己指着自己、没完没了。所以两处都先算代价：解析之前算这份定义的（太贵的、自己套着自己的不收），
// 校验之前算「这份定义 × 这次的参数」的（太贵的不校验、按参数不对交回）。交给模型的、问主人之前核对的、执行前校验的都走这里。
package toolschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

// 上限都是定值。代价的单位是「校验一个值走一步」：约 1 微秒、几百字节（2026-12-23 在开发机上量的；一步里要比对、要写进错误说明的文字每
// 256 字节另算一步，见 cost.go）。
const (
	// maxNesting 是定义、参数最多嵌套几层（数 JSON 的括号）。平常的定义十几层；解析定义的库每一层都把里面的再扫一遍，越深越慢
	maxNesting = 64
	// maxValueCost 是校验一个值（不算它里面的属性、数组的各项）最多多少步。平常的定义几步到几百步（几十种给法的 anyOf）
	maxValueCost = 10_000
	// maxCheckCost 是校验一次调用的全部参数最多多少步：最坏约 0.1 秒。平常的几十到几千步（500 行、每行 10 个字段约 1 万步）
	maxCheckCost = 100_000
	// maxMatchingCost 是校验一次调用时对正则最多算多少步：最坏约 0.3 秒。和上面分开：「一到一千字」这样的正则按指令数算很贵，
	// 真的对起来只要几十微秒，合在一起会把平常的长文字当成太贵
	maxMatchingCost = 500_000
	// maxPatternSize 是一份定义里的正则编译出来一共最多多少条指令（一条约 40 字节）：{1,1000} 这样的一处约 2,000 条
	maxPatternSize = 20_000
	// maxErrorRunes 是「参数哪里不对」的说明最多多少字：几种给法都不对时，每一种的原因都写着
	maxErrorRunes = 2_000
)

// ErrTooCostly 是定义或者这次的参数校验起来太贵（或者定义自己套着自己，没有尽头）。
var ErrTooCostly = errors.New("校验起来太费了")

// Parameters 是一份解析好的参数定义。零值不能用，用 ParseParameters 建。
type Parameters struct {
	resolved    *jsonschema.Resolved
	definitions *definitions
}

// ParseParameters 解析一份参数定义。自己套着自己的、展开以后太大的不收；通过 properties、items 往下递归的（树形的条件）照收。
// $ref 只认同一份里的位置（"#"、"#/$defs/…" 这类），$dynamicRef 不认：算不出它们指着什么，就算不出代价。
func ParseParameters(definition json.RawMessage) (*Parameters, error) {
	if nestingOf(definition) > maxNesting {
		return nil, fmt.Errorf("参数定义嵌套超过 %d 层：%w", maxNesting, ErrTooCostly)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(definition, &schema); err != nil {
		return nil, fmt.Errorf("参数定义读不了: %w", err)
	}
	definitions, err := measure(&schema)
	if err != nil {
		return nil, err
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("参数定义解析不了: %w", err)
	}
	return &Parameters{resolved: resolved, definitions: definitions}, nil
}

// Schema 是整份定义。
func (p *Parameters) Schema() *jsonschema.Schema { return p.resolved.Schema() }

// Target 是 schema（这份定义里的一处）的 $ref 指着的那份；没有写 $ref 时为 nil。
func (p *Parameters) Target(schema *jsonschema.Schema) *jsonschema.Schema {
	return p.definitions.targets[schema]
}

// CheckArguments 按定义校验一次调用的参数（照 JSON 的样子：模型给的参数本来就是 JSON 解出来的）。
func (p *Parameters) CheckArguments(arguments map[string]any) error {
	if arguments == nil {
		arguments = map[string]any{}
	}
	raw, err := json.Marshal(arguments)
	if err != nil {
		return fmt.Errorf("参数编不成 JSON: %w", err)
	}
	if nestingOf(raw) > maxNesting {
		return fmt.Errorf("参数嵌套超过 %d 层：%w，少嵌套几层", maxNesting, ErrTooCostly)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("参数不是 JSON: %w", err)
	}
	counter := newCounter(p.definitions, maxCheckCost)
	if counter.cost(p.resolved.Schema(), instanceOf(value)); counter.exceeded {
		return fmt.Errorf("参数太多，或者嵌套得太深：%w，分几次、少嵌套几层", ErrTooCostly)
	}
	if counter.unmatchable {
		return fmt.Errorf("参数里的文字太长：%w，写短一些或者分几次", ErrTooCostly)
	}
	if err := p.resolved.Validate(value); err != nil {
		return errors.New(shorten(err.Error(), maxErrorRunes))
	}
	return nil
}

// nestingOf 数一段 JSON 的括号最多套了几层。
func nestingOf(data []byte) int {
	depth, deepest, inString := 0, 0, false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case inString:
		case c == '{' || c == '[':
			depth++
			deepest = max(deepest, depth)
		case c == '}' || c == ']':
			depth--
		}
	}
	return deepest
}

func shorten(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit]) + "……（后面的没有写）"
}
