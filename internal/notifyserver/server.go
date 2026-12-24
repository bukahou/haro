// Package notifyserver 是集群内的通知入口（契约 api/notify.yaml）：同一个集群里的服务拿管理员发的令牌，把出事了、恢复了交进来；怎么告诉主人在
// internal/servicealerts。
//
// 单独一个监听地址（HARO_NOTIFY_LISTEN），只有这一条路；App 的接口、终端的入口上没有它。经公网隧道进来的（带着 Cloudflare 加的头）一律当没有这条路：
// 就算哪天网关配错了，也进不来。
//
// 顺序：请求体上限、读的期限 → 按来源地址限量 → 验令牌 → 按令牌限量 → 照契约核对 → 收下。
package notifyserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	middleware "github.com/oapi-codegen/nethttp-middleware"

	"github.com/bukahou/haro/internal/notifyapi"
	"github.com/bukahou/haro/internal/ratelimit"
	"github.com/bukahou/haro/internal/servicealerts"
)

// 限量（定值）：一个地址（验令牌以前）、一个令牌各自每分钟几次；请求体多大、多久要读完；收不了时请对方过多久再来。
const (
	maxBodyBytes     = 64 << 10
	readWithin       = 10 * time.Second
	addressPerMinute = 240
	sourcePerMinute  = 60
	unavailableRetry = 60 * time.Second
)

// Caller 是认出来的来源：名字、告诉主人用哪种语言。
type Caller struct{ Name, Language string }

// ErrNotAllowed 表示令牌不对、作废了（Authenticator 返回它）；别的错当成这会儿验不了。
var ErrNotAllowed = errors.New("令牌不对，或者已经作废了")

// Authenticator 用令牌认出是哪个来源。现在是 haro 自己发的令牌（accounts.Store）；akasha 能发机器凭证以后，换掉这一处就行。
type Authenticator interface {
	AuthenticateCaller(ctx context.Context, token string) (Caller, error)
}

// Desk 收下一次通知（servicealerts.Service 实现）。
type Desk interface {
	Receive(ctx context.Context, notice servicealerts.Notice) (servicealerts.Alert, servicealerts.Result, error)
}

// Options 是入口要的东西。
type Options struct {
	Callers Authenticator
	Desk    Desk
	Logger  *slog.Logger
	// ReadWithin 是请求体多久要读完；零值 = readWithin
	ReadWithin time.Duration
}

type server struct{ opts Options }

var _ notifyapi.StrictServerInterface = (*server)(nil)

type callerKey struct{}

// NewHandler 建入口的 http.Handler；ctx 结束时停下后台清理。
func NewHandler(ctx context.Context, opts Options) (http.Handler, error) {
	opts.Logger, opts.ReadWithin = opts.Logger.With("component", "notifyserver"), cmp.Or(opts.ReadWithin, readWithin)
	spec, err := notifyapi.GetSwagger()
	if err != nil {
		return nil, fmt.Errorf("读通知入口的契约: %w", err)
	}
	spec.Servers = nil
	s := &server{opts: opts}
	strict := notifyapi.NewStrictHandlerWithOptions(s, nil, notifyapi.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeProblem(w, problem{code: notifyapi.CodeValidationFailed, detail: err.Error()})
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) { s.failed(w, err) },
	})
	validate := middleware.OapiRequestValidatorWithOptions(spec, &middleware.Options{
		Options:              openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc, MultiError: true}, // 令牌在前面验过了
		ErrorHandlerWithOpts: refused,
	})
	return s.guard(ratelimit.NewLimiter(ctx), validate(notifyapi.Handler(strict))), nil
}

// guard 是契约核对之前的几道。
func (s *server) guard(limiter *ratelimit.Limiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("CF-Connecting-IP") != "" || r.Header.Get("CF-Ray") != "" {
			s.opts.Logger.Error("有请求经公网进到了集群内的通知入口：查一下网关、隧道的配置", "remote", r.RemoteAddr)
			writeProblem(w, problem{code: notifyapi.CodeNotFound, detail: "没有这个地址"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.opts.ReadWithin)) // 测试用的 ResponseWriter 没有期限可设
		address, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			address = r.RemoteAddr
		}
		if !limiter.Allow("address|"+address, addressPerMinute) {
			tooFast(w, addressPerMinute)
			return
		}
		token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token = strings.TrimSpace(token); !found || token == "" {
			writeProblem(w, problem{code: notifyapi.CodeUnauthorized, detail: "要带令牌：Authorization: Bearer <令牌>"})
			return
		}
		caller, err := s.opts.Callers.AuthenticateCaller(r.Context(), token)
		if errors.Is(err, ErrNotAllowed) {
			s.opts.Logger.Warn("通知入口：令牌不对或者作废了", "remote", address)
			writeProblem(w, problem{code: notifyapi.CodeUnauthorized, detail: "令牌不对，或者已经作废了：请管理员在 haro 的 App 里重新发一个"})
			return
		}
		if err != nil {
			s.failed(w, fmt.Errorf("验令牌: %w", err))
			return
		}
		if !limiter.Allow("source|"+caller.Name, sourcePerMinute) {
			tooFast(w, sourcePerMinute)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, caller)))
	})
}

// SendNotice 实现 notifyapi.StrictServerInterface。
func (s *server) SendNotice(ctx context.Context, request notifyapi.SendNoticeRequestObject) (notifyapi.SendNoticeResponseObject, error) {
	caller, ok := ctx.Value(callerKey{}).(Caller)
	if !ok {
		return nil, errors.New("请求里没有来源（几道的顺序不对）")
	}
	body := request.Body
	notice := servicealerts.Notice{Source: caller.Name, Language: caller.Language, EventID: body.EventId, Recovered: body.Status == notifyapi.NoticeStatusRecovered,
		Severity: servicealerts.Severity(body.Severity), Title: body.Title, At: body.OccurredAt}
	if body.Body != nil {
		notice.Body = *body.Body
	}
	if body.Url != nil {
		notice.URL = *body.Url
	}
	alert, result, err := s.opts.Desk.Receive(ctx, notice)
	switch {
	case errors.Is(err, servicealerts.ErrNoVisibleTitle):
		return problem{code: notifyapi.CodeValidationFailed, detail: "title：" + err.Error(), fields: []field{{"/title", err.Error()}}}, nil
	case errors.Is(err, servicealerts.ErrAddress):
		return problem{code: notifyapi.CodeValidationFailed, detail: "url：" + err.Error(), fields: []field{{"/url", err.Error()}}}, nil
	case errors.Is(err, servicealerts.ErrNoOwner):
		return problem{code: notifyapi.CodeUnavailable, detail: err.Error(), retryAfter: unavailableRetry}, nil
	case err != nil:
		return nil, err
	}
	return notifyapi.SendNotice200JSONResponse{Accepted: true, Result: string(result), AlertId: alert.ID}, nil
}

func (s *server) failed(w http.ResponseWriter, err error) {
	s.opts.Logger.Error("通知入口出错：没收下", "err", err)
	writeProblem(w, problem{code: notifyapi.CodeInternal, detail: "haro 这边出错了，没收下，过一会儿再发"})
}

func tooFast(w http.ResponseWriter, perMinute int) {
	writeProblem(w, problem{code: notifyapi.CodeRateLimited, detail: "发得太快了", retryAfter: time.Duration(ratelimit.RetryAfter(perMinute)) * time.Second})
}

// refused 是照契约核对没过的。
func refused(_ context.Context, err error, w http.ResponseWriter, _ *http.Request, opts middleware.ErrorHandlerOpts) {
	var tooLarge *http.MaxBytesError
	switch {
	case opts.StatusCode == http.StatusNotFound || opts.StatusCode == http.StatusMethodNotAllowed:
		writeProblem(w, problem{code: notifyapi.CodeNotFound, detail: "没有这个地址"})
	case errors.As(err, &tooLarge):
		writeProblem(w, problem{code: notifyapi.CodeTooLarge, detail: fmt.Sprintf("请求体最多 %d KiB", maxBodyBytes>>10)})
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, io.ErrUnexpectedEOF): // 不是内容不对：路上断了
		writeProblem(w, problem{code: notifyapi.CodeUnavailable, detail: "请求体没收全，再发一次", retryAfter: time.Second})
	default:
		fields := invalidFields(err)
		detail := "请求体不是契约里的样子"
		if len(fields) > 0 {
			parts := make([]string, len(fields))
			for i, field := range fields {
				parts[i] = field.pointer + "：" + field.detail
			}
			detail = strings.Join(parts, "；")
		}
		writeProblem(w, problem{code: notifyapi.CodeValidationFailed, detail: detail, fields: fields})
	}
}

// field 是不对的一项：在哪、怎么不对。
type field struct{ pointer, detail string }

// invalidFields 从校验库交出的结构里取出是哪几项不对。
func invalidFields(err error) []field {
	var many openapi3.MultiError
	var request *openapi3filter.RequestError
	var schema *openapi3.SchemaError
	switch {
	case errors.As(err, &request) && request != err: // 外面包着一层的
		return invalidFields(request)
	case errors.As(err, &many):
		var fields []field
		for _, inner := range many {
			fields = append(fields, invalidFields(inner)...)
		}
		return fields
	case errors.As(err, &schema):
		return []field{{"/" + strings.Join(schema.JSONPointer(), "/"), schema.Reason}}
	}
	return nil
}

// problem 是没收下的一次回答（RFC 9457）。
type problem struct {
	code, detail string
	fields       []field
	retryAfter   time.Duration
}

// kinds 是每一种没收下：状态码、过一会儿原样再发有没有用。
var kinds = map[string]struct {
	status    int
	retryable bool
}{
	notifyapi.CodeUnauthorized: {http.StatusUnauthorized, false}, notifyapi.CodeValidationFailed: {http.StatusBadRequest, false},
	notifyapi.CodeTooLarge: {http.StatusRequestEntityTooLarge, false}, notifyapi.CodeRateLimited: {http.StatusTooManyRequests, true},
	notifyapi.CodeNotFound: {http.StatusNotFound, false}, notifyapi.CodeUnavailable: {http.StatusServiceUnavailable, true},
	notifyapi.CodeInternal: {http.StatusInternalServerError, true},
}

func writeProblem(w http.ResponseWriter, p problem) { _ = p.VisitSendNoticeResponse(w) }

// VisitSendNoticeResponse 实现 notifyapi.SendNoticeResponseObject。
func (p problem) VisitSendNoticeResponse(w http.ResponseWriter) error {
	kind := kinds[p.code]
	reply := notifyapi.Problem{Type: "about:blank", Title: http.StatusText(kind.status), Status: kind.status, Code: p.code, Detail: p.detail, Retryable: kind.retryable}
	if len(p.fields) > 0 {
		reply.Errors = &[]struct {
			Detail  string `json:"detail"`
			Pointer string `json:"pointer"`
		}{}
		for _, one := range p.fields {
			*reply.Errors = append(*reply.Errors, struct {
				Detail  string `json:"detail"`
				Pointer string `json:"pointer"`
			}{one.detail, one.pointer})
		}
	}
	w.Header().Set("Content-Type", "application/problem+json")
	if p.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(p.retryAfter/time.Second)))
	}
	if p.code == notifyapi.CodeUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(kind.status)
	return json.NewEncoder(w).Encode(reply)
}
