// Package connectors 是每个账号自己接的外部服务（连接器）：在 App、网页上点「接入」，去对方那里登录、同意
// （OAuth 2.1，照 MCP 的授权规范：受保护资源的元数据 RFC 9728、授权服务器的元数据 RFC 8414、PKCE、resource 参数 RFC 8707），
// 授权按人加密存下；之后这个人打字、或者声纹认出是本人说话时，haro 用他的授权调这个服务开着的工具（实现 brain.ConnectorTools）。
// 别的账号看不到、用不到。
//
// 客户端怎么来（照 MCP 规范推荐的顺序）：服务支持 Client ID Metadata Document 时用 haro 自己公开的身份（不用登记）；
// 支持动态登记（RFC 7591）时自动登记一次、大家共用；只认事先登记的客户端的（谷歌）只能是常用服务，编号和密钥来自配置。
package connectors

import (
	"encoding/json"
	"errors"
	"time"
)

// Status 是一个连接器现在的状态（和契约的 ConnectorStatus 一致）。
type Status string

const (
	StatusConnected   Status = "connected"
	StatusPending     Status = "authorization_pending" // 还没在对方那里同意完（刚加、或中途关掉了）
	StatusDenied      Status = "authorization_denied"  // 在对方那里点了不同意
	StatusExpired     Status = "authorization_expired" // 授权过期或被撤销了
	StatusUnreachable Status = "unreachable"           // 连不上这个服务、或读不出它的工具
)

// Connector 是一个人接的一个外部服务。
type Connector struct {
	ID          string
	Person      string
	Preset      string // 常用服务的键；填地址加的为空
	Name        string // 服务自己报的名字（没连上过时是主机名）
	URL         string
	Status      Status
	Tools       []Tool // 上次连上时读的（按服务给的顺序）
	Unlisted    int    // 工具太多、没列出来的有几个
	ConnectedAt time.Time
	LastUsedAt  time.Time // haro 上次调它的工具（没调成的也算）；零值 = 没用过
	LastUsed    string    // 那次是哪个工具（Tool.Name）
	CreatedAt   time.Time
	UpdatedAt   time.Time

	prefix string
	auth   authorization
}

// LastUsedTool 是上次用的那个工具给人看的名字：服务没起名字的、后来没有了的是工具名；没用过的是空的。
func (c Connector) LastUsedTool() string {
	for _, tool := range c.Tools {
		if tool.Name == c.LastUsed && tool.Title != "" {
			return tool.Title
		}
	}
	return c.LastUsed
}

// Title 是交给模型、写日志用的名字：常用服务用 haro 起的，别的用服务自己报的。
func (c Connector) Title() string {
	if preset, ok := PresetOf(c.Preset); ok {
		return preset.Title
	}
	return c.Name
}

// address 是平常连它的哪个地址：常用服务有内容给得全的（Preset.FullURL）就用那个，别的是存着的那个。
func (c Connector) address() string {
	if preset, ok := PresetOf(c.Preset); ok && preset.FullURL != "" {
		return preset.FullURL
	}
	return c.URL
}

// Tool 是服务的一个工具。
type Tool struct {
	Name                 string
	Title                string
	Description          string
	ReadOnly             bool // 服务标了只读
	RequiresConfirmation bool // 用之前要主人确认（MCP 的标注：不是只读、又没标「不会破坏」）
	Enabled              bool
	Parameters           json.RawMessage // 服务报的原样；空 = 太大，没有存
	// Issue 是为什么没给 haro 用（空 = 没问题；关着的也算）；Changes 是给模型之前改了什么。都是读出来时按 shape.go 的规则算的
	Issue   ToolIssue
	Changes []ToolChange
	model   modelTool
}

// NeedsConfirmation 判断用这个工具之前要不要主人确认：只有服务标了只读的不用。「不会破坏」的也要 —— 发信、发帖、建日程
// 按 MCP 的规范都标成不会破坏，但主人要先点头。
func (t Tool) NeedsConfirmation() bool { return !t.ReadOnly || t.RequiresConfirmation }

// MaxPerPerson：一个账号最多接几个服务。工具一共能给模型多少个另有上限（shape.go），接得再多也用不上。来历：用户 2026-12-22 认可的默认
const MaxPerPerson = 10

// Client 是谁发起的授权（决定授权完跳回哪里；和契约的 ConnectorClient 一致）。
type Client string

const (
	ClientApp Client = "app"
	ClientWeb Client = "web"
)

// Result 是授权完跳回时告诉发起方的结果（和契约的 ConnectorCallbackResult 一致）。
type Result string

const (
	ResultConnected   Result = "connected"
	ResultDenied      Result = "denied"
	ResultUnreachable Result = "unreachable"
	ResultFailed      Result = "failed"
	ResultExpired     Result = "flow_expired"
)

// Outcome 是一次授权回调的结果：跳回哪一方、哪个连接器（state 过期时不知道，为空）。
type Outcome struct {
	Client    Client
	Connector string
	Result    Result
}

// 出错的种类（errors.Is 判断；接口按它给稳定的错误码）。
var (
	ErrNotFound = errors.New("没有这个连接器")
	ErrExists   = errors.New("这个服务已经加过了")
	ErrFull     = errors.New("接的服务太多了：先删掉用不着的")
	ErrInvalid  = errors.New("请求不对")
	// ErrAddressNotAllowed：这个账号不能自己填地址接服务
	ErrAddressNotAllowed = errors.New("这个账号只能接列出来的常用服务，不能自己填地址")
	ErrUnsupported       = errors.New("这个服务接不了")             // 只认事先登记的客户端（haro 没登记），或者授权方式 haro 不支持
	ErrUnreachable       = errors.New("连不上这个服务，或者读不出它的授权信息") // 网络、对方的元数据有问题
)
