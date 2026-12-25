package brain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// haro 来找主人的（到点的提醒、到期没办的催、调查查完了），每找一次在主对话（VoiceThread）里恰好一轮：说出来的是说的那一轮
// （runAnnouncement），只响一声、只放在 App 的由 PutOutreach 加一轮。走哪条路由 internal/outreach 定，这里只管留下这一轮。
//
// 恰好一轮靠 Outreach.ID：同一次找他总是同一个编号，这一轮和它的记录写在同一次保存里（ConversationStore.SaveConversation）。没说完就断了
// 再说一遍、写了这一轮还没来得及记下「说过了」就重启，都会再来一次：找得到这个编号，改的还是那一轮。

// Outreach 是一轮对着哪一条「haro 找你」的消息。
type Outreach struct {
	ID     string // 同一次找他总是同一个
	Kind   string // 哪一类（internal/outreach 的 Kind）
	Target OutreachTarget
	// Important：要紧的提醒，没人应会再说一遍（internal/outreach）。Lead、Due 是这一次提醒提前多久、在什么时候响（再说一遍之前拿它们问日历：
	// 这一次还在不在、现在该怎么说）；不是提醒的为零值
	Important bool
	Lead      time.Duration
	Due       time.Time
}

// OutreachTarget 是点开去哪：哪一页、那一页上的哪一件（空 = 就是那一页）；日程的还有是哪一次（那一次的开始，重复的靠它分）。
type OutreachTarget struct {
	Screen, ID      string
	OccurrenceStart time.Time
}

// OutreachTurns 按编号找「haro 找你」的那一轮（对话库实现）：已经不在带给模型的历史里的、重启以前写的，靠它找。
type OutreachTurns interface {
	// OutreachSeq 是这个编号写在第几轮；没有这一条时 ok 为 false。
	OutreachSeq(person, id string) (seq int, ok bool, err error)
	// RewriteTurn 改完整记录里的一轮（已经不在带给模型的历史里的）：只换消息和怎么结束的。
	RewriteTurn(person string, seq int, turn ConversationTurn) error
}

// FindOutreachIn 接上对话库里的记录（组装时、开始接待之前调用一次）；不调用 = 只在内存里找。
func (b *ConversationBook) FindOutreachIn(turns OutreachTurns) { b.outreach = turns }

// errOutreachNotSaved 表示这一轮没存进对话库：内存里可能有，重启就没了，之后要再存一次。
var errOutreachNotSaved = errors.New("「找你」的这一轮没存进对话库")

// OutreachMessage 是只放进主对话、不念出来的一条。
type OutreachMessage struct {
	Outreach Outreach
	Note     string // 系统附注：这是什么、家里响没响
	Text     string
	// FromOutside：见 AnnouncementLine；OwnerOnly：见 Announcement
	FromOutside bool
	OwnerOnly   bool
	NoContent   bool // 见 Announcement.NoContent
}

// PutOutreach 把一条「找你」放进这个人的主对话；有一轮正在答就等它答完，排在后面（不插在中间：正在答的那一轮不受影响，模型看到的历史只在
// 末尾变长）。已经有这一条的（上次说到一半断了、放了没记成）改成现在的样子。存进对话库才算成；出错的可以再来一次，不会多出一轮。
func (b *ConversationBook) PutOutreach(ctx context.Context, person string, message OutreachMessage) error {
	conversation := b.enter(person, VoiceThread)
	defer b.leave(conversation)
	turn := outreachTurn(message.Outreach, EndingCompleted, message.FromOutside, message.Note, ChatMessage{Role: RoleAssistant, Text: stripEmotionTags(message.Text), OwnerOnly: message.OwnerOnly, OwnerOnlyEnds: message.NoContent})
	for {
		_, placed, err := conversation.placeOutreach(turn, true)
		if placed {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(outreachWaitPoll):
		}
	}
}

// outreachWaitPoll：等正在答的那一轮时隔多久看一次；定值
const outreachWaitPoll = 100 * time.Millisecond

// HasOutreach 判断这一条在主对话里有没有、存没存进对话库。
func (b *ConversationBook) HasOutreach(person, id string) bool {
	conversation := b.enter(person, VoiceThread)
	defer b.leave(conversation)
	_, found, err := conversation.findOutreach(id)
	return found && err == nil && !conversation.saveFailed.Load()
}

// outreachTurn 整理成历史里的一轮：系统附注（这是什么）+ haro 说的那句。
func outreachTurn(outreach Outreach, ending TurnEnding, fromOutside bool, note string, said ChatMessage) ConversationTurn {
	turn := ConversationTurn{At: time.Now(), Ending: ending, Messages: []ChatMessage{situationMessage(note), said}, Outreach: &outreach}
	if fromOutside {
		turn.OutsideSeen = OutsideWasSeen
	}
	turn.Messages[0].OwnerOnly, turn.Messages[0].OwnerOnlyEnds = said.OwnerOnly, said.OwnerOnlyEnds
	return turn
}

// 没认出是本人的那一轮里，只能跟本人说的那几条换成的话。
const (
	ownerOnlyNote = "haro 找过主人一次，是什么事只能跟他本人说。这一句没认出是本人：有人问起来，请本人来问。"
	ownerOnlySaid = "（这一句只跟主人本人说，没有给你。有人问起来，请本人来问。）"
	// ownerOnlyResult 代替只给本人的工具交回的结果
	ownerOnlyResult = "（查到的只给主人本人看，这一句没认出是本人：没有给你。有人问起来，请本人来问。）"
)

// privacy 是带给模型的历史里有没有只跟本人说的。有的话，这一轮说的、写进工具参数的都标上：分不清哪一句说的是它（接着问「他还说什么了」，
// 不用再读信也答得出来）。
//
// 什么时候停：source 是有内容原样在（工具交回的、haro 来说的那一条）。它移出窗口以后，紧跟着的几轮还带着看得到它时说的话，照样标，但是标成
// OwnerOnlyEnds，不再往后传 —— 不然一轮接一轮，读过一次信就再也恢复不了。
type privacy struct{ seen, source bool }

func privacyOf(history []ChatMessage) (found privacy) {
	for _, message := range history {
		if message.KeptForOwner() && !message.OwnerOnlyEnds {
			found.seen = true
			found.source = found.source || message.OwnerOnly && (message.Role == RoleTool || message.Synthetic)
		}
	}
	return found
}

// withoutOwnerOnly 把历史里只能跟本人说的几条换掉（改的是传进来的这一份）：说的话、工具交回的，和看着它写的工具参数（照着信记的一件要办的，
// 标题就在里面）。那几次调用交回的也换掉：常把写进去的再说一遍。
func withoutOwnerOnly(history []ChatMessage) []ChatMessage {
	results, written := map[string]bool{}, map[string]bool{} // 按调用的编号：结果只跟本人说的；看着它写的
	for _, message := range history {
		if message.Role == RoleTool && message.OwnerOnly {
			results[message.ToolCallID] = true
		}
		for _, call := range message.ToolCalls { // 有的模型服务每一轮都从头编号：撞上的都算
			written[call.ID] = written[call.ID] || message.OwnerOnlyCalls
		}
	}
	for i, message := range history {
		switch {
		case message.Role == RoleAssistant && len(message.ToolCalls) > 0: // 调用和结果要成对，只换说的话和参数
			calls := slices.Clone(message.ToolCalls)
			for at, call := range calls {
				if results[call.ID] || written[call.ID] {
					calls[at].Arguments = nil
				}
			}
			if message.OwnerOnlyCalls {
				message = ChatMessage{Role: RoleAssistant}
				if history[i].Text != "" {
					message.Text = ownerOnlySaid
				}
			}
			message.ToolCalls = calls
			history[i] = message
		case message.Role == RoleTool && (message.OwnerOnly || written[message.ToolCallID]):
			history[i] = ChatMessage{Role: RoleTool, ToolName: message.ToolName, ToolCallID: message.ToolCallID, Text: ownerOnlyResult}
		case !message.OwnerOnly:
		case message.Synthetic:
			history[i] = situationMessage(ownerOnlyNote)
		default:
			history[i] = ChatMessage{Role: message.Role, Text: ownerOnlySaid}
		}
	}
	return history
}

// cutOutreachNote 是「haro 找你」没放完时的附注：那句话留整句（App 里要看得出是什么事），在附注里写明主人听到了哪些（heard，按句算；空 = 一句都没有）。
// differs：念的和记下的不一样，只说没放完。
func cutOutreachNote(note, heard string, differs bool) string {
	switch {
	case heard == "":
		return note + "这句没有放完就断了，主人一个字都没听到。"
	case differs:
		return note + "没有念完就断了，主人只听到前面一点。"
	}
	return note + "这句没有放完就断了，主人最多听到：「" + heard + "」。"
}

// noteOutreachCut 把第 seq 轮的附注换成 note、标成没说完；已经是这样、不在带给模型的历史里了返回 false。
func (c *Conversation) noteOutreachCut(seq int, note string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	message := situationMessage(note)
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for i := range turns {
			if turns[i].Seq != seq || len(turns[i].Messages) == 0 || !turns[i].Messages[0].Synthetic || turns[i].Messages[0].Text == message.Text {
				continue
			}
			message.OwnerOnly, message.OwnerOnlyEnds = turns[i].Messages[0].OwnerOnly, turns[i].Messages[0].OwnerOnlyEnds
			turns[i].Messages[0], turns[i].Ending = message, EndingStopped
			return true
		}
	}
	return false
}

// posted 判断这一轮是不是没出声、只放进主对话的（主人没说话，也不是在哪台终端上说的）：不算「上一次说话」。
func (t ConversationTurn) posted() bool {
	return t.Via == "" && !slices.ContainsFunc(t.Messages, func(message ChatMessage) bool { return message.Role == RoleUser && !message.Synthetic })
}

// placeOutreach 把「找你」的一轮写进对话，返回它是第几轮：没有就加在末尾，已经有就改那一轮（编号、时间不变）。afterAnswer 时正在答着就
// 先不写，placed 为 false。err 不为空 = 没存进对话库。
func (c *Conversation) placeOutreach(turn ConversationTurn, afterAnswer bool) (seq int, placed bool, err error) {
	if c.detached {
		return 0, true, fmt.Errorf("%w：之前的对话这时读不出来", errOutreachNotSaved)
	}
	seq, found, err := c.findOutreach(turn.Outreach.ID)
	if err != nil {
		return 0, true, err
	}
	if found {
		if c.replaceMessages(seq, turn) {
			return seq, true, c.saveOutreach()
		}
		if c.book.outreach == nil { // 只在内存里的，已经压进摘要了
			return seq, true, nil
		}
		return seq, true, c.book.outreach.RewriteTurn(c.person, seq, turn)
	}
	if seq, placed = c.appendUnlessAnswering(turn, afterAnswer); !placed {
		return 0, false, nil
	}
	return seq, true, c.saveOutreach()
}

// findOutreach 找这一条在第几轮：先看内存里的（刚加上、没存成的只在这里），再问对话库。
func (c *Conversation) findOutreach(id string) (seq int, found bool, err error) {
	c.mu.Lock()
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for _, turn := range turns {
			if turn.Outreach != nil && turn.Outreach.ID == id {
				c.mu.Unlock()
				return turn.Seq, true, nil
			}
		}
	}
	c.mu.Unlock()
	if c.book.outreach == nil {
		return 0, false, nil
	}
	return c.book.outreach.OutreachSeq(c.person, id)
}

// replaceMessages 把编号为 seq 的那一轮换成 turn 的消息、怎么结束的；不在带给模型的历史里了返回 false。
func (c *Conversation) replaceMessages(seq int, turn ConversationTurn) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for i := range turns {
			if turns[i].Seq != seq {
				continue
			}
			turns[i].Messages, turns[i].Ending, turns[i].Outreach = slices.Clone(turn.Messages), turn.Ending, turn.Outreach
			if turn.OutsideSeen == OutsideWasSeen {
				turns[i].OutsideSeen = OutsideWasSeen
			}
			return true
		}
	}
	return false
}

// appendUnlessAnswering 加一轮，返回它的编号；afterAnswer 而正在答着时不加，返回 false。看有没有在答和加上去在同一把锁里：答的那一方先占住
// （Conversation.answering）再取历史，所以要么它看得到这一轮，要么这一轮排在它后面。
func (c *Conversation) appendUnlessAnswering(turn ConversationTurn, afterAnswer bool) (seq int, appended bool) {
	summarizing := c.book.summarizer() != nil
	c.mu.Lock()
	defer c.mu.Unlock()
	if afterAnswer && c.answering.Load() > 0 {
		return 0, false
	}
	c.turnCount = c.nextSeqLocked()
	turn.Seq = c.turnCount
	c.history = append(c.history, turn)
	c.compactLocked(0, false, summarizing)
	return turn.Seq, true
}

// saveOutreach 把刚写的「找你」存进对话库；没存成返回错误（appendTurn 只记日志：平常的一轮下次说话再存就行，这里还没有下次）。
func (c *Conversation) saveOutreach() error {
	c.book.save(c)
	c.book.maybeSummarize(c)
	if c.forgotten.Load() || c.saveFailed.Load() {
		return errOutreachNotSaved
	}
	return nil
}
