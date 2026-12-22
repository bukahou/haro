package llm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/bukahou/haro/internal/brain"
)

// markUnavailable 把「连不上模型服务」的错误标成 brain.ErrModelUnavailable、「不收这次请求」的标成 brain.ErrRequestRejected、
// 「这个账户、这套设置用不了」的标成 brain.ErrModelRefused（errors.Is 判断）；别的不标是哪类。都带上能写进任何日志的摘要（LogSafe）。
// 调用方自己取消（主人打断、调查到了总时限）不算：那不是服务的问题，原样返回。
func markUnavailable(callerCtx context.Context, err error) error {
	if err == nil || callerCtx.Err() != nil {
		return err
	}
	failure := &serviceFailure{err: err}
	switch status, errorType := apiErrorOf(err); {
	case rejected(status, errorType):
		failure.kind = brain.ErrRequestRejected
	case refused(status, errorType):
		failure.kind = brain.ErrModelRefused
	case unavailable(err):
		failure.kind = brain.ErrModelUnavailable
	}
	return failure
}

// serviceFailure 是模型服务出的错：是哪一类（kind，认不出时为 nil）+ 原来的错误。
type serviceFailure struct{ kind, err error }

func (f *serviceFailure) Error() string {
	text := f.err.Error()
	var openaiErr *openai.Error
	if errors.As(f.err, &openaiErr) && openaiErr.Message != "" { // 这个 SDK 的错误只写状态码，不写接口给的说明
		text += ": " + openaiErr.Message
	}
	if f.kind == nil {
		return text
	}
	return f.kind.Error() + ": " + text
}

func (f *serviceFailure) Unwrap() []error {
	if f.kind == nil {
		return []error{f.err}
	}
	return []error{f.kind, f.err}
}

// LogSafe 见 brain.LogModelError：接口回的错误只写状态码、错误类型、错误码、请求编号，不写它的说明文字；
// 连接、超时这些不是接口回的，不带请求的内容，照写。
func (f *serviceFailure) LogSafe() string {
	if !fromAPI(f.err) {
		return f.Error()
	}
	status, errorType := apiErrorOf(f.err)
	parts := []string{errorType}
	if status != 0 {
		parts = []string{strconv.Itoa(status), errorType}
	}
	var anthropicErr *anthropic.Error
	var openaiErr *openai.Error
	switch {
	case errors.As(f.err, &anthropicErr):
		parts = append(parts, string(anthropicErr.ErrorCode()), anthropicErr.RequestID)
	case errors.As(f.err, &openaiErr):
		parts = append(parts, openaiErr.Code)
	}
	detail := cmp.Or(strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " "), "没有给错误码")
	if f.kind == nil {
		return "模型服务出错：" + detail
	}
	return f.kind.Error() + "：" + detail
}

// apiErrorOf 取接口回的错误的状态码和错误类型（错误体里的 error.type）；没有的（不是接口回的、流里的错误没写）为零值。
func apiErrorOf(err error) (status int, errorType string) {
	var anthropicErr *anthropic.Error
	var openaiErr *openai.Error
	var streamErr *ssestream.StreamError
	switch {
	case errors.As(err, &anthropicErr):
		return anthropicErr.StatusCode, string(anthropicErr.Type())
	case errors.As(err, &openaiErr):
		return openaiErr.StatusCode, openaiErr.Type
	case errors.As(err, &streamErr):
		status, _ = streamErrorStatus(streamErr)
	}
	return status, ""
}

// rejected 判断是不是服务收到了请求、不收它：格式不对或上下文太长（400）、请求体太大（413）、内容处理不了（422）。
// 有的账户、设置问题 Claude 也回 400 invalid_request_error（接口文档没有另外的类型），这里分不出来。
// 流开始之后来的 error 事件（SDK 给的状态码是流的 200）按错误类型认。
func rejected(status int, errorType string) bool {
	if status == http.StatusOK {
		return errorType == string(anthropic.ErrorTypeInvalidRequestError)
	}
	return slices.Contains([]int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}, status)
}

// refused 判断是不是服务明说这个账户、这套设置用不了：付款有问题（402 billing_error）、没有这个模型（404 not_found_error）。
func refused(status int, errorType string) bool {
	if status == http.StatusOK {
		return errorType == string(anthropic.ErrorTypeBillingError) || errorType == string(anthropic.ErrorTypeNotFoundError)
	}
	return status == http.StatusPaymentRequired || status == http.StatusNotFound
}

// fromAPI 判断这个错误是不是接口正常回应的（带状态码、错误体），而不是连接、读取出的错。
func fromAPI(err error) bool {
	var anthropicErr *anthropic.Error
	var openaiErr *openai.Error
	var streamErr *ssestream.StreamError
	return errors.As(err, &anthropicErr) || errors.As(err, &openaiErr) || errors.As(err, &streamErr)
}

// decodeArguments 解出工具调用的参数。超过 2^53 的整数（有的服务拿它当编号）留成 int64：当浮点数的话末几位会变。
func decodeArguments(data []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var arguments map[string]any
	if err := decoder.Decode(&arguments); err != nil {
		return nil, err
	}
	for key, value := range arguments {
		arguments[key] = plainNumbers(value)
	}
	return arguments, nil
}

// maxExactFloat 是 float64 能一个不差地表示的最大整数。
const maxExactFloat = 1 << 53

func plainNumbers(value any) any {
	switch value := value.(type) {
	case json.Number:
		if whole, err := value.Int64(); err == nil && (whole > maxExactFloat || whole < -maxExactFloat) {
			return whole
		}
		number, _ := value.Float64()
		return number
	case []any:
		for i := range value {
			value[i] = plainNumbers(value[i])
		}
	case map[string]any:
		for key := range value {
			value[key] = plainNumbers(value[key])
		}
	}
	return value
}

// errStreamUnfinished 表示流读到了结尾（连接正常关掉），却没收到约定的结束标志（Claude：停下的原因和 message_stop；
// OpenAI 兼容：finish_reason）：回答可能只说了一半。SDK 在连接正常关掉时不报错，要适配层自己认。
var errStreamUnfinished = errors.New("流没按约定收尾（没收到结束标志）")

// unavailable 判断是不是连不上：网络错误（连不上、DNS、连接被重置、流读到一半断了）、流读到结尾却没收到结束标志、
// 等不到开始回答、整次请求超时、认证失败（401 / 403）、请求超时（408）、限流（429）、服务端出错或过载（5xx、529）。
// 流已经开始（HTTP 回了 200）之后才来的错误事件同样按这几类认。请求本身有问题（400 等）不算。
func unavailable(err error) bool {
	var anthropicErr *anthropic.Error
	var openaiErr *openai.Error
	var streamErr *ssestream.StreamError
	var netErr net.Error
	switch {
	case errors.Is(err, errNoFirstToken), errors.Is(err, errStreamUnfinished), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, io.ErrUnexpectedEOF):
		return true
	case errors.As(err, &anthropicErr) && anthropicErr.StatusCode == http.StatusOK:
		// 流开始之后来的 error 事件：SDK 给的状态码是流的 200，按错误体里的错误类型认
		return slices.Contains(unavailableClaudeErrorTypes, anthropicErr.Type())
	case errors.As(err, &anthropicErr):
		return unavailableStatus(anthropicErr.StatusCode)
	case errors.As(err, &openaiErr):
		return unavailableStatus(openaiErr.StatusCode)
	case errors.As(err, &streamErr):
		// OpenAI 兼容接口流开始之后来的错误事件：错误体带数字状态码的按状态码认；不带的（各家写法不一）是服务端接下请求后
		// 生成途中出错，和流读到一半断了同一类
		if code, ok := streamErrorStatus(streamErr); ok {
			return unavailableStatus(code)
		}
		return true
	case errors.As(err, &netErr):
		return true
	}
	return false
}

func unavailableStatus(code int) bool {
	switch {
	case code == http.StatusUnauthorized, code == http.StatusForbidden, code == http.StatusRequestTimeout,
		code == http.StatusTooManyRequests, code >= http.StatusInternalServerError:
		return true
	}
	return false
}

// unavailableClaudeErrorTypes 是算连不上的 Claude 错误类型（错误体的 error.type），和 unavailableStatus 的状态码对应：
// 认证失败 401、没有权限 403、限流 429、服务端出错 500、超时、过载 529。
var unavailableClaudeErrorTypes = []anthropic.ErrorType{anthropic.ErrorTypeAuthenticationError, anthropic.ErrorTypePermissionError,
	anthropic.ErrorTypeRateLimitError, anthropic.ErrorTypeAPIError, anthropic.ErrorTypeTimeoutError, anthropic.ErrorTypeOverloadedError}

// streamErrorStatus 取 OpenAI 兼容接口流里错误事件的状态码：有的服务把 HTTP 状态码写在错误体的 error.code 里（数字）。
// 不是数字（字符串、null、没有）时 ok = false。
func streamErrorStatus(streamErr *ssestream.StreamError) (code int, ok bool) {
	var body struct {
		Error struct {
			Code *int `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(streamErr.Event.Data, &body) != nil || body.Error.Code == nil {
		return 0, false
	}
	return *body.Error.Code, true
}
