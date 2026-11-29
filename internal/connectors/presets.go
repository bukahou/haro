package connectors

import "slices"

// Preset 是 haro 列好的常用服务：地址、授权服务器、只申请哪些权限、默认开哪些工具都写在这里（一处）。
// 只认事先登记的客户端的服务（谷歌）：管理员在对方的开发者后台给 haro 登记一次，客户端编号和密钥写进服务端的配置
// （Options.Credentials，按 Key）；没配时这个服务不能添加。
type Preset struct {
	Key    string
	Title  string // 交给模型、写日志用的名字（App 里显示的名字按语言另给）
	URL    string // MCP 服务的地址
	Issuer string // 授权服务器
	Scopes []string
	// AuthParams 是这个授权服务器另要的授权参数（厂商特有的写法只在这里）
	AuthParams map[string]string
	// DefaultTools 是接好后默认开着的工具（其余的主人自己开）；空 = 服务标了只读的
	DefaultTools []string
	ToolPrefix   string // 交给模型的工具名前缀
}

// Credentials 是事先登记的客户端（凭证只来自配置）。
type Credentials struct {
	ClientID     string
	ClientSecret string
}

// Presets 是全部常用服务（按显示的顺序）。
var Presets = []Preset{gmailPreset}

// gmailPreset 是谷歌官方的 Gmail MCP 服务。只申请读邮件的权限（gmail.readonly）：模型就算想发信、删信，谷歌也会拒绝。
// 用不带「中途要主人确认」（MCP elicitation）的那个地址：haro 不支持中途确认。
// 谷歌要刷新令牌得带 access_type=offline（它不认 offline_access 这个权限），prompt=consent 让每次重新接入都发新的刷新令牌。
var gmailPreset = Preset{
	Key:        "gmail",
	Title:      "谷歌邮箱",
	URL:        "https://gmailmcp.googleapis.com/mcp/v1self",
	Issuer:     "https://accounts.google.com",
	Scopes:     []string{"https://www.googleapis.com/auth/gmail.readonly"},
	AuthParams: map[string]string{"access_type": "offline", "prompt": "consent"},
	// 只读的 7 个：搜会话、读会话和邮件、读草稿、读标签、读过滤规则
	DefaultTools: []string{"search_threads", "get_thread", "get_message", "list_drafts", "get_draft", "list_labels", "list_filters"},
	ToolPrefix:   "gmail",
}

// PresetOf 是键为 key 的常用服务。
func PresetOf(key string) (Preset, bool) {
	index := slices.IndexFunc(Presets, func(preset Preset) bool { return preset.Key == key })
	if index < 0 {
		return Preset{}, false
	}
	return Presets[index], true
}

// defaultEnabled 判断这个工具接好后默认开不开。
func (p Preset) defaultEnabled(tool string, readOnly bool) bool {
	if len(p.DefaultTools) == 0 {
		return readOnly
	}
	return slices.Contains(p.DefaultTools, tool)
}
