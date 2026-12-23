package brain

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/bukahou/haro/internal/toolschema"
)

// 确认闸：找不回来的、发给别人的、要花钱的操作（ToolSpec.RequiresConfirmation）每次都先问主人；能找回的删除、取消
// （ToolSpec.MayRequireConfirmation）平常直接做，看过别人写的内容、一次太多时才问（由工具在动手之前判断，见 AllowRemoval）。
//  1. 模型调用它 → 先核对这一轮说话的是登记过声纹的人；不是就不做。再按工具的定义校验参数；不对就把哪里不对交回模型，不存下。
//  2. 都对 → 存成一条待确认的操作（ConfirmationStore：编号、工具、参数、要动的几条、到期时间）。
//     家里：这一轮的最后由代码把要动的几条念给主人、问他要不要做（不靠模型转述）；App 里出一张确认卡片。
//  3. 主人回答。家里这句话照常交给模型；主人算不算同意由模型判断，同意就调用 confirm_action、不同意就调用 cancel_action
//     （有要确认的工具时这两个工具的定义一直带着，见 sessionTool.gate）。App 里只认主人在卡片上点的；交给外部服务的、提高月上限（ToolSpec.ConfirmInApp）
//     只能在 App 里点，家里提出来的由代码告诉主人去 App 里点。
//  4. confirm_action → 再核对：还在等确认、没过期、是之后的一轮、这次醒着的时候念给主人听过、这一轮说话的是登记过的人（家里的还要这次醒着期间
//     有一句确实像他，不够就请他再说一次、再不够去 App 里点）、
//     参数还合工具现在的定义 → 取走（只有一处取得到）、用当初存下的参数执行（不用模型这次给的），执行时带上主人的确认
//     （Confirmation，经 ctx）；要动的东西这中间变了就不做、重新问。执行失败时交回 failed，不算做成。
//     cancel_action → 作废，同一个人其他待确认的一并作废；在卡片上点的取消只作废那一张。过期的自动作废。
// 只有「这一次允许」和「拒绝」，没有「以后都允许」。
//
// 执行方自己也守门（不假设上游拦过）：工具箱、连接器、提高月度上限都核对 ctx 里主人的确认，见不到就拒绝。
// 以后别的入口（手机、后台代理）要执行会破坏的操作，也要先取得主人的确认、带着它来。

// Confirmation 是主人对一次会破坏的操作的确认，由确认闸在执行时放进 ctx（WithConfirmation），执行方据此核对。
type Confirmation struct {
	ActionID string // 待确认操作的编号
	Tool     string // 确认的是哪个工具
	Person   string // 谁确认的（按声纹认出的对话名）
	// Items 是主人看到（听到）的、要动的几条：执行方拿它和现在的比，变了就不做（AllowRemoval）。没有这一层的为空
	Items []ActionItem
}

type ownerConfirmationKey struct{}

// WithConfirmation 把主人的确认放进执行用的 ctx。
func WithConfirmation(ctx context.Context, confirmation Confirmation) context.Context {
	return context.WithValue(ctx, ownerConfirmationKey{}, confirmation)
}

// ConfirmationFrom 取出 ctx 里主人的确认；没有时 ok 为 false。
func ConfirmationFrom(ctx context.Context) (Confirmation, bool) {
	confirmation, ok := ctx.Value(ownerConfirmationKey{}).(Confirmation)
	return confirmation, ok
}

// ErrNotConfirmed 表示执行方没见到主人对这次操作的确认（errors.Is 判断）。
var ErrNotConfirmed = errors.New("没有主人的确认")

// AskReason 是能找回的操作这次为什么要先问主人。
type AskReason string

const (
	AskOutsideContent AskReason = "outside_content" // 模型看得到别人写的内容，里面可能藏着这个要求
	AskMany           AskReason = "many"            // 这一轮一共要删掉、取消的超过 MaxUnaskedRemovals 条
	AskOutsideMany    AskReason = "outside_many"    // 模型看得到别人写的内容，又一共要动超过 MaxUnaskedRemovals 条（AllowBatch）
	AskChanged        AskReason = "changed"         // 主人确认的那几条，现在和当时不一样了
	AskNoTurn         AskReason = "no_turn"         // 不在一轮回答里（不知道看没看过别人写的内容）
)

// ConfirmationNeeded 是工具在动手之前交回的「这次要先问主人」（errors.As 判断；也算 ErrNotConfirmed）：什么都还没做。
type ConfirmationNeeded struct {
	Reason AskReason    `json:"reason"`
	Items  []ActionItem `json:"items"` // 要动的几条
}

func (e *ConfirmationNeeded) Error() string {
	return fmt.Sprintf("%v：要动 %d 条，先问主人（%s）", ErrNotConfirmed, len(e.Items), e.Reason)
}

func (e *ConfirmationNeeded) Is(target error) bool { return target == ErrNotConfirmed }

type askOnlyKey struct{}

// WithAskOnly 标明这次调用只来问「要先问主人的话，动的是哪几条」（卡片上的「再来一次」）：有时才问的工具什么都不做，交回要动的几条
// （ConfirmationNeeded），没有要动的就报错。
func WithAskOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, askOnlyKey{}, true)
}

// AskOnly 判断这次调用是不是只来问的。
func AskOnly(ctx context.Context) bool {
	only, _ := ctx.Value(askOnlyKey{}).(bool)
	return only
}

// errNothingToAsk：只来问的那次，没有要动的东西。
var errNothingToAsk = errors.New("现在没有要动的东西")

// answerAskOnly 是只来问的那次交回的：要动的几条，或者没有要动的。
func answerAskOnly(items []ActionItem) error {
	if len(items) == 0 {
		return errNothingToAsk
	}
	return &ConfirmationNeeded{Reason: AskNoTurn, Items: items}
}

// MaxUnaskedRemovals 是一轮里一共删掉、取消几条以内不用先问（能找回的）；一次能动好几条的（AllowBatch）看得到别人写的内容时也按它。
const MaxUnaskedRemovals = 3

// AllowRemoval 是能找回的删除、取消的执行方在动手之前的核对，返回 nil 才能做：items 是要动的几条，从现在的数据里取。
// 主人确认过、内容没变的，或者这一轮不用问的才行，要问的交回 *ConfirmationNeeded。允许的都算进这一轮删了几条。
func AllowRemoval(ctx context.Context, tool string, items []ActionItem) error {
	return allowItems(ctx, tool, items, (*TurnGuard).removeUnasked, (*TurnGuard).countRemoved)
}

// AllowBatch 是一次能动好几条、不删东西、改得回来的操作（打勾）动手之前的核对：平常不问；模型看得到别人写的内容、又一共要动超过
// MaxUnaskedRemovals 条的先问（一大批从清单里没了、都不再催，和删掉差不多）。
func AllowBatch(ctx context.Context, tool string, items []ActionItem) error {
	return allowItems(ctx, tool, items, (*TurnGuard).batchUnasked, (*TurnGuard).countBatched)
}

// allowItems 是按条数的核对：unasked 判断再动几条要不要先问（不用问的顺便算进这一轮），count 把主人确认过的几条算进这一轮。
func allowItems(ctx context.Context, tool string, items []ActionItem, unasked func(*TurnGuard, int) AskReason, count func(*TurnGuard, int)) error {
	if AskOnly(ctx) {
		return answerAskOnly(items)
	}
	guard, _ := ctx.Value(turnGuardKey{}).(*TurnGuard)
	if confirmation, err := RequireConfirmation(ctx, tool, ""); err == nil {
		if !sameItems(confirmation.Items, items) {
			return askFirst(ctx, AskChanged, items)
		}
		count(guard, len(recordsIn(items)))
		return nil
	}
	if reason := unasked(guard, len(recordsIn(items))); reason != "" {
		return askFirst(ctx, reason, items)
	}
	return nil
}

// AllowChange 是不删东西、但会改东西的工具（记住、改）要不要先问主人的核对：主人确认过、要改的那一条没变的，或者模型看不到别人写的
// 内容的才行。改成什么照当初存下的参数，不会变，不用再比（「十分钟后」这种写法，执行时算出来的时间会差一点）。
func AllowChange(ctx context.Context, tool string, items []ActionItem) error {
	if AskOnly(ctx) {
		return answerAskOnly(items)
	}
	guard, _ := ctx.Value(turnGuardKey{}).(*TurnGuard)
	if confirmation, err := RequireConfirmation(ctx, tool, ""); err == nil {
		if !sameItems(recordsIn(confirmation.Items), recordsIn(items)) {
			return askFirst(ctx, AskChanged, items)
		}
		return nil
	}
	if reason := guard.changeUnasked(); reason != "" {
		return askFirst(ctx, reason, items)
	}
	return nil
}

// askFirst 是动手之前交回的「这次要先问主人」。要动的几条也交给模型看：里面标着别人写的，这一轮就算看过。
func askFirst(ctx context.Context, reason AskReason, items []ActionItem) error {
	if slices.ContainsFunc(items, func(item ActionItem) bool { return item.FromOutside }) {
		NoteOutsideContent(ctx)
	}
	return &ConfirmationNeeded{Reason: reason, Items: items}
}

// RequireConfirmation 是执行方的核对：ctx 里要带着主人对 tool 这次操作的确认，确认的人是按声纹认出的人；
// person 不为空时还要是这个人确认的。
func RequireConfirmation(ctx context.Context, tool, person string) (Confirmation, error) {
	confirmation, ok := ConfirmationFrom(ctx)
	switch {
	case !ok:
		return Confirmation{}, fmt.Errorf("%w：%s 会删掉或改掉东西，要主人确认后才能执行", ErrNotConfirmed, tool)
	case confirmation.Tool != tool:
		return Confirmation{}, fmt.Errorf("%w：主人确认的是 %s，不是 %s", ErrNotConfirmed, confirmation.Tool, tool)
	case confirmation.Person == "" || confirmation.Person == SharedPerson || confirmation.Person == VisitorPerson:
		return Confirmation{}, fmt.Errorf("%w：%s 的确认没有认出是谁", ErrNotConfirmed, tool)
	case person != "" && confirmation.Person != person:
		return Confirmation{}, fmt.Errorf("%w：%s 是 %s 确认的，不是 %s", ErrNotConfirmed, tool, confirmation.Person, person)
	}
	return confirmation, nil
}

const (
	confirmActionTool = "confirm_action"
	cancelActionTool  = "cancel_action"
)

// DefaultConfirmationTimeout 是待确认的操作多久没确认就作废：Options.ConfirmationTimeout 为零时用（服务端没设
// HARO_CONFIRMATION_TIMEOUT 时就是它，默认值只写在这里）。
const DefaultConfirmationTimeout = 10 * time.Minute

// turnCounter 给每一轮编号（确认必须在发起之后的一轮）。只在这个进程里有效、不存盘：从库里读回来的操作都算以前的轮次提出的。
var turnCounter atomic.Int64

type actionInput struct {
	ActionID string `json:"action_id" jsonschema:"待确认操作的编号（needs_confirmation 结果里的 action_id）"`
}

var (
	confirmActionSpec = ToolSpec{Name: confirmActionTool, Parameters: ParametersFor[actionInput](),
		Description: "主人同意了刚才问的那件事时调用：按编号执行那次待确认的操作（用当初的参数）。" +
			"主人的回答算不算同意由你判断：明确同意才调用；没听清、答非所问、只是叫了你，都不算同意，可以再问一次。"}
	cancelActionSpec = ToolSpec{Name: cancelActionTool, Parameters: ParametersFor[actionInput](),
		Description: "主人不同意、或者说算了时调用：作废那次待确认的操作（同一个人别的待确认操作也一并作废）。"}
)

// confirmationResult 是交给模型的确认闸结果。
type confirmationResult struct {
	Status    string          `json:"status"` // needs_confirmation / invalid_arguments / denied / refused / cancelled / done / failed / unknown
	ActionID  string          `json:"action_id,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"` // 存下的参数（校验时编好的 JSON）
	Items     []string        `json:"items,omitempty"`     // 要动的几条（写成字的）
	ExpiresIn int             `json:"expires_in_seconds,omitempty"`
	Result    string          `json:"result,omitempty"` // 执行之后工具交回的结果；失败时是出错的说明
	Note      string          `json:"note,omitempty"`
}

// text 编成交给模型的 JSON：字段都是字符串、数字和已经编好的 JSON（Arguments），编码不会出错。
func (r confirmationResult) text() string {
	data, _ := json.Marshal(r)
	return string(data)
}

// specOf 是名为 name 的工具的定义：会话自己的（这一轮不提供时也给出它的定义）、自带的、这一轮的人的连接器的；不认识时 ok 为 false。
func (s *Session) specOf(name string) (ToolSpec, bool) {
	for _, tool := range sessionTools {
		if tool.name == name {
			spec, _ := tool.offer(s)
			return spec, true
		}
	}
	for _, spec := range s.toolboxSpecs() {
		if spec.Name == name {
			return spec, true
		}
	}
	return ToolSpec{}, false
}

// requiresConfirmation 判断这个工具是不是每次都要过确认闸（看它的定义上的标注）。
func (s *Session) requiresConfirmation(name string) bool {
	spec, ok := s.specOf(name)
	return ok && spec.RequiresConfirmation
}

// validateArguments 按工具的参数定义校验模型给的参数，交回编成 JSON 的参数。和执行时那一层同一个定义（交给模型的那份换过写法的，按
// ToolSpec.CheckArguments）：问主人之前就知道参数对不对，不让主人确认一个执行不了的操作。
func validateArguments(spec ToolSpec, arguments map[string]any) (json.RawMessage, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	raw, err := json.Marshal(arguments)
	if err != nil {
		return nil, fmt.Errorf("参数格式不对: %w", err)
	}
	check := spec.CheckArguments
	if check == nil && len(spec.Parameters) > 0 {
		parameters, err := toolschema.ParseParameters(spec.Parameters)
		if err != nil {
			return nil, err
		}
		check = parameters.CheckArguments
	}
	if check != nil {
		if err := check(arguments); err != nil {
			return nil, fmt.Errorf("参数不对: %w", err)
		}
	}
	return raw, nil
}

// callOrAsk 执行一次调用；每次都要确认的、工具自己说这次要先问的，存下来问主人（没有执行）。
func (s *Session) callOrAsk(ctx context.Context, record *turnRecord, call ToolCall) string {
	if s.requiresConfirmation(call.Name) {
		return s.holdForConfirmation(ctx, record, call, nil)
	}
	result, err := s.runTool(ctx, record, call)
	var needed *ConfirmationNeeded
	if errors.As(err, &needed) {
		return s.holdForConfirmation(ctx, record, call, needed)
	}
	if spec, ok := s.specOf(call.Name); ok && !spec.ReadOnly && (err == nil || outcomeUnknown(err)) {
		record.markChanged(call)
	}
	return toolResultText(result, err)
}

// outcomeUnknown 判断这个错误是不是「开始做了、没等到结果」：可能做成了。
func outcomeUnknown(err error) bool {
	return errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// holdForConfirmation 拦下一次要确认的调用：说话的不是登记过的人就不做；参数不对就交回哪里不对、不存下；
// 都对就存成待确认的操作，把要点交给模型。needed 是工具自己说要先问时交回的（带着要动的几条）；nil = 每次都要确认的。
// 家里由代码在这一轮的最后念给主人（askOwner）；打字会话（App）里主人在卡片上点确认 / 取消。两边都记下确认卡片，在 App 里打开那条对话看得到。
func (s *Session) holdForConfirmation(ctx context.Context, record *turnRecord, call ToolCall, needed *ConfirmationNeeded) string {
	if !record.voiceVerified {
		s.logger.Info("要确认的操作：这句话没认出是登记过的人，不做", "tool", call.Name)
		return confirmationResult{Status: "denied", Tool: call.Name,
			Note: "这件事只有登记过声纹的人能让你做，这句话没认出是谁，所以没有做。照实告诉对方。"}.text()
	}
	spec, _ := s.specOf(call.Name)
	arguments, err := validateArguments(spec, call.Arguments)
	if err != nil {
		s.logger.Info("要确认的操作：参数不对，没有存下", "tool", call.Name, "err", err)
		return confirmationResult{Status: "invalid_arguments", Tool: call.Name,
			Note: err.Error() + "。没有存下，也还没问主人：按工具的参数定义改好再调用。"}.text()
	}
	items, why := s.itemsOf(spec, call), ""
	if needed != nil {
		items, why = needed.Items, askReasonNotes[needed.Reason]
	}
	conversation, now, timeout := s.currentConversation(), time.Now(), s.confirmationTimeout()
	action := ConfirmationRecord{Person: conversation.Person(), Thread: conversation.Thread(), ActionID: conversation.nextActionID(), Source: s.via(),
		TerminalID: s.parts.TerminalID, Tool: call.Name, Arguments: arguments, Items: items, AppOnly: spec.ConfirmInApp, ProposedAt: now, ExpiresAt: now.Add(timeout),
		State: ConfirmationOpen}
	if err := conversation.propose(action, record.turn); err != nil {
		s.logger.Error("要确认的操作没存下：不做，也不问", "tool", call.Name, "err", err)
		return confirmationResult{Status: "failed", Tool: call.Name,
			Note: "没存下这件要确认的事，所以没有执行、也没法问主人。照实告诉主人这次没办成，请他过一会儿再说一次。"}.text()
	}
	record.proposed = append(record.proposed, action.ActionID)
	record.asking = append(record.asking, action.ActionID)
	s.logger.Info("要确认的操作：先问主人", "tool", call.Name, "action", action.ActionID, "items", len(items), "expires_in", timeout)
	ShowCard(ctx, Card{Kind: CardConfirmation, ActionID: action.ActionID, Tool: call.Name, ExpiresAt: action.ExpiresAt, Items: items})
	note := spokenConfirmationNote
	if action.AppOnly {
		note = inAppConfirmationNote
	}
	if s.parts.TextOnly {
		record.asked = append(record.asked, action.ActionID)
		note = cardConfirmationNote
	}
	result := confirmationResult{Status: "needs_confirmation", ActionID: action.ActionID, Tool: call.Name, Arguments: arguments,
		ExpiresIn: int(timeout.Seconds()), Note: why + note}
	for _, item := range s.opts.Phrases.ConfirmationItems(s.currentLanguage(), items) {
		result.Items = append(result.Items, item.Text())
	}
	return result.text()
}

// itemsOf 是每次都要确认的一次调用要给主人看的：提高上限是加多少，别的照参数写（连接器的写明哪个服务、哪个工具、全部参数）。
func (s *Session) itemsOf(spec ToolSpec, call ToolCall) []ActionItem {
	if call.Name == RaiseMonthlyCapTool {
		return []ActionItem{{Amount: s.opts.MonthlyRaise}}
	}
	return CallItems(spec, call.Arguments)
}

func (s *Session) confirmationTimeout() time.Duration {
	if s.opts.ConfirmationTimeout > 0 {
		return s.opts.ConfirmationTimeout
	}
	return DefaultConfirmationTimeout
}

// askReasonNotes 告诉模型平常直接做的这次为什么要先问（主人问起时照实说）。
var askReasonNotes = map[AskReason]string{
	AskOutsideContent: "为什么要先问：这段对话里有别人写的内容（网页、邮件、手机日历里的邀请、图片……），这时记住、改、删除、取消都要主人点头。",
	AskMany:           fmt.Sprintf("为什么要先问：这一轮一共要删掉、取消的超过 %d 条。", MaxUnaskedRemovals),
	AskOutsideMany:    fmt.Sprintf("为什么要先问：这段对话里有别人写的内容（网页、邮件、手机日历里的邀请、图片……），这时一下子动超过 %d 条要主人点头。", MaxUnaskedRemovals),
	AskChanged:        "为什么又要问：主人刚才确认的那几条，现在的内容和当时不一样了，所以没有做。",
}

// spokenConfirmationNote：家里由代码在你说完以后把要做的事原样念给主人（askOwner），模型不用转述、也转述不了别的意思。
const spokenConfirmationNote = "还没有执行。你说完以后，系统会把要做的事（items）原样念给主人、问他要不要做：你不用复述，也不要自己再问一遍，更不要说已经做了；" +
	"别的事该说的照说。主人回答后，同意就调用 " + confirmActionTool + "，不同意就调用 " + cancelActionTool + "。"

// inAppConfirmationNote：家里提出来、只能在 App 里点的：由代码告诉主人去 App 里点，不问他。
const inAppConfirmationNote = "还没有执行。这件事只能由主人自己在 App 里点头，家里口头说「好」不算：已经放进 App 的「等你处理」了。你说完以后，系统会告诉主人是哪件事、去 App 里点；" +
	"你不用复述，不要问他要不要做，也不要说已经做了。主人说不要了，就调用 " + cancelActionTool + "。"

// cardConfirmationNote：打字会话里，确认只能由主人在卡片上点（模型不能代为确认）；主人打字说不要了，还可以作废。
const cardConfirmationNote = "还没有执行。聊天里已经给主人出了一张确认卡片（要动哪几条、确认 / 取消）。" +
	"用你自己的话把要做的事（按 items）说清楚，请主人在卡片上点「确认」；不要自己确认，也不要让主人打字回答。" +
	"主人打字说不要了，就调用 " + cancelActionTool + "。"

// askOwner 是这一轮最后要念给主人听的：把存下的、还在等的几件事原样说出来问他（家里的会话；App 里出的是卡片）。没有时为空。
func (s *Session) askOwner(record *turnRecord) string {
	if s.parts.TextOnly {
		return ""
	}
	question, language := "", s.currentLanguage()
	for _, id := range record.asking {
		if action, ok := s.openAction(id); ok {
			if action.AppOnly { // 不问他：告诉他去 App 里点
				question += s.opts.Phrases.confirmInApp(language, action.Tool, action.Items)
				continue
			}
			record.asked = append(record.asked, id)
			question += s.opts.Phrases.confirmationQuestion(language, action.Tool, action.Items)
		}
	}
	return question
}

// openAction 是这条对话里还在等确认的一次。
func (s *Session) openAction(id string) (ConfirmationRecord, bool) {
	action, ok, err := s.currentConversation().confirmation(id)
	if err != nil {
		s.logger.Warn("读待确认的操作出错", "action", id, "err", err)
	}
	return action, err == nil && ok && action.StateAt(time.Now()) == ConfirmationOpen
}

// markAsked 在这一轮说完以后记下：这几件事问过主人了，他下一句同意就能执行。
func (s *Session) markAsked(record *turnRecord) {
	if len(record.asked) == 0 {
		return
	}
	conversation := s.currentConversation()
	s.mu.Lock()
	s.lastAsked = nil
	for _, id := range record.asked {
		key := confirmationKey{conversation.Person(), conversation.Thread(), id}
		s.asked[key] = true
		s.lastAsked = append(s.lastAsked, key)
	}
	s.mu.Unlock()
	if err := conversation.confirmations.MarkConfirmationsAsked(conversation.Person(), conversation.Thread(), record.asked); err != nil {
		s.logger.Warn("没记下已经问过主人：服务端这时重启的话，这几件事会作废", "err", err)
	}
}

// askedHere 判断这件事在这次醒着的时候问过主人、问话没被打断。睡过、换了终端、重启过的要先再说一遍是哪一件：
// 主人这时说的「好」不一定是在答它。
func (s *Session) askedHere(action ConfirmationRecord) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[action.key()]
}

// heardUnsure 记下这件事因为声音不够像没确认成，返回以前是不是已经有过一次（再来一次还不够，就请他去 App 里点）。
func (s *Session) heardUnsure(action ConfirmationRecord) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsure == nil {
		s.unsure = map[confirmationKey]bool{}
	}
	before := s.unsure[action.key()]
	s.unsure[action.key()] = true
	return before
}

// confirmAction 执行 confirm_action：核对都过了，才用当初存下的参数执行。
func (s *Session) confirmAction(ctx context.Context, record *turnRecord, call ToolCall) string {
	in, err := DecodeArguments[actionInput](call.Arguments)
	if err != nil {
		return confirmationResult{Status: "refused", Note: err.Error()}.text()
	}
	conversation := s.currentConversation()
	refuse := func(note string) string {
		s.logger.Info("确认没通过", "action", in.ActionID, "why", note)
		return confirmationResult{Status: "refused", ActionID: in.ActionID, Note: note}.text()
	}
	action, found, err := conversation.confirmation(in.ActionID)
	if err != nil {
		s.logger.Error("读待确认的操作出错：不执行", "action", in.ActionID, "err", err)
		return refuse("这次没读出要确认的是什么，没有执行。照实告诉主人，请他过一会儿再说一次。")
	}
	switch {
	case !found:
		return refuse("没有这个编号的待确认操作：没有执行。要做的话重新调用那个工具。")
	case action.StateAt(time.Now()) == ConfirmationExpired:
		return refuse("已经过期了，没有执行。告诉主人已经过期；要做的话重新调用那个工具，再问一次。")
	case action.State != ConfirmationOpen:
		return refuse("这次操作已经处理过了（执行过、取消了或作废了）：没有再执行一次。要再做的话重新调用那个工具。")
	case !s.handles(action):
		return refuse("这件事是在 App 里提出的，要主人在 App 的确认卡片上点，家里说的不算：没有执行。照实告诉主人。")
	case action.AppOnly && record.decision == nil:
		if !s.parts.TextOnly && !slices.Contains(record.asking, action.ActionID) { // 再告诉他一遍去哪点
			record.asking = append(record.asking, action.ActionID)
		}
		return refuse("这件事只能由主人自己在 App 里点，家里说的不算：没有执行。")
	case conversation.proposedIn(action.ActionID) >= record.turn:
		return refuse("要等主人回答之后（下一句话）才能确认：不要自己确认。")
	case !record.voiceVerified:
		return refuse("这句话没认出是登记过声纹的人，不能确认：没有执行。")
	case !s.parts.TextOnly && !record.voiceSure:
		if s.heardUnsure(action) {
			return refuse("没有执行：声音还是不够像主人，家里确认不了。请他在 App 的「等你处理」里点「确认」；不要再让他重复说。")
		}
		return refuse("没有执行：这次听着不够像主人本人。请他再清楚地说一次要不要做（说长一点，靠近一点），不要说已经做了。")
	case s.parts.TextOnly && (record.decision == nil || record.decision.ActionID != in.ActionID):
		return refuse("打字的对话里，要主人在确认卡片上点「确认」才执行，不能由你确认：没有执行。请主人点卡片。")
	case !s.parts.TextOnly && !s.askedHere(action):
		if !slices.Contains(record.asking, action.ActionID) {
			record.asking = append(record.asking, action.ActionID)
		}
		return refuse("没有执行：问过以后睡过、换过终端，或者问的时候被打断了，主人这句不一定是在答它。你说完以后，系统会再念一遍是哪件事、问他要不要做；" +
			"等他下一句再确认。")
	}
	pending, err := s.storedCall(action)
	if err != nil {
		s.logger.Warn("主人确认了，但这个工具现在用不了：不执行", "action", action.ActionID, "tool", action.Tool, "err", err)
		if taken, err := conversation.take(action.ActionID); err == nil && taken {
			s.finishAction(conversation, action, ConfirmationFailed, ReasonUnavailable)
		}
		return refuse("没有执行：" + err.Error() + "。照实告诉主人；要做的话按工具现在的说明重新调用，再问一次。")
	}
	if taken, err := conversation.take(action.ActionID); err != nil || !taken {
		if err != nil {
			s.logger.Error("取走待确认的操作出错：不执行", "action", action.ActionID, "err", err)
		}
		return refuse("这次操作刚刚在别处处理过了，或者没取到：没有执行。")
	}
	return s.executeTaken(ctx, record, call, action, pending)
}

// storedCall 是当初存下的那次调用；工具现在没有了、参数不合它现在的定义（中间发过版、服务改了工具）时报错。
func (s *Session) storedCall(action ConfirmationRecord) (ToolCall, error) {
	spec, ok := s.specOf(action.Tool)
	if !ok {
		return ToolCall{}, errors.New("这个工具现在用不了")
	}
	arguments, err := decodeStoredArguments(action.Arguments)
	if err != nil {
		return ToolCall{}, err
	}
	if _, err := validateArguments(spec, arguments); err != nil {
		return ToolCall{}, err
	}
	return ToolCall{Name: action.Tool, Arguments: arguments}, nil
}

// decodeStoredArguments 读存下的参数：数字照原样（连接器的编号可能是 64 位整数，变成浮点数会差几位）。
func decodeStoredArguments(raw json.RawMessage) (map[string]any, error) {
	if raw == nil {
		return nil, errors.New("内容已经清掉了")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var arguments map[string]any
	if err := decoder.Decode(&arguments); err != nil {
		return nil, fmt.Errorf("存下的参数读不出: %w", err)
	}
	return arguments, nil
}

// executeTaken 执行取走了的一次，记下做得怎样，把结果交给模型。confirming 是确认的那次调用。
func (s *Session) executeTaken(ctx context.Context, record *turnRecord, confirming ToolCall, action ConfirmationRecord, pending ToolCall) string {
	conversation := s.currentConversation()
	s.logger.Info("主人确认了：执行", "action", action.ActionID, "tool", action.Tool)
	confirmed := WithConfirmation(ctx, Confirmation{ActionID: action.ActionID, Tool: action.Tool, Person: conversation.Person(), Items: action.Items})
	result, err := s.executeConfirmed(confirmed, record, pending)
	var needed *ConfirmationNeeded
	switch {
	case err == nil:
		record.markChanged(confirming)
		s.finishAction(conversation, action, ConfirmationConfirmed, "")
		return confirmationResult{Status: "done", ActionID: action.ActionID, Tool: action.Tool, Result: result}.text()
	case errors.As(err, &needed): // 要动的东西变了：没有做，按现在的重新问
		s.logger.Info("主人确认的内容变了：没有执行，重新问", "action", action.ActionID, "tool", action.Tool)
		s.finishAction(conversation, action, ConfirmationFailed, ReasonContentChanged)
		return s.holdForConfirmation(ctx, record, pending, needed)
	case outcomeUnknown(err):
		record.markChanged(confirming)
		s.logger.Warn("主人确认了，执行到一半没等到结果", "action", action.ActionID, "tool", action.Tool, "err", LogError(ctx, err))
		s.finishAction(conversation, action, ConfirmationConfirmed, ReasonOutcomeUnknown)
		return confirmationResult{Status: "unknown", ActionID: action.ActionID, Tool: action.Tool, Result: err.Error(),
			Note: "主人确认了，也开始做了，但没等到结果：可能做成了，也可能没有。照实告诉主人不确定，请主人先看一眼（能查的话你先查）；" +
				"不要说没做成，也不要直接再做一次。"}.text()
	}
	s.logger.Warn("主人确认了，但执行失败", "action", action.ActionID, "tool", action.Tool, "err", LogError(ctx, err))
	s.finishAction(conversation, action, ConfirmationFailed, ReasonExecutionFailed)
	return confirmationResult{Status: "failed", ActionID: action.ActionID, Tool: action.Tool, Result: err.Error(),
		Note: "主人确认了，但没有做成（原因见 result）。照实告诉主人没做成，不要说做好了；要再做的话重新调用那个工具，再问一次。"}.text()
}

// finishAction 记下一次操作执行得怎样；记不下只留日志：事情已经做了（或没做成），不会因此再做一次（已经取走了）。
func (s *Session) finishAction(conversation *Conversation, action ConfirmationRecord, state ConfirmationState, reason ConfirmationReason) {
	if err := conversation.confirmations.FinishConfirmation(action.Person, action.Thread, action.ActionID, state, reason, time.Now()); err != nil {
		s.logger.Warn("没记下这次操作的结果", "action", action.ActionID, "state", state, "err", err)
	}
}

// handles 判断这个会话能不能确认、取消这次操作：终端上的只管终端上提出的（家里随口一句不会执行、作废 App 里等着的），
// 打字会话能处理这条对话里的全部。
func (s *Session) handles(action ConfirmationRecord) bool {
	return s.parts.TextOnly || action.Source == ViaTerminal
}

// cancelAction 执行 cancel_action：作废这个人在这条对话里待确认的操作（终端上只作废终端上提出的）。主人是在卡片上点的，只作废那一张：
// 他说的是具体一件，别的还等着。
func (s *Session) cancelAction(record *turnRecord, call ToolCall) string {
	in, _ := DecodeArguments[actionInput](call.Arguments) // 编号不对也照样作废全部：主人说了不要
	if decision := record.decision; decision != nil && in.ActionID != decision.ActionID {
		return confirmationResult{Status: "refused", ActionID: in.ActionID, Note: "主人这次点的是另一张卡片：这一件没有作废，还等着他点。"}.text()
	}
	conversation, now := s.currentConversation(), time.Now()
	open, err := conversation.confirmations.OpenConfirmations(conversation.Person(), conversation.Thread(), now)
	dropped := 0
	if err == nil {
		var ids []string
		for _, action := range open {
			if s.handles(action) && (record.decision == nil || action.ActionID == record.decision.ActionID) {
				ids = append(ids, action.ActionID)
			}
		}
		dropped, err = conversation.confirmations.CancelConfirmations(conversation.Person(), conversation.Thread(), ids, "", now)
	}
	if err != nil {
		s.logger.Error("作废待确认的操作出错", "action", in.ActionID, "err", err)
		return confirmationResult{Status: "failed", ActionID: in.ActionID, Note: "没有执行，但这次没能作废它：过一会儿它会自己过期。照实告诉主人。"}.text()
	}
	s.logger.Info("主人不同意：作废待确认的操作", "action", in.ActionID, "dropped", dropped)
	return confirmationResult{Status: "cancelled", ActionID: in.ActionID, Note: "已作废，没有执行。"}.text()
}

// 过期的一次不能重新提出来时的两种原因（errors.Is 判断）。
var (
	ErrNoSuchAction = errors.New("没有这次要确认的操作")
	ErrCannotRetry  = errors.New("这次操作不能重新提出来了：没有过期、内容已经清掉，或者要动的东西没有了")
)

// ProposeAgain 把过期的一次操作重新提出来（App 卡片上的「再来一次」，打字会话里用）：什么都不执行，仍要主人再点一次确认。
// 和当初提出时一样走一遍：工具现在还在不在、参数合不合它现在的定义、要动的是哪几条（内容变了以现在的为准）。
func (s *Session) ProposeAgain(ctx context.Context, person, language, actionID string) (ConfirmationRecord, error) {
	s.useConversationOf(person)
	s.useConnectorsOf(person, true)
	s.rememberLanguage(language)
	conversation := s.currentConversation()
	action, ok, err := conversation.confirmation(actionID)
	switch {
	case err != nil:
		return ConfirmationRecord{}, err
	case !ok:
		return ConfirmationRecord{}, ErrNoSuchAction
	case !action.CanRetryAt(time.Now()):
		return ConfirmationRecord{}, ErrCannotRetry
	}
	call, err := s.storedCall(action)
	if err != nil {
		return ConfirmationRecord{}, fmt.Errorf("%w：%w", ErrCannotRetry, err)
	}
	spec, _ := s.specOf(call.Name)
	items := s.itemsOf(spec, call)
	switch {
	case spec.RequiresConfirmation:
	case !spec.MayRequireConfirmation: // 提出以后改成了从来不问的：调了就会做
		return ConfirmationRecord{}, fmt.Errorf("%w：这个工具现在不用确认", ErrCannotRetry)
	default:
		_, err := s.parts.Tools.Call(WithAskOnly(WithVoiceVerified(WithSpeaker(ctx, person), true)), call)
		var needed *ConfirmationNeeded
		if !errors.As(err, &needed) {
			return ConfirmationRecord{}, fmt.Errorf("%w：%w", ErrCannotRetry, cmp.Or(err, errNothingToAsk))
		}
		items = needed.Items
	}
	now := time.Now()
	reopened, err := conversation.confirmations.ReopenConfirmation(person, conversation.Thread(), actionID, items, now, now.Add(s.confirmationTimeout()))
	if err != nil {
		return ConfirmationRecord{}, err
	}
	if !reopened { // 两处同时点「再来一次」：先到的已经重新提出来了
		return ConfirmationRecord{}, ErrCannotRetry
	}
	s.logger.Info("过期的操作重新提出来：等主人确认", "action", actionID, "tool", call.Name, "items", len(items))
	action, _, err = conversation.confirmation(actionID)
	return action, err
}

// confirmationSpecs 是确认、取消两个工具的定义：有会破坏的工具时一直有（见 sessionTool.gate）。
func (s *Session) confirmationSpecs() []ToolSpec { return s.sessionToolSpecs(true) }

// applyDecision 按主人在确认卡片上点的确认或作废那次操作（和模型调用 confirm_action / cancel_action 同样的核对），
// 记成这一轮的一段工具往来，交回要接在这一轮请求里的两条消息（调用和结果），模型据此告诉主人结果。
func (s *Session) applyDecision(ctx context.Context, record *turnRecord) []ChatMessage {
	decision := record.decision
	name := cancelActionTool
	if decision.Confirm {
		name = confirmActionTool
	}
	calls := []ToolCall{{Name: name, Arguments: map[string]any{"action_id": decision.ActionID}}}
	s.assignToolCallIDs(calls)
	call := calls[0]
	round := record.beginRound("", calls)
	var result string
	if decision.Confirm {
		result = s.confirmAction(s.withCards(ctx, record, round, call), record, call) // 做了的改动、内容变了重新问的，都出卡片
	} else {
		result = s.cancelAction(record, call)
	}
	record.recordResult(round, call, result)
	s.keepOpenTurn(record) // 已经执行了：模型还没说结果服务端就重启的话，历史里也要有
	return []ChatMessage{{Role: RoleAssistant, ToolCalls: calls}, {Role: RoleTool, ToolName: name, ToolCallID: call.ID, Text: result}}
}
