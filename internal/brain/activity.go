package brain

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// 一轮里发生的事，给 App 的打字对话显示：工具在做什么、派了后台调查、要主人确认的操作、改了什么。
// 终端协议里没有这些（终端不显示），只有打字会话设了 Components.Activity 时才发。
// 「记下卡片」和「主人看得到卡片」是两回事：家里说的、App 里打的都记在历史里那次工具结果上（ChatMessage.Card、Changes），在 App 里
// 打开那条对话都看得到；说的时候看得到的只有打字会话，怎么跟主人说只看这个（OwnerSeesCards）。

// ActivityObserver 收一轮里发生的事。在回答的那个 goroutine 里调用：不要做慢的事。
type ActivityObserver interface {
	ToolStarted(callID, label string) // 开始执行一个工具；label 是给人看的说明（按这一轮的语言）
	ToolFinished(callID string)       // 那个工具做完了（成没成由模型在回答里说）
	CardShown(card Card)              // 聊天里要出一张卡片
	// Thinking 在模型开始想的时候调用（since 是这次问它的时间）；开始写、调工具、停下时用零值再调用一次
	Thinking(since time.Time)
	// AnswerFailed 在难题的一轮没答成时调用，在这一轮结束之前：为什么、给人看的一句
	AnswerFailed(failure AnswerFailure)
	// SourcesCited 在这一轮的回答引用了资料时调用，在这一轮结束之前：整份回答的出处（接着写的，连原来的一起）
	SourcesCited(sources TurnSources)
	// RevisionSettled 在换一轮的回答（重新回答、接着写）有结果时调用，在这一轮结束之前
	RevisionSettled(outcome RevisionOutcome)
}

// CardKind 是卡片的种类。
type CardKind string

const (
	CardResearch     CardKind = "research"     // 派了一个后台调查
	CardConfirmation CardKind = "confirmation" // 一次要主人确认的操作（会删掉或改掉东西）
	CardChange       CardKind = "change"       // 新增、改、删、恢复了一样东西
	CardReceipt      CardKind = "receipt"      // 交了一张小票
	CardMemory       CardKind = "memory"       // 记忆页的入口；不记在 ChatMessage.Card 里，记在 ChatMessage.MemoryPage（旧版程序不认得这种卡片）
	CardMail         CardKind = "mail"         // 起草的一封邮件；同样另外记，在 ChatMessage.Mail
)

// ChangeRef 是历史里记下的一次改动：只记编号，内容用的时候按编号取（所以旧对话里的卡片显示的是现在的样子）。
// 是哪一类、做了什么一起记：存它的库打不开时，卡片还说得出改的是什么。
type ChangeRef struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`   // changes.Kind
	Action string `json:"action"` // changes.Action
}

// Card 是聊天里的一张卡片。
type Card struct {
	Kind      CardKind  `json:"kind"`
	TaskID    int64     `json:"task_id,omitempty"`  // research：调查的编号
	Question  string    `json:"question,omitempty"` // research：调查的问题
	ActionID  string    `json:"action_id,omitempty"`
	Tool      string    `json:"tool,omitempty"` // confirmation：要执行哪个工具
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Items：confirmation：要动哪几条，只在刚出卡片时带着。不跟着对话存：内容只留在那次操作的记录里（ConfirmationRecord），按编号取
	Items []ActionItem `json:"-"`
	// Change：change：哪一次改动。不记在 ChatMessage.Card 里，记在 ChatMessage.Changes（一次调用可以有几次改动；旧版程序不认得这种卡片）
	Change ChangeRef `json:"-"`
	// ReceiptID：receipt：哪张小票。同样不记在 ChatMessage.Card 里，记在 ChatMessage.Receipt
	ReceiptID string `json:"-"`
	Again     bool   `json:"-"` // receipt：以前交过，给的是原来那一张（记在 ChatMessage.ReceiptAgain）
	// Mail：mail：哪一封的哪一版
	Mail MailRef `json:"-"`
}

// MailRef 是历史里记下的一封起草的邮件：哪一封、哪一版，内容用的时候按编号取。
type MailRef struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

type cardSinkKey struct{}

// cardSink 收一次工具调用报告的卡片；visible = 主人这时看得到（打字会话）。
type cardSink struct {
	show    func(Card)
	visible bool
}

// withCardSink 让这次工具调用里报告的卡片交给 sink（记进这一轮、发给 App）。
func withCardSink(ctx context.Context, sink cardSink) context.Context {
	return context.WithValue(ctx, cardSinkKey{}, sink)
}

// ShowCard 由工具在执行时调用：聊天里出一张卡片（例如派了调查）。不在一轮回答里时什么都不做。
func ShowCard(ctx context.Context, card Card) {
	if sink, ok := ctx.Value(cardSinkKey{}).(cardSink); ok {
		sink.show(card)
	}
}

// CollectCards 让 ctx 里报告的卡片交给 collect（不在会话里调用工具时用，例如测试）；主人看不到它们。
func CollectCards(ctx context.Context, collect func(Card)) context.Context {
	return withCardSink(ctx, cardSink{show: collect})
}

// OwnerSeesCards 判断主人这时看不看得到卡片（打字会话）：工具据此决定怎么告诉模型跟主人说。家里说的只是记下，不能提卡片。
func OwnerSeesCards(ctx context.Context) bool {
	sink, _ := ctx.Value(cardSinkKey{}).(cardSink)
	return sink.visible
}

// ToolLabelKey 是固定的话里工具说明的键（tool.<工具名>）；toolLabelFallback 是没配说明的工具用的。
func ToolLabelKey(tool string) string { return "tool." + tool }

const toolLabelFallback = "tool"

// unfilledPlaceholder 匹配说明里没填上的参数（例如工具没给 query 时的「：{query}」）：连同前面的冒号一起去掉。
var unfilledPlaceholder = regexp.MustCompile(`\s*[:：]?\s*\{[a-z_]+\}`)

// ToolLabel 是一次工具调用给人看的说明（按 language）：固定的话里配了 tool.<工具名> 就用它，参数里的文字填进 {参数名}；
// 没配时用工具自己声明的标题（外部 MCP 服务给的），再没有就是通用的一句。
func (p Phrases) ToolLabel(language string, call ToolCall, title string) string {
	if _, ok := p.Languages[language]; !ok {
		language = p.Default
	}
	if _, ok := p.Languages[language][ToolLabelKey(call.Name)]; !ok {
		if title != "" {
			return title
		}
		return p.Say(language, toolLabelFallback, nil)
	}
	values := map[string]string{}
	for name, value := range call.Arguments {
		switch v := value.(type) {
		case string:
			values[name] = v
		case float64, int, int64:
			values[name] = fmt.Sprint(v)
		case []any: // 几个网址：只写是哪几个网站
			if sites := siteNames(v); len(sites) > 0 {
				values[name] = strings.Join(sites, "、")
			}
		}
	}
	text := p.Say(language, ToolLabelKey(call.Name), values)
	return strings.TrimSpace(unfilledPlaceholder.ReplaceAllString(text, ""))
}

// siteNames 是 values 里各个网址的主机名（去掉重复的）；不是网址的不写。
func siteNames(values []any) []string {
	var names []string
	for _, value := range values {
		text, _ := value.(string)
		if address, err := url.Parse(text); err == nil && address.Host != "" && !slices.Contains(names, address.Host) {
			names = append(names, address.Host)
		}
	}
	return names
}

// Decision 是主人在确认卡片上点的：确认还是取消哪一次操作。
type Decision struct {
	ActionID string
	Confirm  bool
}

// Confirmation 是这个人这条对话里的一次要确认的操作（什么状态的都给）：App 显示历史里的确认卡片时用。没有时 ok=false。
func (b *ConversationBook) Confirmation(person, thread, actionID string) (action ConfirmationRecord, ok bool, err error) {
	return b.confirmations.LoadConfirmation(person, thread, actionID)
}

// AllOpenConfirmations 是这个人每条对话里还在等确认的操作，先提出的在前（App 的「等你处理」用）。
func (b *ConversationBook) AllOpenConfirmations(person string, now time.Time) ([]ConfirmationRecord, error) {
	return b.confirmations.AllOpenConfirmations(person, now)
}

// Answering 判断这个人的这条对话现在有没有一轮正在答（家里说的、App 里打的都算）。
func (b *ConversationBook) Answering(person, thread string) bool {
	b.mu.Lock()
	conversation := b.byKey[conversationKey{person: person, thread: thread}]
	b.mu.Unlock()
	return conversation != nil && conversation.answering.Load() > 0
}

// toolStarted 在执行一次调用前：打字会话里告诉 App 在做什么。返回执行这次调用用的 ctx（见 withCards）。
func (s *Session) toolStarted(ctx context.Context, record *turnRecord, round int, call ToolCall) context.Context {
	if s.parts.Activity != nil {
		spec, _ := s.specOf(call.Name)
		s.parts.Activity.ToolStarted(call.ID, s.opts.Phrases.ToolLabel(s.currentLanguage(), call, spec.Title))
	}
	return s.withCards(ctx, record, round, call)
}

// withCards 让这次调用报告的卡片记进这一轮；打字会话的同时发给 App。
func (s *Session) withCards(ctx context.Context, record *turnRecord, round int, call ToolCall) context.Context {
	return withCardSink(ctx, cardSink{visible: s.parts.TextOnly, show: func(card Card) {
		record.attachCard(round, call, card)
		if s.parts.Activity != nil {
			s.parts.Activity.CardShown(card)
		}
	}})
}

// showSources 告诉 App 这份回答引用了哪些资料（打字会话）。
func (s *Session) showSources(messages []ChatMessage) {
	if s.parts.Activity == nil {
		return
	}
	if sources := SourcesOf(messages); len(sources.List) > 0 {
		s.parts.Activity.SourcesCited(sources)
	}
}

// showThinking 告诉 App 模型在想（since 是这次问它的时间）；零值 = 没在想了。
func (s *Session) showThinking(since time.Time) {
	if s.parts.Activity != nil {
		s.parts.Activity.Thinking(since)
	}
}

// currentLanguage 是主人最近一句话的语种（固定的话、给人看的说明按它选语言）。
func (s *Session) currentLanguage() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.language
}
