package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
)

// 远程 MCP 服务的回答有多大由对方定：一次连接、一次调用里收到的合起来算，超过就不再收。一次调用不一定只有一个请求（SDK 会断线重连、
// 重新读工具清单），所以额度跟着 ctx 走，这中间发的每个请求都从同一份里扣。

// errResponsesTooLarge 是对方的回答一共超过了额度。
var errResponsesTooLarge = errors.New("对方的回答太大")

// responseBudget 是还能收多少字节（解压以后算）；用完就取消这个 ctx，不让 SDK 接着重连。
type responseBudget struct {
	limit  int64
	left   atomic.Int64
	cancel context.CancelFunc
}

// spend 扣掉 bytes，返回还有没有剩。
func (b *responseBudget) spend(bytes int64) bool {
	if b.left.Add(-bytes) > 0 {
		return true
	}
	b.cancel()
	return false
}

type responseBudgetKey struct{}

// withResponseBudget 给这个 ctx 里发出的请求定一份额度；用完以后调用 budget.cancel。
func withResponseBudget(ctx context.Context, limit int64) (context.Context, *responseBudget) {
	ctx, cancel := context.WithCancel(ctx)
	budget := &responseBudget{limit: limit, cancel: cancel}
	budget.left.Store(limit)
	return context.WithValue(ctx, responseBudgetKey{}, budget), budget
}

// explain 在额度用完时写明是这个原因（SDK 的错误里只剩文字，认不出来）。
func (b *responseBudget) explain(err error) error {
	if err == nil || b.left.Load() > 0 {
		return err
	}
	return fmt.Errorf("%w（超过 %d MiB）：%w", errResponsesTooLarge, b.limit>>20, err)
}

// withinResponseBudget 返回一个收回答时照 ctx 里的额度扣的客户端（不改原来的；nil = http.DefaultClient）。
func withinResponseBudget(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	budgeted := *client
	if budgeted.Transport == nil {
		budgeted.Transport = http.DefaultTransport
	}
	budgeted.Transport = budgetTransport{base: budgeted.Transport}
	return &budgeted
}

// bytesPerResponse 是每个回答另外扣多少：正文再短也有收发的代价，对方不停地断开、叫客户端马上重连时，请求的个数也有上限。
const bytesPerResponse = 4 << 10

type budgetTransport struct{ base http.RoundTripper }

func (t budgetTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	budget, ok := request.Context().Value(responseBudgetKey{}).(*responseBudget)
	if !ok {
		return t.base.RoundTrip(request)
	}
	if !budget.spend(bytesPerResponse) {
		return nil, errResponsesTooLarge
	}
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = &budgetedBody{ReadCloser: response.Body, budget: budget}
	return response, nil
}

type budgetedBody struct {
	io.ReadCloser
	budget *responseBudget
}

func (b *budgetedBody) Read(p []byte) (int, error) {
	left := b.budget.left.Load()
	if left <= 0 {
		return 0, errResponsesTooLarge
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), left)])
	b.budget.spend(int64(n))
	return n, err
}
