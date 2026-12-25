package connectors

import "slices"

// PresetGmail 是谷歌邮箱的键。
const PresetGmail = "gmail"

// Preset 是 haro 列好的常用服务：地址、授权服务器、只申请哪些权限、默认开哪些工具都写在这里（一处）。
// 只认事先登记的客户端的服务（谷歌）：管理员在对方的开发者后台给 haro 登记一次，客户端编号和密钥写进服务端的配置
// （Options.Credentials，按 Key）；没配时这个服务不能添加。
type Preset struct {
	Key   string
	Title string // 交给模型、写日志用的名字（App 里显示的名字按语言另给）
	URL   string // MCP 服务的地址（存在每个人的连接器里，认是不是已经加过也看它：⛔ 不改）
	// FullURL 是同一个服务内容给得全的地址；空 = 只有 URL。读的时候先用它，对方要主人本人当场确认的那一次改用 URL（Service.callTool）。
	// 不存进库：已经接好的升级以后直接用它，不用重新接入；退回旧程序照旧用 URL
	FullURL string
	Issuer  string // 授权服务器
	Scopes  []string
	// ReadOnly：申请的权限只够读（Scopes 里没有写的权限）。这时只提供服务标了只读的工具：写的工具对方反正会拒绝，
	// 列出来只是开了也用不了的开关
	ReadOnly bool
	// AuthParams 是这个授权服务器另要的授权参数（厂商特有的写法只在这里）
	AuthParams map[string]string
	// DefaultTools 是接好后默认开着的工具（其余的主人自己开）；空 = 服务标了只读的
	DefaultTools []string
	ToolPrefix   string // 交给模型的工具名前缀
	// Private：查到的只跟本人说（brain.ToolSpec.OwnerOnly）
	Private bool
	// Unattended 是主人不在场时（盯邮箱到点去看）haro 自己能调的工具，别的一律不行（Service.ReadUnattended）；空 = 都不行
	Unattended []string
	// Sending 是主人在 App 里点了头以后替他发出去用的（发邮件）；nil = 这个服务不能替他发
	Sending *Sending
}

// Sending 是一个服务怎么替主人发：开了（Options.Sending）才向对方多申请 Scope。模型碰不到它：不列在工具里，只有 Service.SendApproved 用。
type Sending struct {
	URL   string // 有发信工具的那个地址（平常读信用的那个没有）
	Tool  string
	Scope string
	// 对方发之前会反过来要一次确认（MCP elicitation）：在 ConsentField 这一项里答 ConsentOnce（只这一次），⛔ 不答「以后都允许」
	ConsentField, ConsentOnce string
}

// Credentials 是事先登记的客户端（凭证只来自配置）。
type Credentials struct {
	ClientID     string
	ClientSecret string
}

// Presets 是全部常用服务（按显示的顺序）。
var Presets = []Preset{gmailPreset}

// gmailPreset 是谷歌官方的 Gmail MCP 服务。只申请读邮件的权限（gmail.readonly）：模型就算想发信、删信，谷歌也会拒绝。
//
// 两个地址（developers.google.com/workspace/guides/mcp-elicitation，2026-12-18 版）：
//   - /mcp/v1 工具、内容都全。个人的谷歌账号读信不用确认，客户端不声明能确认也不会少给；单位的账号由管理员定，要确认的那一次，
//     没声明能确认的客户端收到 MissingRequiredClientCapability，什么都没做。
//   - /mcp/v1self 给见不到主人的程序用：搜信只给不用确认就能看的那些，别的写明略掉了几个。
//
// 所以先问前一个，它要主人本人确认时改问后一个。⛔ 不声明能确认、不替主人答：谷歌要求确认框一定给本人看，决定不能由程序自动交。
//
// 谷歌要刷新令牌得带 access_type=offline（它不认 offline_access 这个权限），prompt=consent 让每次重新接入都发新的刷新令牌。
var gmailPreset = Preset{
	Key:        PresetGmail,
	Title:      "谷歌邮箱",
	URL:        "https://gmailmcp.googleapis.com/mcp/v1self",
	FullURL:    "https://gmailmcp.googleapis.com/mcp/v1",
	Issuer:     "https://accounts.google.com",
	Scopes:     []string{"https://www.googleapis.com/auth/gmail.readonly"},
	ReadOnly:   true,
	AuthParams: map[string]string{"access_type": "offline", "prompt": "consent"},
	// 只读的 7 个：搜会话、读会话和邮件、读草稿、读标签、读过滤规则
	DefaultTools: []string{"search_threads", "get_thread", "get_message", "list_drafts", "get_draft", "list_labels", "list_filters"},
	ToolPrefix:   "gmail",
	Private:      true,
	Unattended:   []string{"search_threads", "get_thread"},
	// 照谷歌的文档：send_message 只在推荐的地址有，发给别人之前要一次确认；gmail.send 只能发，读不了、删不了、改不了
	Sending: &Sending{URL: "https://gmailmcp.googleapis.com/mcp/v1", Tool: "send_message", Scope: "https://www.googleapis.com/auth/gmail.send",
		ConsentField: "approval_choice", ConsentOnce: "ALLOW_ONCE"},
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

// offeredTools 是这个连接器提供的工具：常用服务只申请了读的权限时只留服务标了只读的；自己填地址接的服务全都提供。
// 存的是服务报的全部工具，读出来时在这里筛（网页、App、模型、开关的检查都经这里）。
func offeredTools(presetKey string, all []Tool) []Tool {
	preset, ok := PresetOf(presetKey)
	if !ok || !preset.ReadOnly {
		return all
	}
	return slices.DeleteFunc(all, func(tool Tool) bool { return !tool.ReadOnly })
}
