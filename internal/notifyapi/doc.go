// Package notifyapi 是集群内通知入口的服务端代码：notifyapi.gen.go 由 oapi-codegen 从 api/notify.yaml 生成（⛔ 不手改），实现在 internal/notifyserver。
package notifyapi

//go:generate go tool oapi-codegen -config ../../api/oapi-codegen-notify.yaml ../../api/notify.yaml

// 契约里开放的清单（x-extensible-enum）不生成常量，发出去的只在这里定义一处；和契约对不上时 internal/notifyserver 的测试会失败。

// 稳定的错误码（Problem.code）。
const (
	CodeUnauthorized     = "unauthorized"
	CodeValidationFailed = "validation_failed"
	CodeTooLarge         = "too_large"
	CodeRateLimited      = "rate_limited"
	CodeNotFound         = "not_found"
	CodeUnavailable      = "unavailable"
	CodeInternal         = "internal"
)

// Codes 是全部，顺序和契约一样。
var Codes = []string{CodeUnauthorized, CodeValidationFailed, CodeTooLarge, CodeRateLimited, CodeNotFound, CodeUnavailable, CodeInternal}
