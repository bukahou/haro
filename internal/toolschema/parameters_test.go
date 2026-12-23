package toolschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

// nested 是 value 外面套 levels 层 open…close。
func nested(open, value, close string, levels int) string {
	return strings.Repeat(open, levels) + value + strings.Repeat(close, levels)
}

// times 是逗号隔开的 count 份 text。
func times(text string, count int) string {
	return strings.TrimSuffix(strings.Repeat(text+",", count), ",")
}

// ladder 是一层指两次下一层的定义（levels 层），没有环。
func ladder(levels int) string {
	var definitions []string
	for level := range levels {
		definitions = append(definitions, fmt.Sprintf(`"A%d":{"allOf":[%s]}`, level, times(fmt.Sprintf(`{"$ref":"#/$defs/A%d"}`, level+1), 2)))
	}
	return strings.Join(append(definitions, fmt.Sprintf(`"A%d":{"type":"string"}`, levels)), ",")
}

// withinLimits 跑 run，核对没花太久、没分配太多内存。
func withinLimits(t *testing.T, run func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	run()
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	if allocated := (after.TotalAlloc - before.TotalAlloc) >> 20; elapsed > time.Second || allocated > 1024 {
		t.Errorf("用了 %v、一共分配了 %d MiB", elapsed, allocated)
	}
}

// 收不了的定义：解析的时候就挡住，不展开、不校验。
func TestCostlyDefinitionsAreRefused(t *testing.T) {
	const toA = `{"$ref":"#/$defs/A"}`
	for name, definition := range map[string]string{
		"最外层自己指自己":            `{"type":"object","$ref":"#/$defs/A","$defs":{"A":` + toA + `}}`,
		"指着整份":                `{"type":"object","allOf":[{"$ref":"#"}]}`,
		"里面自己指自己":             `{"type":"object","properties":{"q":` + toA + `},"$defs":{"A":{"anyOf":[{"type":"string"},` + toA + `]}}}`,
		"两份互相指着":              `{"type":"object","properties":{"q":` + toA + `},"$defs":{"A":{"not":{"$ref":"#/$defs/B"}},"B":{"if":` + toA + `}}}`,
		"关键字大小写不一样也照认":        `{"type":"object","properties":{"q":` + toA + `},"$defs":{"A":{"ALLOF":[{"$REF":"#/$defs/A"}]}}}`,
		"旧写法 dependencies 里的": `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","dependencies":{"q":{"$ref":"#"}}}`,
		"一层指两次下一层":            `{"type":"object","properties":{"q":{"$ref":"#/$defs/A0"}},"$defs":{` + ladder(20) + `}}`,
		"嵌套太深":                nested(`{"allOf":[`, `{"type":"string"}`, `]}`, 1300),
		"很大的枚举指很多次": `{"type":"object","properties":{"q":{"anyOf":[` + times(`{"$ref":"#/$defs/B"}`, 100) + `]}},"$defs":{"B":{"anyOf":[` + times(toA, 100) +
			`]},"A":{"enum":["` + strings.Repeat("x", 8000) + `"]}}}`,
		"展开很大的正则":            `{"type":"object","properties":{"q":{"pattern":"(` + strings.Repeat("a", 1000) + `){1000}"}}}`,
		"名字上展开很大的正则":         `{"type":"object","patternProperties":{"(` + strings.Repeat("a", 1000) + `){1000}":{}}}`,
		"$dynamicRef":        `{"type":"object","$dynamicAnchor":"n","properties":{"q":{"$dynamicRef":"#n"}}}`,
		"指着别处的":              `{"type":"object","properties":{"q":{"$ref":"https://example.com/schema"}}}`,
		"带 $id 的一份里面指着自己那份的": `{"type":"object","properties":{"q":{"$id":"https://example.com/q","allOf":[{"$ref":"#/$defs/A"}],"$defs":{"A":{"$ref":"#"}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			withinLimits(t, func() {
				if _, err := ParseParameters(json.RawMessage(definition)); err == nil {
					t.Error("收下了")
				} else if len(err.Error()) > 1000 {
					t.Errorf("说明有 %d 字节", len(err.Error()))
				}
			})
		})
	}
}

// 平常的递归定义（树形的条件）照用；参数嵌套得太深、太多时交回说明，不校验。
func TestRecursiveDefinitionsStayUsable(t *testing.T) {
	parameters, err := ParseParameters(json.RawMessage(`{"type":"object","required":["filter"],"properties":{"filter":{"$ref":"#/$defs/filter"}},"$defs":{"filter":{"anyOf":[
		{"type":"object","required":["and"],"additionalProperties":false,"properties":{"and":{"type":"array","items":{"$ref":"#/$defs/filter"}}}},
		{"type":"object","required":["or"],"additionalProperties":false,"properties":{"or":{"type":"array","items":{"$ref":"#/$defs/filter"}}}},
		{"type":"object","required":["field","equals"],"additionalProperties":false,"properties":{"field":{"type":"string","pattern":"^[a-z_]{1,64}$"},"equals":{"type":["string","number"]}}}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	leaf := map[string]any{"field": "title", "equals": "买菜"}
	filter := any(leaf)
	for range 10 {
		filter = map[string]any{"and": []any{leaf, map[string]any{"or": []any{filter, leaf}}}}
	}
	if err := parameters.CheckArguments(map[string]any{"filter": filter}); err != nil {
		t.Errorf("嵌套 20 层的条件：%v", err)
	}
	many := make([]any, 500)
	for i := range many {
		many[i] = leaf
	}
	if err := parameters.CheckArguments(map[string]any{"filter": map[string]any{"or": many}}); err != nil {
		t.Errorf("500 个条件：%v", err)
	}
	if err := parameters.CheckArguments(map[string]any{"filter": map[string]any{"field": 5}}); err == nil || errors.Is(err, ErrTooCostly) {
		t.Errorf("参数不对：%v", err)
	}
}

// 定义本身不贵、和这次的参数配起来才贵的：校验之前就交回，说明不会很长。
func TestCostlyArgumentsAreNotChecked(t *testing.T) {
	deep := func(levels int) any {
		value := any(map[string]any{})
		for range levels {
			value = map[string]any{"c": value}
		}
		return value
	}
	chain := func(length int) string {
		var definitions []string
		for i := range length {
			definitions = append(definitions, fmt.Sprintf(`"a%d":{"$ref":"#/$defs/a%d"}`, i, i+1))
		}
		return strings.Join(append(definitions, fmt.Sprintf(`"a%d":{"properties":{"c":{"$ref":"#/$defs/a0"}},"required":["d"]}`, length)), ",")
	}
	for _, c := range []struct {
		name, definition string
		value            any
		costly           bool
	}{
		{"两种给法都往下走", `{"properties":{"q":{"$ref":"#/$defs/A"}},"$defs":{"A":{"anyOf":[{"properties":{"c":{"$ref":"#/$defs/A"}}},{"properties":{"c":{"$ref":"#/$defs/A"}}}]}}}`, deep(40), true},
		{"每深一层再绕很多步", `{"properties":{"q":{"$ref":"#/$defs/a0"}},"$defs":{` + chain(400) + `}}`, deep(60), true},
		{"很多种给法 × 很长的文字", `{"properties":{"q":{"anyOf":[` + times(`{"enum":["x"]}`, 900) + `]}}}`, strings.Repeat("字", 20_000), true},
		{"正则 × 很长的文字", `{"properties":{"q":{"pattern":"^([a-z]?[a-z]?[a-z]?){500}$"}}}`, strings.Repeat("a", 100_000), true},
		{"嵌套太深", `{"properties":{"q":{}}}`, deep(5000), true},
		{"说明很长", `{"properties":{"q":{"anyOf":[` + times(`{"enum":["`+strings.Repeat("x", 100)+`"]}`, 100) + `]}}}`, "a", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			parameters, err := ParseParameters(json.RawMessage(c.definition))
			if err != nil {
				t.Fatal(err)
			}
			withinLimits(t, func() {
				err := parameters.CheckArguments(map[string]any{"q": c.value})
				if err == nil || errors.Is(err, ErrTooCostly) != c.costly {
					t.Errorf("交回 %.300v", err)
				} else if len([]rune(err.Error())) > maxErrorRunes+100 {
					t.Errorf("说明有 %d 字", len([]rune(err.Error())))
				}
			})
		})
	}
}

// 校验器认得的、里面能再写一份定义的地方，这里都数到了：换新版的库多出来的，这个测试会不过。
func TestEverySubschemaIsCounted(t *testing.T) {
	var node jsonschema.Schema
	fields, want := reflect.ValueOf(&node).Elem(), 0
	for i := range fields.NumField() {
		if !fields.Type().Field(i).IsExported() {
			continue
		}
		switch field := fields.Field(i); field.Interface().(type) {
		case *jsonschema.Schema:
			field.Set(reflect.ValueOf(&jsonschema.Schema{}))
		case []*jsonschema.Schema:
			field.Set(reflect.ValueOf([]*jsonschema.Schema{{}}))
		case map[string]*jsonschema.Schema:
			field.Set(reflect.ValueOf(map[string]*jsonschema.Schema{"a/b": {}}))
		default:
			continue
		}
		want++
	}
	if found := subschemas(&node); len(found) != want {
		t.Errorf("数到 %d 处，应该 %d 处", len(found), want)
	}
	raw := `{"$defs":{"a/b":{"type":"string"}},"properties":{"x y":{"items":{"$ref":"#/$defs/a~1b"}},"z":{"$ref":"#/properties/x%20y"}}}`
	if parameters, err := ParseParameters(json.RawMessage(raw)); err != nil || parameters.CheckArguments(map[string]any{"z": []any{5}}) == nil {
		t.Errorf("按位置指着的：%v", err)
	}
}

// 「一到一千字」这样限长短的正则：平常的长文字照收（真的对起来很快）；文字长得离谱时说是文字太长，不说成参数太多。
func TestLengthPatternsTakeOrdinaryText(t *testing.T) {
	field := `{"type":"string","pattern":"^[\\s\\S]{1,1000}$"}`
	parameters, err := ParseParameters([]byte(`{"type":"object","properties":{"title":` + field + `,"body":` + field + `,"note":` + field + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	fill := func(runes int) error {
		text := strings.Repeat("字", runes)
		return parameters.CheckArguments(map[string]any{"title": text, "body": text, "note": text})
	}
	if err := fill(1000); err != nil {
		t.Errorf("一千字：%v", err)
	}
	if err := fill(1001); err == nil || errors.Is(err, ErrTooCostly) {
		t.Errorf("多一个字，应是不合正则：%.200v", err)
	}
	if err := fill(50_000); !errors.Is(err, ErrTooCostly) || !strings.Contains(err.Error(), "文字太长") {
		t.Errorf("五万字：%.200v", err)
	}
	var many strings.Builder
	for i := range 60 {
		fmt.Fprintf(&many, `,"id%d":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"}`, i)
	}
	if _, err := ParseParameters([]byte(`{"type":"object","properties":{` + many.String()[1:] + `}}`)); err != nil {
		t.Errorf("六十个写着 uuid 正则的：%v", err)
	}
}
