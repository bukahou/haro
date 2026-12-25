package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/retrypolicy"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"golang.org/x/sync/singleflight"

	"github.com/bukahou/haro/internal/brain"
)

// RemoteConnection 是到一个远程 MCP 服务的连接（联网搜索、连接器共用）：用到时才连；连接出了问题
// （不是服务说这次调用有错、也不是回答太大）就丢掉会话，当次重连再试一次，之后用到时照样重连。
type RemoteConnection struct {
	spec   ServerSpec
	verify func(*MCPServer) error // 连上后核对（例如要用的工具都在）；nil = 不核对
	logger *slog.Logger

	connecting singleflight.Group // 同时要连的只连一次

	mu     sync.Mutex
	server *MCPServer // nil = 还没连上，或者断了
}

// connectTimeout 是连上一个服务（握手、读工具清单）最多等多久；定值。
const connectTimeout = 15 * time.Second

// NewRemoteConnection 建到 spec 的连接（还不连）；verify 是连上后的核对（nil = 不核对）。
func NewRemoteConnection(spec ServerSpec, verify func(*MCPServer) error, logger *slog.Logger) *RemoteConnection {
	return &RemoteConnection{spec: spec, verify: verify, logger: logger}
}

// Connected 返回连着的会话；还没连就连上（并按 verify 核对）。几处同时要时只连一次，各按自己的期限等：
// 一处等得久（后台调查）不会拖住另一处（主人在等回答）。
func (r *RemoteConnection) Connected(ctx context.Context) (*MCPServer, error) {
	if server := r.current(); server != nil {
		return server, nil
	}
	done := r.connecting.DoChan("", func() (any, error) {
		if server := r.current(); server != nil {
			return server, nil
		}
		connectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout)
		defer cancel()
		return r.connect(connectCtx)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*MCPServer), nil
	}
}

func (r *RemoteConnection) current() *MCPServer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.server
}

func (r *RemoteConnection) connect(ctx context.Context) (*MCPServer, error) {
	server, err := ConnectMCPServer(ctx, r.spec, r.logger)
	if err != nil {
		return nil, err
	}
	if r.verify != nil {
		if err := r.verify(server); err != nil {
			_ = server.Close()
			return nil, err
		}
	}
	r.mu.Lock()
	r.server = server
	r.mu.Unlock()
	return server, nil
}

// drop 丢掉断了的会话（下次用到时重连）。
func (r *RemoteConnection) drop(server *MCPServer) {
	r.mu.Lock()
	if r.server == server {
		r.server = nil
	}
	r.mu.Unlock()
	_ = server.Close()
	r.logger.Warn("和工具服务的会话断了，下次用到时重连", "server", r.spec.Name)
}

// Call 调用一个工具（只带上工具清单里声明过的参数）。连接出问题时丢掉会话；readOnly 的重连再试一次，会改东西的不重试
// （对方可能已经做了，再发一次就做两遍），交回 brain.ErrOutcomeUnknown。
// 每真的发出一次请求就调一次 sent（err 是那次的结果；nil = 不用知道）；连都没连上时请求没发出去，不调。
func (r *RemoteConnection) Call(ctx context.Context, name string, arguments map[string]any, readOnly bool, sent func(err error)) (string, error) {
	retry := retrypolicy.NewBuilder[string]().WithMaxRetries(1).
		HandleIf(func(_ string, err error) bool {
			return connectionFailed(ctx, err) && !errors.Is(err, brain.ErrOutcomeUnknown) && !errors.Is(err, errResponsesTooLarge)
		}).Build()
	return failsafe.With(retry).WithContext(ctx).Get(func() (string, error) {
		server, err := r.Connected(ctx)
		if err != nil {
			return "", fmt.Errorf("连不上 %s: %w", r.spec.Name, err)
		}
		text, err := server.CallKnown(ctx, name, arguments)
		if sent != nil {
			sent(err)
		}
		if connectionFailed(ctx, err) {
			r.drop(server)
		}
		if err != nil && !readOnly && !answered(err) { // 断线、超时、网关出错：请求可能已经到了
			return "", fmt.Errorf("%w（%w）", brain.ErrOutcomeUnknown, err)
		}
		return text, err
	})
}

// CallOnce 调用一个会改东西的工具，只发一次，连都没连上时也不重试；参数一项都不丢（MCPServer.CallWhole）。请求发出去以后没等到对方回答的
// （断线、等太久、网关出错）一律是 brain.ErrOutcomeUnknown；别的错误都是确定没做：没连上，参数对方不收，或者对方回答了说不行。
func (r *RemoteConnection) CallOnce(ctx context.Context, name string, arguments map[string]any) (string, error) {
	server, err := r.Connected(ctx)
	if err != nil {
		return "", fmt.Errorf("连不上 %s: %w", r.spec.Name, err)
	}
	text, err := server.CallWhole(ctx, name, arguments)
	if connectionFailed(ctx, err) {
		r.drop(server)
	}
	if err != nil && !answered(err) {
		return "", fmt.Errorf("%w（%w）", brain.ErrOutcomeUnknown, err)
	}
	return text, err
}

// ErrNotAuthorized 是授权没过：服务在处理之前就拒绝了（401 / 403），或者没有能用的授权、请求没发出去。什么都没做，重连也没用。
var ErrNotAuthorized = errors.New("服务没收下授权")

// answered 判断对方是不是正常回应了（只是说这次调用有错）：工具自己报的错、协议层的错误回应、参数不对、授权没过、要主人本人确认。
func answered(err error) bool {
	var toolErr *ToolError
	if errors.As(err, &toolErr) || errors.Is(err, brain.ErrInvalidArguments) || errors.Is(err, ErrNotAuthorized) || errors.Is(err, ErrNeedsConsent) {
		return true
	}
	var protocolErr *jsonrpc.Error
	return errors.As(err, &protocolErr) && !slices.Contains(sdkLocalCodes, protocolErr.Code)
}

// sdkLocalCodes 是 SDK 自己造的错误码（没送到、连接在关），类型和对方回的协议错误一样，但不是对方的回答：
// 连接正在关（-32004）、传输层没收下（-32005，断线、网关的 5xx 都是这个）。SDK 没有把它们公开成常量。
var sdkLocalCodes = []int64{-32004, -32005}

// connectionFailed 判断这次失败是不是连接出了问题：对方正常回应的错误不是，调用方自己取消、超时的也不算。
func connectionFailed(ctx context.Context, err error) bool {
	return err != nil && !answered(err) && ctx.Err() == nil
}

// Close 断开会话（没连着时什么都不做；之后用到时照样重连）。
func (r *RemoteConnection) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.server == nil {
		return nil
	}
	err := r.server.Close()
	r.server = nil
	return err
}
