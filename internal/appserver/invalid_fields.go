package appserver

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/fieldissue"
)

// 出错时说明是哪几项不对（Problem 的 errors，RFC 9457 的扩展成员）：位置和违反的规则都从校验库交出的结构里取
// （哪个参数、请求体里的哪个位置、契约里的哪一条），每一项的说明按语言写在 texts.json 里（field.<规则>）；
// ⛔ 不看校验库给人看的英文说明。

// fieldIssue 是不对的一项：在哪（pointer 是请求体里的位置、parameter 是参数名，二选一），违反的哪一条（rule），
// 说明里要填的值（values）。
type fieldIssue struct {
	pointer   []string // JSON Pointer 的每一段（还没转义）
	parameter string
	rule      string
	values    map[string]string
}

// invalidProblem 是某几项不对的 400：errors 里一项一项列出来，detail 把它们连成一句（App 没有对应的输入框时显示它）。
func (s *Server) invalidProblem(language string, issues []fieldIssue) appapi.Problem {
	items := make([]appapi.ProblemError, 0, len(issues))
	summary := make([]string, 0, len(issues))
	for _, issue := range issues {
		detail := s.texts.say(language, "field."+issue.rule, issue.values)
		item := appapi.ProblemError{Detail: detail}
		name := issue.parameter
		if issue.parameter != "" {
			item.Parameter = &issue.parameter
		} else {
			pointer := jsonPointerFragment(issue.pointer)
			item.Pointer = &pointer
			name = strings.Join(issue.pointer, "/")
		}
		items = append(items, item)
		summary = append(summary, s.texts.say(language, "problem.field", map[string]string{"name": name, "detail": detail}))
	}
	problem := s.problemIn(language, http.StatusBadRequest, appapi.ErrorCodeValidationFailed,
		map[string]string{"detail": strings.Join(summary, s.texts.say(language, "problem.field_separator", nil))})
	problem.Errors = &items
	return problem
}

// jsonPointerFragment 是 JSON Pointer 的 URI 片段写法（RFC 6901 第 6 节）：每段先按 RFC 6901 转义，再按 URI 片段转义。
func jsonPointerFragment(path []string) string {
	var pointer strings.Builder
	for _, token := range path {
		pointer.WriteString("/")
		pointer.WriteString(strings.NewReplacer("~", "~0", "/", "~1").Replace(token))
	}
	return (&url.URL{Fragment: pointer.String()}).String()
}

// businessIssue 是领域包按业务规则查出来的「某一项不对」（fieldissue.Issue）；不是这种错时 ok = false。
func businessIssue(err error) (fieldIssue, bool) {
	var issue *fieldissue.Issue
	if !errors.As(err, &issue) {
		return fieldIssue{}, false
	}
	return fieldIssue{pointer: issue.Pointer, parameter: issue.Parameter, rule: issue.Rule, values: issue.Values}, true
}

// requestIssues 是校验请求时查出来、指得出位置的那几项。整体的错（请求体不是 JSON、Content-Type 不对）指不出位置，不在里面。
func requestIssues(err error) []fieldIssue {
	var issues []fieldIssue
	for _, requestErr := range requestErrors(err) {
		switch {
		case requestErr.Parameter != nil:
			rule, values := parameterRule(requestErr.Err)
			issues = append(issues, fieldIssue{parameter: requestErr.Parameter.Name, rule: rule, values: values})
		case requestErr.RequestBody != nil:
			for _, schemaErr := range schemaErrors(requestErr.Err) {
				rule, values := schemaRule(schemaErr)
				issues = append(issues, fieldIssue{pointer: schemaErr.JSONPointer(), rule: rule, values: values})
			}
		}
	}
	return issues
}

// requestErrors 摊开校验库交出的错：一次报全时是 MultiError，里面每个参数、请求体各是一个 RequestError。
func requestErrors(err error) []*openapi3filter.RequestError {
	switch typed := err.(type) {
	case openapi3.MultiError:
		var all []*openapi3filter.RequestError
		for _, inner := range typed {
			all = append(all, requestErrors(inner)...)
		}
		return all
	case *openapi3filter.RequestError:
		return []*openapi3filter.RequestError{typed}
	}
	return nil
}

// schemaErrors 摊开请求体的校验错：一次报全时是 MultiError；allOf 不合时，里面那几条挂在 Origin 上
// （校验库给外层记位置时也记到了里面那几条上，各自的 JSONPointer 就是完整的位置）。
func schemaErrors(err error) []*openapi3.SchemaError {
	switch typed := err.(type) {
	case openapi3.MultiError:
		var all []*openapi3.SchemaError
		for _, inner := range typed {
			all = append(all, schemaErrors(inner)...)
		}
		return all
	case *openapi3.SchemaError:
		var nested openapi3.MultiError
		if typed.SchemaField == "allOf" && errors.As(typed.Origin, &nested) {
			return schemaErrors(nested)
		}
		return []*openapi3.SchemaError{typed}
	}
	return nil
}

// parameterRule 是一个参数违反的那一条：没带、带了空的、解析不了、不合 schema。
func parameterRule(err error) (string, map[string]string) {
	var schemaErr *openapi3.SchemaError
	var parseErr *openapi3filter.ParseError
	switch {
	case errors.Is(err, openapi3filter.ErrInvalidRequired), errors.Is(err, openapi3filter.ErrInvalidEmptyValue):
		return "required", nil
	case errors.As(err, &schemaErr):
		return schemaRule(schemaErr)
	case errors.As(err, &parseErr):
		return "format", nil
	}
	return "invalid", nil
}

// schemaRule 是一条校验错违反的契约规则（SchemaField 是 JSON Schema 的关键字）和说明里要填的上下限、可选值。
func schemaRule(err *openapi3.SchemaError) (string, map[string]string) {
	schema := err.Schema
	switch err.SchemaField {
	case "required", "format", "pattern", "type", "nullable", "uniqueItems":
		return err.SchemaField, nil
	case "maxLength":
		return withLimit(err.SchemaField, schema.MaxLength)
	case "minLength":
		return "minLength", map[string]string{"limit": strconv.FormatUint(schema.MinLength, 10)}
	case "maxItems":
		return withLimit(err.SchemaField, schema.MaxItems)
	case "minItems":
		return "minItems", map[string]string{"limit": strconv.FormatUint(schema.MinItems, 10)}
	case "maximum", "exclusiveMaximum":
		return withNumber(err.SchemaField, schema.Max)
	case "minimum", "exclusiveMinimum":
		return withNumber(err.SchemaField, schema.Min)
	case "enum":
		allowed := make([]string, 0, len(schema.Enum))
		for _, value := range schema.Enum {
			allowed = append(allowed, fmt.Sprint(value))
		}
		return "enum", map[string]string{"allowed": strings.Join(allowed, " / ")}
	}
	return "invalid", nil
}

func withLimit(rule string, limit *uint64) (string, map[string]string) {
	if limit == nil {
		return "invalid", nil
	}
	return rule, map[string]string{"limit": strconv.FormatUint(*limit, 10)}
}

func withNumber(rule string, limit *float64) (string, map[string]string) {
	if limit == nil {
		return "invalid", nil
	}
	return rule, map[string]string{"limit": strconv.FormatFloat(*limit, 'f', -1, 64)}
}
