package brain

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// 打字会话（Components.TextOnly，App 的打字入口）：不开识别流、不合成语音，说的话由 SubmitText 交进来，回答以文字发出。

// textItems 给打字会话交进来的话编号（日志里的 item）。
var textItems atomic.Int64

// TextInput 是打字会话收到的一句话。
type TextInput struct {
	Text     string
	Person   string    // 登录的账号本人（App 里登录过，等同声纹确认）
	Language string    // App 的语言（固定的话按它选）
	Pictures []Picture // 这句带的图片，按顺序（最多 MaxPictures 张，由调用方核对）；只发图时 Text 可以是空的
	// Files 是这句带的文件，按顺序（最多 MaxFiles 份，由调用方核对）；只发文件时 Text 可以是空的
	Files []File
	// Lookup：这一句是接着某样东西问的（例如一个查完的调查）：先替模型调用一次这个只读的工具，结果和模型自己调用的一样记、一样用；
	// 重新回答时照样先查。nil = 平常的一句
	Lookup *ToolCall
	// About：这一句带着的是哪一条（记在历史里给 App 显示；给模型看的那次查由 Lookup 做）
	About *About
	// Decision：这一句是主人在确认卡片上点的（Text 留空：记成按语言的「确认」「取消」）。这一轮先确认或作废，再请模型说结果
	Decision *Decision
	// Revision：主人点了「重新回答」「接着写」（Text 留空）：换那一轮的回答，不加新的一轮。带的图片是当时那句的
	Revision *RevisionRequest
	// Tier：这一句用哪一档回答；空 = 平常的那档，换一轮的回答时是那一轮用过的那档。用不了难题时 SubmitText 返回为什么（见 TierGate），
	// ⛔ 不换成平常的悄悄答
	Tier AnswerTier
}

// SubmitText 是打字会话收到的一句话。回答经 Events() 发出（文字，不合成语音）。同一时间只答一句：
// 上一句还在答时返回 CodeResponseInProgress。
func (s *Session) SubmitText(input TextInput) error {
	if !s.parts.TextOnly {
		return realtimeproto.ProtocolErrorf(realtimeproto.CodeUnsupportedFeature, "语音会话不收打字的话")
	}
	done := make(chan struct{})
	close(done) // 打的字不用等识别
	text := input.Text
	if input.Decision != nil {
		key := PhraseCardCancel
		if input.Decision.Confirm {
			key = PhraseCardConfirm
		}
		text = s.opts.Phrases.Say(input.Language, key, nil)
	}
	var revising *revision
	if input.Revision != nil { // 能不能换在这里就定：不能时返回 *RevisionError，什么都没开始
		var err error
		if revising, err = s.prepareRevision(input.Person, *input.Revision); err != nil {
			return err
		}
		var pictures []Attachment
		var files []FileAttachment
		if text, pictures, files = revising.previous.question(); len(input.Pictures) == 0 {
			for _, picture := range pictures { // 没给图片本身：编号照样留在这一轮里
				input.Pictures = append(input.Pictures, Picture{Attachment: picture})
			}
		}
		if len(input.Files) == 0 {
			for _, file := range files {
				input.Files = append(input.Files, File{FileAttachment: file})
			}
		}
		input.Lookup, input.About = revising.previous.lookup()
	}
	tier := input.Tier
	if tier == "" && revising != nil {
		tier = revising.previous.Tier
	}
	if tier == TierHard {
		if err := s.useHardTier(input.Person); err != nil {
			if revising != nil {
				s.currentConversation().endRevision(noOpenTurn)
			}
			return err
		}
	}
	job := &transcriptionJob{item: fmt.Sprintf("text-%d", textItems.Add(1)), done: done, text: text, started: time.Now(),
		speaker: input.Person, speakerChecked: true, language: input.Language, pictures: input.Pictures, files: input.Files, about: input.About,
		lookup: input.Lookup, decision: input.Decision, revision: revising, tier: tier}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelResponse != nil {
		if revising != nil {
			s.conversation.endRevision(noOpenTurn)
		}
		return realtimeproto.ProtocolErrorf(realtimeproto.CodeResponseInProgress, "已有进行中的回答")
	}
	s.transcription = job
	return s.startResponseLocked()
}

// useHardTier 核对这个人现在能不能用难题那档，能就让这个会话用它（打字会话只答一句）；不能时返回为什么。
func (s *Session) useHardTier(person string) error {
	if s.parts.HardGate == nil {
		return &TierError{Block: TierClosed}
	}
	if err := s.parts.HardGate.AllowHard(s.lifetime, person); err != nil {
		return err
	}
	if s.parts.Hard == nil {
		return &TierError{Block: TierClosed}
	}
	s.parts.Handoff = Handoff{} // 它就是最强的一档：没有更强的可以交，也不能换成别的模型答
	return nil
}

// lookUp 先替模型查好主人接着问的那样东西（TextInput.Lookup），记成这一轮的一次工具往来。这时没有这个工具、它不是只读的，就不查：
// 模型照样看得到主人的话。
func (s *Session) lookUp(ctx context.Context, record *turnRecord) []ChatMessage {
	calls := []ToolCall{{Name: record.lookup.Name, Arguments: record.lookup.Arguments}}
	if spec, ok := s.specOf(record.lookup.Name); !ok || !spec.ReadOnly {
		s.logger.Warn("主人接着问的东西现在查不了：不带", "tool", record.lookup.Name)
		return nil
	}
	s.assignToolCallIDs(calls)
	call := calls[0]
	round := record.beginRound("", calls)
	result := record.limitResult(s.callOrAsk(s.toolStarted(ctx, record, round, call), record, call))
	record.recordResult(round, call, result)
	if s.parts.Activity != nil {
		s.parts.Activity.ToolFinished(call.ID)
	}
	s.keepOpenTurn(record)
	return []ChatMessage{{Role: RoleAssistant, ToolCalls: calls}, {Role: RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: result}}
}

// wholeText 是打字会话的「切句器」：模型写一段就原样交出一段（写给人看，不用按句子合成语音，也不去掉 Markdown）。
type wholeText struct{}

func (*wholeText) Push(text string) []string {
	if text == "" {
		return nil
	}
	return []string{text}
}

func (*wholeText) Flush() []string { return nil }
