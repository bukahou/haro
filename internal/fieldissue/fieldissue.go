// Package fieldissue 是业务规则查出来的「某一项不对」：哪一项（契约里请求体的位置，或者查询参数名）、违反了哪条规则、
// 说明里要填的值。领域包（日历、记账……）报这种错；App 接口按 Rule 取各语言的说明、按位置告诉 App 是哪一项
// （RFC 9457 的 errors）；Error() 是原来那句给模型和日志看的说明；errors.Is 照旧认得领域的错误种类（Kind）。
package fieldissue

// Issue 是某一项不对。
type Issue struct {
	Kind      error             // 领域的错误种类（例如 calendar.ErrInvalid）
	Pointer   []string          // 请求体里的位置：JSON Pointer 的每一段（还没转义）；和 Parameter 二选一
	Parameter string            // 查询参数名
	Rule      string            // 违反的规则（App 接口的说明按它取）
	Values    map[string]string // 说明里要填的值（例如 limit、other）
	Message   string            // 给模型、日志看的说明
}

// InBody 是请求体里 pointer 那一项不对。
func InBody(kind error, rule string, values map[string]string, message string, pointer ...string) *Issue {
	return &Issue{Kind: kind, Pointer: pointer, Rule: rule, Values: values, Message: message}
}

// InQuery 是查询参数 parameter 不对。
func InQuery(kind error, parameter, rule string, values map[string]string, message string) *Issue {
	return &Issue{Kind: kind, Parameter: parameter, Rule: rule, Values: values, Message: message}
}

func (i *Issue) Error() string { return i.Kind.Error() + "：" + i.Message }

func (i *Issue) Unwrap() error { return i.Kind }
