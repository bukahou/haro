// Package brain 是 haro 的服务端：识别 → 模型流式回答 → 按句切分 → 合成。
//
// 对外只暴露 Session（经 realtimeproto 事件与终端交互）；本文件定义服务端依赖的各段能力（Go interface），
// 实现在 speech / llm 等包，由 cmd/haro-server 组装注入；和终端之间的 WebSocket 在本包外面。
package brain

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// ChatModel 根据完整的消息列表（系统提示词 + 历史 + 本轮输入 + 工具往来）流式给出回答。
type ChatModel interface {
	// StreamReply 逐段产出可见文字与工具调用；调用方 range 拉取，提前 break 即中止生成。
	// 流只有两种结束：最后一段带 Usage 和 Stop（为什么停下，不是 StopUnknown），或者出错（那一段带知道的那部分用量）。
	// 连接正常关掉却没收到厂商约定的结束标志，适配层按出错交出，不当成说完。
	StreamReply(ctx context.Context, request ChatRequest) iter.Seq2[ReplyDelta, error]
}

// ChatRequest 是一次模型请求。
type ChatRequest struct {
	Messages []ChatMessage
	Tools    []ToolSpec // 这次带的工具定义；空 = 没有工具
	// ForbidToolCalls：工具定义照给（定义不变，提示词缓存的前缀就不变），但这一轮不许调用 ——
	// 例如最后一轮逼模型直接回答。各适配用厂商的「不许调用工具」选项实现；服务端不认这个选项的，这一轮不带工具。
	ForbidToolCalls bool
}

// ErrOutcomeUnknown 表示会改东西的操作发出去了、却没收到结果：不知道做没做成（errors.Is 判断）。
var ErrOutcomeUnknown = errors.New("没收到结果，不知道做没做成：先查一下现在的情况，不要直接再做一次")

// ErrFreeSearchesUsed 表示今天免费的搜索次数用完了（errors.Is 判断）：还能不能搜，看有没有按钱算的搜索接着用。
var ErrFreeSearchesUsed = errors.New("今天免费的搜索次数用完了")

// ErrRequestRejected 表示模型服务收到了请求、但不收（errors.Is 判断）：原样再发还是被拒。多半是内容的问题（太长、格式不对……），
// 也可能是账户、设置的问题（有的服务用同一个状态码回）：光看它分不出来，去掉工具结果再试一次才知道（见 generateSentences）。
var ErrRequestRejected = errors.New("模型服务不收这次请求")

// ErrModelRefused 表示模型服务明说这个账户、这套设置用不了（欠费、没有这个模型，errors.Is 判断）：和说了什么无关，要改账户或配置。
var ErrModelRefused = errors.New("模型服务不给用（账户或设置的问题）")

// ErrAnswerRefused 表示模型的安全审核不回答这次请求（errors.Is 判断）：和请求里的内容有关，去掉引起的那一样就能答。
var ErrAnswerRefused = errors.New("模型拒绝回答")

// ErrModelUnavailable 表示连不上模型服务（网络不通、等不到回答、认证失败、限流、服务端出错或过载）：
// 不是请求本身有问题，过一会儿再试可能就好了。适配层把厂商的错误标成它（errors.Is 判断）；
// 大脑据此进入最低能力：不调用模型，念「连不上」和现在的时间（第 7 段）。
var ErrModelUnavailable = errors.New("连不上模型服务")

// ErrThinkingTimeout 表示模型一直在想、到了时限还没开口（errors.Is 判断）：同时也算 ErrModelUnavailable，要分开说明的地方先看它。
var ErrThinkingTimeout = errors.New("想得太久，还没开口")

// ModelWarmer 是需要预热的模型（可选）：按需加载模型的服务（本地 Ollama）在第一轮对话前先把模型装进显存，
// 免得第一轮等几十秒；云端不用实现。包装别的模型的那几层用 WarmUp 转发。
type ModelWarmer interface {
	Warmup(ctx context.Context) error
}

// WarmUp 预热 model（它需要预热的话）。
func WarmUp(ctx context.Context, model ChatModel) error {
	if warmer, ok := model.(ModelWarmer); ok {
		return warmer.Warmup(ctx)
	}
	return nil
}

// StopReason 是模型这次为什么停下。零值是「不知道」：没说为什么停的流不当成说完了。
type StopReason int

const (
	// StopUnknown：不知道为什么停（流结束了，最后一段却没交出原因）。大脑和 CollectReply 按失败处理（ErrStopUnknown）
	StopUnknown   StopReason = iota
	StopCompleted            // 说完了，或停下来等工具的结果
	// StopMaxTokens：输出到了上限（或上下文满了），被截断。截断时适配不交出工具调用（参数可能不完整）
	StopMaxTokens
)

// ErrStopUnknown 表示模型的流结束了，却没说为什么停（StopUnknown），或者给的原因认不出：不当成说完，
// 说了一半的回答、写了一半的摘要都不能当完整的用。
var ErrStopUnknown = errors.New("模型没说为什么停下，不当成说完")

// TerminalCamera 是终端经 MCP 提供的摄像头（每条终端连接一个，由连接层注入）。
type TerminalCamera interface {
	// Available 是终端现在能不能拍（它的工具清单里有没有「拍一帧」）。
	Available() bool
	// Capture 让终端现拍一帧（JPEG）。失败时 error 的说明可以直接交给模型。
	Capture(ctx context.Context) ([]byte, error)
}

// FrameExpert 是看画面的幕后专家（可选，代理「看画面」，以子任务方式调用）：设了它，look_at_camera 不把画面交给前台模型，
// 而是把画面和主人这一轮的原话交给专家，前台拿到的是专家的判断（文字），再用自己的口吻转述。
// 专家出错时退回把画面直接交给前台。
type FrameExpert interface {
	AgentName() string // 日志、代理链里的名字
	ExamineFrame(ctx context.Context, question FrameQuestion) (FrameReport, error)
}

// FrameQuestion 是交给专家的一次看画面。
type FrameQuestion struct {
	Frame   []byte // 摄像头当前画面（JPEG）
	Request string // 主人这一轮的原话
	// Question 是前台整理的要看清什么（主人的话接着上文时，指代已经说清楚）；空 = 只看主人的原话
	Question string
	Style    string // 说给主人听的那句用的口吻（当前性格的说明）；空 = 不限
}

// FrameReport 是专家看完画面的结论，分两段交出：Spoken 直接念给主人，Details 留在这一轮的工具结果里供主人追问。
type FrameReport struct {
	Spoken  string // 说给主人听的一两句（专家已压到很短）；空 = 专家没按要求分开交，只有 Details
	Details string // 看到的细节、判断依据、查到的资料（不念给主人）
}

// SpokenError 是可以直接念给主人的错误（例如「这个月的额度用完了」）：模型返回它时，服务端按 Phrase
// 取固定的话念出来（每种语言一份，见 Phrases），而不是只报「出错了」。用 errors.As 判断。
type SpokenError interface {
	error
	// Phrase 是要念的那句话的键（Phrase* 常量）和要填进去的值。
	Phrase() (key string, values map[string]string)
}

// ErrInvalidArguments 表示一次工具调用的参数不对（缺了、格式不对、取值之间对不上、编号指向的东西没有）：照工具说明改了参数
// 再调一次就行，不是服务出了问题。工具返回的错误满足 errors.Is(err, ErrInvalidArguments) 时，交给模型的附注叫它改参数重调，
// 而不是当成「这次没查到」。用 InvalidArguments 包装。
var ErrInvalidArguments = errors.New("参数不对")

// InvalidArguments 把一个参数问题标成 ErrInvalidArguments：说明原样保留（Error() 不变），原来的错误照样能 errors.Is / errors.As。
func InvalidArguments(err error) error {
	if err == nil {
		return nil
	}
	return &invalidArgumentsError{err: err}
}

type invalidArgumentsError struct{ err error }

func (e *invalidArgumentsError) Error() string        { return e.err.Error() }
func (e *invalidArgumentsError) Unwrap() error        { return e.err }
func (e *invalidArgumentsError) Is(target error) bool { return target == ErrInvalidArguments }

// ErrNoRetry 表示这次没做成不是暂时的，改了参数、过一会儿再调也一样（例如不是账号本人）：交给模型的只有原因，不叫它之后再试。用 NoRetry 包装。
var ErrNoRetry = errors.New("再试也一样")

// NoRetry 把一个错误标成 ErrNoRetry：说明原样保留，原来的错误照样能 errors.Is / errors.As。
func NoRetry(err error) error { return &noRetryError{err: err} }

type noRetryError struct{ err error }

func (e *noRetryError) Error() string        { return e.err.Error() }
func (e *noRetryError) Unwrap() error        { return e.err }
func (e *noRetryError) Is(target error) bool { return target == ErrNoRetry }

// ProfileSource 给出主人资料：全家共用的 + 说话人自己的事实与偏好，外部注入（不在公开代码里）。
// 放在系统提示词里内置规矩之后、性格之前；很少变，所以不影响提示词缓存。没有资料时返回空。
type ProfileSource interface {
	Profile(person string) string
}

// Briefer 在每轮对话前给模型补充即时情况（时间、位置、额度提醒、后台调查的任务板……）。
// 给出的几行附在这一轮主人的话前面（不放系统提示词：见 Session.userTurn）、不进历史；person 是这一轮说话人的对话名。
// 每轮都会调用：不要在这里做网络请求。
type Briefer interface {
	Brief(person string) Briefing
}

// Briefing 是一个 Briefer 这一轮附上的情况。
type Briefing struct {
	Lines []string
	// Basis：Lines 里要他告诉主人的那几件是什么事（只写事，不写怎么说）。跟着这一轮留在历史里：附注只有这一轮有，不留的话，之后几轮它找不到
	// 自己那句话的依据，会当成编的，向主人改口。每轮都附的（时间、任务板上在查的）不用写
	Basis []string
	// FromOutside：Lines 里有别人写的字（例如调查里变了什么）：这一轮算看过别人写的内容
	FromOutside bool
	// Delivered 在这一轮说完、主人也听完了（播放没被打断）之后调用：这些情况算是告诉主人了（任务板上失败的调查、
	// 额度提醒，下一轮不再附上）。被打断、出错时不调用，下一轮照样附上。nil = 不用确认（时间、位置这类每轮重新算的）
	Delivered func()
	// Interrupted 在附上这些情况的那一轮被主人打断时调用（生成时或播放时；出错不算）。Delivered 和它最多调用一个。
	// 用来限制被打断后再附上几次（BriefingCuts）。可以为 nil
	Interrupted func()
}

// Deliveries 收集「主人听完这一轮才算数」的事（见 OnDelivered）；会话里是这一轮的记录。
type Deliveries interface {
	Add(delivered func())
}

type deliveriesKey struct{}

// WithDeliveries 把收集处放进工具执行用的 ctx。
func WithDeliveries(ctx context.Context, deliveries Deliveries) context.Context {
	return context.WithValue(ctx, deliveriesKey{}, deliveries)
}

// DeliveriesFrom 取出 ctx 里的收集处；没有时为 nil（工具不在一轮回答里执行，或经别的进程转交时要另外带过去）。
func DeliveriesFrom(ctx context.Context) Deliveries {
	deliveries, _ := ctx.Value(deliveriesKey{}).(Deliveries)
	return deliveries
}

// OnDelivered 让工具登记一件「主人听完这一轮才算数」的事，例如把调查结论取出来讲了，听完才标已汇报：
// 和 Briefing.Delivered 同一个时机调用（这一轮说完、播放没被打断）；被打断、出错时不调用。
// ctx 用工具执行时收到的那个（工具在回答的那个 goroutine 里同步执行）；ctx 里没有收集处时不登记。
func OnDelivered(ctx context.Context, delivered func()) {
	if deliveries := DeliveriesFrom(ctx); deliveries != nil {
		deliveries.Add(delivered)
	}
}

type ownerOnlyKey struct{}

// OwnerOnlyMark 收着「这次交回的只能跟本人说」（见 NoteOwnerOnly）。
type OwnerOnlyMark struct{ noted bool }

// Noted 判断工具说过没有。
func (m *OwnerOnlyMark) Noted() bool { return m.noted }

// WithOwnerOnlyMark 让这一次调用能说明交回的只能跟本人说。
func WithOwnerOnlyMark(ctx context.Context) (context.Context, *OwnerOnlyMark) {
	mark := &OwnerOnlyMark{}
	return context.WithValue(ctx, ownerOnlyKey{}, mark), mark
}

// NoteOwnerOnly 让工具说明：这次交回的结果里有只能跟本人说的（信的内容）。平常不是、这次才是的用它；每次都是的写在 ToolSpec.OwnerOnly。
func NoteOwnerOnly(ctx context.Context) {
	if mark, _ := ctx.Value(ownerOnlyKey{}).(*OwnerOnlyMark); mark != nil {
		mark.noted = true
	}
}

// BriefLines 把只给几行情况、不用确认的函数当作 Briefer（时间、位置这类每轮重新算的）。
type BriefLines func(person string) []string

// Brief 实现 Briefer。
func (f BriefLines) Brief(person string) Briefing { return Briefing{Lines: f(person)} }

// SpeechSynthesizer 把一句话合成为语音（在内存里传，不落临时文件）。
// 边合成边产出：第一段声音一到就交给调用方，不等整句合成完。
// 调用方 range 拉取，提前 break 即中止合成。
type SpeechSynthesizer interface {
	Synthesize(ctx context.Context, utterance Utterance) iter.Seq2[realtimeproto.PCMAudio, error]
}

// SynthesisAvailable 是能提前说「现在合成不了」的语音合成（可选的能力）：刚才不回答、还没到再试的时候返回原因，别的时候返回 nil。
// 会话据此不白问一次模型 —— 回答念不出来，主人听不到，还照样花钱。
type SynthesisAvailable interface {
	Unavailable() error
}

// Utterance 是要合成的一句话：文字（情绪标记已取出）+ 情绪。用什么语言念由语音合成自己从文字判断。
// 情绪怎么体现由各语音合成实现决定（GPT-SoVITS 选参考录音；不支持情绪的实现忽略它）。
type Utterance struct {
	Text    string
	Emotion Emotion
	// Insistent：语音合成刚才不回答、正歇着，这句也真的去合成一次（到点的提醒：不说出来就错过了）
	Insistent bool
}

// Emotion 是一句话的情绪（与语音合成引擎无关的一层）。空值 = 平常。
type Emotion string

const (
	EmotionDefault Emotion = ""        // 平常
	EmotionTease   Emotion = "tease"   // 调侃
	EmotionLaugh   Emotion = "laugh"   // 笑
	EmotionExcited Emotion = "excited" // 激动
	EmotionGentle  Emotion = "gentle"  // 温柔
	EmotionWhisper Emotion = "whisper" // 轻声
	EmotionFlirt   Emotion = "flirt"   // 俏皮暧昧的语气（给需要的性格用）
)

// TextSegmenter 把流式文字切成适合逐句合成的句子。每次回答用一个新实例（有内部状态）。
type TextSegmenter interface {
	// Push 喂入新文字，返回已经可以合成的完整句子（可能为空）。
	Push(text string) []string
	// Flush 在文字结束时调用，返回剩余内容（不会返回空句）。
	Flush() []string
}

// ChatRole 是对话消息的角色。
type ChatRole string

const (
	RoleSystem    ChatRole = "system"
	RoleUser      ChatRole = "user"
	RoleAssistant ChatRole = "assistant"
	RoleTool      ChatRole = "tool"
)

// ChatMessage 是一条对话消息。json 标签：对话存盘用；图片本身不进历史，历史里是它们的编号（见 pictures.go）。
type ChatMessage struct {
	Role ChatRole `json:"role"`
	Text string   `json:"text,omitempty"`
	// Images：user：这次请求带给模型看的图片（JPEG，按顺序）：主人发的、摄像头的画面、小票
	Images [][]byte `json:"-"`
	// Attachment、Attachments：user：主人在 App 里发的图片，用 Pictures 取。前者是第一张的编号，旧版程序只认得它；
	// 后者是全部，旧版重写历史时会丢掉
	Attachment  string       `json:"attachment,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	// Files：user：主人在 App 里发的文件。写在他那句原话上（记录），和带给模型的那一条上（filesMessage，不存）；旧版程序不认得，重写历史时会丢掉
	Files []FileAttachment `json:"files,omitempty"`
	// Documents：user：这次请求带给模型看的文件（Files，加上内容怎么读）；fresh = 就是这一句新发的，不是历史里的
	Documents []File `json:"-"`
	fresh     bool
	// Lookup：user：这一句是接着某样东西问的，先查了它（TextInput.Lookup）；重新回答时照样先查。不交给模型
	Lookup     *ToolCall  `json:"lookup,omitempty"`
	About      *About     `json:"about,omitempty"`        // user：这一句带着的是哪一条；旧版程序不认得，重写历史时会丢掉
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`   // assistant：这一轮模型要求调用的工具
	ToolName   string     `json:"tool_name,omitempty"`    // tool：这条是哪个工具的结果
	ToolCallID string     `json:"tool_call_id,omitempty"` // tool：对应哪一次调用（ToolCall.ID）
	// Synthetic：用户角色里系统合成的消息，不是主人说的话（每轮附带的「现在的情况」、历史里「当时看了画面」的替身）。
	// 怎么交给模型由各适配层决定；找「本轮主人那句话」时跳过它
	Synthetic bool `json:"synthetic,omitempty"`
	// Replay：assistant：这次回答里模型服务要求原样带回的内容（见 ProviderReplay）；不存盘
	Replay *ProviderReplay `json:"-"`
	// Card：tool：这次调用在聊天里出的卡片（派了调查、要主人确认）；App 重新打开对话时照样显示。不交给模型
	Card *Card `json:"card,omitempty"`
	// Changes：tool：这次调用做的改动（见 ChangeRef），一次一张卡片。不交给模型；旧版程序不认得，重写历史时会丢掉
	Changes []ChangeRef `json:"changes,omitempty"`
	// Receipt：tool：这次调用交的小票的编号（一张卡片，内容用的时候按编号取）。不交给模型；旧版程序不认得，重写历史时会丢掉
	Receipt string `json:"receipt,omitempty"`
	// ReceiptAgain：Receipt 是以前交过的那一张，这次没有另记
	ReceiptAgain bool `json:"receipt_again,omitempty"`
	// MemoryPage：tool：这次调用出了记忆页的入口（一张卡片）。不交给模型；旧版程序不认得，重写历史时会丢掉
	MemoryPage bool `json:"memory_page,omitempty"`
	// Mail：tool：这次调用起草、改了一封邮件（一张卡片）。不交给模型；旧版程序不认得，重写历史时会丢掉
	Mail *MailRef `json:"mail,omitempty"`
	// Changed：tool：这次调用改过东西（不是只读的工具，做成了；没等到结果的也算）。办过事的一轮不能当成没办过重新回答
	Changed bool `json:"changed,omitempty"`
	// OwnerOnly：这一条只能跟本人说：没认出是本人的那一轮换成一句不说是什么的（withoutOwnerOnly）。旧版程序不认得，重写历史时会丢掉
	OwnerOnly bool `json:"owner_only,omitempty"`
	// OwnerOnlyCalls：assistant，带着工具调用的：看得到只跟本人说的内容时说的话、写的参数，藏法同 OwnerOnly，调用本身留着（和结果要成对）。
	// 不标成 OwnerOnly：旧版程序藏的时候会把调用一起拿掉
	OwnerOnlyCalls bool `json:"owner_only_calls,omitempty"`
	// OwnerOnlyEnds：OwnerOnly、OwnerOnlyCalls 只管这一条，历史里有它，后面说的话不跟着标（见 privacy）
	OwnerOnlyEnds bool `json:"owner_only_ends,omitempty"`
	// StandIn：assistant：这段字不是模型说的，是系统补的说明（停下、出错、没说话的一轮）
	StandIn bool `json:"stand_in,omitempty"`
	// SystemTail：assistant：Text 末尾有几个字节是系统补的说明（到了输出上限那句），不是模型写的。接着写时从它前面接
	SystemTail int `json:"system_tail,omitempty"`
	// Citations：assistant：这段话的哪几处引用了哪些资料；没有引用时为 nil。不交给模型；旧版程序不认得，重写历史时会丢掉
	Citations *Citations `json:"citations,omitempty"`
	// Consulted：assistant：这一轮查到、读过的网页（见 ConsultedPages），不是逐句的引用；只在回答的模型自己不标引用时有。
	// 不交给模型；旧版程序不认得，重写历史时会丢掉
	Consulted []Source `json:"consulted,omitempty"`
}

// ReplyDelta 是模型流式输出的一段。
type ReplyDelta struct {
	Text      string          // 新增的可见文字（可能为空）
	ToolCalls []ToolCall      // 模型要求调用的工具（可能为空）
	Usage     *ReplyUsage     // 只在最后一段上有
	Stop      StopReason      // 只在最后一段上有意义（最后一段是 StopUnknown = 没说为什么停）
	Replay    *ProviderReplay // 只在最后一段上有：要原样带回的内容（没有时为 nil）
	Thinking  bool            // 开始想了（思考的内容不给）；之后来了文字、工具调用就是想完了
	Cited     *CitedText      // 刚交出的文字里，一处引用写完了：引用了哪几份资料（只有开着引用的服务有）
	Web       *WebFindings    // 只在最后一段上有：模型用服务商自己的联网工具拿到的（没用时为 nil）
}

// WebFindings 是一次请求里，模型用服务商自己的联网工具（搜索、读网页）拿到的。
type WebFindings struct {
	Asked   bool      // 真的用了工具；false = 模型没搜、没读就写了
	Hits    []WebHit  // 搜到的网页，照服务商给的顺序
	Pages   []WebPage // 读到的网页
	Failure string    // 工具没做成时服务商给的错误码；空 = 做成了
}

// WebHit 是搜到的一个网页：网址、标题是服务商给的，Text 是模型依据它写的那几句（没用到它的为空）。
type WebHit struct{ URL, Title, Text string }

// WebPage 是读到的一个网页；Text 是正文（不是文字的，例如 PDF，为空）。
type WebPage struct{ URL, Title, Text string }

// ToolSpec 描述一个可以给模型用的工具。
type ToolSpec struct {
	Name        string
	Title       string // 给人看的名字（外部 MCP 服务声明的；没有时为空）：App 显示工具在做什么时，固定的话里没配说明就用它
	Description string
	Parameters  json.RawMessage // 参数的 JSON Schema
	// CheckArguments 核对参数对不对（问主人之前就核对）；nil = 按 Parameters。Parameters 换过写法、比原来的松时（连接器的）才要给
	CheckArguments       func(arguments map[string]any) error
	RequiresConfirmation bool // 会删除或修改数据（MCP destructiveHint）：执行前要用户口头确认
	// ConfirmInApp：要确认时只能由主人自己在 App 的卡片上点，家里口头同意不算（交给外部服务的、提高月上限）
	ConfirmInApp bool
	ReadOnly     bool           // 只读：不改任何东西。别的工具只有认出了本人才做（见 ErrOwnerOnly）
	Outside      OutsideContent // 结果会不会带回别人写的内容
	// OwnerOnly：只给本人的工具（Toolbox.OfferOnlyTo、连接器里的邮箱）：之后没认出是本人的那几轮里，模型看不到它交回的结果、haro 照着说的话
	//（ChatMessage.OwnerOnly）；这些话也不进那条家里人都能搭话的对话的摘要、不进背景记录、按意思找不到
	OwnerOnly bool
	// MayRequireConfirmation：有时要先问主人（能找回的删除、取消）：要不要问由工具在动手之前判断（AllowRemoval），要问时交回
	// *ConfirmationNeeded。和 RequiresConfirmation（每次都问，工具不用自己说）只会有一个
	MayRequireConfirmation bool
	// Service、ServiceTool：连接器的工具是哪个外部服务的（给主人看的名字）、服务那边叫什么。自带的工具为空
	Service, ServiceTool string
	// OutsideDescription：说明是别人写的（自己填地址接的服务），每一轮都带给模型：这时当成看得到别人写的内容
	OutsideDescription bool
	// Timeout 是这个工具单次执行最多多久（例如连接器连的外部服务比自带的工具慢）；0 = 会话的 ToolTimeout
	Timeout time.Duration
}

// confirmable 判断这个工具会不会要主人确认（每次，或者有时）。
func (s ToolSpec) confirmable() bool { return s.RequiresConfirmation || s.MayRequireConfirmation }

// ToolCall 是模型发起的一次工具调用。ID 在一次会话内唯一（模型没给时由服务端补上），
// 用来把调用和结果对上；各家模型对 ID 格式的要求不同，由适配器按目标模型重写。
type ToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// Toolbox 是服务端自带的工具（大家共用）。
type Toolbox interface {
	Specs() []ToolSpec
	// Call 执行一次调用，返回给模型看的结果（一般是 JSON 文本）。
	Call(ctx context.Context, call ToolCall) (string, error)
}

// PersonalTools 是工具箱可以另外实现的：工具的说明按人补上他自己的信息（例如记账工具里他自己加的分类）。
// 名字、参数、要不要确认和 Specs 一样，只是说明多一段；会话只对认出的本人用它（同连接器，见 useConnectorsOf）。
type PersonalTools interface {
	SpecsFor(person string) []ToolSpec
}

// ConnectorTools 是每个人自己接的外部服务（连接器）的工具：只给接它的那个人，只在声纹认出是本人
// （或者 App 里登录的本人）的那一轮提供。工具名不和自带的撞（实现方保证）。
type ConnectorTools interface {
	// SpecsFor 是这个人现在能用的连接器工具（接好了、开着的）；没有时为空。
	SpecsFor(person string) []ToolSpec
	// CallFor 以这个人的授权执行一次调用。执行方自己再核对：是本人（WithVoiceVerified）、工具开着、会破坏的带着主人的确认。
	CallFor(ctx context.Context, person string, call ToolCall) (string, error)
	// NotAccepted：带着这个人自己填地址接的服务的工具（OutsideDescription），模型服务不收请求；不带就收了。先不再提供，直到他改了连接器
	NotAccepted(person string)
}

// ReplyUsage 是一次回答的用量与诊断信息。
type ReplyUsage struct {
	PromptTokens int // 输入的总数（含下面两项）
	OutputTokens int
	// 提示词缓存（Claude）：命中缓存读进来的、这次写进缓存的输入 token。价格和普通输入不同（读约 0.1 倍、写约 1.25 倍），
	// 记账时分开算；不报缓存的模型都是 0
	CacheReadTokens  int
	CacheWriteTokens int
	// CacheWriteLongTokens 是 CacheWriteTokens 里写进留得久的缓存的（Claude 的 1 小时缓存）：单价比一般的缓存写更高
	CacheWriteLongTokens int
	ThinkingChars        int // 思考内容的字数（只统计，不朗读）；用来查「看不见的输出」
	Requests             int // 这次回答请求了模型几次（调工具时不止一次；add 累加时计数）
	WebSearches          int // 服务商自己的联网搜索搜了几次：按次另收钱
	// Incomplete：请求被打断或出错，用量只知道一部分：OutputTokens 不知道（为 0，不编）；
	// 知道多少输入取决于厂商（Claude 在流的开头就报了输入）。TokensUnknown：连输入也不知道（还没开始就失败了，
	// 或服务端不报用量）。累加时有一次不知道，合计就不知道
	Incomplete    bool
	TokensUnknown bool
	// Estimated：Incomplete 时，不知道的那部分往多了估以后的整份用量。只用来判断花没花到上限，不当成真的用量，也不累加；
	// nil = 没有要估的（服务没收下这次请求，不收钱）
	Estimated *ReplyUsage
}

// InputKnown 是知不知道输入的 token 数（含缓存读写）；OutputKnown 是知不知道输出的 token 数（请求完整结束才知道）。
// 不知道的不往外报（回答结束的事件、观测里都不写），不编成 0。
func (u *ReplyUsage) InputKnown() bool  { return u != nil && !u.TokensUnknown }
func (u *ReplyUsage) OutputKnown() bool { return u.InputKnown() && !u.Incomplete }

// add 把一次模型请求的用量累加进来：调工具时一次回答要请求模型好几次，每次都要计费，
// 只记最后一次会让日志里的用量比账单少。哪一次不知道（不完整），合计就不知道（不完整）。
func (u *ReplyUsage) add(request *ReplyUsage) *ReplyUsage {
	if request == nil { // 这次请求没交出用量：不知道
		request = &ReplyUsage{TokensUnknown: true}
	}
	total := ReplyUsage{}
	if u != nil {
		total = *u
	}
	total.PromptTokens += request.PromptTokens
	total.OutputTokens += request.OutputTokens
	total.CacheReadTokens += request.CacheReadTokens
	total.CacheWriteTokens += request.CacheWriteTokens
	total.CacheWriteLongTokens += request.CacheWriteLongTokens
	total.WebSearches += request.WebSearches
	total.ThinkingChars += request.ThinkingChars
	total.Requests++
	total.Incomplete = total.Incomplete || request.Incomplete
	total.TokensUnknown = total.TokensUnknown || request.TokensUnknown
	return &total
}

// StreamingRecognizer 打开流式转写会话（server_vad）：持续送音频，收「说话开始 / 结束 / 识别结果」事件。
type StreamingRecognizer interface {
	OpenStream(ctx context.Context, config StreamConfig) (RecognizerStream, error)
}

// StreamConfig 是流式转写会话的配置。
type StreamConfig struct {
	TurnDetection realtimeproto.TurnDetection
	WakeWord      bool // 启用唤醒门（haro 扩展）：会话从休眠开始
}

// RecognizerStream 是一个进行中的转写会话。
type RecognizerStream interface {
	// SendAudio 送一块 16kHz 单声道 pcm16。
	SendAudio(ctx context.Context, pcm []byte) error
	// SetAwake 切换唤醒门（只在启用唤醒词时有意义）：false = 休眠，true = 手动唤醒。
	SetAwake(ctx context.Context, awake bool) error
	// SetPlayback 告诉语音前端终端在不在播放回答（打断用）：true = 只听唤醒词（听到即打断），false = 恢复。
	SetPlayback(ctx context.Context, playing bool) error
	// Events 发出 InputAudioBufferSpeechStarted / SpeechStopped / InputAudioTranscriptionCompleted /
	// HaroWakeWordDetected / Error；连接断开时关闭。打开时转写服务确认设置的 SessionUpdated（带着它认的唤醒词）
	// 排在最前面（实现可以不发：会话就不知道唤醒词，终端的提示里不写具体是哪个词）。
	Events() <-chan realtimeproto.ServerEvent
	Close() error
}

type speakerKey struct{}

// WithSpeaker 把这一轮说话人（对话名）放进 ctx：工具执行时据此区分是谁的事（后台调查按人记任务）。
func WithSpeaker(ctx context.Context, person string) context.Context {
	return context.WithValue(ctx, speakerKey{}, person)
}

// SpeakerFrom 取出这一轮说话人；没有时为 SharedPerson（全家共用）。
func SpeakerFrom(ctx context.Context) string {
	if person, ok := ctx.Value(speakerKey{}).(string); ok && person != "" {
		return person
	}
	return SharedPerson
}

type languageKey struct{}

// WithLanguage 把主人这句话的语种放进 ctx（工具存下以后要念给主人的话时用，例如日程的提醒）；空 = 没认出来。
func WithLanguage(ctx context.Context, language string) context.Context {
	return context.WithValue(ctx, languageKey{}, language)
}

// LanguageFrom 取出主人这句话的语种；没有时为空（按默认语言念）。
func LanguageFrom(ctx context.Context) string {
	language, _ := ctx.Value(languageKey{}).(string)
	return language
}

type turnPlaceKey struct{}

// TurnPlace 是正在答的这一轮在哪条对话、主人什么时候说的（完整记录里按它找得到这一轮：编号要收尾时才发）。
type TurnPlace struct {
	Thread string
	At     time.Time // 零值 = 不知道
}

// WithTurnPlace 把正在答的这一轮在哪放进工具执行用的 ctx：记下的东西标明是哪一轮说的。
func WithTurnPlace(ctx context.Context, place TurnPlace) context.Context {
	return context.WithValue(ctx, turnPlaceKey{}, place)
}

// TurnPlaceFrom 取出正在答的这一轮在哪；不在一轮回答里时 At 是零值。
func TurnPlaceFrom(ctx context.Context) TurnPlace {
	place, _ := ctx.Value(turnPlaceKey{}).(TurnPlace)
	return place
}

type voiceVerifiedKey struct{}

// WithVoiceVerified 记下这一轮的话是不是声纹认出的登记过的人说的（算不出声纹、沿用上一句的人时不算）：
// 只许本人做的事（例如定提醒）据此决定做不做。
func WithVoiceVerified(ctx context.Context, verified bool) context.Context {
	return context.WithValue(ctx, voiceVerifiedKey{}, verified)
}

// ErrOwnerOnly 表示这句话没认出是登记过的人说的，会改东西的工具没有做（errors.Is 判断）：不是只读的工具都只听本人的，
// 由执行的一方统一核对（自带的在工具箱、连接器的在连接器），各个工具不用自己查。App 里登录的本人算认出了。
var ErrOwnerOnly = errors.New("这句话没认出是登记过的人说的：只有本人能让你做这件事，所以没有做。照实告诉主人，请他再说一次")

type transcriptKey struct{}

// WithTranscript 把这一轮到现在为止交给模型的对话（历史、主人这句、前几步的工具结果）放进工具执行用的 ctx。
func WithTranscript(ctx context.Context, messages []ChatMessage) context.Context {
	return context.WithValue(ctx, transcriptKey{}, messages)
}

// TranscriptFrom 取出这一轮的对话（例如核对网址是不是在里面出现过）；没有时为空。不要改它。
func TranscriptFrom(ctx context.Context) []ChatMessage {
	messages, _ := ctx.Value(transcriptKey{}).([]ChatMessage)
	return messages
}

// VoiceVerifiedFrom 取出这一轮的话是不是声纹认出的登记过的人说的；没记过（不是在会话里调用）时为 false。
func VoiceVerifiedFrom(ctx context.Context) bool {
	verified, _ := ctx.Value(voiceVerifiedKey{}).(bool)
	return verified
}
