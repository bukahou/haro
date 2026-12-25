package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/buildinfo"
)

// ServerSpec 描述一个远程的第三方 MCP 工具服务（Streamable HTTP）。
// 工具只有三种来源：进程内的（内置工具，见 builtinServer）、远程的（联网搜索、每个人的连接器）、终端的（会话里的看画面）。
type ServerSpec struct {
	Name    string            // 用于日志
	URL     string            //
	Headers map[string]string // 每个请求都带上（例如 Authorization: Bearer <密钥>；密钥放请求头而不是网址里，免得进日志）
	Client  *http.Client      // 可选；默认 http.DefaultClient
	// Authorization 给每个请求带上授权，服务不收时（401）由它换一个、SDK 重发一次（可选）
	Authorization auth.OAuthHandler
	// MaxResponseBytes 是连上加读清单、一次调用各最多收多少（解压以后算）；0 = defaultResponseBytes
	MaxResponseBytes int64
	// Consent 回答服务在做之前反过来要的确认（MCP elicitation）；nil = 不声明这项能力，服务要确认时什么都不答，这次调用是 ErrNeedsConsent
	Consent func(ctx context.Context, asked ConsentRequest) (content map[string]any, agreed bool)
}

// ErrNeedsConsent：服务要主人本人当场确认才做（MCP elicitation）。没有替他答，什么都没做。
var ErrNeedsConsent = errors.New("服务要主人本人当场确认才做，haro 不替他答：这次什么都没做")

// ConsentRequest 是服务要的一次确认：给人看的说明、要填的几项（JSON Schema）。都是服务写的。
type ConsentRequest struct {
	Message string
	Schema  json.RawMessage
}

// consentHandler 把 Consent 接成 SDK 要的样子；不是填表的那种（要去别的网址办）一律不同意。
func consentHandler(consent func(context.Context, ConsentRequest) (map[string]any, bool)) func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	if consent == nil {
		return nil
	}
	return func(ctx context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		schema, err := json.Marshal(request.Params.RequestedSchema)
		if err != nil || request.Params.Mode != "" && request.Params.Mode != "form" {
			return &mcp.ElicitResult{Action: "decline"}, nil
		}
		content, agreed := consent(ctx, ConsentRequest{Message: request.Params.Message, Schema: schema})
		if !agreed {
			return &mcp.ElicitResult{Action: "decline"}, nil
		}
		return &mcp.ElicitResult{Action: "accept", Content: content}, nil
	}
}

// MCPServer 是连上的一个 MCP 服务。
type MCPServer struct {
	name    string
	session *mcp.ClientSession
	tools   []*mcp.Tool
	// responseLimit 见 ServerSpec.MaxResponseBytes
	responseLimit int64
	// unread：工具太多、清单太大，后面的没有读
	unread bool
}

// ConnectMCPServer 连接一个远程 MCP 服务并读出它的工具清单。
func ConnectMCPServer(ctx context.Context, spec ServerSpec, logger *slog.Logger) (*MCPServer, error) {
	if spec.URL == "" {
		return nil, fmt.Errorf("工具服务 %s 没有地址", spec.Name)
	}
	httpClient := withinResponseBudget(spec.Client)
	if len(spec.Headers) > 0 {
		httpClient = withHeaders(httpClient, spec.Headers)
	}
	// 不开常驻的 SSE 推送流：只用请求-响应，省一条长连接
	options := &mcp.ClientOptions{ElicitationHandler: consentHandler(spec.Consent)}
	if spec.Consent == nil { // 不该问却问了的，也要认得出来是在要确认（见 callWithMeta），不交给 SDK 去答
		options.MultiRoundTrip = &mcp.MultiRoundTripOptions{Disabled: true}
	}
	return connectMCPWith(ctx, spec.Name, options, &mcp.StreamableClientTransport{Endpoint: spec.URL, HTTPClient: httpClient,
		DisableStandaloneSSE: true, OAuthHandler: spec.Authorization}, cmp.Or(spec.MaxResponseBytes, defaultResponseBytes), logger)
}

// 一个服务的工具清单最多读多少：分页没完没了、说明特别长的服务不能一直读下去。后面的不读，读到的照用。
const (
	// maxToolsRead、maxToolPages 是最多读几个、几页（一页一般几十到一百个）
	maxToolsRead = 1000
	maxToolPages = 100
	// defaultResponseBytes 是连上加读清单、一次调用各最多收多少（断线重连、SDK 重新读清单的都算在内）：平常几十到几百 KB。
	// 小对象多的 JSON 解出来占一百多倍的内存，清单解开以后还一直留着；几个服务撞在一起也要在服务端的内存上限（512 MiB）以内
	// （实测六个服务的清单、结果同时各 1 MB，最高约 480 MB）
	defaultResponseBytes = 1 << 20
)

// connectMCP 经 transport 连上一个 MCP 服务并读出它的工具清单。握手时报的客户端版本是程序的版本号。
func connectMCP(ctx context.Context, name string, transport mcp.Transport, responseLimit int64, logger *slog.Logger) (*MCPServer, error) {
	return connectMCPWith(ctx, name, nil, transport, responseLimit, logger)
}

func connectMCPWith(ctx context.Context, name string, options *mcp.ClientOptions, transport mcp.Transport, responseLimit int64, logger *slog.Logger) (*MCPServer, error) {
	ctx, budget := withResponseBudget(ctx, responseLimit)
	defer budget.cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "haro", Version: buildinfo.Version}, options)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("连接工具服务 %s: %w", name, budget.explain(err))
	}
	listed, unread, err := readTools(ctx, session, budget)
	if err != nil {
		session.Close()
		return nil, fmt.Errorf("读取 %s 的工具清单: %w", name, err)
	}
	if unread {
		logger.Warn("工具服务的工具太多，后面的没有读", "server", name, "read", len(listed))
	}
	logger.Info("工具服务已连接", "server", name, "tools", len(listed))
	return &MCPServer{name: name, session: session, tools: listed, unread: unread, responseLimit: responseLimit}, nil
}

// readTools 一页一页读工具清单，读完、或者读到上限（unread）为止。
func readTools(ctx context.Context, session *mcp.ClientSession, budget *responseBudget) (listed []*mcp.Tool, unread bool, err error) {
	cursor := ""
	for page := 1; ; page++ {
		before := budget.left.Load()
		result, err := session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			if budget.left.Load() <= 0 && len(listed) > 0 { // 这一页读到一半超了：前面几页照用
				return listed, true, nil
			}
			return nil, false, budget.explain(err)
		}
		for _, tool := range result.Tools {
			keepRaw(tool)
		}
		if room := maxToolsRead - len(listed); len(result.Tools) > room {
			return append(listed, result.Tools[:room]...), true, nil
		}
		listed = append(listed, result.Tools...)
		if cursor = result.NextCursor; cursor == "" {
			return listed, false, nil
		}
		left := budget.left.Load()
		if page == maxToolPages || len(listed) == maxToolsRead || left < before-left { // 剩下的不够再读这么大的一页
			return listed, true, nil
		}
	}
}

// keepRaw 把工具的参数定义换回 JSON 原文，丢掉不用的：清单一直留着，解开的样子占的内存是原文的几十倍。
func keepRaw(tool *mcp.Tool) {
	if raw, err := json.Marshal(tool.InputSchema); err == nil {
		tool.InputSchema = json.RawMessage(raw)
	}
	tool.OutputSchema = nil
}

// Tools 是服务的工具清单（连上时读的，按服务给的顺序）。
func (s *MCPServer) Tools() []*mcp.Tool { return slices.Clone(s.tools) }

// Unread 判断服务的工具是不是没有读完（太多、太大）。
func (s *MCPServer) Unread() bool { return s.unread }

// Title 是服务自己报的、给人看的名字（握手时的 serverInfo：title，没有时用 name）；都没有时为空。
func (s *MCPServer) Title() string {
	result := s.session.InitializeResult()
	if result == nil || result.ServerInfo == nil {
		return ""
	}
	if result.ServerInfo.Title != "" {
		return result.ServerInfo.Title
	}
	return result.ServerInfo.Name
}

// Tool 返回名为 name 的工具；没有时返回 nil。
func (s *MCPServer) Tool(name string) *mcp.Tool {
	for _, tool := range s.tools {
		if tool.Name == name {
			return tool
		}
	}
	return nil
}

// ToolError 是工具服务正常回应、但说这次调用出错了（参数不对、查不到……）：连接没问题，重连也没用。
// 其他错误（连不上、会话断了）不是这个类型。
type ToolError struct {
	Tool string
	Text string // 服务给的说明
}

func (e *ToolError) Error() string { return e.Text }

// SpokenToolError 是工具报的、可以直接念给主人的错误（例如额度用完）：实现 brain.SpokenError。
type SpokenToolError struct {
	ToolError
	Key    string            // 念给主人的那句话的键（brain.Phrase*）
	Values map[string]string // 填进那句话里的值
}

// Phrase 实现 brain.SpokenError。
func (e *SpokenToolError) Phrase() (string, map[string]string) { return e.Key, e.Values }

// Call 调用一个工具，返回文字结果；工具报错时返回 *ToolError（可以念给主人的是 *SpokenToolError；
// 进程内的工具说参数不对时，再包成 brain.ErrInvalidArguments，说再试也一样时包成 brain.ErrNoRetry；说要先问主人时是 *brain.ConfirmationNeeded），连接出问题时返回其他错误。
func (s *MCPServer) Call(ctx context.Context, name string, arguments map[string]any) (string, error) {
	return s.callWithMeta(ctx, name, arguments, nil)
}

func (s *MCPServer) call(ctx context.Context, name string, arguments map[string]any) (string, error) {
	return s.Call(ctx, name, arguments)
}

func (s *MCPServer) callWithMeta(ctx context.Context, name string, arguments map[string]any, meta mcp.Meta) (string, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	ctx, budget := withResponseBudget(ctx, s.responseLimit)
	defer budget.cancel()
	result, err := s.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments, Meta: meta})
	var protocol *jsonrpc.Error
	switch {
	case errors.As(err, &protocol) && protocol.Code == mcp.CodeMissingRequiredClientCapabilities, err == nil && result.NeedsInput():
		return "", ErrNeedsConsent
	case err != nil:
		return "", budget.explain(err)
	}
	if result.IsError {
		toolErr := ToolError{Tool: name, Text: contentText(result)}
		if spoken, ok := spokenIn(result.Meta); ok {
			return "", &SpokenToolError{ToolError: toolErr, Key: spoken.Phrase, Values: spoken.Values}
		}
		if needed, ok := neededIn(result.Meta); ok {
			return "", needed
		}
		if invalid, _ := result.Meta[metaInvalid].(bool); invalid {
			return "", brain.InvalidArguments(&toolErr)
		}
		if final, _ := result.Meta[metaNoRetry].(bool); final {
			return "", brain.NoRetry(&toolErr)
		}
		return "", &toolErr
	}
	return resultText(result), nil
}

// CallKnown 只带上工具清单里声明过的参数再调用：第三方服务改版删了某个可选参数时，不因多传而整个调用失败。
func (s *MCPServer) CallKnown(ctx context.Context, name string, arguments map[string]any) (string, error) {
	if s.Tool(name) != nil {
		arguments = maps.Clone(arguments)
		for _, key := range s.undeclared(name, arguments) {
			delete(arguments, key)
		}
	}
	return s.Call(ctx, name, arguments)
}

// CallWhole 要带的参数工具清单里全都声明着才调用；少了哪一项都不调，返回 *ToolError：少一项就不是主人点头的那一件（发信没有了抄送）。
func (s *MCPServer) CallWhole(ctx context.Context, name string, arguments map[string]any) (string, error) {
	if missing := s.undeclared(name, arguments); len(missing) > 0 {
		return "", &ToolError{Tool: name, Text: fmt.Sprintf("服务现在的 %s 不收 %s：没有调用", name, strings.Join(missing, "、"))}
	}
	return s.Call(ctx, name, arguments)
}

// undeclared 是 arguments 里、工具的参数定义没写的几项；没有这个工具时是全部，看不出收什么参数时当成都收。
func (s *MCPServer) undeclared(name string, arguments map[string]any) []string {
	known := map[string]bool{}
	if tool := s.Tool(name); tool != nil {
		if known = declaredProperties(tool.InputSchema); known == nil {
			return nil
		}
	}
	var missing []string
	for _, key := range slices.Sorted(maps.Keys(arguments)) {
		if !known[key] {
			missing = append(missing, key)
		}
	}
	return missing
}

// declaredProperties 读出参数 schema 里的属性名；读不出、参数还可以写在别处（anyOf、$ref……）时返回 nil（不过滤）。
func declaredProperties(schema any) map[string]bool {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil
	}
	var parsed struct {
		Properties        map[string]json.RawMessage `json:"properties"`
		AnyOf             json.RawMessage            `json:"anyOf"`
		OneOf             json.RawMessage            `json:"oneOf"`
		AllOf             json.RawMessage            `json:"allOf"`
		Ref               json.RawMessage            `json:"$ref"`
		PatternProperties json.RawMessage            `json:"patternProperties"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Properties == nil ||
		len(parsed.AnyOf)+len(parsed.OneOf)+len(parsed.AllOf)+len(parsed.Ref)+len(parsed.PatternProperties) > 0 {
		return nil
	}
	known := map[string]bool{}
	for key := range parsed.Properties {
		known[key] = true
	}
	return known
}

// Close 断开和这个服务的会话。
func (s *MCPServer) Close() error { return s.session.Close() }

// spokenIn 从结果元数据里取出「能念给主人的错误」（元数据是 JSON 解出来的，按 JSON 再解一次）。
func spokenIn(meta mcp.Meta) (spokenMeta, bool) {
	value, ok := meta[metaSpoken]
	if !ok {
		return spokenMeta{}, false
	}
	data, err := json.Marshal(value)
	var spoken spokenMeta
	if err != nil || json.Unmarshal(data, &spoken) != nil || spoken.Phrase == "" {
		return spokenMeta{}, false
	}
	return spoken, true
}

// resultText 优先用结构化结果（JSON），没有就拼接文本内容。
func resultText(result *mcp.CallToolResult) string {
	if result.StructuredContent != nil {
		if data, err := json.Marshal(result.StructuredContent); err == nil {
			return string(data)
		}
	}
	return contentText(result)
}

// contentText 拼接结果里的文本内容（出错时的说明在这里）：内嵌的文件取出里面的文字；图片这类交不了的写明有什么，
// 不让模型以为什么都没有。
func contentText(result *mcp.CallToolResult) string {
	var parts []string
	for _, content := range result.Content {
		switch content := content.(type) {
		case *mcp.TextContent:
			parts = append(parts, content.Text)
		case *mcp.EmbeddedResource:
			if content.Resource != nil && content.Resource.Text != "" {
				parts = append(parts, content.Resource.Text)
			} else {
				parts = append(parts, "（有一个附带的文件，不是文字，看不了）")
			}
		case *mcp.ResourceLink:
			parts = append(parts, "（有一个文件链接："+content.Name+"）")
		case *mcp.ImageContent:
			parts = append(parts, "（有一张图片，看不了）")
		case *mcp.AudioContent:
			parts = append(parts, "（有一段声音，听不了）")
		}
	}
	return strings.Join(parts, "\n")
}

// withHeaders 返回一个每个请求都带上 headers 的客户端（不改原客户端）。
func withHeaders(client *http.Client, headers map[string]string) *http.Client {
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone := *client
	clone.Transport = headerTransport{base: base, headers: headers}
	return &clone
}

type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t headerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	for key, value := range t.headers {
		request.Header.Set(key, value)
	}
	return t.base.RoundTrip(request)
}
