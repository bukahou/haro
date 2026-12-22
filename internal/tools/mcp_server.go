package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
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
}

// MCPServer 是连上的一个 MCP 服务。
type MCPServer struct {
	name    string
	session *mcp.ClientSession
	tools   []*mcp.Tool
}

// ConnectMCPServer 连接一个远程 MCP 服务并读出它的工具清单。
func ConnectMCPServer(ctx context.Context, spec ServerSpec, logger *slog.Logger) (*MCPServer, error) {
	if spec.URL == "" {
		return nil, fmt.Errorf("工具服务 %s 没有地址", spec.Name)
	}
	httpClient := spec.Client
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if len(spec.Headers) > 0 {
		httpClient = withHeaders(httpClient, spec.Headers)
	}
	// 不开常驻的 SSE 推送流：只用请求-响应，省一条长连接
	return connectMCP(ctx, spec.Name, &mcp.StreamableClientTransport{Endpoint: spec.URL, HTTPClient: httpClient,
		DisableStandaloneSSE: true, OAuthHandler: spec.Authorization}, logger)
}

// maxToolsRead 是一个服务的工具清单最多读多少个（分页没完没了的服务不能一直读下去）。
const maxToolsRead = 1000

// connectMCP 经 transport 连上一个 MCP 服务并读出它的工具清单。握手时报的客户端版本是程序的版本号。
func connectMCP(ctx context.Context, name string, transport mcp.Transport, logger *slog.Logger) (*MCPServer, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "haro", Version: buildinfo.Version}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("连接工具服务 %s: %w", name, err)
	}
	var listed []*mcp.Tool
	for tool, err := range session.Tools(ctx, nil) { // 一页一页读完
		if err != nil {
			session.Close()
			return nil, fmt.Errorf("读取 %s 的工具清单: %w", name, err)
		}
		if listed = append(listed, tool); len(listed) == maxToolsRead {
			logger.Warn("工具服务的工具太多，后面的没有读", "server", name, "read", len(listed))
			break
		}
	}
	logger.Info("工具服务已连接", "server", name, "tools", len(listed))
	return &MCPServer{name: name, session: session, tools: listed}, nil
}

// Tools 是服务的工具清单（连上时读的，按服务给的顺序）。
func (s *MCPServer) Tools() []*mcp.Tool { return slices.Clone(s.tools) }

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
// 进程内的工具说参数不对时，再包成 brain.ErrInvalidArguments；说要先问主人时是 *brain.ConfirmationNeeded），连接出问题时返回其他错误。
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
	result, err := s.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments, Meta: meta})
	if err != nil {
		return "", err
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
		return "", &toolErr
	}
	return resultText(result), nil
}

// CallKnown 只带上工具清单里声明过的参数再调用：第三方服务改版删了某个可选参数时，不因多传而整个调用失败。
func (s *MCPServer) CallKnown(ctx context.Context, name string, arguments map[string]any) (string, error) {
	if tool := s.Tool(name); tool != nil {
		if known := declaredProperties(tool.InputSchema); known != nil {
			kept := map[string]any{}
			for key, value := range arguments {
				if known[key] {
					kept[key] = value
				}
			}
			arguments = kept
		}
	}
	return s.Call(ctx, name, arguments)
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
