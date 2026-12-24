package brain

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"
)

// 日志里写多少内容：服务端主人自己的照写（查「为什么没听懂、为什么调错工具」要用）；别的账号的、无痕对话里的只写有多少字，
// 看得到日志的人不该看到别人说了什么、记了什么。

type privateLogKey struct{}

// WithPrivateLog 标明这一轮（这个后台任务）的内容不写进日志。会话按账号、是不是无痕对话标；派到后台的事按派它的那一轮标。
func WithPrivateLog(ctx context.Context) context.Context {
	return context.WithValue(ctx, privateLogKey{}, true)
}

// PrivateLogFrom 判断 ctx 标没标 WithPrivateLog。
func PrivateLogFrom(ctx context.Context) bool {
	private, _ := ctx.Value(privateLogKey{}).(bool)
	return private
}

// LogText 是 text 写进日志的样子：标了 WithPrivateLog 时只写有多少字。
func LogText(ctx context.Context, text string) string {
	return logText(PrivateLogFrom(ctx), text)
}

// maxLoggedRunes 是一段文字写进日志最多几个字（一句话最多几万字，整段写进去日志没法看）。定值
const maxLoggedRunes = 2000

// HeadRunes 是 text 的前 limit 个字。
func HeadRunes(text string, limit int) string {
	count := 0
	for i := range text {
		if count == limit {
			return text[:i]
		}
		count++
	}
	return text
}

func logText(private bool, text string) string {
	if !private || text == "" {
		if length := utf8.RuneCountInString(text); length > maxLoggedRunes {
			return fmt.Sprintf("%s……（一共 %d 字）", HeadRunes(text, maxLoggedRunes), length)
		}
		return text
	}
	return fmt.Sprintf("（%d 字，不写内容）", utf8.RuneCountInString(text))
}

// LogError 是 err 写进日志、追踪的样子：标了 WithPrivateLog 时只写是哪种错误，不写文字。errors.Is 照样认得出。
func LogError(ctx context.Context, err error) error {
	if err == nil || !PrivateLogFrom(ctx) {
		return err
	}
	return &unwrittenError{err: err}
}

type unwrittenError struct{ err error }

func (e *unwrittenError) Error() string { return logText(true, e.err.Error()) }
func (e *unwrittenError) Unwrap() error { return e.err }

// privateLog 判断这个会话的内容写不写进日志。
func (s *Session) privateLog() bool { return s.parts.Incognito || s.parts.Residents.separate() }

// contentFreeError 是能说清原因、又不带对话内容的错误（模型适配层交出的）：日志里不便写全文时写 LogSafe。
type contentFreeError interface {
	error
	// LogSafe 是这个错误能写进任何日志的样子：状态码、错误类型、请求编号这些，⛔ 不带服务回的说明文字（里面可能有请求的内容）
	LogSafe() string
}

// LogModelError 是模型出的错写进日志的样子：平常照写；标了 WithPrivateLog 时只写能写的部分，原因照样看得出来。
func LogModelError(ctx context.Context, err error) error {
	if err == nil || !PrivateLogFrom(ctx) {
		return err
	}
	var safe contentFreeError
	if errors.As(err, &safe) {
		return errors.New(safe.LogSafe())
	}
	for _, known := range []error{ErrRequestRejected, ErrModelRefused, ErrModelUnavailable, ErrMonthlyCapReached, ErrAccountClosed, ErrStopUnknown} {
		if errors.Is(err, known) {
			return known
		}
	}
	return fmt.Errorf("%T%w", err, LogError(ctx, err))
}
