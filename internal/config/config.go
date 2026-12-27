// Package config 从环境变量读取 haro 的全部配置（通常放在一个 env 文件里，例如 haro.env，由启动脚本加载）。
// 设备名、地址一律可配，搬到树莓派只改环境变量，不改代码。
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"golang.org/x/text/language"

	"github.com/bukahou/haro/internal/realtimeproto"

	"github.com/bukahou/haro/internal/money"
)

// 前台的模型从哪来（HARO_LLM_PROVIDER）。
const (
	LLMLocal = "local" // 本机 ollama
	LLMCloud = "cloud" // 云端（接口格式见 HARO_CLOUD_LLM_API）
)

// 云端模型的接口格式。
const (
	CloudAPIOpenAI    = "openai"    // OpenAI 兼容的 /chat/completions
	CloudAPIAnthropic = "anthropic" // Claude API 的 Messages 接口（官方 Go SDK）
)

// 语音合成引擎。
const (
	TTSPiper     = "piper"      // Piper 官方 HTTP 服务：开发用（不支持情绪、只会中文）
	TTSGPTSoVITS = "gpt-sovits" // GPT-SoVITS api_v2（按情绪选参考录音，流式）
)

// 拍照用哪套底层（都是要看的时候才打开摄像头）。
const (
	CameraBackendAuto         = "auto"         // 按系统选：Linux 用 mediadevices，其余用 ffmpeg
	CameraBackendMediaDevices = "mediadevices" // pion/mediadevices，预热到曝光稳定再取帧（目前只有 Linux）
	CameraBackendFFmpeg       = "ffmpeg"       // ffmpeg 抓一帧（备用；不预热）
)

// 回答时怎么打断（HARO_BARGE_IN）。
const (
	// BargeInVoice：主人一开口就停（播放时语音前端也听人声）。要终端的麦克风有回声消除（例如 PipeWire 的 echo-cancel，
	// 见 deploy/pipewire/），否则会被自己的声音打断
	BargeInVoice = "voice"
	BargeInWake  = "wake" // 只有喊唤醒词才停（播放时语音前端只听唤醒词）
	BargeInOff   = "off"  // 不能打断：播放时麦克风上传静音
)

// FrameSize 是「宽x高」写法的分辨率配置（例如 1280x720）。
type FrameSize struct{ Width, Height int }

// UnmarshalText 解析「宽x高」；写错时报错（启动失败），不悄悄换成默认值。
func (s *FrameSize) UnmarshalText(text []byte) error {
	widthText, heightText, found := strings.Cut(string(text), "x")
	width, widthErr := strconv.Atoi(widthText)
	height, heightErr := strconv.Atoi(heightText)
	if !found || widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return fmt.Errorf("分辨率要写成「宽x高」，例如 1280x720，现在是 %q", text)
	}
	s.Width, s.Height = width, height
	return nil
}

// ClockTime 是「时:分」写法的钟点配置（24 小时制，例如 20:00）：从 0 点起多久。
type ClockTime time.Duration

// UnmarshalText 解析「时:分」；写错时报错（启动失败）。
func (c *ClockTime) UnmarshalText(text []byte) error {
	at, err := time.Parse("15:04", string(text))
	if err != nil {
		return fmt.Errorf("钟点要写成「时:分」，例如 20:00，现在是 %q", text)
	}
	*c = ClockTime(time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute)
	return nil
}

// ClockRange 是「时:分-时:分」写法的一段钟点（可以跨过半夜，例如 23:00-07:00）；写 off = 没有（零值）。
type ClockRange struct{ Start, End ClockTime }

// UnmarshalText 解析一段钟点；写错、开始和结束一样时报错（启动失败）。
func (r *ClockRange) UnmarshalText(text []byte) error {
	if string(text) == "off" {
		*r = ClockRange{}
		return nil
	}
	start, end, found := strings.Cut(string(text), "-")
	var parsed ClockRange
	if !found || parsed.Start.UnmarshalText([]byte(start)) != nil || parsed.End.UnmarshalText([]byte(end)) != nil || parsed.Start == parsed.End {
		return fmt.Errorf("一段钟点要写成「时:分-时:分」（例如 23:00-07:00），不要的话写 off，现在是 %q", text)
	}
	*r = parsed
	return nil
}

// ClockTimes 是一天里的几个钟点，「时:分」用逗号隔开（例如 09:00,20:00）；写 off = 一个都没有。
type ClockTimes []ClockTime

// UnmarshalText 解析几个钟点；写错、重复时报错（启动失败）。
func (c *ClockTimes) UnmarshalText(text []byte) error {
	if string(text) == "off" {
		*c = nil
		return nil
	}
	var times ClockTimes
	for part := range strings.SplitSeq(string(text), ",") {
		var at ClockTime
		if err := at.UnmarshalText([]byte(strings.TrimSpace(part))); err != nil || slices.Contains(times, at) {
			return fmt.Errorf("几个钟点要写成「时:分,时:分」、不重复（例如 09:00,20:00），不要的话写 off，现在是 %q", text)
		}
		times = append(times, at)
	}
	*c = times
	return nil
}

// Common 是终端和服务端都用的配置。
type Common struct {
	// RemovedSettingNotes 是环境里还写着、但已经删掉的配置项的提醒（不从环境变量读；启动时写进日志）
	RemovedSettingNotes []string
	// OTLP/HTTP 的根地址，如 http://collector:4318。标准的 OTEL_EXPORTER_OTLP_ENDPOINT（或分信号的 _TRACES_ / _METRICS_）
	// 设了时以标准的为准；都没设 = 不导出，只打日志（见 internal/telemetry）
	OTLPEndpoint string `env:"HARO_OTLP_ENDPOINT"`
}

// validateCommon 检查终端和服务端都有的配置：遥测的地址设了就要是 http(s)。
func (c Common) validateCommon() error {
	if c.OTLPEndpoint == "" {
		return nil
	}
	return requireHTTPURL("HARO_OTLP_ENDPOINT", c.OTLPEndpoint, "OTLP/HTTP 的根地址")
}

// ServerSettings 是服务端（haro-server）的配置：模型、代理、识别与语音合成服务、工具、费用、对话。
type ServerSettings struct {
	Common

	// 模型
	OllamaURL string `env:"HARO_OLLAMA_URL" envDefault:"http://127.0.0.1:11434"`
	Model     string `env:"HARO_MODEL"` // 本地（ollama）模型名：HARO_LLM_PROVIDER=local 时必须设（模型名不写在程序里）
	// 等本地模型开始回答的上限：ollama 卸掉模型后的第一句要先从磁盘载入（冷启动十几秒），不能按等云端的几秒算，
	// 否则会被当成连不上、触发熔断
	LocalLLMTimeout time.Duration `env:"HARO_LOCAL_LLM_TIMEOUT" envDefault:"30s"`
	// 追加在前台的基础规则后面（前台的定义见 internal/agents/builtin/front.md）
	ExtraSystemPrompt string `env:"HARO_SYSTEM_PROMPT"`
	// 代理定义的覆盖目录：里面同名的 *.md 替换程序里带的那份（internal/agents/builtin/）；空 = 用程序里带的
	AgentsDir string `env:"HARO_AGENTS_DIR"`
	// 主人资料：household.md（全家）+ 每人一份 *.md（开头 front matter 写 person: <声纹名字>）；空 = 不用。
	// 设了就必须是读得到的目录（挂载没成、名字拼错时起不来，不当作「没有资料」）。
	// 开着 App 的接口时只给管理员账号在 App 里没改过的时候用（internal/household）
	ProfileDir string `env:"HARO_PROFILE_DIR"`
	// 带上最近几轮对话（一问一答算一轮）；更早的压成摘要或丢掉（HARO_CONVERSATION_SUMMARY）。0 = 不按轮数截，
	// 只在上下文到了 HARO_CONTEXT_COMPACT_TOKENS 时压缩（每轮前面带着那一轮的日期和时间，隔天的话模型分得清）；
	// 模型服务不报用量的那几轮改按 6 轮截。只管语音那条对话；App 里打字的只在放不下时压缩（internal/brain/typed_context.go）
	MaxHistoryTurn int `env:"HARO_MAX_HISTORY_TURN" envDefault:"0"`
	// 一轮里请求模型带的上下文（最大的那次请求的输入 token，模型报的）到了这么多，就提前把较早的几轮移出窗口、压缩（0 = 不看）。
	// 守的是每次请求的输入低于 10 万（超过后 Claude Haiku 的单价翻五倍）：到 8 万就压，留出下一轮工具结果的余量。
	// 系统提示词、工具定义、主人资料约一万；不按轮数截时，聊上几十轮才会碰到它。App 里打字的对话也看它
	CompactContextTokens int `env:"HARO_CONTEXT_COMPACT_TOKENS" envDefault:"80000"`
	// 语音那条对话闲了这么久（最后一轮之后没人说话），就在后台同样提前压缩（0 = 不按闲置压缩；App 里打字的不因为闲着压缩）：和对话的提示词缓存
	// （HARO_CLOUD_LLM_CACHE_TTL）一样长——缓存过期后再开口，第一次请求不必带着整段旧对话按全价重新处理
	IdleCompactAfter time.Duration `env:"HARO_CONTEXT_IDLE_COMPACT" envDefault:"1h"`
	// 安静时段（按服务端的时区）：调查查完的提示音不响，等主人下次说话时告诉他；要办的到期那天的催推到它结束；提醒、日程照响。off = 没有
	QuietHours ClockRange `env:"HARO_QUIET_HOURS" envDefault:"23:00-07:00"`
	// 要主人确认的操作（提高上限、连接器里会改东西的……）问了主人之后，多久没确认就作废；不设（0）= 程序里的默认值 brain.DefaultConfirmationTimeout
	ConfirmationTimeout time.Duration `env:"HARO_CONFIRMATION_TIMEOUT"`
	// 单次工具执行最多多久（所有工具共用，包括远程 MCP）；天气这类工具在这个期限里自己分配主力和备用的时间。
	// 不设（0）= 程序里的默认值 brain.DefaultToolTimeout
	ToolTimeout time.Duration `env:"HARO_TOOL_TIMEOUT"`
	// 不经模型、直接念的固定的话（每种语言一份，JSON）；空 = 用程序里带的那份
	PhrasesFile string `env:"HARO_PHRASES_FILE"`
	// 滚动摘要：掉出最近 N 轮的对话压成摘要放进提示词；false = 直接丢掉（旧行为）
	ConversationSummary bool `env:"HARO_CONVERSATION_SUMMARY" envDefault:"true"`

	// 服务端用哪个模型：local（ollama）/ cloud（云端）。两者不自动互相顶替：云端连不上时只保留最低能力（念「连不上」和现在的时间）
	LLMProvider string `env:"HARO_LLM_PROVIDER" envDefault:"cloud"`
	// 云端的接口格式：openai（OpenAI 兼容）/ anthropic（Claude API）
	CloudLLMAPI    string `env:"HARO_CLOUD_LLM_API" envDefault:"anthropic"`
	CloudLLMURL    string `env:"HARO_CLOUD_LLM_URL"`     // openai：接口的根地址（…/v1）；anthropic：留空 = 官方地址
	CloudLLMModel  string `env:"HARO_CLOUD_LLM_MODEL"`   // 云端的模型 ID（例如 claude-haiku-5-5）
	CloudLLMAPIKey string `env:"HARO_CLOUD_LLM_API_KEY"` // openai 的凭证：无默认值，只来自环境变量
	// openai：服务端要求的工具调用编号格式（opaque / kimi / mistral；空 = 不挑格式）。按服务显式写，不按模型名猜
	CloudLLMToolCallIDs string `env:"HARO_CLOUD_LLM_TOOL_CALL_IDS"`
	// anthropic 的凭证：开发机放 key；集群里留空，用 Workload Identity Federation（ANTHROPIC_FEDERATION_* 等，取值和检查在 llm 包），
	// 不放长期密钥。⚠️ 不用 ANTHROPIC_API_KEY 这个名字：Claude Code 也读它
	AnthropicAPIKey string `env:"HARO_ANTHROPIC_API_KEY"`
	// anthropic 的回答力度（low / medium / high；思考写法是 adaptive 时还可以 xhigh / max）：聊天和摘要求快，调查多花点力气
	// （HARO_RESEARCH_EFFORT 管后台调查的两个代理：查资料的和审查结论的；在后台、主人不用等，开着思考用 xhigh）
	CloudLLMEffort string `env:"HARO_CLOUD_LLM_EFFORT" envDefault:"low"`
	ResearchEffort string `env:"HARO_RESEARCH_EFFORT" envDefault:"xhigh"`
	// 等它开始说话或调工具的上限（要大于 0）：开着思考时，「开始响应」之后还可以想很久。前台、强模型各一个
	CloudLLMOutputTimeout time.Duration `env:"HARO_CLOUD_LLM_OUTPUT_TIMEOUT" envDefault:"20s"`
	// 同上，打字时用（比上面短时按上面的）：屏幕上看得到它在想、随时能停，等得久一些
	CloudLLMTypedOutputTimeout time.Duration `env:"HARO_CLOUD_LLM_TYPED_OUTPUT_TIMEOUT" envDefault:"2m"`
	CloudLLMTimeout            time.Duration `env:"HARO_CLOUD_LLM_TIMEOUT" envDefault:"4s"` // 等云端开始响应的上限（要大于 0），超过就当连不上（正常 2 s 内开始响应）
	// 打字时一次请求从发出到写完的上限（要大于 0）：要放得下输出写满（每秒约 100 个 token）。家里说话的照 HARO_REQUEST_TIMEOUT
	CloudLLMRequestTimeout time.Duration `env:"HARO_CLOUD_LLM_REQUEST_TIMEOUT" envDefault:"5m"`
	// 每次最多输出多少 token（要大于 0）：开着思考时思考也算在里面；App 里写长文也要装得下（上限只是封顶，按实际输出计费）
	CloudMaxTokens int `env:"HARO_CLOUD_LLM_MAX_TOKENS" envDefault:"16000"`
	// anthropic 的思考：disabled（关掉）/ between_tools（Sonnet 5.5 关掉思考的写法，它不接受 disabled）/ adaptive（开着，想多少由模型按力度定；
	// 关不掉思考的模型也用它）。对话默认开着（力度 low）：关着时 Haiku 调工具前会念英文自言自语；开着第一句约晚 1 秒（前台评测）。
	// 调完工具的下一次请求带回刚才的思考（同一轮之内，见 brain.ProviderReplay）
	CloudLLMThinking string `env:"HARO_CLOUD_LLM_THINKING" envDefault:"adaptive"`
	// anthropic 的提示词缓存留多久（5m / 1h），只管云端模型的对话（后台调查一步接一步，用 5 分钟）：对话不按轮数截，
	// 隔了 5 分钟再开口就要按全价重新处理整段历史；1 小时的写缓存贵一些（输入价的 2 倍，5 分钟是 1.25 倍），一小时内回来都读得到
	CloudLLMCacheTTL string `env:"HARO_CLOUD_LLM_CACHE_TTL" envDefault:"1h"`

	// 更强的模型（可选）：按规则把几类请求交给它，其余仍用 HARO_CLOUD_LLM_MODEL；接口（HARO_CLOUD_LLM_API）与凭证和云端模型相同。
	// 空 = 不分，全部用云端模型。用在哪些地方（逗号分隔）：vision = 看摄像头画面；correction = 主人纠正、或明说要想清楚时由前台模型交给它重答；
	// research = 审查后台调查的结论（云端模型查资料、写草稿，它只核对、提出疑点，疑点退回云端模型复查；不设就不审查；
	// HARO_RESEARCH_REVIEWER=base 时改由云端模型审查）。
	// 思考写法的取值同 HARO_CLOUD_LLM_THINKING，默认开着：前台判断自己答不好时才交给它，它要比前台想得深（可以是同一个模型、开着思考）；
	// 开着思考时思考也算在每次输出的上限（HARO_STRONG_LLM_MAX_TOKENS）里。接手回答时它出错或等太久由云端模型接手，审查出错时用草稿
	StrongLLMModel string   `env:"HARO_STRONG_LLM_MODEL"`
	StrongLLMUse   []string `env:"HARO_STRONG_LLM_USE" envDefault:"vision,correction,research" envSeparator:","`
	// 力度：看画面、接手重答时主人在等。看图评测里开着思考各档认得一样准，力度越高越慢（专家看一次：medium 平均约 5 秒、最长约 7 秒，
	// xhigh 平均约 7 秒、最长约 11 秒）；审查调查结论时用 HARO_RESEARCH_EFFORT
	StrongLLMEffort   string `env:"HARO_STRONG_LLM_EFFORT" envDefault:"medium"`
	StrongLLMThinking string `env:"HARO_STRONG_LLM_THINKING" envDefault:"adaptive"`
	// 每次最多输出多少 token（要大于 0）：开着思考时思考也算在里面。看图评测里一次最多约 1,100（high）/ 1,800（xhigh）；
	// 接手重答要带着整段对话想、可能还要调工具，留出余量（上限只是封顶，按实际输出计费）
	StrongLLMMaxTokens     int           `env:"HARO_STRONG_LLM_MAX_TOKENS" envDefault:"8000"`
	StrongLLMOutputTimeout time.Duration `env:"HARO_STRONG_LLM_OUTPUT_TIMEOUT" envDefault:"60s"`
	StrongLLMTimeout       time.Duration `env:"HARO_STRONG_LLM_TIMEOUT" envDefault:"10s"` // 看画面 / 纠正时等它开始回答的上限（带图片比平时慢）
	// vision 用在哪：expert = 它当幕后专家看画面，把判断交给云端模型转述（前台始终是云端模型）；
	// takeover = 带画面的那次请求直接换它回答。都要 HARO_STRONG_LLM_USE 里有 vision
	StrongLLMVisionMode string `env:"HARO_STRONG_LLM_VISION_MODE" envDefault:"expert"`

	// 难题那一档（可选；App 里打字的对话能选，只有管理员能用）：接口（HARO_CLOUD_LLM_API）与凭证和云端模型相同。空 = 没有这一档。
	// 它出错就是出错，不换云端模型答；启动后核对一次，模型不收现在的设置、价格目录里没有它时只关掉这一档，别的照常。
	// 回答里的出处用 Claude 的引用，标到每一句（只对 HARO_CLOUD_LLM_API=anthropic 有效）
	HardLLMModel string `env:"HARO_HARD_LLM_MODEL"`
	// 力度（low / medium / high / xhigh / max）：思考总是开着（这一档的模型关不掉），想多少由它管；越高越慢、越贵
	HardLLMEffort string `env:"HARO_HARD_LLM_EFFORT" envDefault:"high"`
	// 每次最多输出多少 token（要大于 0，思考也算在里面）
	HardLLMMaxTokens int `env:"HARO_HARD_LLM_MAX_TOKENS" envDefault:"32000"`
	// 等它开始响应（长对话第一次要整段重新读）、想到写出第一段（到了照实说没答成）、一次请求从发出到写完，各最多多久（都要大于 0）
	HardLLMTimeout        time.Duration `env:"HARO_HARD_LLM_TIMEOUT" envDefault:"60s"`
	HardLLMOutputTimeout  time.Duration `env:"HARO_HARD_LLM_OUTPUT_TIMEOUT" envDefault:"5m"`
	HardLLMRequestTimeout time.Duration `env:"HARO_HARD_LLM_REQUEST_TIMEOUT" envDefault:"15m"`
	// 提示词缓存留多久（5m / 1h）：读完一份长回答再问下一句，常常过了 5 分钟
	HardLLMCacheTTL string `env:"HARO_HARD_LLM_CACHE_TTL" envDefault:"1h"`
	// 这一档每月最多花多少（默认货币；算在 HARO_MONTHLY_CAP 里，口头提高月度上限不提高它）：设了模型就必须设、要大于 0
	HardMonthlyCap float64 `env:"HARO_HARD_MONTHLY_CAP"`

	// 费用：用量账本与上限。每笔按原始币种记（服务商按美元收费），上限和念给主人的金额用默认货币，换算用每天的参考汇率；
	// 云端模型的单价来自公共的模型价格目录（启动时拉取、每天重拉，见 pricecatalog）。
	// 用量账本（SQLite 文件）：上限按账本合计，空 = 只在内存里、重启清零 ⇒ 设了月度上限（用到云端模型时必须设）就必须设它
	UsageDB string `env:"HARO_USAGE_DB"`
	// 花费、账号的库文件不见了（或是空的）、别的库里却有数据时不启动（多半是换错了卷、没拷全、还原到一半）；
	// 确实要从空的开始（例如第一次开 App 的接口）就设成 true 启动一次，之后去掉
	CreateMissingDatabases bool `env:"HARO_CREATE_MISSING_DATABASES"`
	// 默认货币（ISO 4217，例如 JPY）：费用上限、念给主人的金额都用它。跟用的人有关，没有默认值；用到云端模型时必须设
	DefaultCurrency string `env:"HARO_DEFAULT_CURRENCY"`
	// 参考汇率（欧洲央行每天公布的那份，公开、不用密钥）：地址、拉到的那份存在哪（下次拉不到时用；空 = 不存，拉不到就起不来）。
	// 默认货币就是美元时不用汇率
	ExchangeRatesURL   string `env:"HARO_EXCHANGE_RATES_URL" envDefault:"https://www.ecb.europa.eu/stats/eurofxref/eurofxref-daily.xml"`
	ExchangeRatesCache string `env:"HARO_EXCHANGE_RATES_CACHE"`
	// 模型价格目录（models.dev 的格式）：地址、取哪一家厂商的价格（目录里的 provider，和云端接口对应）、
	// 拉到的那份存在哪（下次拉不到时用；空 = 不存，拉不到就起不来）
	ModelPricesURL      string `env:"HARO_MODEL_PRICES_URL" envDefault:"https://models.dev/api.json"`
	ModelPricesProvider string `env:"HARO_MODEL_PRICES_PROVIDER" envDefault:"anthropic"`
	ModelPricesCache    string `env:"HARO_MODEL_PRICES_CACHE"`
	// 下面四个金额都是默认货币的（数值跟着币种走，所以没有默认值）。
	// 后台调查每天上限；0 / 不设 = 不限（月度上限照样管着）
	ResearchDailyCap float64 `env:"HARO_RESEARCH_DAILY_CAP"`
	// 盯着的每天上限（所有账号一起，算在每月的里面）；0 / 不设 = 不限。到了就停到第二天
	WatchDailyCap float64 `env:"HARO_WATCH_DAILY_CAP"`
	// 每月总费用上限（大模型 + 搜索）。用到云端模型时必须设、要大于 0（漏配时起不来，不悄悄不限）；
	// 真想不限就写一个足够大的数。只用本地模型（不花钱）时可以不设
	MonthlyCap float64 `env:"HARO_MONTHLY_CAP"`
	// 月度上限到了以后：主人口头确认一次提高多少（0 / 不设 = 不能口头提高，到上限就停到下个月）；
	// 判断主人要不要提高的那次小调用每天最多几次（它不受额度管，靠这个封顶；能口头提高时要大于 0）
	MonthlyRaise         float64 `env:"HARO_MONTHLY_RAISE"`
	OverBudgetDailyCalls int     `env:"HARO_OVER_BUDGET_DAILY_CALLS" envDefault:"30"`
	SearchDailyCredits   int     `env:"HARO_SEARCH_DAILY_CREDITS" envDefault:"30"` // 搜索积分每天上限（封在 Tavily 免费额度内）；0 = 不限
	SearchCreditUSD      float64 `env:"HARO_SEARCH_CREDIT_USD"`                    // 每个搜索积分的美元价；0 = 免费额度内
	// 每天的搜索积分用完以后，改用 Claude 自己的联网搜索、读网页（按钱算，算进每月的上限；HARO_CLOUD_LLM_API=anthropic 时才有）；
	// false = 用完了就搜不了，等第二天
	SearchOverflow bool `env:"HARO_SEARCH_OVERFLOW" envDefault:"true"`

	// 语音识别：haro-asr 单独运行（模型等配置见 ASRSettings），服务端只认它的地址
	ASRURL string `env:"HARO_ASR_URL"` // 流式转写服务的根地址（协议照 OpenAI Realtime 的转写会话），例如 http://127.0.0.1:59126

	// 工具（见 docs/architecture.md）：内置的按组开关（逗号分隔，组名见 ToolGroups；不设 = 全开，none = 一个都不要）。
	// 外部的 MCP 服务由每个人在 App 里自己接（连接器，见下面），不在配置里列
	ToolGroups []string `env:"HARO_TOOLS" envSeparator:","`

	// 连接器（internal/connectors）：每个账号在 App、网页上自己接的外部服务（MCP），授权按人加密存。
	// 设了 HARO_CONNECTOR_KEY 才开，要开着 App 的接口（对方授权完回到它的公网地址）。凭证都没有默认值，只来自环境变量（K8s Secret）
	// 日历订阅的地址（每个人自己打开才有）也用这把密钥加密，没设也就没有订阅
	ConnectorKey string `env:"HARO_CONNECTOR_KEY"` // 加密授权的密钥：32 字节随机数的 base64（例如 openssl rand -base64 32）
	ConnectorsDB string `env:"HARO_CONNECTORS_DB"` // 连接器的库（SQLite 文件；镜像里定好了）；开了连接器就必须设
	// 常用服务「谷歌邮箱」要事先在谷歌登记的 OAuth 客户端（两个都设才能添加；不设 = 列表里显示还没登记）
	ConnectorGmailClientID     string `env:"HARO_CONNECTOR_GMAIL_CLIENT_ID"`
	ConnectorGmailClientSecret string `env:"HARO_CONNECTOR_GMAIL_CLIENT_SECRET"`
	// 替主人发邮件（haro 只起草，主人在 App 里点了才发）：接入谷歌邮箱时多申请「发信」一项权限（gmail.send）。
	// 要先在谷歌后台的「数据访问」里加上这一项再开：没登记就申请的，谷歌会多出警告页、或者直接拦下来，接入、重新接入都可能不成
	ConnectorGmailSend bool `env:"HARO_CONNECTOR_GMAIL_SEND" envDefault:"false"`

	// App 的接口（/api/v1/...，契约 api/openapi.yaml）：设了 HARO_APP_PUBLIC_URL 才开。登录经 haro 后端代理 akasha（OIDC，机密客户端），
	// App 不直接调 akasha。下面的地址、凭证都跟部署有关，没有默认值；凭证只来自环境变量（K8s Secret）
	AppPublicURL string `env:"HARO_APP_PUBLIC_URL"` // 公网上 App 连的根地址（例如 https://haro.example.com），登录回调 = 它 + /api/v1/auth/oidc/callback
	AccountsDB   string `env:"HARO_ACCOUNTS_DB"`    // 账号库（SQLite 文件）
	// ExportsDir 是「导出全部数据」做好的压缩包放在哪（数据盘上单独的一个目录，留 24 小时）；空 = 不开导出
	ExportsDir     string `env:"HARO_EXPORTS_DIR"`
	AttachmentsDir string `env:"HARO_ATTACHMENTS_DIR"` // App 里发的图片、小票的原图存在哪（目录）；空 = 不收图片
	ExpensesDB     string `env:"HARO_EXPENSES_DB"`     // 记账（主人自己的账目、小票）：SQLite 文件路径；空 = 没有记账。要 HARO_ATTACHMENTS_DIR 存小票的原图
	// 删掉的东西留多少天再彻底删（这期间能找回）：哪一类:几天。只写账目（expense）这一类：对话、日程、要办的、记忆、背景跟着它一样久（KeepRemoved），写了别的类别不认
	DeletedKeepDays map[string]int `env:"HARO_DELETED_KEEP_DAYS" envDefault:"expense:30"`

	OIDCIssuer       string `env:"HARO_OIDC_ISSUER"`                        // akasha 的 issuer
	OIDCClientID     string `env:"HARO_OIDC_CLIENT_ID"`                     // 在 akasha 注册的 haro 客户端
	OIDCClientSecret string `env:"HARO_OIDC_CLIENT_SECRET"`                 // 凭证
	OIDCCookieSecret string `env:"HARO_OIDC_COOKIE_SECRET"`                 // 给登录流程的状态 cookie 签名（凭证，至少 32 个字符）
	AppWebURL        string `env:"HARO_APP_WEB_URL"`                        // 网页版的公开根地址（例如 https://haro-web.example.com）：放行它跨域调接口、登录完回它；空 = 没有网页版
	AdminSubject     string `env:"HARO_ADMIN_SUBJECT"`                      // 管理员在 akasha 的 sub（信任的根）；不知道时先空着，第一次登录的日志里有
	AdminPerson      string `env:"HARO_ADMIN_PERSON"`                       // 管理员原来的声纹名（现有的对话、记忆按它存）；设了 HARO_ADMIN_SUBJECT 就必须设
	AdminName        string `env:"HARO_ADMIN_NAME"`                         // 管理员的显示名；空 = 用声纹名
	AppMinVersion    string `env:"HARO_APP_MIN_VERSION" envDefault:"0.0.0"` // 支持的最低 App 版本（更旧时 App 提示更新）
	PrivacyContact   string `env:"HARO_PRIVACY_CONTACT"`                    // 隐私政策里写的联系邮箱（公开，不是凭证）；空 = 正文写请联系管理员
	// 隐私政策里写的、App 和网页的流量经过的网络服务（隧道、CDN 的名字，例如 Cloudflare）；空 = 没有，不写
	PrivacyNetworkService string `env:"HARO_PRIVACY_NETWORK_SERVICE"`
	AppMonthlyCapList     string `env:"HARO_APP_MONTHLY_CAP_OPTIONS"` // 管理员给账号 / 终端定月上限时的可选档位（默认货币，逗号分隔）；空 = 没有档位
	NotesDB               string `env:"HARO_NOTES_DB"`                // 记事与记忆（v10：记事已并进记忆）、提醒、日历、要办的的存储：SQLite 文件路径（服务端直接连）
	// 列出记忆、没法按意思找时交给模型挑的最多条数（新的在前）；超过时结果里写明一共几条、只给了几条
	NotesListLimit int `env:"HARO_NOTES_LIST_LIMIT" envDefault:"200"`

	// 对话里记日程、主人没说要不要提醒时按默认补（App 手动新建时用同一套）：有钟点的提前多久，不到这么久就开始的改成开始时；
	// 全天的在前几天的几点
	DefaultAlertLead       time.Duration `env:"HARO_DEFAULT_ALERT_LEAD" envDefault:"1h"`
	DefaultAllDayAlertDays int           `env:"HARO_DEFAULT_ALL_DAY_ALERT_DAYS" envDefault:"1"`
	DefaultAllDayAlertTime ClockTime     `env:"HARO_DEFAULT_ALL_DAY_ALERT_TIME" envDefault:"20:00"`
	// 记、改日程时找时间撞上的：重复的往后看几天、最多列几条
	CalendarConflictDays  int `env:"HARO_CALENDAR_CONFLICT_DAYS" envDefault:"60"`
	CalendarConflictLimit int `env:"HARO_CALENDAR_CONFLICT_LIMIT" envDefault:"3"`
	// 要办的：到期那天还没办的几点说一声（按服务端的时区，几件并成一句）；落在安静时段的推到它结束，推到第二天的不说。off = 不说
	TodoNagTimes ClockTimes `env:"HARO_TODO_NAG_TIMES" envDefault:"09:00,20:00"`
	// 长期记忆按意思找（v10）：OpenAI 兼容的嵌入接口的根（集群里是 Text Embeddings Inference，例如 http://host/v1）。
	// 不设 = 不按意思找（照样能记、列、忘、恢复；「查」只给最近记的，以前的对话查不了）。环境相关：没有默认值
	EmbeddingURL    string `env:"HARO_EMBEDDING_URL"`
	EmbeddingModel  string `env:"HARO_EMBEDDING_MODEL"`   // 设了 HARO_EMBEDDING_URL 就必须设（模型名不写在程序里）
	EmbeddingAPIKey string `env:"HARO_EMBEDDING_API_KEY"` // 云端的嵌入服务才要（凭证：无默认值，只来自环境变量）
	// 模型要求的前缀（跟着模型走，所以没有默认值）：e5 系列问句加「query: 」、被检索的内容加「passage: 」；不设 = 不加
	EmbeddingQueryPrefix    string `env:"HARO_EMBEDDING_QUERY_PREFIX"`
	EmbeddingDocumentPrefix string `env:"HARO_EMBEDDING_DOCUMENT_PREFIX"`
	// 联网搜索：Tavily 官方远程 MCP。密钥不设 = 不提供联网搜索（凭证：无默认值，只来自环境变量）
	TavilyAPIKey string `env:"HARO_TAVILY_API_KEY"`
	TavilyMCPURL string `env:"HARO_TAVILY_MCP_URL" envDefault:"https://mcp.tavily.com/mcp/"`
	// 后台调查（有搜索时才有，只用云端模型）：任务账本、每个任务的上限。上限不能是负数，不设（0）= 程序里的默认值：
	// 时限、搜索次数、token 在 research.DefaultLimits，轮数是代理定义 research（internal/agents/builtin/research.md）的 max_steps，
	// 每次输出上限是两个代理定义的 max_output_tokens，审查的时限是代理定义 research_review 的 timeout
	ResearchDB             string        `env:"HARO_RESEARCH_DB"`              // 任务账本（SQLite）；空 = 只在内存里
	ResearchTimeout        time.Duration `env:"HARO_RESEARCH_TIMEOUT"`         // 搜索阶段最多多久
	ResearchMaxRounds      int           `env:"HARO_RESEARCH_MAX_ROUNDS"`      // 搜索阶段最多请求模型几轮（搜一次、读一次各占一轮）
	ResearchMaxSearches    int           `env:"HARO_RESEARCH_MAX_SEARCHES"`    // 最多搜几次
	ResearchMaxTokens      int           `env:"HARO_RESEARCH_MAX_TOKENS"`      // 累计 token 上限
	ResearchMaxCallTokens  int           `env:"HARO_RESEARCH_MAX_CALL_TOKENS"` // 一次请求带的上下文上限（到了就用已有资料写结论）
	ResearchWriteUpTimeout time.Duration `env:"HARO_RESEARCH_WRITEUP_TIMEOUT"` // 到上限后写结论最多多久
	ResearchRecheckTimeout time.Duration `env:"HARO_RESEARCH_RECHECK_TIMEOUT"` // 审查提出疑点后复查最多多久
	ResearchReviewTimeout  time.Duration `env:"HARO_RESEARCH_REVIEW_TIMEOUT"`  // 审一次最多多久
	// 两个调查代理每次请求最多输出多少 token（开着思考时思考也算在里面）
	ResearchMaxOutputTokens int `env:"HARO_RESEARCH_MAX_OUTPUT_TOKENS"`
	// 两个调查代理的思考写法（取值同 HARO_CLOUD_LLM_THINKING；两个代理用同一种，审查用更强的模型时要是它也认的写法）。
	// 力度是 HARO_RESEARCH_EFFORT。开着思考查得更细（读的网页更多、会交代来源之间的出入）
	ResearchThinking string `env:"HARO_RESEARCH_THINKING" envDefault:"adaptive"`
	// 审查用哪个模型：base = 云端模型（HARO_CLOUD_LLM_MODEL），strong = 更强的模型（HARO_STRONG_LLM_MODEL）。
	// 有没有审查看 HARO_STRONG_LLM_USE 有没有 research（见 ResearchReviewed）
	ResearchReviewer string `env:"HARO_RESEARCH_REVIEWER" envDefault:"base"`
	// 天气：Open-Meteo 公开接口，不用密钥。家的位置：「纬度,经度」（只放在配置里，不进代码），
	// 或 "ip"（按家里的公网 IP 推定，城市级）；不设 = 查天气时必须说地名
	// 告诉模型哪个国家的节假日（今天、明天是节假日时每轮附一行）：ISO 3166-1 两位代码（例如 JP，支持的见 internal/holidays）；
	// 空 = 不告诉。跟部署的地方有关，没有默认值。开着 App 的接口时，它和 HARO_WEATHER_HOME 只给管理员账号在 App 里没设过的时候用
	Holidays            string `env:"HARO_HOLIDAYS"`
	WeatherHome         string `env:"HARO_WEATHER_HOME"`
	WeatherHomeName     string `env:"HARO_WEATHER_HOME_NAME"`                                         // 家的名字；空 = 坐标时不写名字，IP 定位时用城市名
	WeatherIPLocateURL  string `env:"HARO_WEATHER_IP_LOCATE_URL" envDefault:"https://ipinfo.io/json"` // IP 定位服务（HTTPS，不用密钥）
	WeatherForecastURL  string `env:"HARO_WEATHER_FORECAST_URL" envDefault:"https://api.open-meteo.com/v1/forecast"`
	WeatherGeocodingURL string `env:"HARO_WEATHER_GEOCODING_URL" envDefault:"https://geocoding-api.open-meteo.com/v1/search"`
	// 按地名找坐标时用的语言（地名库返回的名字用这种语言写）：ISO 639 的小写语言代码，例如 ja、en（启动时按语言代码表检查；
	// 写错时地名库不报错、只是改用英文或当地的名字）。跟部署的地方有关，没有默认值：不设 = 地名库默认的语言（英文）
	WeatherGeocodingLanguage string `env:"HARO_WEATHER_GEOCODING_LANGUAGE"`
	// Open-Meteo 查不到时的备用：jma = 日本气象厅网站的数据（只覆盖日本、按地区；地区按坐标自动找：
	// 国土地理院的地址反查 + 气象厅的地区表，所以要查的坐标也会发给国土地理院）。跟部署的地方有关，没有默认值：不设或 none = 不用备用
	WeatherBackup             string `env:"HARO_WEATHER_BACKUP"`
	WeatherJMAURL             string `env:"HARO_WEATHER_JMA_URL" envDefault:"https://www.jma.go.jp/bosai"`
	WeatherReverseGeocoderURL string `env:"HARO_WEATHER_REVERSE_GEOCODER_URL" envDefault:"https://mreversegeocoder.gsi.go.jp/reverse-geocoder/LonLatToAddress"`

	// 语音合成：HARO_TTS 选引擎；服务都单独运行，服务端只认地址
	TTS        string        `env:"HARO_TTS" envDefault:"gpt-sovits"`  // piper / gpt-sovits
	TTSURL     string        `env:"HARO_TTS_URL"`                      // 语音合成服务的根地址（必填）
	TTSTimeout time.Duration `env:"HARO_TTS_TIMEOUT" envDefault:"30s"` // 单句合成（含边收边播）的超时（要大于 0）
	// gpt-sovits：参考录音在服务那台机器上的目录；声音文件（各情绪的参考录音名与文字）；流式档位（2 = 中等，R-2）
	TTSRefDir        string `env:"HARO_TTS_REF_DIR"`
	TTSVoiceFile     string `env:"HARO_TTS_VOICE_FILE"`
	TTSStreamingMode int    `env:"HARO_TTS_STREAMING_MODE" envDefault:"2"`

	// 性格档案：目录下的 *.json；不设目录 = 不分性格（只用基础提示词）
	PersonasDir     string        `env:"HARO_PERSONAS_DIR"`
	PersonaDefault  string        `env:"HARO_PERSONA_DEFAULT" envDefault:"buddy"`  // 没记过当前性格时用哪个（ID；不在性格档案里就起不来）
	PersonaState    string        `env:"HARO_PERSONA_STATE"`                       // 记住上次选的性格的文件（按账号各一份，见 internal/persona）；空 = 重启回到默认
	ConversationsDB string        `env:"HARO_CONVERSATIONS_DB"`                    // 对话库（SQLite 文件）：对话跟人走；空 = 只在内存里（服务端重启就没了）
	WakeArbitration time.Duration `env:"HARO_WAKE_ARBITRATION" envDefault:"300ms"` // 多台终端同时听到唤醒词时等多久再选一台；0 = 不仲裁

	// 切句
	// 切句的长短按会念出来的词数算（中文一个汉字算一个词，英文一个单词算一个）；变量名沿用以前按字数算时的
	FirstSegmentMinRunes int `env:"HARO_FIRST_SEGMENT_MIN_RUNES" envDefault:"4"` // 0 = 第一句不在逗号处提前切
	MaxSegmentRunes      int `env:"HARO_MAX_SEGMENT_RUNES" envDefault:"40"`      // 超过这么多词还没断开就切（要大于 0）

	// 终端 ↔ 服务端：默认都在本机，服务端只监听本机；终端在别的机器上时改监听地址（只在可信网络里）
	ServerListen string `env:"HARO_SERVER_LISTEN" envDefault:"127.0.0.1:59130"` // haro-server 监听地址（局域网的入口）
	// 局域网的入口要不要设备凭证。默认不要：没配对的旧终端照旧能连、能登记声纹，归管理员账号。打开以后和公网的入口一样，只收配对过的终端；
	// 盯邮箱也要它开着（家里谁的设备都能连的时候，能混进声纹、冒充主人问信的内容）。打开之前先把家里的终端都配对（haro -pair）
	TerminalCredentialRequired bool `env:"HARO_TERMINAL_CREDENTIAL_REQUIRED" envDefault:"false"`
	// 公网的入口（例如 :59131；空 = 不开）：公网的路由只指它。这里语音连接、登记声纹都要设备凭证；登记终端、App 的接口照常
	PublicListen string `env:"HARO_PUBLIC_LISTEN"`
	// NotifyListen 是集群内的通知入口单独的监听地址：同一个集群里的服务（例如监控）拿管理员在 App 里发的令牌，把出事了、恢复了交进来，由 haro 去找管理员。
	// 只给集群里连：⛔ 不接公网的网关、隧道。空 = 不开。要 App 的接口（令牌在那里发）
	NotifyListen string `env:"HARO_NOTIFY_LISTEN"`
	// 一个账号同时连着几台终端（管理员不限）；0 = 不限
	TerminalMaxOnline int `env:"HARO_TERMINAL_MAX_ONLINE" envDefault:"3"`
	// 新建的匿名账号（终端批准、终端带邀请码登记时建的）的月上限（默认货币），建的时候就定下；0 = 不单独定，用 HARO_MEMBER_MONTHLY_CAP
	TerminalMonthlyCap float64 `env:"HARO_TERMINAL_MONTHLY_CAP" envDefault:"0"`
	// 没单独定过上限的账号（受邀的、匿名的；管理员不受限）每月最多花多少（默认货币；0 = 不设，靠全局的上限兜底）
	MemberMonthlyCap float64 `env:"HARO_MEMBER_MONTHLY_CAP" envDefault:"1000"`
	// 匿名账号的终端都这么多天没连过就软删除（30 天后彻底删）；0 = 不清
	AnonymousIdleDays int `env:"HARO_ANONYMOUS_IDLE_DAYS" envDefault:"90"`

	// 其他：普通 HTTP 请求、每次模型请求的总期限（要大于 0）
	RequestTimeout time.Duration `env:"HARO_REQUEST_TIMEOUT" envDefault:"120s"`
}

// TerminalSettings 是终端（haro）的配置：说完判断与唤醒、设备、服务端地址。
type TerminalSettings struct {
	Common

	// 说完判断与 VAD（每次打开识别流时随 session.update 交给 haro-asr）
	// 说完判断：semantic_vad（默认，Smart Turn 判断语气；haro-asr 要配了 HARO_TURN_MODEL）/ server_vad（只等静音 HARO_VAD_SILENCE）
	TurnDetection string `env:"HARO_TURN_DETECTION" envDefault:"semantic_vad"`
	TurnEagerness string `env:"HARO_TURN_EAGERNESS" envDefault:"auto"` // semantic_vad：low / auto / high，判定没说完后最长等多久（数值见 asrserver.Timing）
	// 语音概率门槛（0–1）、server_vad 时静音持续多久算说完：不设（0）= 不交给 haro-asr，用它的默认值
	// （asrserver.Timing 的 VADThreshold、VADSilence，默认值和实测的来历只在那里写）
	VADThreshold float64       `env:"HARO_VAD_THRESHOLD"`
	VADSilence   time.Duration `env:"HARO_VAD_SILENCE"`
	VADPrefix    time.Duration `env:"HARO_VAD_PREFIX" envDefault:"300ms"` // 识别时带上语音开始前的这段（定值，没有单独实测）
	EchoGuard    time.Duration `env:"HARO_ECHO_GUARD" envDefault:"300ms"` // 播完后再静音这么久才恢复收音（实测音箱的余音会被当成一句话；300 ms 是定值）；0 = 不等

	// 唤醒词（唯一的对话方式）。唤醒词本身只在 haro-asr 的关键词文件里写一处：终端从服务端拿（session.updated）
	// 对话窗口：回答播完后安静这么久就休眠，休眠时说一声。醒着时的话都算叫醒的人（不再每句比对声纹），
	// 窗口越长、外放的声音越容易被当成主人说的；20 秒又太快（接着问时已经睡了），取 25 秒
	WakeIdle time.Duration `env:"HARO_WAKE_IDLE" envDefault:"25s"`
	BargeIn  string        `env:"HARO_BARGE_IN" envDefault:"wake"` // 回答时怎么打断：voice / wake / off（见 BargeInVoice 等）

	// 硬件
	// 设备一律自动检测（规则见 internal/terminal/device_rules.go）；只在要手动指定时才设，值是各系统自己的设备 ID
	AudioSource  string `env:"HARO_AUDIO_SOURCE"`  // 空 = 自动：跟系统默认，但跳过蓝牙麦克风
	AudioSink    string `env:"HARO_AUDIO_SINK"`    // 空 = 跟系统默认（蓝牙重连后自动接回）
	CameraDevice string `env:"HARO_CAMERA_DEVICE"` // 空 = 自动找；none = 不用摄像头
	// 终端的提示音：目录里放 offline.wav、online.wav、sleep.wav、notice.wav、reminder.wav、failure.wav（16 bit PCM，缺哪个就用内置的）；不设 = 内置的不含人声的提示音。
	// 设了就必须是读得到的目录（挂载没成、名字拼错时起不来，不悄悄全用内置的）
	TonesDir string `env:"HARO_TONES_DIR"`
	// 拍照用哪套底层：auto / mediadevices / ffmpeg
	CameraBackend string `env:"HARO_CAMERA_BACKEND" envDefault:"auto"`
	// 想向摄像头要的分辨率；摄像头没有它时，改要宽度够的里面最小的（都不够宽就要最大的）
	CameraSize FrameSize `env:"HARO_CAMERA_SIZE" envDefault:"1280x720"`
	// 送给模型的画面最大宽度（要大于 0）：画面更宽就缩到这么宽，更窄就原样送（不放大）。1280×720 约 1,200 token，640×480 约 400
	FrameWidth int `env:"HARO_FRAME_WIDTH" envDefault:"1280"`

	ServerURL string `env:"HARO_SERVER_URL" envDefault:"http://127.0.0.1:59130"` // 终端连服务端的地址
	// 设备凭证（haro -pair 配对后存下的）放在哪；空 = ~/.config/haro/device-credential。没有这个文件 = 没配对（过渡期照旧能连）
	DeviceCredentialFile string `env:"HARO_DEVICE_CREDENTIAL_FILE"`
}

// DeviceCredentialPath 是设备凭证的文件：HARO_DEVICE_CREDENTIAL_FILE，没设时在用户的配置目录下。
func (s TerminalSettings) DeviceCredentialPath() (string, error) {
	if s.DeviceCredentialFile != "" {
		return s.DeviceCredentialFile, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("找不到用户的配置目录（设 HARO_DEVICE_CREDENTIAL_FILE）: %w", err)
	}
	return filepath.Join(dir, "haro", "device-credential"), nil
}

// parseSettings 从环境变量读出一种配置，并记下环境里还写着、但已经删掉的配置项（提醒记在 RemovedSettingNotes 里）。
func parseSettings[T interface {
	*ServerSettings | *TerminalSettings
}](settings T, common *Common, side settingSide) error {
	if err := env.Parse(settings); err != nil {
		return err
	}
	notes, err := checkRemovedSettings(os.LookupEnv, side)
	common.RemovedSettingNotes = append(notes, unknownSettingNotes(os.Environ())...)
	return err
}

// LoadBrainSettings 读取并校验服务端（haro-server）的配置。
func LoadBrainSettings() (ServerSettings, error) {
	var settings ServerSettings
	if err := parseSettings(&settings, &settings.Common, serverSide); err != nil {
		return settings, err
	}
	return settings, settings.validateBrain()
}

// LoadTerminalSettings 读取并校验终端（haro）的配置。
func LoadTerminalSettings() (TerminalSettings, error) {
	var settings TerminalSettings
	if err := parseSettings(&settings, &settings.Common, terminalSide); err != nil {
		return settings, err
	}
	return settings, settings.validateTerminal()
}

// TurnDetectionSettings 是交给 haro-asr 的说完判断（每次打开识别流时随 session.update 发出）。
// 门槛、静音时长没设（0）时不带，由 haro-asr 用它自己的默认值。
func (settings TerminalSettings) TurnDetectionSettings() realtimeproto.TurnDetection {
	interrupt := settings.BargeIn == BargeInVoice
	return realtimeproto.TurnDetection{Type: settings.TurnDetection, Eagerness: settings.TurnEagerness,
		Threshold: settings.VADThreshold, SilenceDurationMs: int(settings.VADSilence.Milliseconds()),
		PrefixPaddingMs: int(settings.VADPrefix.Milliseconds()), InterruptResponse: &interrupt}
}

func (settings TerminalSettings) validateTerminal() error {
	if err := settings.validateCommon(); err != nil {
		return err
	}
	if err := settings.TurnDetectionSettings().Validate(); err != nil { // 取值只在 realtimeproto 定义一处，haro-asr 收到时也按它查
		return fmt.Errorf("说完判断的配置（HARO_TURN_DETECTION、HARO_TURN_EAGERNESS、HARO_VAD_THRESHOLD、HARO_VAD_SILENCE、HARO_VAD_PREFIX）：%w", err)
	}
	if settings.WakeIdle <= 0 {
		return fmt.Errorf("HARO_WAKE_IDLE 要大于 0（回答播完后安静多久就休眠），现在是 %v", settings.WakeIdle)
	}
	switch settings.BargeIn {
	case BargeInVoice, BargeInWake, BargeInOff:
	default:
		return fmt.Errorf("HARO_BARGE_IN 只能是 %s、%s 或 %s（以前的 true 现在写 %s，false 写 %s），现在是 %q",
			BargeInVoice, BargeInWake, BargeInOff, BargeInWake, BargeInOff, settings.BargeIn)
	}
	if err := errors.Join(notNegative("HARO_ECHO_GUARD", settings.EchoGuard), positive("HARO_FRAME_WIDTH", settings.FrameWidth)); err != nil {
		return err
	}
	switch settings.CameraBackend {
	case CameraBackendAuto, CameraBackendMediaDevices, CameraBackendFFmpeg:
	default:
		return fmt.Errorf("HARO_CAMERA_BACKEND 只能是 %s、%s 或 %s，现在是 %q", CameraBackendAuto, CameraBackendMediaDevices,
			CameraBackendFFmpeg, settings.CameraBackend)
	}
	if err := optionalDir("HARO_TONES_DIR", settings.TonesDir); err != nil {
		return err
	}
	// 对话（WebSocket）和登记声纹（HTTP）都按这个地址连：要是 http(s)
	return requireHTTPURL("HARO_SERVER_URL", settings.ServerURL, "haro-server 的地址，例如 http://127.0.0.1:59130")
}

// validateBrain 校验服务端的配置。判断说完、唤醒词要用到的模型由服务端（haro-asr）加载，所以也在这里看。
func (settings ServerSettings) validateBrain() error {
	for _, validate := range []func() error{settings.validateCommon, settings.validateSpeech, settings.validateModels,
		settings.validateSpending, settings.validateWeather, settings.validateStorage, settings.validateCalendar, settings.validateConversation,
		settings.validateResearch, settings.validateListen, settings.validateToolGroups, settings.validateAppAPI, settings.validateConnectors} {
		if err := validate(); err != nil {
			return err
		}
	}
	return nil
}

// validateSpeech 检查语音合成和语音识别服务、切句。
func (settings ServerSettings) validateSpeech() error {
	if err := requireHTTPURL("HARO_TTS_URL", settings.TTSURL, "语音合成服务的地址；Piper 也要自己先运行起来，例如 python -m piper.http_server"); err != nil {
		return err
	}
	switch settings.TTS {
	case TTSPiper:
	case TTSGPTSoVITS:
		if settings.TTSRefDir == "" || settings.TTSVoiceFile == "" {
			return fmt.Errorf("HARO_TTS=gpt-sovits 时必须设 HARO_TTS_REF_DIR 和 HARO_TTS_VOICE_FILE")
		}
		if settings.TTSStreamingMode < 0 || settings.TTSStreamingMode > 3 {
			return fmt.Errorf("HARO_TTS_STREAMING_MODE 只能是 0–3，现在是 %d", settings.TTSStreamingMode)
		}
	default:
		return fmt.Errorf("HARO_TTS 只能是 %s 或 %s，现在是 %q", TTSPiper, TTSGPTSoVITS, settings.TTS)
	}
	if err := requireHTTPURL("HARO_ASR_URL", settings.ASRURL, "语音识别服务 haro-asr 的地址；haro-asr 单独运行，见 ASRSettings"); err != nil {
		return err
	}
	return errors.Join(positive("HARO_TTS_TIMEOUT", settings.TTSTimeout), positive("HARO_MAX_SEGMENT_RUNES", settings.MaxSegmentRunes),
		notNegative("HARO_FIRST_SEGMENT_MIN_RUNES", settings.FirstSegmentMinRunes))
}

// validateModels 检查用哪种模型、云端模型和更强的模型配齐了没有、等待和输出的上限、费用怎么折算。
func (settings ServerSettings) validateModels() error {
	switch settings.LLMProvider {
	case LLMLocal:
		if settings.Model == "" {
			return fmt.Errorf("HARO_LLM_PROVIDER=local 时必须设 HARO_MODEL（本地模型名）")
		}
	case LLMCloud:
		if err := settings.cloudLLMReady(); err != nil {
			return fmt.Errorf("HARO_LLM_PROVIDER=cloud 时%w（或临时用 HARO_LLM_PROVIDER=local）", err)
		}
	default:
		return fmt.Errorf("HARO_LLM_PROVIDER 只能是 %s 或 %s，现在是 %q", LLMLocal, LLMCloud, settings.LLMProvider)
	}
	if settings.ResearchesWithCloud() {
		if err := settings.cloudLLMReady(); err != nil {
			return fmt.Errorf("开着后台调查（设了搜索的密钥）时%w", err)
		}
	}
	if err := errors.Join(positive("HARO_LOCAL_LLM_TIMEOUT", settings.LocalLLMTimeout),
		positive("HARO_CLOUD_LLM_TIMEOUT", settings.CloudLLMTimeout), positive("HARO_CLOUD_LLM_OUTPUT_TIMEOUT", settings.CloudLLMOutputTimeout), positive("HARO_CLOUD_LLM_MAX_TOKENS", settings.CloudMaxTokens),
		positive("HARO_CLOUD_LLM_REQUEST_TIMEOUT", settings.CloudLLMRequestTimeout), positive("HARO_CLOUD_LLM_TYPED_OUTPUT_TIMEOUT", settings.CloudLLMTypedOutputTimeout),
		positive("HARO_STRONG_LLM_TIMEOUT", settings.StrongLLMTimeout), positive("HARO_STRONG_LLM_OUTPUT_TIMEOUT", settings.StrongLLMOutputTimeout), positive("HARO_STRONG_LLM_MAX_TOKENS", settings.StrongLLMMaxTokens),
		positive("HARO_REQUEST_TIMEOUT", settings.RequestTimeout)); err != nil {
		return err
	}
	if settings.UsesCloudLLM() && (settings.DefaultCurrency == "" || settings.ModelPricesURL == "" || settings.ModelPricesProvider == "") {
		return fmt.Errorf("用到云端模型时必须设 HARO_DEFAULT_CURRENCY、HARO_MODEL_PRICES_URL、HARO_MODEL_PRICES_PROVIDER（费用上限要靠单价和汇率换算，v5 R5）")
	}
	if err := settings.validateStrongLLM(); err != nil {
		return err
	}
	if err := settings.validateHardLLM(); err != nil {
		return err
	}
	return nil
}

// validateSpending 检查费用的上限：都不能是负数；用到云端模型时必须有月度上限，有月度上限就必须有账本。
func (settings ServerSettings) validateSpending() error {
	if settings.DefaultCurrency != "" {
		if _, err := money.ParseCurrency(settings.DefaultCurrency); err != nil {
			return fmt.Errorf("HARO_DEFAULT_CURRENCY：%w", err)
		}
	}
	if err := errors.Join(notNegative("HARO_MONTHLY_CAP", settings.MonthlyCap),
		notNegative("HARO_RESEARCH_DAILY_CAP", settings.ResearchDailyCap), notNegative("HARO_WATCH_DAILY_CAP", settings.WatchDailyCap), notNegative("HARO_MONTHLY_RAISE", settings.MonthlyRaise),
		notNegative("HARO_OVER_BUDGET_DAILY_CALLS", settings.OverBudgetDailyCalls),
		notNegative("HARO_SEARCH_DAILY_CREDITS", settings.SearchDailyCredits),
		notNegative("HARO_SEARCH_CREDIT_USD", settings.SearchCreditUSD)); err != nil {
		return err
	}
	if settings.UsesCloudLLM() && settings.MonthlyCap <= 0 {
		return fmt.Errorf("用到云端模型时必须设 HARO_MONTHLY_CAP（每月总费用上限，按 HARO_DEFAULT_CURRENCY 的币种）且大于 0；真想不限就写一个足够大的数")
	}
	if settings.HasSpendingCaps() && settings.DefaultCurrency == "" {
		return fmt.Errorf("设了费用上限就必须设 HARO_DEFAULT_CURRENCY（上限是哪种货币）")
	}
	if settings.MonthlyCap > 0 && settings.UsageDB == "" {
		return fmt.Errorf("设了 HARO_MONTHLY_CAP（月度上限）就必须设 HARO_USAGE_DB：上限按账本合计，只记在内存里时一重启就清零")
	}
	if settings.CanRaiseMonthlyCap() && settings.OverBudgetDailyCalls == 0 {
		return fmt.Errorf("能口头提高月度上限时 HARO_OVER_BUDGET_DAILY_CALLS 要大于 0（是 0 就一次都判断不了）；" +
			"不让主人口头提高就不设 HARO_MONTHLY_RAISE（或设成 0）")
	}
	return nil
}

// validateStorage 检查记事库、主人资料的目录。
func (settings ServerSettings) validateStorage() error {
	for kind, days := range settings.DeletedKeepDays {
		if kind != KeptExpenses {
			return fmt.Errorf("HARO_DELETED_KEEP_DAYS 里的 %q 不认得：只写 %s，别的几类跟着它一样久", kind, KeptExpenses)
		}
		if days < 1 {
			return fmt.Errorf("HARO_DELETED_KEEP_DAYS 里 %s 要至少 1 天，现在是 %d", kind, days)
		}
	}
	if settings.KeepDeleted(KeptExpenses) == 0 {
		return fmt.Errorf("HARO_DELETED_KEEP_DAYS 要写明删掉的账目留几天（例如 %s:30）", KeptExpenses)
	}
	if settings.ExpensesDB != "" && settings.AttachmentsDir == "" {
		return errors.New("设了 HARO_EXPENSES_DB（记账）就必须设 HARO_ATTACHMENTS_DIR（存小票的原图）")
	}
	if settings.ToolGroupOn(ToolGroupMemory) && settings.NotesDB == "" {
		return fmt.Errorf("开着记事与记忆（HARO_TOOLS 里有 %s，不设 HARO_TOOLS 时也是）就必须设 HARO_NOTES_DB", ToolGroupMemory)
	}
	if settings.ToolGroupOn(ToolGroupMemory) && settings.NotesListLimit <= 0 {
		return fmt.Errorf("HARO_NOTES_LIST_LIMIT 要大于 0（列出记忆时交给模型的最多条数），现在是 %d", settings.NotesListLimit)
	}
	if settings.EmbeddingURL != "" {
		if err := requireHTTPURL("HARO_EMBEDDING_URL", settings.EmbeddingURL, "嵌入服务的地址"); err != nil {
			return err
		}
		if settings.EmbeddingModel == "" {
			return fmt.Errorf("设了 HARO_EMBEDDING_URL 就要有 HARO_EMBEDDING_MODEL（存向量时记下是哪个模型算的）")
		}
	}
	return optionalDir("HARO_PROFILE_DIR", settings.ProfileDir)
}

// validateConversation 检查对话：带几轮历史、压缩的门槛、确认时效、工具时限、多台终端的仲裁。
func (settings ServerSettings) validateConversation() error {
	return errors.Join(notNegative("HARO_MAX_HISTORY_TURN", settings.MaxHistoryTurn),
		notNegative("HARO_CONTEXT_COMPACT_TOKENS", settings.CompactContextTokens),
		notNegative("HARO_CONTEXT_IDLE_COMPACT", settings.IdleCompactAfter),
		notNegative("HARO_CONFIRMATION_TIMEOUT", settings.ConfirmationTimeout), notNegative("HARO_TOOL_TIMEOUT", settings.ToolTimeout),
		notNegative("HARO_WAKE_ARBITRATION", settings.WakeArbitration))
}

// validateResearch 检查后台调查的上限（0 = 程序里的默认值）和审查用哪个模型（思考写法这类厂商的取值由适配层检查）。
func (settings ServerSettings) validateResearch() error {
	var reviewer error
	if settings.ResearchReviewer != ReviewerStrong && settings.ResearchReviewer != ReviewerBase {
		reviewer = fmt.Errorf("HARO_RESEARCH_REVIEWER 只能是 %s 或 %s，现在是 %q", ReviewerStrong, ReviewerBase, settings.ResearchReviewer)
	}
	return errors.Join(notNegative("HARO_RESEARCH_TIMEOUT", settings.ResearchTimeout),
		notNegative("HARO_RESEARCH_MAX_ROUNDS", settings.ResearchMaxRounds),
		notNegative("HARO_RESEARCH_MAX_SEARCHES", settings.ResearchMaxSearches),
		notNegative("HARO_RESEARCH_MAX_TOKENS", settings.ResearchMaxTokens),
		notNegative("HARO_RESEARCH_MAX_CALL_TOKENS", settings.ResearchMaxCallTokens),
		notNegative("HARO_RESEARCH_WRITEUP_TIMEOUT", settings.ResearchWriteUpTimeout),
		notNegative("HARO_RESEARCH_RECHECK_TIMEOUT", settings.ResearchRecheckTimeout),
		notNegative("HARO_RESEARCH_REVIEW_TIMEOUT", settings.ResearchReviewTimeout),
		notNegative("HARO_RESEARCH_MAX_OUTPUT_TOKENS", settings.ResearchMaxOutputTokens), reviewer)
}

// validateCalendar 检查默认的提醒（最多提前一周，和日程的上限一样；全天的从那天 0 点往前算，不能写成当天）和找撞车的范围。
func (settings ServerSettings) validateCalendar() error {
	switch {
	case settings.DefaultAlertLead < 0 || settings.DefaultAlertLead > 7*24*time.Hour:
		return fmt.Errorf("HARO_DEFAULT_ALERT_LEAD 要在 0 到 7 天（168h）之间，现在是 %v", settings.DefaultAlertLead)
	case settings.DefaultAllDayAlertDays < 1 || settings.DefaultAllDayAlertDays > 7:
		return fmt.Errorf("HARO_DEFAULT_ALL_DAY_ALERT_DAYS 要在 1 到 7 之间（全天的日程提前几天提醒），现在是 %d", settings.DefaultAllDayAlertDays)
	case settings.CalendarConflictDays < 1 || settings.CalendarConflictDays > 366:
		return fmt.Errorf("HARO_CALENDAR_CONFLICT_DAYS 要在 1 到 366 之间，现在是 %d", settings.CalendarConflictDays)
	}
	return errors.Join(notNegative("HARO_CALENDAR_CONFLICT_LIMIT", settings.CalendarConflictLimit))
}

// KeptExpenses 是 HARO_DELETED_KEEP_DAYS 里账目那一类的名字（和改动记录里的类别 changes.KindExpense 同一个写法）。
const KeptExpenses = "expense"

// KeepDeleted 是 kind 这一类删掉以后留多久再彻底删；没写的是 0（一直留着）。
func (settings ServerSettings) KeepDeleted(kind string) time.Duration {
	return time.Duration(settings.DeletedKeepDays[kind]) * 24 * time.Hour
}

// KeepRemoved 是删掉的对话、日程、要办的、记忆、背景记录留多久再彻底删：和账目一样久，一起改。
func (settings ServerSettings) KeepRemoved() time.Duration { return settings.KeepDeleted(KeptExpenses) }

// validateListen 检查服务端的监听地址。
func (settings ServerSettings) validateListen() error {
	if settings.ServerListen == "" {
		return fmt.Errorf("必须设 HARO_SERVER_LISTEN（haro-server 的监听地址）")
	}
	if settings.PublicListen != "" && settings.PublicListen == settings.ServerListen {
		return fmt.Errorf("HARO_PUBLIC_LISTEN 和 HARO_SERVER_LISTEN 不能是同一个地址（公网的入口要单独一个）")
	}
	if settings.NotifyListen != "" && (settings.NotifyListen == settings.ServerListen || settings.NotifyListen == settings.PublicListen) {
		return fmt.Errorf("HARO_NOTIFY_LISTEN 不能和 HARO_SERVER_LISTEN、HARO_PUBLIC_LISTEN 是同一个地址（集群内的通知入口要单独一个，不能让公网连得到）")
	}
	if settings.NotifyListen != "" && !settings.AppAPIEnabled() {
		return fmt.Errorf("开集群内的通知入口（HARO_NOTIFY_LISTEN）要有 App 的接口（HARO_APP_PUBLIC_URL）：令牌由管理员在那里发")
	}
	if settings.PublicListen != "" && settings.AccountsDB == "" {
		return fmt.Errorf("开公网的入口（HARO_PUBLIC_LISTEN）要有账号库（HARO_ACCOUNTS_DB）：那里只收配对过的终端")
	}
	if settings.TerminalCredentialRequired && settings.AccountsDB == "" {
		return fmt.Errorf("局域网也要设备凭证（HARO_TERMINAL_CREDENTIAL_REQUIRED）要有账号库（HARO_ACCOUNTS_DB）：没有它终端配对不了，全都连不上")
	}
	if settings.TerminalMaxOnline < 0 {
		return fmt.Errorf("HARO_TERMINAL_MAX_ONLINE 不能是负数，现在是 %d", settings.TerminalMaxOnline)
	}
	if err := notNegative("HARO_MEMBER_MONTHLY_CAP", settings.MemberMonthlyCap); err != nil {
		return err
	}
	if !finite(settings.TerminalMonthlyCap) || settings.TerminalMonthlyCap < 0 || settings.AnonymousIdleDays < 0 {
		return fmt.Errorf("HARO_TERMINAL_MONTHLY_CAP、HARO_ANONYMOUS_IDLE_DAYS 不能是负数")
	}
	return nil
}

// number 是数值配置的类型：个数、金额、时长。
type number interface{ ~int | ~int64 | ~float64 }

// positive 检查要大于 0 的配置（时长、token、轮数这类，0 没有意义）。
func positive[T number](name string, value T) error {
	if !finite(value) || value <= 0 {
		return fmt.Errorf("%s 要大于 0，现在是 %v", name, value)
	}
	return nil
}

// notNegative 检查不能是负数的配置（上限、单价这类；0 的意思写在各项的注释里：不限、关掉、用程序里的默认值……）。
func notNegative[T number](name string, value T) error {
	if !finite(value) || value < 0 {
		return fmt.Errorf("%s 不能是负数，现在是 %v", name, value)
	}
	return nil
}

// finite 判断是不是有限的数：NaN、+Inf 也能从配置里解析出来，当上限用就等于没有上限。
func finite[T number](value T) bool {
	return !math.IsNaN(float64(value)) && !math.IsInf(float64(value), 0)
}

// optionalDir 检查可选的目录：没设时不管；设了就必须是读得到的目录（挂载没成、名字拼错时起不来，不当作「没有」）。
func optionalDir(name, path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s：%w", name, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s 要是目录，%s 不是", name, path)
	}
	if _, err := os.ReadDir(path); err != nil {
		return fmt.Errorf("%s：%w", name, err)
	}
	return nil
}

// requireHTTPURL 检查必填的服务地址：解析得出、是 http / https、有主机名（按结构判断，不比字符串前缀）。
func requireHTTPURL(name, value, what string) error {
	if value == "" {
		return fmt.Errorf("必须设 %s（%s）", name, what)
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%s 要是 http(s)://主机[:端口] 形式的地址，现在是 %q", name, value)
	}
	return nil
}

// requireWebOrigin 检查网页版的地址：空（没有网页版），或只有 http(s)://主机[:端口]（跨域按它放行，回调页接在它后面）。
func requireWebOrigin(value string) error {
	if value == "" {
		return nil
	}
	if err := requireHTTPURL("HARO_APP_WEB_URL", value, "网页版的公开根地址"); err != nil {
		return err
	}
	parsed, _ := url.Parse(value)
	if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return fmt.Errorf("HARO_APP_WEB_URL 只写 http(s)://主机[:端口]（不带路径、参数），现在是 %q", value)
	}
	return nil
}

// cloudLLMReady 按接口格式检查云端模型的配置齐不齐；返回的说明接在「…时」后面。
func (s ServerSettings) cloudLLMReady() error {
	switch s.CloudLLMAPI {
	case CloudAPIOpenAI:
		if s.CloudLLMURL == "" || s.CloudLLMModel == "" {
			return fmt.Errorf("必须设 HARO_CLOUD_LLM_URL 和 HARO_CLOUD_LLM_MODEL")
		}
		if s.CloudLLMAPIKey == "" {
			return fmt.Errorf("必须填 HARO_CLOUD_LLM_API_KEY（放在环境变量里）")
		}
	case CloudAPIAnthropic:
		if s.CloudLLMModel == "" {
			return fmt.Errorf("必须设 HARO_CLOUD_LLM_MODEL（例如 claude-haiku-5-5）")
		}
	default:
		return fmt.Errorf("HARO_CLOUD_LLM_API 只能是 %s 或 %s，现在是 %q", CloudAPIOpenAI, CloudAPIAnthropic, s.CloudLLMAPI)
	}
	return nil
}

// UsesCloudLLM 判断会不会调用云端模型（主用云端，或开着后台调查）。
func (s ServerSettings) UsesCloudLLM() bool {
	return s.LLMProvider == LLMCloud || s.ResearchesWithCloud()
}

// OwnWebSearch 判断免费的搜索次数用完以后有没有 Claude 自己的联网搜索接着用。
func (s ServerSettings) OwnWebSearch() bool {
	return s.SearchOverflow && s.CloudLLMAPI == CloudAPIAnthropic && s.SearchDailyCredits > 0
}

// ResearchesWithCloud 判断开没开后台调查（有联网搜索才有；调查只用云端模型）。
func (s ServerSettings) ResearchesWithCloud() bool {
	return s.ToolGroupOn(ToolGroupResearch) && s.TavilyAPIKey != ""
}

// WeatherHomePlace 解析 HARO_WEATHER_HOME（「纬度,经度」）；没设时 Set=false。
func (s ServerSettings) WeatherHomePlace() (home WeatherHome, err error) {
	if strings.TrimSpace(s.WeatherHome) == "" {
		return WeatherHome{}, nil
	}
	if strings.EqualFold(strings.TrimSpace(s.WeatherHome), WeatherHomeByIP) {
		return WeatherHome{Set: true, ByIP: true}, nil
	}
	parts := strings.Split(s.WeatherHome, ",")
	if len(parts) == 2 {
		latitude, errLat := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		longitude, errLon := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if errLat == nil && errLon == nil && latitude >= -90 && latitude <= 90 && longitude >= -180 && longitude <= 180 {
			return WeatherHome{Set: true, Latitude: latitude, Longitude: longitude}, nil
		}
	}
	return WeatherHome{}, fmt.Errorf("HARO_WEATHER_HOME 要写成「纬度,经度」（例如 35.68,139.76）或 ip，现在是 %q", s.WeatherHome)
}

// WeatherHome 是家的位置。
type WeatherHome struct {
	Set                 bool
	ByIP                bool // 按公网 IP 推定（HARO_WEATHER_HOME=ip）
	Latitude, Longitude float64
}

// WeatherHomeByIP 是 HARO_WEATHER_HOME 的特殊值：按公网 IP 定位。
const WeatherHomeByIP = "ip"

// 内置工具的组（HARO_TOOLS 的取值）：一组是一项能力的全部工具，组名只在这里定义。
const (
	ToolGroupMemory    = "memory"    // 记事与长期记忆（要 HARO_NOTES_DB）
	ToolGroupReminders = "reminders" // 提醒、日程、要办的
	ToolGroupWeather   = "weather"   // 天气
	ToolGroupSearch    = "search"    // 前台的联网搜索、读网页（要搜索的密钥）
	ToolGroupResearch  = "research"  // 后台调查（要搜索的密钥）
	ToolGroupExpenses  = "expenses"  // 语音记账、查账（要 HARO_EXPENSES_DB；没设时这组没有工具，不报错）
	ToolGroupWatches   = "watches"   // 盯着：网页、天气有变化就告诉主人
	// ToolGroupsNone 是「一个都不要」（不设 HARO_TOOLS 是全开）
	ToolGroupsNone = "none"
)

// ToolGroups 是全部的组：不设 HARO_TOOLS 时全开。
var ToolGroups = []string{ToolGroupMemory, ToolGroupReminders, ToolGroupWeather, ToolGroupSearch, ToolGroupResearch, ToolGroupExpenses, ToolGroupWatches}

// ToolGroupOn 判断开没开这组内置工具：不设 HARO_TOOLS 时全开。
func (s ServerSettings) ToolGroupOn(group string) bool {
	if len(s.ToolGroups) == 0 {
		return true
	}
	return slices.Contains(s.ToolGroups, group)
}

// validateToolGroups 检查 HARO_TOOLS：只能是组名，或单独一个 none。原来的 true / false 不再认（写明怎么改）。
// AppAPIEnabled 判断开不开 App 的接口。
func (s ServerSettings) AppAPIEnabled() bool { return s.AppPublicURL != "" }

// MonthlyCapOptions 是管理员定月上限时的可选档位（加载时已校验）。
func (s ServerSettings) MonthlyCapOptions() []float64 {
	var options []float64
	for _, part := range strings.Split(s.AppMonthlyCapList, ",") {
		if value, err := strconv.ParseFloat(strings.TrimSpace(part), 64); err == nil && value > 0 {
			options = append(options, value)
		}
	}
	return options
}

// validateAppAPI 检查 App 接口的配置：开了就要有账号库、akasha 的地址和凭证；设了管理员就要有他原来的声纹名。
func (s ServerSettings) validateAppAPI() error {
	if !s.AppAPIEnabled() {
		if s.AppWebURL != "" {
			return fmt.Errorf("设了 HARO_APP_WEB_URL 就要开 App 的接口（HARO_APP_PUBLIC_URL）：网页版调的是它")
		}
		if s.PrivacyContact != "" {
			return fmt.Errorf("设了 HARO_PRIVACY_CONTACT 就要开 App 的接口（HARO_APP_PUBLIC_URL）：隐私政策由它给")
		}
		if s.PrivacyNetworkService != "" {
			return fmt.Errorf("设了 HARO_PRIVACY_NETWORK_SERVICE 就要开 App 的接口（HARO_APP_PUBLIC_URL）：隐私政策由它给")
		}
		return nil
	}
	if err := requireWebOrigin(s.AppWebURL); err != nil {
		return err
	}
	if err := requireHTTPURL("HARO_APP_PUBLIC_URL", s.AppPublicURL, "App 连的公网根地址"); err != nil {
		return err
	}
	if err := requireHTTPURL("HARO_OIDC_ISSUER", s.OIDCIssuer, "akasha 的 issuer"); err != nil {
		return err
	}
	switch {
	case s.AccountsDB == "":
		return fmt.Errorf("开着 App 的接口（HARO_APP_PUBLIC_URL）时必须设 HARO_ACCOUNTS_DB")
	case s.OIDCClientID == "" || s.OIDCClientSecret == "":
		return fmt.Errorf("开着 App 的接口时必须设 HARO_OIDC_CLIENT_ID、HARO_OIDC_CLIENT_SECRET（在 akasha 注册的 haro 客户端）")
	case len(s.OIDCCookieSecret) < 32:
		return fmt.Errorf("HARO_OIDC_COOKIE_SECRET 至少要 32 个字符（给登录流程的状态 cookie 签名）")
	case s.AdminSubject != "" && s.AdminPerson == "":
		return fmt.Errorf("设了 HARO_ADMIN_SUBJECT 就必须设 HARO_ADMIN_PERSON（管理员原来的声纹名，现有数据按它存）")
	}
	if err := requireEmail("HARO_PRIVACY_CONTACT", s.PrivacyContact); err != nil {
		return err
	}
	for _, part := range strings.Split(s.AppMonthlyCapList, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		if value, err := strconv.ParseFloat(strings.TrimSpace(part), 64); err != nil || value <= 0 {
			return fmt.Errorf("HARO_APP_MONTHLY_CAP_OPTIONS 要是大于 0 的数（逗号分隔），现在有 %q", part)
		}
	}
	return nil
}

// requireEmail 检查 name 是一个邮箱地址（只写地址，不带名字和尖括号）；空 = 没设，不查。
func requireEmail(name, value string) error {
	if value == "" {
		return nil
	}
	address, err := mail.ParseAddress(value)
	if err != nil || address.Name != "" || address.Address != value {
		return fmt.Errorf("%s 要是一个邮箱地址（例如 someone@example.com），现在是 %q", name, value)
	}
	return nil
}

// ConnectorsEnabled 判断开不开连接器。
func (s ServerSettings) ConnectorsEnabled() bool { return s.ConnectorKey != "" }

// SendsMail 判断替不替主人发邮件（开着连接器、登记了谷歌的客户端才有用）。
func (s ServerSettings) SendsMail() bool {
	return s.ConnectorsEnabled() && s.ConnectorGmailClientID != "" && s.ConnectorGmailSend
}

// OffersCalendarSubscription 判断给不给开日历订阅的地址：要有日历、App 的接口和加密用的密钥（设了密钥就一定开着 App 的接口，加载时查过）。
func (s ServerSettings) OffersCalendarSubscription() bool {
	return s.ConnectorsEnabled() && s.AppAPIEnabled() && s.ToolGroupOn(ToolGroupReminders)
}

// ConnectorKeyBytes 是加密授权的密钥（加载时已校验：base64、正好 ConnectorKeySize 字节）。
func (s ServerSettings) ConnectorKeyBytes() []byte {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(s.ConnectorKey))
	return key
}

// ConnectorKeySize 是加密授权的密钥长度（AES-256；和 sealing.KeySize 一致，cmd/haro-server 的测试守着）。
const ConnectorKeySize = 32

// validateConnectors 检查连接器的配置：开了就要有 App 的接口、库文件、够长的密钥；客户端的编号和密钥要成对。
func (s ServerSettings) validateConnectors() error {
	gmail := s.ConnectorGmailClientID != "" || s.ConnectorGmailClientSecret != ""
	if s.ConnectorGmailSend && !s.SendsMail() {
		return fmt.Errorf("开了 HARO_CONNECTOR_GMAIL_SEND（替主人发邮件）就要设 HARO_CONNECTOR_KEY 和 HARO_CONNECTOR_GMAIL_*：发信走每个人自己接的谷歌邮箱")
	}
	if !s.ConnectorsEnabled() { // 库的路径是镜像里定的，没开连接器时用不着；登记了客户端却没开，多半是漏了密钥
		if gmail {
			return fmt.Errorf("设了 HARO_CONNECTOR_GMAIL_* 就要设 HARO_CONNECTOR_KEY（加密授权的密钥）：不然连接器没开")
		}
		return nil
	}
	if key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s.ConnectorKey)); err != nil || len(key) != ConnectorKeySize {
		return fmt.Errorf("HARO_CONNECTOR_KEY 要是 %d 字节随机数的 base64（例如 openssl rand -base64 %d 的输出）", ConnectorKeySize, ConnectorKeySize)
	}
	switch {
	case !s.AppAPIEnabled():
		return fmt.Errorf("开连接器（HARO_CONNECTOR_KEY）要开着 App 的接口（HARO_APP_PUBLIC_URL）：对方授权完回到它的公网地址")
	case s.ConnectorsDB == "":
		return fmt.Errorf("开了连接器（HARO_CONNECTOR_KEY）就必须设 HARO_CONNECTORS_DB（连接器的库）")
	case gmail && (s.ConnectorGmailClientID == "" || s.ConnectorGmailClientSecret == ""):
		return fmt.Errorf("HARO_CONNECTOR_GMAIL_CLIENT_ID、HARO_CONNECTOR_GMAIL_CLIENT_SECRET 要一起设（在谷歌登记的 OAuth 客户端）")
	}
	return nil
}

func (s ServerSettings) validateToolGroups() error {
	for _, group := range s.ToolGroups {
		switch {
		case slices.Contains(ToolGroups, group):
		case group == ToolGroupsNone && len(s.ToolGroups) == 1:
		case group == "true" || group == "false":
			return fmt.Errorf("HARO_TOOLS 现在是内置工具的组（逗号分隔：%s；%s = 一个都不要）：原来的 true 删掉这一行即可（不设 = 全开），false 改成 %s",
				strings.Join(ToolGroups, ","), ToolGroupsNone, ToolGroupsNone)
		default:
			return fmt.Errorf("HARO_TOOLS 只能是 %s 里的组（逗号分隔），或单独一个 %s；现在有 %q",
				strings.Join(ToolGroups, "、"), ToolGroupsNone, group)
		}
	}
	return nil
}

// HARO_WEATHER_BACKUP 的取值。
const (
	WeatherBackupJMA  = "jma"
	WeatherBackupNone = "none"
)

// HARO_STRONG_LLM_USE 的取值：更强的模型用在哪些地方。
const (
	StrongForVision     = "vision"     // 带摄像头画面的请求
	StrongForCorrection = "correction" // 主人纠正、或明说要想清楚时，由前台模型交给它重答
	StrongForResearch   = "research"   // 审查后台调查的结论（只核对、提出疑点，不重写）
)

// HARO_STRONG_LLM_VISION_MODE 的取值：看画面时更强的模型怎么用。
const (
	VisionByExpert   = "expert"   // 当幕后专家：看画面、需要时自己联网查，判断交给前台转述
	VisionByTakeover = "takeover" // 带画面的那次请求直接换它回答
)

// CanRaiseMonthlyCap 判断主人能不能在月度上限到了以后口头临时提高：设了上限和每次提高的金额，判断用云端的模型。
// Currency 是默认货币的规范写法（大写的 ISO 4217；加载时已校验过）；没设时为空。
func (s ServerSettings) Currency() string {
	code, _ := money.ParseCurrency(s.DefaultCurrency)
	return code
}

// HasSpendingCaps 判断设没设费用上限（设了就要用汇率把账本的原始金额换成默认货币）。
func (s ServerSettings) HasSpendingCaps() bool {
	return s.MonthlyCap > 0 || s.ResearchDailyCap > 0 || s.WatchDailyCap > 0
}

func (s ServerSettings) CanRaiseMonthlyCap() bool {
	return s.MonthlyCap > 0 && s.MonthlyRaise > 0 && s.LLMProvider == LLMCloud
}

// VisionExpert 判断看画面是否交给幕后专家（更强的模型）。
func (s ServerSettings) VisionExpert() bool {
	return s.StrongLLMFor(StrongForVision) && s.StrongLLMVisionMode == VisionByExpert
}

// VisionTakeover 判断带画面的请求是否直接换更强的模型回答。
func (s ServerSettings) VisionTakeover() bool {
	return s.StrongLLMFor(StrongForVision) && s.StrongLLMVisionMode == VisionByTakeover
}

// StrongLLMFor 判断更强的模型是否用在 use（StrongForVision 等）上。
func (s ServerSettings) StrongLLMFor(use string) bool {
	return s.StrongLLMModel != "" && slices.Contains(s.StrongLLMUse, use)
}

// 审查后台调查用的模型（HARO_RESEARCH_REVIEWER）。
const (
	ReviewerStrong = "strong" // 更强的模型（HARO_STRONG_LLM_MODEL）
	ReviewerBase   = "base"   // 云端模型（HARO_CLOUD_LLM_MODEL）
)

// ResearchReviewed 判断后台调查有没有审查：HARO_STRONG_LLM_USE 有 research；审查用更强的模型时还要设了它。
func (s ServerSettings) ResearchReviewed() bool {
	if !slices.Contains(s.StrongLLMUse, StrongForResearch) {
		return false
	}
	return s.ResearchReviewer == ReviewerBase || s.StrongLLMModel != ""
}

// validateHardLLM 检查难题那一档的配置（设了模型才查；力度、缓存这类厂商的取值由适配层检查，见 llm 包）。
func (s ServerSettings) validateHardLLM() error {
	if s.HardLLMModel == "" {
		return nil
	}
	if err := s.cloudLLMReady(); err != nil {
		return fmt.Errorf("设了 HARO_HARD_LLM_MODEL（难题）时%w", err)
	}
	if err := errors.Join(positive("HARO_HARD_LLM_MAX_TOKENS", s.HardLLMMaxTokens), positive("HARO_HARD_LLM_TIMEOUT", s.HardLLMTimeout),
		positive("HARO_HARD_LLM_OUTPUT_TIMEOUT", s.HardLLMOutputTimeout),
		positive("HARO_HARD_LLM_REQUEST_TIMEOUT", s.HardLLMRequestTimeout)); err != nil {
		return err
	}
	if !finite(s.HardMonthlyCap) || s.HardMonthlyCap <= 0 {
		return fmt.Errorf("设了 HARO_HARD_LLM_MODEL（难题）就必须设 HARO_HARD_MONTHLY_CAP（这一档每月最多花多少，按 HARO_DEFAULT_CURRENCY 的币种）且大于 0")
	}
	return nil
}

// validateStrongLLM 检查更强的模型的配置（回答力度、思考写法这类厂商的取值由各自的适配层检查，见 llm 包）。
func (s ServerSettings) validateStrongLLM() error {
	if s.StrongLLMVisionMode != VisionByExpert && s.StrongLLMVisionMode != VisionByTakeover {
		return fmt.Errorf("HARO_STRONG_LLM_VISION_MODE 只能是 %s 或 %s，现在是 %q", VisionByExpert, VisionByTakeover, s.StrongLLMVisionMode)
	}
	if s.StrongLLMModel == "" {
		return nil
	}
	for _, use := range s.StrongLLMUse {
		if use != StrongForVision && use != StrongForCorrection && use != StrongForResearch {
			return fmt.Errorf("HARO_STRONG_LLM_USE 只能是 %s、%s、%s 的组合（逗号分隔），现在有 %q", StrongForVision, StrongForCorrection, StrongForResearch, use)
		}
	}
	if err := s.cloudLLMReady(); err != nil {
		return fmt.Errorf("设了 HARO_STRONG_LLM_MODEL（它和云端模型用同一个接口）时%w", err)
	}
	if s.DefaultCurrency == "" {
		return fmt.Errorf("设了 HARO_STRONG_LLM_MODEL 时必须设 HARO_DEFAULT_CURRENCY（费用上限要靠它换算；单价从模型价格目录取）")
	}
	return nil
}

// validateWeather 检查天气相关的配置：家的位置、备用来源、地名库用的语言。
func (s ServerSettings) validateWeather() error {
	if _, err := s.WeatherHomePlace(); err != nil {
		return err
	}
	if s.WeatherBackup != "" && s.WeatherBackup != WeatherBackupJMA && s.WeatherBackup != WeatherBackupNone {
		return fmt.Errorf("HARO_WEATHER_BACKUP 只能是 %s 或 %s（不设 = 不用备用），现在是 %q", WeatherBackupJMA, WeatherBackupNone, s.WeatherBackup)
	}
	if s.WeatherGeocodingLanguage == "" {
		return nil
	}
	// 地名库要小写的 ISO 639 语言代码；按语言代码表（x/text/language）查，写法也要是规范的那个（jpn、JA 都不行，要 ja）
	if base, err := language.ParseBase(s.WeatherGeocodingLanguage); err != nil || base.String() != s.WeatherGeocodingLanguage {
		return fmt.Errorf("HARO_WEATHER_GEOCODING_LANGUAGE 要是小写的语言代码（例如 ja、en），现在是 %q", s.WeatherGeocodingLanguage)
	}
	return nil
}
