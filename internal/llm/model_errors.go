package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/bukahou/haro/internal/brain"
)

// markUnavailable 把「连不上模型服务」的错误标成 brain.ErrModelUnavailable、「不收这次请求」的标成 brain.ErrRequestRejected
// （errors.Is 判断），别的原样返回。
// 调用方自己取消（主人打断、调查到了总时限）不算：那不是服务的问题。
func markUnavailable(callerCtx context.Context, err error) error {
	if err == nil || callerCtx.Err() != nil {
		return err
	}
	if rejected(err) {
		return fmt.Errorf("%w: %w", brain.ErrRequestRejected, err)
	}
	if !unavailable(err) {
		return err
	}
	return fmt.Errorf("%w: %w", brain.ErrModelUnavailable, err)
}

// rejected 判断是不是服务收到了请求、不收它的内容：格式不对或上下文太长（400）、请求体太大（413）、内容处理不了（422）。
func rejected(err error) bool {
	status := 0
	var anthropicErr *anthropic.Error
	var openaiErr *openai.Error
	switch {
	case errors.As(err, &anthropicErr) && anthropicErr.StatusCode == http.StatusOK: // 流开始之后来的 error 事件
		return anthropicErr.Type() == anthropic.ErrorTypeInvalidRequestError
	case errors.As(err, &anthropicErr):
		status = anthropicErr.StatusCode
	case errors.As(err, &openaiErr):
		status = openaiErr.StatusCode
	}
	return slices.Contains([]int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}, status)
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
