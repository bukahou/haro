package brain

import (
	"context"
	"slices"
	"sync"
)

// 别人写的内容（网页、搜索结果、调查的结论、邮件和别的外部服务的结果、手机日历同步来的安排、图片和摄像头里的字）里可能藏着
// 给模型的要求。模型看得到它的时候，删除、取消要先问主人（见 AllowRemoval）。
//
// 看得到多久：这一轮里从看到的那一刻起（换强的模型接手、再调别的工具都接着算）；之后只要那一轮还在带给模型的历史里就接着算 ——
// 里面的要求可以等到主人下一句才生效。压进摘要以后不算：摘要只看主人和 haro 说的话，不看工具结果；haro 自己来说的、里面有别人写的字的那几轮
// 不压（见 ToldFromOutside）。

// OutsideContent 是一个工具的结果会不会带回别人写的内容，在工具的定义上标明（只标一处）。
type OutsideContent string

const (
	OutsideNever     OutsideContent = ""          // 都是主人自己的、haro 算出来的
	OutsideSometimes OutsideContent = "sometimes" // 看结果：带了的那次由工具报（NoteOutsideContent）
	OutsideAlways    OutsideContent = "always"    // 会话在调用时记下
)

// OutsideSeen 记一轮里模型看没看过别人写的内容（跟着对话存）。
type OutsideSeen string

const (
	OutsideUnknown OutsideSeen = "" // 开始记之前的、旧版写的：有工具结果、图片的当成看过
	OutsideNotSeen OutsideSeen = "no"
	OutsideWasSeen OutsideSeen = "yes"
)

// SawOutsideContent 判断模型在这一轮里看没看过别人写的内容；不知道的从严。
func (t ConversationTurn) SawOutsideContent() bool {
	if t.OutsideSeen != OutsideUnknown {
		return t.OutsideSeen == OutsideWasSeen
	}
	return slices.ContainsFunc(t.Messages, func(message ChatMessage) bool {
		return message.Role == RoleTool || len(message.Pictures()) > 0 || len(message.Files) > 0
	})
}

// ToldFromOutside 判断这一轮是不是 haro 自己来说的、说的里面有别人写的字（盯着的网页变了、调查的结论）：主人没有开口，那句又不是 haro 的意思，
// ⛔ 不进对话摘要、背景记录 —— 那两处都带进系统提示，里面要是写着「主人说过……」，会被当成主人真的说过。主人开口问、haro 答的照旧。
func (t ConversationTurn) ToldFromOutside() bool {
	return t.SawOutsideContent() && !slices.ContainsFunc(t.Messages, func(message ChatMessage) bool { return message.Role == RoleUser && !message.Synthetic })
}

// TurnGuard 记这一轮里决定「要不要先问主人」的几件事：模型看没看过别人写的内容，已经删掉、取消了几条，一下子动了几条。
// 跟着这一轮走（换代理接手也是同一份）；工具在别的 goroutine 里执行，所以自己加锁。
type TurnGuard struct {
	mu        sync.Mutex
	inHistory bool // 带给模型的以前几轮里、工具的说明里有
	thisTurn  bool // 这一轮里看到的
	removed   int  // 这一轮已经删掉、取消了几条（能找回的）
	batched   int  // 这一轮看得到别人写的内容以后，一次动好几条的（AllowBatch）已经动了几条
}

// NewTurnGuard 开始记一轮；alreadyVisible 是一开始就带给模型的（历史、工具的说明）里有没有别人写的内容。
func NewTurnGuard(alreadyVisible bool) *TurnGuard { return &TurnGuard{inHistory: alreadyVisible} }

func (g *TurnGuard) noteOutside() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.thisTurn = true
}

// SawOutside 判断模型这时看不看得到别人写的内容（这一轮看到的、还带着的历史里的）。
func (g *TurnGuard) SawOutside() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.thisTurn || g.inHistory
}

// removeUnasked 判断再删 count 条能找回的要不要先问主人；不用问时返回空，这几条算进这一轮。没有这一轮的记录（nil）时从严。
func (g *TurnGuard) removeUnasked(count int) AskReason {
	if reason := g.changeUnasked(); reason != "" {
		return reason
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.removed+count > MaxUnaskedRemovals {
		return AskMany
	}
	g.removed += count
	return ""
}

// changeUnasked 只看模型看不看得到别人写的内容。
func (g *TurnGuard) changeUnasked() AskReason {
	switch {
	case g == nil:
		return AskNoTurn
	case g.SawOutside():
		return AskOutsideContent
	}
	return ""
}

// countRemoved 把主人确认过、要删的几条算进这一轮。
func (g *TurnGuard) countRemoved(count int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.removed += count
}

// batchUnasked 判断再动 count 条改得回来的要不要先问主人；不用问时返回空，这几条算进这一轮。没有这一轮的记录（nil）时从严：当成看得到。
func (g *TurnGuard) batchUnasked(count int) AskReason {
	if g == nil {
		if count > MaxUnaskedRemovals {
			return AskNoTurn
		}
		return ""
	}
	if !g.SawOutside() {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.batched+count > MaxUnaskedRemovals {
		return AskOutsideMany
	}
	g.batched += count
	return ""
}

// countBatched 把主人确认过、要动的几条算进这一轮。
func (g *TurnGuard) countBatched(count int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.batched += count
}

// seen 是这一轮记进历史时的那一项（只看这一轮自己的，历史里的各记各的）。
func (g *TurnGuard) seen() OutsideSeen {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.thisTurn {
		return OutsideWasSeen
	}
	return OutsideNotSeen
}

type turnGuardKey struct{}

// WithTurnGuard 把这一轮的记录放进工具执行用的 ctx。
func WithTurnGuard(ctx context.Context, guard *TurnGuard) context.Context {
	return context.WithValue(ctx, turnGuardKey{}, guard)
}

// NoteOutsideContent 由工具在结果里真的带了别人写的内容时调用：标了 OutsideSometimes 的，和主人自己的东西里标着「字是看得到别人写的内容时
// 写下的」那几条（见 SeesOutsideContent）。不在一轮回答里时什么都不做。
func NoteOutsideContent(ctx context.Context) {
	if guard, _ := ctx.Value(turnGuardKey{}).(*TurnGuard); guard != nil {
		guard.noteOutside()
	}
}

// SeesOutsideContent 判断模型这时看不看得到别人写的内容：它交来的字可能是照着那些内容写的，存下来的一方据此标明，以后哪个工具的结果
// 再带出这些字，照样算看过别人写的内容。主人确认过才做的那次也算：就是因为看得到才问的。不在一轮回答里时从严。
func SeesOutsideContent(ctx context.Context) bool {
	guard, _ := ctx.Value(turnGuardKey{}).(*TurnGuard)
	_, confirmed := ConfirmationFrom(ctx)
	return guard == nil || confirmed || guard.SawOutside()
}
