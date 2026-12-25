package brain

import (
	"cmp"
	"context"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// 服务端自己开口（v9 D2，协议 v4）：到点的提醒不等主人说话，由服务端直接说出来。
//
//   - 只在这台终端没在播、服务端没在答、主人没在说的时候开口：终端的回答事件里没有回答编号，
//     开口的声音不能和别的回答混在一起；主人说着话时开口会打断他。之前的事一结束就接着看要不要开口。
//   - 说的话不经模型，直接合成（云端模型连不上照样说；合成刚才不回答、正歇着，也真的再去合成一次）；合成用不了时改让终端播
//     提醒的提示音（D2 c）。
//   - 是「haro 找你」的一条消息时（Announcement.Outreach），说的这一轮就是那条消息（outreach.go）。
//   - 说出的话记进这个人的对话历史，前面标上它是什么（Note），主人接着说「再过十分钟提醒我」时模型知道刚才说了什么。
//     播的时候被打断，照回答的规则只记听到的部分；「haro 找你」的留整句，附注里写明听到了哪些。

// Announcement 是服务端自己开口要说的一句话。
type Announcement struct {
	Reason string // 为什么开口（realtimeproto.UnpromptedReminder 等）：终端据此知道这不是在回答
	Person string // 说给谁：记进他的对话
	Text   string // 要说的话（情绪标记会去掉）
	// Language 是 Text 的语言；空 = 不知道（照默认的）
	Language string
	// FromOutside：Text 里有字是模型看得到别人写的内容时写下的（见 AnnouncementLine）
	FromOutside bool
	// Note 是记进历史时放在前面的一句说明（系统附注，不是主人说的话），例如「到点提醒 #3」
	Note string
	// Latest 在真的要开口的那一刻调用一次，交回这时该说的话（代替 Text）：排着等主人说完的那会儿，事情可能已经办完了。话是空的就不开口了
	// （AnnouncementMoot），出错的当没能说。nil = 照 Text 说
	Latest func() (AnnouncementLine, error)
	// Done 在这句说完、被打断、改成提示音、没能说或不用说了之后调用一次（在会话的 goroutine 里，不能阻塞）。可以为 nil
	Done func(AnnouncementOutcome)
	// Outreach：对着哪一条「haro 找你」的消息；同一条再说一遍时改的还是那一轮，不多出一轮。nil = 不是（记成单独的一轮）
	Outreach *Outreach
	// About 是「这是什么」（系统附注里的半句，例如「到点提醒 #3（定的时间是 1月2日 15:04）」）：没念出来、只放进主对话时，附注用它写
	About string
	// Aloud 是念出来的话和记下的不一样时念的那句（例如前面加「再说一次」、简报念短的）；空 = 照 Text 念。没放完时附注不写听到了哪些：里面可能有
	// 别人写的字，而 FromOutside 说的只是 Text
	Aloud string
	// Again：同一条「haro 找你」再说一遍，原来那一轮已经说完整了 —— 不改它，也不多记一轮
	Again bool
	// OwnerOnly：这件事只能跟本人说：家里最多响一声、不念（internal/outreach；有一类例外，念得出大意），之后没认出是本人的那一轮里模型也看不到它
	// （ChatMessage.OwnerOnly）
	OwnerOnly bool
	// NoContent：OwnerOnly 的这一句里没写是什么（邮箱只说来了几封）：之后接着问的，haro 答的不跟着算只跟本人说的（privacy）
	NoContent bool
	// Heard 在终端报播完了、没被打断时调用，在 Done 之前（同一个 goroutine）。可以为 nil
	Heard func()
}

// AnnouncementLine 是要说的话。FromOutside：里面有字是模型看得到别人写的内容时写下的，记进历史后那一轮算看过别人写的内容。
type AnnouncementLine struct {
	Text        string
	FromOutside bool
	Language    string // 这句话是哪种语言的；空 = 不知道（照默认的）
	TargetID    string // 说的只是一件时是哪一件（OutreachTarget.ID）；空 = 几件，或者早就写在 Announcement.Outreach 里
	// OccurrenceStart 是说的那条日程的哪一次（OutreachTarget.OccurrenceStart）；Important：要紧的提醒（Outreach.Important）
	OccurrenceStart time.Time
	Important       bool
	Aloud           string // 见 Announcement.Aloud
}

// AnnouncementOutcome 是一次开口的结果。
type AnnouncementOutcome int

const (
	// AnnouncementSpoken：说出来了（播的时候被主人打断也算：他已经听到了开头）。
	AnnouncementSpoken AnnouncementOutcome = iota
	// AnnouncementChimed：语音合成用不了，终端播了提醒的提示音。
	AnnouncementChimed
	// AnnouncementDropped：没能说：会话在开口之前关了，或者合成失败、提示音也没发出去。可以之后再试
	AnnouncementDropped
	// AnnouncementMoot：轮到开口时已经不用说了（见 Announcement.Latest）
	AnnouncementMoot
	// AnnouncementPosted：家里没出声，只放进了主对话（internal/outreach 定的）
	AnnouncementPosted
)

// maxQueuedAnnouncements：一台终端最多排着几句等开口（同一时刻几条提醒到点）。再多的交不出去，由调度那边按没送到处理。
// 定值：家里同时到点的提醒远到不了这个数
const maxQueuedAnnouncements = 4

// announce 把一句话排进这台终端的开口队列；条件允许就马上开口。会话关了或排满时返回 false。
func (s *Session) announce(announcement Announcement) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closed:
		return false
	default:
	}
	if len(s.announcements) >= maxQueuedAnnouncements {
		s.logger.Warn("排着等开口的话太多：这句不收", "reason", announcement.Reason)
		return false
	}
	s.announcements = append(s.announcements, announcement)
	s.startAnnouncementLocked()
	return true
}

// startAnnouncementLocked 在可以开口的时候开口说排着的第一句：没在答（也没有判定说完、等着回答的那句）、
// 主人没在说、终端没在播。调用方持有 s.mu；凡是这几个条件可能刚变成满足的地方都调用它。
func (s *Session) startAnnouncementLocked() {
	if len(s.announcements) == 0 || s.cancelResponse != nil || s.transcription != nil || s.speech != nil || s.playing {
		return
	}
	select {
	case <-s.closed:
		return
	default:
	}
	announcement := s.announcements[0]
	s.announcements = s.announcements[1:]
	ctx, cancel := context.WithCancel(s.lifetime)
	s.cancelResponse = cancel
	s.announcing = true
	s.responses.Add(1)
	go func() {
		defer s.responses.Done()
		s.runAnnouncement(ctx, announcement)
	}()
}

// runAnnouncement 开口说一句：和回答一样恰好一个 response.created（带上为什么开口）和一个 response.done。
func (s *Session) runAnnouncement(ctx context.Context, announcement Announcement) {
	defer s.afterAnnouncement()
	outside := OutsideUnknown
	if announcement.Latest != nil {
		line, err := announcement.Latest()
		if err != nil || line.Text == "" {
			s.skipAnnouncement(announcement, err)
			return
		}
		announcement.Settle(line)
	}
	if announcement.FromOutside {
		outside = OutsideWasSeen
	}
	s.emit(realtimeproto.ResponseCreated{Unprompted: announcement.Reason})
	s.beginResponse("")
	conversation := s.parts.Conversations.Conversation(announcement.Person)
	s.mu.Lock()
	s.conversation = conversation // 说给他听：记进他的对话，被打断时也改他的
	s.mu.Unlock()
	aloud := stripEmotionTags(cmp.Or(announcement.Aloud, announcement.Text))
	s.logger.Info("服务端自己开口", "reason", announcement.Reason, "person", conversation.Person(), "again", announcement.Again, "text", logText(s.privateLog(), aloud))

	done := s.speakAlone(ctx, 0, Utterance{Text: aloud, Emotion: s.voiceEmotion(EmotionDefault), Insistent: true})
	s.mu.Lock()
	spokeAny := len(s.spoken) > 0
	said, note, ending, unheard := stripEmotionTags(announcement.Text), announcement.Note, EndingCompleted, false
	switch {
	case done.Status == realtimeproto.StatusCancelled && s.truncateAtMs >= 0: // 说到一半被打断
		heard := heardText(s.spoken, s.truncateAtMs, 0)
		ending = EndingStopped
		if announcement.Outreach != nil { // 「haro 找你」的留整句（App 里要看得出是什么事），附注里写明听到了哪些
			note = cutOutreachNote(note, heard, announcement.Aloud != "")
		} else if said, unheard = heard, heard == ""; unheard {
			said = interruptedBeforeSpeaking
		}
	case done.Status == realtimeproto.StatusCancelled:
		ending = EndingStopped
	case done.Status == realtimeproto.StatusFailed:
		ending = EndingFailed
	}
	s.answerRound = 0
	s.mu.Unlock()
	if spokeAny && !announcement.Again {
		about := situationMessage(note)
		about.OwnerOnly, about.OwnerOnlyEnds = announcement.OwnerOnly, announcement.NoContent
		s.rememberAnnouncement(ConversationTurn{At: time.Now(), Ending: ending, OutsideSeen: outside, Outreach: announcement.Outreach, Messages: []ChatMessage{
			about,
			{Role: RoleAssistant, Text: said, StandIn: unheard, OwnerOnly: announcement.OwnerOnly, OwnerOnlyEnds: announcement.NoContent},
		}}, announcement.Note, announcement.Aloud != "")
	}

	s.emit(done)
	outcome := AnnouncementSpoken
	switch {
	case done.Status == realtimeproto.StatusFailed: // 合成用不了：这次开口结束以后，让终端播提醒的提示音
		outcome = AnnouncementDropped
		if s.tryEmit(realtimeproto.HaroNotice{Kind: realtimeproto.NoticeReminder}) {
			outcome = AnnouncementChimed
		}
	case !spokeAny: // 一句都没发出去（会话在关）
		outcome = AnnouncementDropped
	}
	s.mu.Lock()
	s.cancelResponse()
	s.cancelResponse, s.announcing = nil, false
	changed := s.playbackCutLocked() // 已经记进历史之后才收到截断：回头改
	s.mu.Unlock()
	if changed {
		conversation.persist()
	}
	s.logger.Info("开口结束", "reason", announcement.Reason, "status", done.Status, "outcome", outcomeLabel(outcome))
	if announcement.Done != nil {
		s.responses.Go(func() { // 声音发出去了不等于听到了：等终端报播完（不挡着接下来的回答）
			if outcome == AnnouncementSpoken {
				switch played, whole := s.playedOut(); {
				case !played:
					outcome = AnnouncementDropped
					s.logger.Warn("终端没播完就断开了：这次开口不算说过", "reason", announcement.Reason)
				case whole && announcement.Heard != nil:
					announcement.Heard()
				}
			}
			announcement.Done(outcome)
		})
	}
}

// Settle 换成现在该说的话（Latest 给的），之后不再问。
func (a *Announcement) Settle(line AnnouncementLine) {
	a.Text, a.FromOutside, a.Language, a.Aloud, a.Latest = line.Text, line.FromOutside, line.Language, line.Aloud, nil
	if a.Outreach != nil && line.TargetID != "" {
		outreach := *a.Outreach
		outreach.Target.ID = line.TargetID
		a.Outreach = &outreach
	}
}

// rememberAnnouncement 把开口说的这一轮记进这个人的对话。「haro 找你」的同一条再说一遍（上次说到一半断了）改的还是那一轮；没存进对话库的，
// 由交来的一方再放一次（PutOutreach）。note 是没被打断时的附注：声音还在终端播的时候被打断，拿它改写；differs 是念的
// 和记下的不一样（Announcement.Aloud）。主动开口不请求模型：没有用量，也不算没报。
func (s *Session) rememberAnnouncement(turn ConversationTurn, note string, differs bool) {
	if turn.Outreach == nil {
		s.rememberTurn(noOpenTurn, turn, 0, false)
		return
	}
	turn.Via, turn.TerminalID = s.via(), s.parts.TerminalID
	seq, _, err := s.currentConversation().placeOutreach(turn, false)
	if err != nil {
		s.logger.Warn("「找你」说出来的这一轮没存进对话库", "id", turn.Outreach.ID, "err", err)
	}
	s.mu.Lock()
	s.answeredSeq, s.outreachNote, s.outreachDiffers = seq, note, differs
	s.mu.Unlock()
}

// skipAnnouncement：轮到开口时不用说了，或者没问到该说什么（err）。什么都没发给终端。
func (s *Session) skipAnnouncement(announcement Announcement, err error) {
	outcome := AnnouncementMoot
	if err != nil {
		outcome = AnnouncementDropped
		s.logger.Warn("没问到这会儿该说什么：这次不开口", "reason", announcement.Reason, "err", err)
	}
	s.mu.Lock()
	s.cancelResponse()
	s.cancelResponse, s.announcing = nil, false
	s.mu.Unlock()
	if announcement.Done != nil {
		announcement.Done(outcome)
	}
}

// afterAnnouncement 在一次开口结束以后，接着做等着的事。
func (s *Session) afterAnnouncement() {
	s.mu.Lock()
	var pendingErr error
	if s.autoRespond {
		pendingErr = s.startPendingResponseLocked() // 开口时主人说完的那句（终端播完才真的开始）
	}
	s.startAnnouncementLocked() // 还有排着的就接着说（有要回答的那句时它挡着）
	s.mu.Unlock()
	if pendingErr != nil {
		s.logger.Warn("开口结束后没能开始回答留着的那句", "err", pendingErr)
		s.emit(realtimeproto.ErrorEventFor("", pendingErr))
	}
}

// audible 判断这台终端现在放不放得出声。
func (s *Session) audible() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasSpeaker
}

// 等终端报播完：隔多久看一次；声音放完之后最多再等多久（到了还没报就当播完了，不反复说同一句）。
const (
	playedOutPoll  = 50 * time.Millisecond
	playedOutSlack = 10 * time.Second
)

// playedOut 等刚发出去的声音在终端播完（或被主人打断：他听到了开头），返回 true；没播完终端就断开了返回 false。whole 是整句都播完了：
// 没被打断，终端也报了播完。
func (s *Session) playedOut() (played, whole bool) {
	s.mu.Lock()
	var length time.Duration
	if n := len(s.spoken); n > 0 {
		length = time.Duration(s.spoken[n-1].endMs) * time.Millisecond
	}
	item := s.firstAudioAt
	s.mu.Unlock()
	deadline := time.After(length + playedOutSlack)
	for {
		s.mu.Lock()
		cut := s.truncateAtMs >= 0
		finished := !s.audioUnplayed || cut || !s.firstAudioAt.Equal(item) // 播完了、被打断了、已经在说别的了（播完才会说别的）
		s.mu.Unlock()
		if finished {
			return true, !cut
		}
		select {
		case <-s.closed:
			return false, false
		case <-deadline:
			s.logger.Warn("终端一直没报播完：当作播完了")
			return true, false
		case <-time.After(playedOutPoll):
		}
	}
}

// dropAnnouncements 会话关闭时：排着还没说的都算没能说（由调度那边之后再试）。
func (s *Session) dropAnnouncements() {
	s.mu.Lock()
	queued := s.announcements
	s.announcements = nil
	s.mu.Unlock()
	for _, announcement := range queued {
		if announcement.Done != nil {
			announcement.Done(AnnouncementDropped)
		}
	}
}

func outcomeLabel(outcome AnnouncementOutcome) string {
	switch outcome {
	case AnnouncementSpoken:
		return "说出来了"
	case AnnouncementChimed:
		return "合成用不了，播了提示音"
	case AnnouncementMoot:
		return "不用说了"
	case AnnouncementPosted:
		return "没出声，放进了主对话"
	default:
		return "没能说"
	}
}
