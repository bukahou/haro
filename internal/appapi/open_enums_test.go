package appapi

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 服务端会发的几块、错误码和契约里列的一样；契约里不写成封闭的 enum（客户端照它生成代码的，遇到不认识的值整个回答都读不了）。
func TestOpenListsMatchTheContract(t *testing.T) {
	contract, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, sent := range map[string][]string{"UnavailableFeature": UnavailableFeatures, "ErrorCode": ErrorCodes} {
		schema := contract.Components.Schemas[name].Value
		if len(schema.Enum) != 0 {
			t.Errorf("%s 应是开放的清单，不写 enum：%v", name, schema.Enum)
		}
		listed, _ := schema.Extensions["x-extensible-enum"].([]any)
		var contracted []string
		for _, value := range listed {
			text, _ := value.(string)
			contracted = append(contracted, text)
		}
		if !slices.Equal(contracted, sent) {
			t.Errorf("%s：契约里是 %v，服务端会发 %v", name, contracted, sent)
		}
	}
}

// 加了常量、忘了放进清单（或者反过来）时失败：发出去的错误码只能是这些常量（appserver 的 TestErrorCodesAreConstants）。
func TestEveryErrorCodeIsListed(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "open_enums.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for name, object := range file.Scope.Objects {
		if value, ok := object.Decl.(*ast.ValueSpec); ok && object.Kind == ast.Con && strings.HasPrefix(name, "ErrorCode") {
			text, err := strconv.Unquote(value.Values[0].(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			declared = append(declared, text)
		}
	}
	if listed := slices.Sorted(slices.Values(ErrorCodes)); !slices.Equal(slices.Sorted(slices.Values(declared)), listed) {
		t.Errorf("常量是 %v，清单是 %v", declared, listed)
	}
}
