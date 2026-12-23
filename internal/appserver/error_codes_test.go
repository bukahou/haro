package appserver

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/appapi"
)

// 出错的回答里的错误码都是 appapi 的常量（清单里有哪些见 appapi.ErrorCodes），不在用的地方现写字符串；每个码都有给人看的说明，三种语言都有。
func TestErrorCodesAreConstants(t *testing.T) {
	inItsOwnWords := []string{appapi.ErrorCodeHardBudgetReached, appapi.ErrorCodeMonthlyBudgetReached, appapi.ErrorCodeHardUnavailable} // 难题那一档的，说明每次现写（tiers.go）
	codeAt := map[string]int{"fail": 2, "problem": 2, "problemIn": 2, "writeProblem": 3}                                                // 函数名 → 错误码是第几个参数（从 0 数）
	calls := 0
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	check := func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		method, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		at, ok := codeAt[method.Sel.Name]
		if !ok || len(call.Args) <= at {
			return true
		}
		calls++
		if literal, ok := call.Args[at].(*ast.BasicLit); ok {
			t.Errorf("%s 的错误码是现写的 %s：用 appapi 的常量", method.Sel.Name, literal.Value)
		}
		return true
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, check)
	}
	if calls < 50 {
		t.Errorf("只看到 %d 处报错：函数改名了？", calls)
	}
	texts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	for language, said := range texts.Languages {
		for _, code := range appapi.ErrorCodes {
			if said["problem."+code] == "" && !slices.Contains(inItsOwnWords, code) {
				t.Errorf("%s 没有错误码 %s 的说明", language, code)
			}
		}
	}
}
