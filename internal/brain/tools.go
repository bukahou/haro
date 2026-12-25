package brain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
)

// toolFailedPrefix 是工具出错时交给模型的结果的开头（后面接错误）。
const toolFailedPrefix = "工具执行失败："

// 工具出错时接在错误后面的附注：参数不对的要马上改了重调；其余的（连不上、超时、上游一时出错）多半是暂时的。
// 实测：只给错误时，小模型之后主人再问也不再调用，一直说「服务在打瞌睡」，所以两种都要求下次重新调用。
// 参数不对时也不能「多半是暂时的」：模型会照着放弃，不改参数（规则和第一次的时间对不上时没定上提醒）。
const (
	invalidArgumentsHint = "（参数不对，不是服务的问题：照工具说明改正参数，这一轮就重新调用；要改的是主人的意思本身（例如时间超出能定的范围）时，先问主人）"
	transientFailureHint = "（多半是暂时的：如实告诉主人这次没查到；主人再问时要重新调用这个工具，不要凭之前的失败回答）"
)

// DefaultToolTimeout 是单次工具执行最多多久的默认值：Options.ToolTimeout 为零时用（服务端没设 HARO_TOOL_TIMEOUT 时就是它，
// 默认值只写在这里）。
const DefaultToolTimeout = 10 * time.Second

// toolTimeout 是这次会话里单次工具执行最多多久（所有工具共用，包括远程 MCP）。
func (s *Session) toolTimeout() time.Duration {
	if s.opts.ToolTimeout > 0 {
		return s.opts.ToolTimeout
	}
	return DefaultToolTimeout
}

// lookAtCameraTool 是服务端内置的「看画面」工具：模型调用时才经 MCP 向终端要一帧（终端能拍时才提供）。
// 怎么看、怎么说都写在工具说明里，不写进系统提示词：没有摄像头时这些说明随工具一起不出现，系统提示词不变。
const lookAtCameraTool = "look_at_camera"

// CameraAnswerChars 是看画面后说给主人听的话的上限（字）：语音每秒约五个字，50 字约十秒。
const CameraAnswerChars = 50

// lookAtCameraInput 是看画面工具的参数。
type lookAtCameraInput struct {
	Question string `json:"question,omitempty" jsonschema:"要看清的是什么。主人的话接着上文（例如「那这个呢」）时把指代说清楚，例如「主人手里这个和刚才那个耳机盒是不是同一个牌子」；只看主人的原话就够时不填"`
}

// 怎么看图的规矩不写在这里：有看画面的专家时规矩在它自己的定义里（vision.md），前台只转述；
// 画面直接交给前台看时（没有专家、或专家出错），规矩随画面那条消息给（directViewNote）。
var lookAtCameraSpec = ToolSpec{Name: lookAtCameraTool,
	Description: "看摄像头拍到的当前画面（调用时才拍）。只有主人问到看得见的东西时才用（例如：你能看到我吗、我旁边有什么、" +
		"我手里拿着什么、我穿的什么）；没看画面就不要说看到了什么，闲聊时也不要提画面。" +
		"调用前说过的话（例如「我看看」），拿到结果后不要再说一遍。",
	Parameters: ParametersFor[lookAtCameraInput]()}

// CameraFrameCaption 是承载画面的那条消息的开头（交给前台、专家的都用它）。
const CameraFrameCaption = "这是摄像头当前画面。"

// frameRecalledNote 是画面那条消息写进历史时的替身（历史里不存图片）。
const frameRecalledNote = "（当时看了摄像头画面；画面不保留，现在要看需要重新调用 " + lookAtCameraTool + "）"

// directViewNote 是画面直接交给前台看时随画面给的看图规矩。
var directViewNote = CameraFrameCaption + "看清形状、颜色和上面的字再下判断。" +
	fmt.Sprintf("回答一两句、不超过 %d 个字：是什么、把握多大（确定 / 看着像 / 不确定）；", CameraAnswerChars) +
	"外观细节主人问到才说；画面里没有的东西不要编。看不清就说看不清，请主人拿近一点或换个角度。" +
	"画面里直接看到的比搜到的资料可靠，两者对不上时以画面为准，并说不确定。认东西要联网查时，搜索词用外观特征加上画面里读到的字。"

// toolSpecs 返回会话这一轮提供的工具：会话自己的（看画面、换性格、交给强模型、提高上限）+ 自带的工具 + 这一轮的人的连接器
// + 有会破坏的工具时的确认、取消（一直带着，见 sessionTool.gate）。交给哪个代理时再按它的允许名单筛（Agent.offer）。
func (s *Session) toolSpecs() []ToolSpec {
	if s.currentConversation().Person() == VisitorPerson {
		return s.visitorToolSpecs()
	}
	return append(append(s.sessionToolSpecs(false), s.toolboxSpecs()...), s.sessionToolSpecs(true)...)
}

// visitorToolSpecs 是给访客的工具（允许名单）：不碰这家人数据的自带工具，会话自己的只给结束对话、交给强模型。
func (s *Session) visitorToolSpecs() []ToolSpec {
	allowed := append([]string{endConversationTool, askStrongerTool}, s.parts.VisitorTools...)
	specs := append(s.sessionToolSpecs(false), s.toolboxSpecs()...)
	return slices.DeleteFunc(specs, func(spec ToolSpec) bool { return !slices.Contains(allowed, spec.Name) })
}

// toolboxSpecs 是这一轮自带的工具，加上这一轮的人的连接器工具（只给声纹认出的本人，见 useConnectorsOf）。
// 自带的工具说明能按人补的（PersonalTools），也只对认出的本人补上他的那一段。
func (s *Session) toolboxSpecs() []ToolSpec {
	var specs []ToolSpec
	person := s.connectorsFor()
	if s.parts.Tools != nil {
		specs = s.parts.Tools.Specs()
		if personal, ok := s.parts.Tools.(PersonalTools); ok && person != "" {
			specs = personal.SpecsFor(person)
		}
	}
	if person != "" && s.parts.Connectors != nil {
		specs = append(specs, s.parts.Connectors.SpecsFor(person)...)
	}
	return specs
}

// hasOutsideDescriptions 判断这一轮交给模型的工具里有没有说明是别人写的。
func (s *Session) hasOutsideDescriptions() bool {
	return slices.ContainsFunc(s.toolboxSpecs(), func(spec ToolSpec) bool { return spec.OutsideDescription })
}

// useConnectorsOf 定这一轮给不给按人的工具（连接器的工具、按人补的工具说明）：verified（声纹认出是登记的人、或 App 里登录的本人）
// 且不是访客、全家共用时给这个人的；否则不给。每一轮开始时调用（系统提示词里的工具介绍按这一轮的清单生成）。
func (s *Session) useConnectorsOf(person string, verified bool) {
	if !verified || person == SharedPerson || person == VisitorPerson || person == s.parts.Residents.Guest {
		person = ""
	}
	s.mu.Lock()
	s.connectorPerson = person
	s.mu.Unlock()
}

// connectorsFor 是这一轮给谁的连接器工具；空 = 不给。
func (s *Session) connectorsFor() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connectorPerson
}

// isConnectorTool 判断这个工具是不是这一轮的人的连接器工具（执行时交给连接器）。
func (s *Session) isConnectorTool(name string) bool {
	person := s.connectorsFor()
	return person != "" && s.parts.Connectors != nil &&
		slices.ContainsFunc(s.parts.Connectors.SpecsFor(person), func(spec ToolSpec) bool { return spec.Name == name })
}

// offeredTools 是系统提示词里介绍的工具：这一轮交给前台的（按前台的允许名单筛过），不含确认、取消
// （只在问过主人之后才用得上，用法写在它们自己的说明里）。
func (s *Session) offeredTools() []ToolSpec {
	specs := s.parts.Front.offer(s.toolSpecs())
	return slices.DeleteFunc(specs, func(spec ToolSpec) bool { return isGateTool(spec.Name) })
}

// toolOverview 是系统提示词里「手边有哪些工具」那一行：从实际提供的清单生成，没提供的不出现（P5）。
func toolOverview(specs []ToolSpec) string {
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	return ToolOverviewOf(names)
}

// ToolOverviewOf 是「手边有哪些工具」那一行的写法（names 为空时是空串）。不经工具箱、由模型服务那边提供的工具
// （例如 Claude 的服务端搜索）也按这个写法介绍。
func ToolOverviewOf(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "你手边的工具：" + strings.Join(names, "、") + "。"
}

// expertReport 是专家看完后交给前台的工具结果（转述的要求只放在这条结果里，不改系统提示词，免得提示词缓存失效）。
// 这一轮只调用了看画面时，专家那句由代码直接念给主人（工具结果就是这一轮的回答），结果里记下已经说了什么；
// 同时调用了别的工具时，由前台把专家那句和别的结果一起说。细节都留在历史里，主人追问时用。
func expertReport(report FrameReport, spokenDirectly bool) string {
	switch {
	case report.Spoken == "":
		return expertDetailsOnlyNote + report.Details
	case spokenDirectly:
		return expertSaidNote + report.Spoken + expertDetailsHeading + report.Details
	default:
		return expertSpokenNote + report.Spoken + expertDetailsHeading + report.Details
	}
}

var (
	expertSaidNote   = "看图更准的专家看了当前画面，已经直接把这句告诉主人：\n"
	expertRecordNote = "看图更准的专家看了当前画面，它的结论："
	expertSpokenNote = "看图更准的专家看了当前画面，替你写好了说给主人听的话。照这句说（不用提专家；可以带上你的口吻，" +
		"但不加内容、不说得更长；调用前说过的话不要再说一遍）：\n"
	expertDetailsHeading = "\n\n专家看到的细节和依据（主人追问时用，不要念出来；它已经按需要联网核对过，不要再为画面里的东西另外去搜）：\n"
	// expertDetailsRecordHeading 是写进历史的那份用的：「不要再另外去搜」只对看画面的这一轮有效，
	// 留在历史里会让之后几轮主人要求查资料时也不去查
	expertDetailsRecordHeading = "\n\n专家看到的细节和依据（主人追问时用，不要念出来）：\n"
	// expertDetailsOnlyNote：专家没把要说的话单独交出来时，前台自己压短。
	expertDetailsOnlyNote = "看图更准的专家看了当前画面，判断如下。用你自己的口吻告诉主人（不用提专家），一两句话、" +
		"不超过 " + strconv.Itoa(CameraAnswerChars) + " 个字：" +
		"它判断是什么、有多大把握，不要说得比它更肯定，不要补充它没说的细节；它请主人拿近或换角度的，照样转达；" +
		"调用前说过的话不要再说一遍。它已经按需要联网核对过，这次不要再为画面里的东西另外去搜。\n\n"
)

// 画面直接交给前台看时的工具结果；专家没看成的，写明没有核对过。
const (
	frameTakenNote   = "已拿到摄像头当前画面，见下一条消息。"
	expertFailedNote = "（本来有专门看图、会上网核对的，这次没来得及或者出错了：照画面说；型号、规格这类没核对过的，照实告诉主人还没核对。）"
)

// captureFailedNote 是拍失败时交给模型的工具结果：说明没拍成和原因（终端给的说明可以直接转述）。
func captureFailedNote(err error) string {
	return "没拍成：" + err.Error() + "。告诉主人现在看不到。"
}

// cameraLook 是一次看画面的结果。
type cameraLook struct {
	frame  []byte       // 拍到的画面；没拍成时为空
	report *FrameReport // 专家的结论；没有专家、专家出错或没拍成时为 nil
	result string       // 交给模型的工具结果（没拍成、或专家出错退回让前台看时）
}

// lookAtCamera 经 MCP 让终端现拍一帧。有看画面的专家时先问专家（带上前台整理的问题 question）；专家出错时退回
// 把画面直接交给前台模型。画面不存盘、不进历史。
func (s *Session) lookAtCamera(ctx context.Context, view cameraView, question string) cameraLook {
	if s.parts.Camera == nil {
		return cameraLook{result: "这个终端没有摄像头，看不到。"}
	}
	started := time.Now()
	frame, err := s.parts.Camera.Capture(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return cameraLook{result: "没看成（被打断了）。"}
		}
		s.logger.Warn("调用工具", "tool", lookAtCameraTool, "err", err, "elapsed", since(started))
		return cameraLook{result: captureFailedNote(err)}
	}
	s.logger.Info("拍了一帧", "frame_bytes", len(frame), "elapsed", since(started))
	if s.parts.FrameExpert != nil {
		frameQuestion := FrameQuestion{Frame: frame, Request: view.request, Question: question}
		if persona := s.currentPersona(); persona != nil {
			frameQuestion.Style = persona.Prompt
		}
		report, err := s.examineFrame(ctx, frameQuestion)
		if err == nil {
			s.logger.Info("调用工具", "tool", lookAtCameraTool, "frame_bytes", len(frame), "by", "专家",
				"spoken_chars", utf8.RuneCountInString(report.Spoken))
			return cameraLook{frame: frame, report: &report}
		}
		if ctx.Err() != nil {
			return cameraLook{result: "没看成（被打断了）。"}
		}
		s.logger.Warn("看画面的专家出错：这次把画面直接交给前台模型", "err", err)
		return cameraLook{frame: frame, result: frameTakenNote + expertFailedNote}
	}
	s.logger.Info("调用工具", "tool", lookAtCameraTool, "frame_bytes", len(frame))
	return cameraLook{frame: frame, result: frameTakenNote}
}

// examineFrame 把画面交给看画面的专家（子任务，经 EnterAgent 记进代理链）。
func (s *Session) examineFrame(ctx context.Context, question FrameQuestion) (FrameReport, error) {
	ctx, err := EnterAgent(ctx, s.logger, s.parts.FrameExpert.AgentName(), Subtask)
	if err != nil {
		return FrameReport{}, err
	}
	return s.parts.FrameExpert.ExamineFrame(ctx, question)
}

// frameMessages 是承载画面的用户消息：只有画面要交给前台模型看时才有（由专家看了、或没拍成时为空）。
func (look cameraLook) frameMessages() []ChatMessage {
	if look.report != nil || len(look.frame) == 0 {
		return nil
	}
	return []ChatMessage{{Role: RoleUser, Text: directViewNote, Images: [][]byte{look.frame}}}
}

// speakDirectly 判断专家那句能不能直接当这一轮的回答：这一轮只调用了看画面、专家单独交出了要说的话。
func (look cameraLook) speakDirectly(calls []ToolCall) bool {
	return len(calls) == 1 && look.report != nil && look.report.Spoken != ""
}

// toolResult 是交给模型的工具结果。
func (look cameraLook) toolResult(spokenDirectly bool) string {
	if look.report != nil {
		return expertReport(*look.report, spokenDirectly)
	}
	return look.result
}

// historyResult 是历史里这次看画面记成的样子：专家的结论和细节（主人追问时用），不带「照这句说」这类只对这一轮的要求。
func (look cameraLook) historyResult(spokenDirectly bool) string {
	switch {
	case look.report == nil:
		return look.result
	case spokenDirectly: // 告诉了主人什么 + 细节
		return expertSaidNote + look.report.Spoken + expertDetailsRecordHeading + look.report.Details
	case look.report.Spoken == "":
		return expertRecordNote + look.report.Details
	default:
		return expertRecordNote + "「" + look.report.Spoken + "」" + expertDetailsRecordHeading + look.report.Details
	}
}

// runTool 执行一次工具调用（带说话人、这一轮的收集处和工具的期限），交回工具的结果或错误。
// record 是这一轮的记录：工具用 OnDelivered 登记的事记在这里。
func (s *Session) runTool(ctx context.Context, record *turnRecord, call ToolCall) (string, error) {
	ctx, span := tracer.Start(ctx, "brain.tool")
	defer span.End()
	timeout := s.toolTimeout()
	ctx, private := WithOwnerOnlyMark(ctx)
	defer func() {
		if private.Noted() {
			record.ownerOnly = append(record.ownerOnly, call.ID)
		}
	}()
	if spec, ok := s.specOf(call.Name); ok {
		if spec.Timeout > 0 {
			timeout = spec.Timeout
		}
		if spec.Outside == OutsideAlways { // 出错时的说明也可能是对方写的：不等结果
			record.guard.noteOutside()
		}
		private.noted = spec.OwnerOnly
	}
	person := s.currentConversation().Person()
	ctx = WithLanguage(WithTranscript(ctx, record.transcript), s.currentLanguage())
	ctx = WithTurnPlace(ctx, TurnPlace{Thread: s.currentConversation().Thread(), At: record.startedAt})
	ctx, cancel := context.WithTimeout(WithDeliveries(WithTurnGuard(WithVoiceVerified(WithSpeaker(ctx, person), record.voiceVerified), record.guard), record), timeout)
	defer cancel()
	started := time.Now()
	var result string
	var err error
	switch {
	case s.isConnectorTool(call.Name):
		result, err = s.parts.Connectors.CallFor(ctx, person, call)
	case s.parts.Tools != nil:
		result, err = s.parts.Tools.Call(ctx, call)
	default:
		err = fmt.Errorf("没有叫 %s 的工具", call.Name)
	}
	span.SetAttributes(semconv.GenAIOperationNameExecuteTool, semconv.GenAIToolName(call.Name), semconv.GenAIToolCallID(call.ID))
	recordSpanError(span, LogError(ctx, err)) // 报错的文字常把查的东西原样带回来（连接器的是对方写的）
	arguments, _ := json.Marshal(call.Arguments)
	s.logger.Info("调用工具", "tool", call.Name, "arguments", LogText(ctx, string(arguments)), "elapsed", since(started), "err", LogError(ctx, err))
	return result, err
}

// toolResultText 是一次工具调用交给模型的结果文字；出错时把错误也交给模型，让它如实告诉用户。
func toolResultText(result string, err error) string {
	if err != nil {
		var spoken SpokenError
		switch {
		case errors.As(err, &spoken), errors.Is(err, ErrOwnerOnly), errors.Is(err, ErrNoRetry): // 例如额度用完、没认出本人：不是暂时的，不提示重试
			return toolFailedPrefix + err.Error()
		case errors.Is(err, ErrInvalidArguments):
			return toolFailedPrefix + err.Error() + invalidArgumentsHint
		}
		return toolFailedPrefix + err.Error() + transientFailureHint
	}
	return result
}

// 交给模型的工具结果的上限（字）：一次的、一轮合计的。太长的结果每一步都要重新带着，又贵又慢，超过模型的上限整个请求会被拒。
// 平常的结果几百到几千字；定值。
const (
	maxToolResultRunes     = 20_000
	maxTurnToolResultRunes = 60_000
)

const (
	emptyToolResult     = "（工具没有返回内容）"
	toolResultCut       = "\n（结果太长，后面的没有给：要的话缩小范围再查）"
	toolResultOverLimit = "（这一轮查到的内容已经太多，这次的结果没有给：先用已有的回答主人）"
)

// limitResult 让交给模型的结果不空、不过长（见上面的上限）。
func (r *turnRecord) limitResult(result string) string {
	if strings.TrimSpace(result) == "" {
		return emptyToolResult
	}
	length, allowed := utf8.RuneCountInString(result), min(maxToolResultRunes, maxTurnToolResultRunes-r.resultRunes)
	r.resultRunes += min(length, max(allowed, 0))
	switch {
	case length <= allowed:
		return result
	case allowed <= 0:
		return toolResultOverLimit
	}
	return string([]rune(result)[:allowed]) + toolResultCut
}

// assignToolCallIDs 给没有 ID 的调用补上会话内唯一的 ID（ollama 不一定给 ID）。
func (s *Session) assignToolCallIDs(calls []ToolCall) {
	conversation := s.currentConversation()
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = conversation.nextToolCallID()
		}
	}
}
