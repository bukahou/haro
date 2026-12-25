// Package chat 是 App 的打字对话：一个人有语音那条对话（brain.VoiceThread）和 App 里新建的几条（线程），
// 每说一句就开一个打字会话（brain.Session 的 TextOnly）答完这一句，回答的事件转给 App（Server-Sent Events）。
// App 断开后这一轮照样答完、存好；同一条对话同时只答一句。
package chat

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/retention"
)

// 错误（App 的接口按它们给状态，⛔ 不看文字）。
var (
	ErrNotFound      = errors.New("没有这条对话")
	ErrBusy          = errors.New("这条对话上一句还在答")
	ErrVoiceThread   = errors.New("语音那条对话不能删")
	errClosing       = errors.New("服务端正在关停，不接新的话")
	ErrTurnNotFound  = errors.New("这一轮已经答完了或没有")
	errSessionClosed = errors.New("打字会话没给出这一轮的结果就结束了")
)

// Store 是线程的信息和完整记录（conversationstore.SQLiteStore 实现）。
type Store interface {
	CreateThread(ctx context.Context, person, id string, incognito bool, now time.Time) (conversationstore.Thread, error)
	ThreadOf(ctx context.Context, person, id string) (conversationstore.Thread, error)
	Threads(ctx context.Context, person string, withDeleted bool) ([]conversationstore.Thread, error)
	DeleteThread(ctx context.Context, person, id string, now time.Time) error
	RestoreThread(ctx context.Context, person, id string, after time.Time) error
	ThreadTurns(ctx context.Context, person, thread string, before int64, limit int) ([]conversationstore.RecordedTurn, error)
	ThreadTurnsAfter(ctx context.Context, person, thread string, after int64, limit int) ([]conversationstore.RecordedTurn, error)
	SetThreadTitle(ctx context.Context, person, id, title string) error
	SetThreadTier(ctx context.Context, person, id string, tier brain.AnswerTier) error
	AddAttachment(ctx context.Context, attachment conversationstore.Attachment) error
	AttachmentOf(ctx context.Context, person, id string) (conversationstore.Attachment, error)
	ClaimAttachments(ctx context.Context, person, thread string, ids []string, at time.Time) (claimed []conversationstore.Attachment, missing int, err error)
	ReleaseAttachments(ctx context.Context, claimed []conversationstore.Attachment) error
	UnusedAttachments(ctx context.Context, before time.Time) ([]string, error)
	DeleteUnusedAttachment(ctx context.Context, id string, now time.Time, removeFile func(id string) error) (deleted bool, err error)
	SearchTurns(ctx context.Context, person, query string, limit int) ([]conversationstore.FoundTurn, error)
	TurnsBySeq(ctx context.Context, person string, seqs []int64) ([]conversationstore.FoundTurn, error)
	TurnVersions(ctx context.Context, person, thread string, seq int64) ([]conversationstore.TurnVersion, bool, error)
	EmptyThreads(ctx context.Context, before time.Time) ([]conversationstore.Thread, error)
	DeleteEmptyThread(ctx context.Context, person, thread string, before time.Time) (deleted bool, err error)
	RemovePurgedImages(ctx context.Context, removeFile func(id string) error) (removed int, err error)
}

// Images 存、取、删 App 里发的图片（attachments.Files 实现）。
type Images interface {
	Write(id string, data []byte) error
	Read(id string) ([]byte, error)
	Remove(id string) error
}

// Recaller 按意思找这个人以前的对话（长期记忆的向量），给出轮次编号；没开按意思找时给空的。
type Recaller interface {
	RecallTurns(ctx context.Context, person, query string) ([]int64, error)
}

// Actions 给出确认卡片上的那次操作（brain.ConversationBook 实现）。
type Actions interface {
	Confirmation(person, thread, actionID string) (brain.ConfirmationRecord, bool, error)
	// AllOpenConfirmations 是这个人每条对话里还在等确认的，先提出的在前
	AllOpenConfirmations(person string, now time.Time) ([]brain.ConfirmationRecord, error)
	// Answering 判断这条对话现在有没有一轮正在答（家里说的也算）
	Answering(person, thread string) bool
}

// OpenThreads 是内存里的对话（brain.ConversationBook 实现）：清一句都没说过的对话时先问它。
type OpenThreads interface {
	// Spoken 判断内存里的这条对话说没说过话（可能还没存进库）、有没有谁正在用
	Spoken(person, thread string) bool
	ForgetThread(person, thread string)
}

// Tiers 是难题那一档给不给选（spending.HardTier 实现）：不是管理员、没开时返回 *brain.TierError。花没花到上限在答的时候看。
type Tiers interface {
	AllowedToChoose(person string) error
}

// Documents 收、取 App 里发的文件（attachments.OpenDocuments 实现）；删的时候和图片一起（Images.Remove）。
type Documents interface {
	Accept(ctx context.Context, id string, body io.Reader) (attachments.Document, error)
	brain.StoredFiles
	Open(id string) (*os.File, error)
}

// Options 是打字对话的部件。Titler、Images、Documents、Recall、Actions、Tiers 可以是 nil
// （不起标题 / 不收图片 / 不收文件 / 只按文字找 / 卡片都当已失效 / 没有难题那一档）。
type Options struct {
	Store    Store
	Sessions SessionFactory
	Titler   Titler
	Images   Images
	// Documents 不为 nil 时 Images 也要有
	Documents Documents
	Recall    Recaller
	Actions   Actions
	Tiers     Tiers
	// Retention：删了的对话留多久再彻底删，这期间能恢复；nil = 一直留着
	Retention *retention.Window
	// ThreadsChanged 在这个人删了、恢复了一条对话以后调用（从它来的背景记录跟着看不到、又回来）；nil = 没人要知道
	ThreadsChanged func(ctx context.Context, person string) error
	// Open 是内存里的对话；nil = 只看库里的
	Open OpenThreads
	// References 是别的库里会写着「在哪条对话里」的几处（起草的邮件、记住的事）：有一处说有，就不当成空的对话清掉
	References []func(ctx context.Context, person, thread string) (bool, error)
	Logger     *slog.Logger
}

// TextSession 是答一句话的打字会话（brain.Session 实现）。
type TextSession interface {
	SubmitText(input brain.TextInput) error
	// ProposeAgain 把过期的一次操作重新提出来（不答话，什么都不执行）
	ProposeAgain(ctx context.Context, person, language, actionID string) (brain.ConfirmationRecord, error)
	Events() <-chan realtimeproto.ServerEvent
	Send(ctx context.Context, event realtimeproto.ClientEvent) error
	Close() error
}

// Speaker 是谁在打字：账号的两个人和是不是管理员（管理员账号的人沿用声纹名，见 brain.Residents）。
type Speaker struct {
	Owner, Guest string
	Admin        bool
}

// SessionFactory 为这个人的一条对话开一个打字会话；activity 收这一轮里发生的事（工具在做什么、卡片）。
type SessionFactory func(speaker Speaker, thread conversationstore.Thread, activity brain.ActivityObserver) TextSession

// titleTimeout 是起一次标题最多等多久（后台做：起不成就没有标题，下一轮再起）。
const titleTimeout = 30 * time.Second

// Service 是打字对话。
type Service struct {
	lifetime   context.Context // 后台起标题跟着它停
	store      Store
	newSession SessionFactory
	titler     Titler    // nil = 不起标题
	images     Images    // nil = 不收图片
	documents  Documents // nil = 不收文件
	recall     Recaller  // nil = 只按文字找
	actions    Actions   // nil = 卡片都当已失效
	tiers      Tiers     // nil = 没有难题那一档
	kept       *retention.Window
	changed    func(ctx context.Context, person string) error
	open       OpenThreads // nil = 只看库里的
	references []func(ctx context.Context, person, thread string) (bool, error)
	logger     *slog.Logger

	// clearing：清一条空的对话时独占，开始答一句、记下传来的图片时共享：不会一边说第一句、一边把它清掉。锁的顺序：先它，后 mu
	clearing sync.RWMutex

	mu      sync.Mutex
	running map[turnKey]*Turn // 正在答的（每条对话最多一句）
	closing bool              // 正在关停：不再接新的
	work    sync.WaitGroup    // 正在答的、正在起标题的
}

type turnKey struct{ person, thread string }

// NewService 建打字对话；后台起标题随 lifetime 停。
func NewService(lifetime context.Context, opts Options) *Service {
	return &Service{lifetime: lifetime, store: opts.Store, newSession: opts.Sessions, titler: opts.Titler, images: opts.Images, documents: opts.Documents,
		recall: opts.Recall, actions: opts.Actions, tiers: opts.Tiers, kept: opts.Retention, changed: opts.ThreadsChanged,
		open: opts.Open, references: opts.References, logger: opts.Logger.With("component", "chat"), running: map[turnKey]*Turn{}}
}

// EventType 是回答的事件。
type EventType string

// 回答的事件（先开始；然后按发生的顺序：文字片段、工具开始 / 做完、卡片；最后结束或失败）。
const (
	EventStarted      EventType = "started"
	EventText         EventType = "text"
	EventToolStarted  EventType = "tool_started"
	EventToolFinished EventType = "tool_finished"
	EventCard         EventType = "card"
	EventThinking     EventType = "thinking"
	EventSources      EventType = "sources"
	EventDone         EventType = "done"
	EventFailed       EventType = "failed"
)

// Event 是回答的一个事件。
type Event struct {
	Type   EventType
	TurnID string      // started
	Text   string      // text
	CallID string      // tool_started、tool_finished
	Label  string      // tool_started：在做什么（给人看的）
	Card   *brain.Card // card
	// Elapsed：thinking：从问它到现在多久了；想着的时候每隔 thinkingEvery 一次
	Elapsed time.Duration
	// Sources：sources：这份回答下面列的资料，在 done、failed 之前
	Sources brain.TurnSources
	Status  realtimeproto.ResponseStatus // done：completed / incomplete / cancelled
	Reason  realtimeproto.ResponseReason // failed、incomplete 的原因
	// Failure：failed：难题那一档没答成的原因；别的是 nil
	Failure *brain.AnswerFailure
	// Revision：done、failed：换一轮的回答（重新回答、接着写）时的结果；平常的一轮是 nil
	Revision *brain.RevisionOutcome
}

// Turn 是正在答的一句。Events 在这一轮结束后关闭；Detach 之后（App 断开）事件丢掉，但这一轮照样答完、存好。
type Turn struct {
	ID       string
	said     string // 主人说的这一句（起标题用）
	events   chan Event
	detached chan struct{}
	detach   sync.Once
	session  TextSession
	ended    bool // 答完了、存好了，只剩关会话（Service.mu 管着）
	// revision 是换一轮的回答的结果：回答的那个 goroutine 在结束的事件之前写好，pump 收到结束的事件以后才读
	revision *brain.RevisionOutcome
	sources  brain.TurnSources    // 回答下面列的资料：同上，排在全部文字后面、结束之前发
	failure  *brain.AnswerFailure // 难题那一档没答成的原因：同上
	thinking atomic.Int64         // 模型从什么时候起在想（UnixNano）；0 = 没在想
	wake     chan struct{}        // 刚开始想：叫 pump 马上发一次
	shown    chan shownEvent      // 用了什么工具、出了什么卡片：交给 pump，排在之前说的字后面发
	pumped   chan struct{}        // pump 结束了（之后来的 shown 不用发了）
}

// thinkingEvery 是想着的时候隔多久告诉 App 一次。定值：够 App 对时，公网的反向代理（隔约 100 秒没有数据就断）也不会断
const thinkingEvery = 5 * time.Second

// Events 是这一轮的事件。
func (t *Turn) Events() <-chan Event { return t.events }

// Detach 不再收这一轮的事件（App 断开了）：这一轮照样答完、存好。
func (t *Turn) Detach() { t.detach.Do(func() { close(t.detached) }) }

// ToolStarted 实现 brain.ActivityObserver。
func (t *Turn) ToolStarted(callID, label string) {
	t.show(Event{Type: EventToolStarted, CallID: callID, Label: label})
}

// ToolFinished 实现 brain.ActivityObserver。
func (t *Turn) ToolFinished(callID string) { t.show(Event{Type: EventToolFinished, CallID: callID}) }

// CardShown 实现 brain.ActivityObserver。
func (t *Turn) CardShown(card brain.Card) { t.show(Event{Type: EventCard, Card: &card}) }

// shownEvent 是一个工具、卡片的事件；sent 在它发出去以后关掉。
type shownEvent struct {
	event Event
	sent  chan struct{}
}

// show 发一个工具、卡片的事件，排在这之前说的字后面；发出去了才返回，之后说的字就排在它后面。
func (t *Turn) show(event Event) {
	shown := shownEvent{event: event, sent: make(chan struct{})}
	select {
	case t.shown <- shown:
	case <-t.pumped:
		return
	}
	select {
	case <-shown.sent:
	case <-t.pumped:
	}
}

// SourcesCited 实现 brain.ActivityObserver。
func (t *Turn) SourcesCited(sources brain.TurnSources) { t.sources = sources }

// Thinking 实现 brain.ActivityObserver：开始想时由 pump 马上发一次，之后隔一会儿发一次。
func (t *Turn) Thinking(since time.Time) {
	if since.IsZero() {
		t.thinking.Store(0)
		return
	}
	t.thinking.Store(since.UnixNano())
	select {
	case t.wake <- struct{}{}:
	default: // 已经叫过、还没发
	}
}

func (t *Turn) emitThinking() {
	if since := t.thinking.Load(); since != 0 {
		t.emit(Event{Type: EventThinking, Elapsed: time.Since(time.Unix(0, since))})
	}
}

// AnswerFailed 实现 brain.ActivityObserver。
func (t *Turn) AnswerFailed(failure brain.AnswerFailure) { t.failure = &failure }

// RevisionSettled 实现 brain.ActivityObserver。
func (t *Turn) RevisionSettled(outcome brain.RevisionOutcome) { t.revision = &outcome }

// CheckThread 核对这条对话是这个人的、没删（语音那条总是有）。
func (s *Service) CheckThread(ctx context.Context, person, thread string) error {
	_, err := s.threadOf(ctx, person, thread)
	return err
}

// Thread 是这个人的这条对话（没删的；语音那条总是有）。
func (s *Service) Thread(ctx context.Context, person, thread string) (conversationstore.Thread, error) {
	return s.threadOf(ctx, person, thread)
}

// threadOf 取出这个人的这条对话（没删的；语音那条总是有）。
func (s *Service) threadOf(ctx context.Context, person, thread string) (conversationstore.Thread, error) {
	if thread == brain.VoiceThread {
		return conversationstore.Thread{Person: person, ID: thread}, nil
	}
	found, err := s.store.ThreadOf(ctx, person, thread)
	switch {
	case errors.Is(err, conversationstore.ErrThreadNotFound):
		return conversationstore.Thread{}, ErrNotFound
	case err != nil:
		return conversationstore.Thread{}, err
	case found.DeletedAt != nil:
		return conversationstore.Thread{}, ErrNotFound
	}
	return found, nil
}

// Message 是说的一句：文字和图片（先用 Upload 传上来的附件编号，按顺序，最多 brain.MaxPictures 张、不重复）。只发图时 Text 可以是空的。
type Message struct {
	Text        string
	Attachments []string
	Files       []string // 先用 UploadFile 传上来的编号，最多 brain.MaxFiles 份
	// Lookup：接着某样东西问的（例如一个调查）：先替模型查一次，见 brain.TextInput.Lookup
	Lookup *brain.ToolCall
	// About：这一句带着的是哪一条，见 brain.TextInput.About
	About *brain.About
	// Tier：只有这一句用哪一档；空 = 照这条对话选的（语音那条是平常的）
	Tier brain.AnswerTier
}

// Send 在这条对话里说一句：开一个打字会话答它。带的图片有一张不行时返回 *AttachmentError。选了难题那一档、现在用不了时返回 *brain.TierError
// 或者到上限的错误（brain.SpokenError），什么都没开始、什么都没记。
func (s *Service) Send(ctx context.Context, speaker Speaker, thread string, message Message, language string) (*Turn, error) {
	found, err := s.threadOf(ctx, speaker.Owner, thread)
	if err != nil {
		return nil, err
	}
	input := brain.TextInput{Text: message.Text, Person: speaker.Owner, Language: language, Lookup: message.Lookup, About: message.About,
		Tier: cmp.Or(message.Tier, found.Tier)}
	pictures, release, err := s.picturesIn(ctx, speaker.Owner, thread, message.Attachments)
	if err != nil {
		return nil, err
	}
	files, releaseFiles, err := s.filesIn(ctx, speaker.Owner, thread, message.Files)
	if err != nil {
		release()
		return nil, err
	}
	input.Pictures, input.Files = pictures, files
	turn, err := s.start(ctx, speaker, found, input, brain.OwnerWords(message.Text, len(message.Attachments), len(message.Files)))
	if err != nil { // 这一句没有收下：图、文件还算没发出去
		release()
		releaseFiles()
	}
	return turn, err
}

// Decide 是主人在确认卡片上点了确认 / 取消：开一个打字会话，先按编号确认或作废那次操作，再由 haro 说结果。
// 过期了、处理过了的也照样开（haro 照实说没有执行）。总是用平常的那档：只是说一句结果，难题到上限了也要点得了确认。
func (s *Service) Decide(ctx context.Context, speaker Speaker, thread, actionID string, confirm bool, language string) (*Turn, error) {
	found, err := s.threadOf(ctx, speaker.Owner, thread)
	if err != nil {
		return nil, err
	}
	input := brain.TextInput{Person: speaker.Owner, Language: language, Decision: &brain.Decision{ActionID: actionID, Confirm: confirm}}
	return s.start(ctx, speaker, found, input, "")
}

// Revise 换掉这条对话最后一轮的回答（重新回答、接着写）：回答的事件和说一句时一样，不加新的一轮。tier 是重新回答时换哪一档答，
// 空 = 照那一轮用过的；接着写总是照那一轮的。那一档现在用不了时同 Send。
// 不能换时返回 *brain.RevisionError（还没开始、什么都没动）；没有这条对话、这一轮时 ErrNotFound；正在答时 ErrBusy。
func (s *Service) Revise(ctx context.Context, speaker Speaker, thread string, request brain.RevisionRequest, tier brain.AnswerTier, language string) (*Turn, error) {
	found, err := s.threadOf(ctx, speaker.Owner, thread)
	if err != nil {
		return nil, err
	}
	turns, err := s.store.ThreadTurns(ctx, speaker.Owner, thread, int64(request.Seq)+1, 1)
	if err != nil {
		return nil, err
	}
	if len(turns) == 0 || turns[0].Seq != int64(request.Seq) {
		return nil, ErrNotFound
	}
	input := brain.TextInput{Person: speaker.Owner, Language: language, Revision: &request}
	said := ""
	if request.Kind == brain.Regenerate {
		input.Tier = tier
		for _, message := range turns[0].Messages {
			if message.Role != brain.RoleUser || message.Synthetic {
				continue
			}
			said = message.OwnerWords()
			var ids []string
			for _, picture := range message.Pictures() {
				ids = append(ids, picture.ID)
			}
			if input.Pictures, _, err = s.picturesIn(ctx, speaker.Owner, thread, ids); err != nil { // 本来就是那一轮用着的：换不成也不放开
				var missing *AttachmentError
				if errors.As(err, &missing) || errors.Is(err, ErrNoImages) {
					return nil, &brain.RevisionError{Block: brain.BlockImageGone}
				}
				return nil, err
			}
			ids = ids[:0]
			for _, file := range message.Files {
				ids = append(ids, file.ID)
			}
			if input.Files, _, err = s.filesIn(ctx, speaker.Owner, thread, ids); err != nil {
				var missing *AttachmentError
				if errors.As(err, &missing) || errors.Is(err, ErrNoFiles) {
					return nil, &brain.RevisionError{Block: brain.BlockImageGone}
				}
				return nil, err
			}
		}
	}
	return s.start(ctx, speaker, found, input, said)
}

// RevisionBlocks 是这条对话最后的一轮现在能不能重新回答、接着写（给画面看的；真的点了以后 Revise 再核对一遍）。
func (s *Service) RevisionBlocks(person, thread string, turn conversationstore.RecordedTurn) (regenerate, continueAnswer brain.RevisionBlock) {
	recorded := brain.ConversationTurn{Messages: turn.Messages, Via: turn.Via, Ending: turn.Ending, Continued: turn.Continued}
	awaiting := func(actionID string) bool {
		action, ok := s.Confirmation(person, thread, actionID)
		return ok && action.StateAt(time.Now()) == brain.ConfirmationOpen
	}
	regenerate = brain.RevisionBlockOf(brain.Regenerate, thread, recorded, awaiting)
	continueAnswer = brain.RevisionBlockOf(brain.ContinueAnswer, thread, recorded, awaiting)
	if s.Answering(person, thread) {
		if regenerate == "" {
			regenerate = brain.BlockAnswering
		}
		if continueAnswer == "" {
			continueAnswer = brain.BlockAnswering
		}
	}
	return regenerate, continueAnswer
}

// Versions 是这一轮换掉了的回答，旧的在前。
func (s *Service) Versions(ctx context.Context, person, thread string, seq int64) ([]conversationstore.TurnVersion, error) {
	if err := s.CheckThread(ctx, person, thread); err != nil {
		return nil, err
	}
	versions, found, err := s.store.TurnVersions(ctx, person, thread, seq)
	if err == nil && !found {
		return nil, ErrNotFound
	}
	return versions, err
}

// Retry 把过期了的一次操作重新提出来（卡片上的「再来一次」）：什么都不执行，返回重新等确认的那次，仍要主人再点一次确认。
// 没有这条对话、这次操作时 ErrNotFound；不能重新提出来时 brain.ErrCannotRetry。
func (s *Service) Retry(ctx context.Context, speaker Speaker, thread, actionID, language string) (brain.ConfirmationRecord, error) {
	found, err := s.threadOf(ctx, speaker.Owner, thread)
	if err != nil {
		return brain.ConfirmationRecord{}, err
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return brain.ConfirmationRecord{}, errClosing
	}
	s.work.Add(1)
	s.mu.Unlock()
	defer s.work.Done()
	session := s.newSession(speaker, found, nil)
	defer session.Close()
	action, err := session.ProposeAgain(ctx, speaker.Owner, language, actionID)
	if errors.Is(err, brain.ErrNoSuchAction) {
		return brain.ConfirmationRecord{}, ErrNotFound
	}
	return action, err
}

// Confirmation 是确认卡片上的那次操作：动哪几条、现在怎样。没有（没设 Actions、很早以前的）、读不出时 ok=false：当成不能点。
func (s *Service) Confirmation(person, thread, actionID string) (brain.ConfirmationRecord, bool) {
	if s.actions == nil {
		return brain.ConfirmationRecord{}, false
	}
	action, ok, err := s.actions.Confirmation(person, thread, actionID)
	if err != nil {
		s.logger.Warn("读要确认的操作出错：卡片当成不能点", "action", actionID, "err", err)
	}
	return action, ok && err == nil
}

// AwaitingConfirmations 是这个人每条对话（家里的、App 里的）里还在等确认的操作，先提出的在前。
func (s *Service) AwaitingConfirmations(person string) ([]brain.ConfirmationRecord, error) {
	if s.actions == nil {
		return nil, nil
	}
	return s.actions.AllOpenConfirmations(person, time.Now())
}

// Answering 判断这条对话现在有没有一轮正在答：这里打的（从收下这一句起），和家里说的。
func (s *Service) Answering(person, thread string) bool {
	s.mu.Lock()
	turn, typed := s.running[turnKey{person: person, thread: thread}]
	typed = typed && !turn.ended
	s.mu.Unlock()
	return typed || s.actions != nil && s.actions.Answering(person, thread)
}

// start 开一个打字会话答这一句（同一条对话同时只答一句）。said 是起标题用的主人原话（点卡片的没有）。
func (s *Service) start(ctx context.Context, speaker Speaker, thread conversationstore.Thread, input brain.TextInput, said string) (*Turn, error) {
	text := said
	id, err := randomID()
	if err != nil {
		return nil, err
	}
	key := turnKey{person: speaker.Owner, thread: thread.ID}
	turn := &Turn{ID: id, said: text, events: make(chan Event, 64), detached: make(chan struct{}), wake: make(chan struct{}, 1), shown: make(chan shownEvent), pumped: make(chan struct{})}
	if err := s.claimThread(ctx, key, turn); err != nil {
		return nil, err
	}
	session := s.newSession(speaker, thread, turn)
	s.mu.Lock()
	turn.session = session
	closing := s.closing // 建会话期间开始关停了：Close 没看到它，自己停
	s.mu.Unlock()
	abandon := func() { // pump 不会跑了
		close(turn.pumped)
		s.finish(key, turn)
		s.work.Done()
	}
	if closing {
		abandon()
		return nil, errClosing
	}
	if err := session.SubmitText(input); err != nil {
		abandon()
		return nil, fmt.Errorf("交给打字会话: %w", err)
	}
	go s.pump(key, turn)
	return turn, nil
}

// claimThread 记下这条对话正在答这一句；上一句还在答、正在关停、刚刚被清掉了（一句都没说过的）的不收。
func (s *Service) claimThread(ctx context.Context, key turnKey, turn *Turn) error {
	s.clearing.RLock()
	defer s.clearing.RUnlock()
	if err := s.CheckThread(ctx, key.person, key.thread); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return errClosing
	}
	if _, busy := s.running[key]; busy {
		return ErrBusy
	}
	s.running[key] = turn
	s.work.Add(1)
	return nil
}

// pump 把打字会话的事件转成回答的事件，直到这一轮结束；结束后关掉会话（Close 等这一轮写进历史）。
func (s *Service) pump(key turnKey, turn *Turn) {
	defer s.work.Done()
	defer s.finish(key, turn)
	defer close(turn.events)
	defer close(turn.pumped)
	turn.emit(Event{Type: EventStarted, TurnID: turn.ID})
	thinking := time.NewTicker(thinkingEvery)
	defer thinking.Stop()
	var answer strings.Builder
	said := turn.session.Events()
	for {
		select {
		case <-turn.wake:
			turn.emitThinking()
		case <-thinking.C:
			turn.emitThinking()
		case shown := <-turn.shown:
			for range len(said) { // 出卡片之前说的字都已经在里面了：先发完，不然卡片会跑到那句话前面
				if event, open := <-said; open && s.deliver(key, turn, event, &answer) {
					return
				}
			}
			turn.emit(shown.event)
			close(shown.sent)
		case event, open := <-said:
			if !open {
				s.logger.Error("打字会话的事件流断了", "err", errSessionClosed)
				turn.emit(Event{Type: EventFailed})
				return
			}
			if s.deliver(key, turn, event, &answer) {
				return
			}
		}
	}
}

// deliver 把打字会话的一个事件发给 App，答的字接在 answer 后面；这一轮结束了返回 true。
func (s *Service) deliver(key turnKey, turn *Turn, event realtimeproto.ServerEvent, answer *strings.Builder) (ended bool) {
	switch e := event.(type) {
	case realtimeproto.ResponseOutputAudioTranscriptDelta:
		answer.WriteString(e.Delta)
		turn.emit(Event{Type: EventText, Text: e.Delta})
	case realtimeproto.ResponseDone:
		s.mu.Lock()
		turn.ended = true // 先记下再告诉 App：它收到结束就来读记录，不能还说正在答
		s.mu.Unlock()
		if len(turn.sources.List) > 0 {
			turn.emit(Event{Type: EventSources, Sources: turn.sources})
		}
		if e.Status == realtimeproto.StatusFailed {
			turn.emit(Event{Type: EventFailed, Reason: e.Reason, Failure: turn.failure, Revision: turn.revision})
		} else {
			turn.emit(Event{Type: EventDone, Status: e.Status, Reason: e.Reason, Revision: turn.revision})
		}
		if e.Status == realtimeproto.StatusCompleted && key.thread != brain.VoiceThread && s.titler != nil && turn.said != "" {
			s.work.Go(func() { s.titleThread(key, turn.said, answer.String()) })
		}
		return true
	}
	return false
}

// emit 发一个事件给 App；App 断开后丢掉（不拖住这一轮）。
func (t *Turn) emit(event Event) {
	select {
	case t.events <- event:
	case <-t.detached:
	}
}

func (s *Service) finish(key turnKey, turn *Turn) {
	s.mu.Lock()
	if s.running[key] == turn {
		delete(s.running, key)
	}
	s.mu.Unlock()
	if turn.session != nil {
		if err := turn.session.Close(); err != nil {
			s.logger.Warn("关打字会话出错", "err", err)
		}
	}
}

// Close 关停：不再接新的；正在答的停下来，等它们把说到的写进历史（之后才能关对话库）。
func (s *Service) Close() error {
	s.mu.Lock()
	s.closing = true
	var sessions []TextSession
	for _, turn := range s.running {
		turn.Detach()
		if turn.session != nil {
			sessions = append(sessions, turn.session)
		}
	}
	s.mu.Unlock()
	for _, session := range sessions {
		if err := session.Send(s.lifetime, realtimeproto.ResponseCancel{}); err != nil {
			s.logger.Warn("关停时停打字的一轮出错", "err", err)
		}
	}
	s.work.Wait()
	return nil
}

// titleThread 给还没有标题的对话起标题（第一轮答完后，后台做）。起不成只记日志：下一轮答完再起。
func (s *Service) titleThread(key turnKey, said, answer string) {
	ctx, cancel := context.WithTimeout(s.lifetime, titleTimeout)
	defer cancel()
	thread, err := s.store.ThreadOf(ctx, key.person, key.thread)
	if err != nil || thread.Title != "" {
		return
	}
	title, err := s.titler.Title(brain.WithBillingPerson(ctx, key.person), said, answer) // 花费算这条对话的人
	if err != nil {
		s.logger.Warn("起标题没成（下一轮再起）", "thread", key.thread, "err", err)
		return
	}
	if err := s.store.SetThreadTitle(ctx, key.person, key.thread, title); err != nil {
		s.logger.Warn("存标题没成", "thread", key.thread, "err", err)
	}
}

// Stop 停止正在答的这一轮（已经说出来的留着）。
func (s *Service) Stop(ctx context.Context, person, thread, turnID string) error {
	s.mu.Lock()
	turn, ok := s.running[turnKey{person: person, thread: thread}]
	var session TextSession
	if ok {
		session = turn.session
	}
	s.mu.Unlock()
	if !ok || turn.ID != turnID || session == nil {
		return ErrTurnNotFound
	}
	return session.Send(ctx, realtimeproto.ResponseCancel{})
}

// StopPerson 停下这个人正在答的每一句（注销账号时）；说到的照样写进历史。
func (s *Service) StopPerson(ctx context.Context, person string) error {
	s.mu.Lock()
	var sessions []TextSession
	for key, turn := range s.running {
		if key.person == person && turn.session != nil {
			sessions = append(sessions, turn.session)
		}
	}
	s.mu.Unlock()
	var failed error
	for _, session := range sessions {
		failed = errors.Join(failed, session.Send(ctx, realtimeproto.ResponseCancel{}))
	}
	return failed
}

// Threads 是这个人的 App 对话（不含删了的，新的在前）。
func (s *Service) Threads(ctx context.Context, person string) ([]conversationstore.Thread, error) {
	return s.store.Threads(ctx, person, false)
}

// maxDeletedThreads：删掉了的一次最多列几条。定值
const maxDeletedThreads = 100

// DeletedThread 是删掉了、还能恢复的一条对话；Until 是什么时候彻底删（零值 = 一直留着）。
type DeletedThread struct {
	conversationstore.Thread
	Until time.Time
}

// Deleted 是删掉了、还能恢复的对话，最近删的在前。
func (s *Service) Deleted(ctx context.Context, person string) ([]DeletedThread, error) {
	threads, err := s.store.Threads(ctx, person, true)
	if err != nil {
		return nil, err
	}
	var deleted []DeletedThread
	for _, thread := range threads {
		if thread.DeletedAt != nil && !s.kept.Expired(*thread.DeletedAt) {
			deleted = append(deleted, DeletedThread{Thread: thread, Until: s.kept.Until(*thread.DeletedAt)})
		}
	}
	slices.SortFunc(deleted, func(a, b DeletedThread) int { return b.DeletedAt.Compare(*a.DeletedAt) })
	return deleted[:min(len(deleted), maxDeletedThreads)], nil
}

// SetTier 定这条对话以后用哪一档。语音那条固定平常的（ErrVoiceThread）；选难题时核对是不是管理员、开没开（*brain.TierError）。
func (s *Service) SetTier(ctx context.Context, person, thread string, tier brain.AnswerTier) (conversationstore.Thread, error) {
	if thread == brain.VoiceThread {
		return conversationstore.Thread{}, ErrVoiceThread
	}
	if err := s.checkTier(person, tier); err != nil {
		return conversationstore.Thread{}, err
	}
	if err := s.store.SetThreadTier(ctx, person, thread, tier); errors.Is(err, conversationstore.ErrThreadNotFound) {
		return conversationstore.Thread{}, ErrNotFound
	} else if err != nil {
		return conversationstore.Thread{}, err
	}
	return s.store.ThreadOf(ctx, person, thread)
}

func (s *Service) checkTier(person string, tier brain.AnswerTier) error {
	switch {
	case tier != brain.TierHard:
		return nil
	case s.tiers == nil:
		return &brain.TierError{Block: brain.TierClosed}
	}
	return s.tiers.AllowedToChoose(person)
}

// Create 新建一条对话；tier 是一开始就用哪一档（空 = 平常的，选难题时的核对同 SetTier）。
func (s *Service) Create(ctx context.Context, person string, incognito bool, tier brain.AnswerTier) (conversationstore.Thread, error) {
	if err := s.checkTier(person, tier); err != nil {
		return conversationstore.Thread{}, err
	}
	id, err := randomID()
	if err != nil {
		return conversationstore.Thread{}, err
	}
	thread, err := s.store.CreateThread(ctx, person, id, incognito, time.Now())
	if err != nil || tier != brain.TierHard {
		return thread, err
	}
	return s.SetTier(ctx, person, id, tier)
}

// Delete 删一条对话（软删除）；语音那条不能删。
func (s *Service) Delete(ctx context.Context, person, thread string) error {
	if thread == brain.VoiceThread {
		return ErrVoiceThread
	}
	if err := s.store.DeleteThread(ctx, person, thread, time.Now()); errors.Is(err, conversationstore.ErrThreadNotFound) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	s.threadsChanged(ctx, person)
	return nil
}

// Restore 恢复删了的对话；到期该彻底删了的（还没清到）当成没有。
func (s *Service) Restore(ctx context.Context, person, thread string) (conversationstore.Thread, error) {
	if err := s.store.RestoreThread(ctx, person, thread, s.kept.ExpiredBefore()); errors.Is(err, conversationstore.ErrThreadNotFound) {
		return conversationstore.Thread{}, ErrNotFound
	} else if err != nil {
		return conversationstore.Thread{}, err
	}
	s.threadsChanged(ctx, person)
	return s.store.ThreadOf(ctx, person, thread)
}

// threadsChanged 告诉背景记录这个人删了、恢复了对话；没告诉成只记日志：库里已经对了，提示词里的那一段下次整理、重启时跟上。
func (s *Service) threadsChanged(ctx context.Context, person string) {
	if s.changed == nil {
		return
	}
	if err := s.changed(context.WithoutCancel(ctx), person); err != nil {
		s.logger.Warn("删了、恢复了对话，背景记录没跟上", "person", person, "err", err)
	}
}

// Turns 往前翻这条对话。
func (s *Service) Turns(ctx context.Context, person, thread string, before int64, limit int) ([]conversationstore.RecordedTurn, error) {
	if err := s.CheckThread(ctx, person, thread); err != nil {
		return nil, err
	}
	return s.store.ThreadTurns(ctx, person, thread, before, limit)
}

// TurnsAfter 是这条对话里编号大于 after 的最早 limit 轮（旧的在前）：App 开着这条对话时看有没有新的一轮。
func (s *Service) TurnsAfter(ctx context.Context, person, thread string, after int64, limit int) ([]conversationstore.RecordedTurn, error) {
	if err := s.CheckThread(ctx, person, thread); err != nil {
		return nil, err
	}
	return s.store.ThreadTurnsAfter(ctx, person, thread, after, limit)
}

// ErrNoImages 是没开收图片（没配存图片的目录）。
var ErrNoImages = errors.New("没开收图片")

// Upload 在这条对话里传一张图片：整理好（转正、缩小、存成 JPEG），返回附件编号。
func (s *Service) Upload(ctx context.Context, person, thread string, data []byte) (conversationstore.Attachment, error) {
	if s.images == nil {
		return conversationstore.Attachment{}, ErrNoImages
	}
	if err := s.CheckThread(ctx, person, thread); err != nil {
		return conversationstore.Attachment{}, err
	}
	picture, err := attachments.Normalize(data)
	if err != nil {
		return conversationstore.Attachment{}, err
	}
	if picture.MetadataErr != nil {
		s.logger.Warn("照片自带的方向、拍摄时间没读出来：照原样收", "err", picture.MetadataErr)
	}
	id, err := randomID()
	if err != nil {
		return conversationstore.Attachment{}, err
	}
	if err := s.images.Write(id, picture.JPEG); err != nil {
		return conversationstore.Attachment{}, err
	}
	attachment := conversationstore.Attachment{ID: id, Person: person, Thread: thread, Width: picture.Width, Height: picture.Height,
		Bytes: len(picture.JPEG), TakenAt: picture.TakenAt, CreatedAt: time.Now()}
	if err := s.recordAttachment(ctx, attachment); err != nil {
		return conversationstore.Attachment{}, err
	}
	return attachment, nil
}

// recordAttachment 记下刚传来的一张图、一份文件；传的这会儿对话没了（删了、清掉了）的不记，文件一起去掉。
func (s *Service) recordAttachment(ctx context.Context, attachment conversationstore.Attachment) error {
	s.clearing.RLock()
	defer s.clearing.RUnlock()
	if err := s.CheckThread(ctx, attachment.Person, attachment.Thread); err != nil {
		return errors.Join(err, s.images.Remove(attachment.ID))
	}
	return s.store.AddAttachment(ctx, attachment)
}

// ErrNoFiles 是没开收文件。
var ErrNoFiles = errors.New("没开收文件")

// UploadFile 在这条对话里传一份文件，body 边收边存；name 是原来的名字（只给人看）。不收的返回 attachments 的几种错误。
func (s *Service) UploadFile(ctx context.Context, person, thread, name string, body io.Reader) (conversationstore.Attachment, string, error) {
	if s.documents == nil {
		return conversationstore.Attachment{}, "", ErrNoFiles
	}
	if err := s.CheckThread(ctx, person, thread); err != nil {
		return conversationstore.Attachment{}, "", err
	}
	id, err := randomID()
	if err != nil {
		return conversationstore.Attachment{}, "", err
	}
	document, err := s.documents.Accept(ctx, id, body)
	if err != nil {
		return conversationstore.Attachment{}, "", err
	}
	attachment := conversationstore.Attachment{ID: id, Person: person, Thread: thread, Kind: string(document.Kind), Name: cmp.Or(fileName(name), unnamed[document.Kind]), Pages: document.Pages,
		Runes: document.Runes, Bytes: document.Bytes, CreatedAt: time.Now()}
	if err := s.recordAttachment(ctx, attachment); err != nil {
		return conversationstore.Attachment{}, "", err
	}
	return attachment, document.Preview, nil
}

// unnamed 是没给名字（或者名字里只有看不见的字）的文件叫什么：和语言无关。
var unnamed = map[attachments.DocumentKind]string{attachments.DocumentPDF: "file.pdf", attachments.DocumentText: "file.txt"}

// maxFileNameRunes 是文件的名字最多留几个字。定值
const maxFileNameRunes = 120

// fileName 是给人看的名字：只占一行、不带目录，太长的从中间省掉（留着扩展名）；没有像样的名字时为空。
func fileName(name string) string {
	name = brain.VisibleLine(name[strings.LastIndexAny(name, `/\`)+1:])
	if strings.Trim(name, ". ") == "" { // 「..」这样的不是名字
		return ""
	}
	if runes := []rune(name); len(runes) > maxFileNameRunes {
		name = string(runes[:maxFileNameRunes-20]) + "…" + string(runes[len(runes)-19:])
	}
	return name
}

// File 打开这个人的一份文件（用完要关），连同它的记录。
func (s *Service) File(ctx context.Context, person, id string) (*os.File, conversationstore.Attachment, error) {
	if s.documents == nil {
		return nil, conversationstore.Attachment{}, ErrNoFiles
	}
	attachment, err := s.store.AttachmentOf(ctx, person, id)
	if errors.Is(err, conversationstore.ErrAttachmentNotFound) || err == nil && attachment.Kind == "" {
		return nil, attachment, ErrNotFound
	} else if err != nil {
		return nil, attachment, err
	}
	file, err := s.documents.Open(id)
	if errors.Is(err, fs.ErrNotExist) {
		s.logger.Warn("文件的记录在、文件没了：当成没有", "file", id)
		return nil, attachment, ErrNotFound
	}
	return file, attachment, err
}

// filesIn 占住、取出这条对话里传的几份文件，按 ids 的顺序；同 picturesIn。
func (s *Service) filesIn(ctx context.Context, person, thread string, ids []string) (files []brain.File, release func(), err error) {
	if len(ids) == 0 {
		return nil, func() {}, nil
	}
	if s.documents == nil {
		return nil, nil, ErrNoFiles
	}
	claimed, release, err := s.claim(ctx, person, thread, ids, func(attachment conversationstore.Attachment) bool { return attachment.Kind != "" })
	if err != nil {
		var missing *AttachmentError
		if errors.As(err, &missing) {
			missing.File = true
		}
		return nil, nil, err
	}
	for i, found := range claimed {
		if err := s.documents.Check(found.ID); err != nil {
			release()
			if errors.Is(err, fs.ErrNotExist) {
				err = &AttachmentError{Index: i, File: true, Err: ErrAttachmentGone}
			}
			return nil, nil, err
		}
		files = append(files, brain.FileFrom(s.documents, brain.FileAttachment{ID: found.ID, Kind: found.Kind, Name: found.Name, Pages: found.Pages, Runes: found.Runes, Bytes: found.Bytes}))
	}
	return files, release, nil
}

// claim 占住这条对话里传的几张图、几份文件；有一张不在了、不是要的那一种（is）就一张都不占，返回 *AttachmentError。
func (s *Service) claim(ctx context.Context, person, thread string, ids []string, is func(conversationstore.Attachment) bool) (claimed []conversationstore.Attachment, release func(), err error) {
	claimed, missing, err := s.store.ClaimAttachments(ctx, person, thread, ids, time.Now())
	if err != nil {
		return nil, nil, err
	}
	release = func() {
		if err := s.store.ReleaseAttachments(context.WithoutCancel(ctx), claimed); err != nil {
			s.logger.Warn("没收下的一句带的图片、文件没放开：当成用上了，不会自动清", "err", err)
		}
	}
	if missing < 0 {
		missing = slices.IndexFunc(claimed, func(attachment conversationstore.Attachment) bool { return !is(attachment) })
	}
	if missing >= 0 {
		release()
		return nil, nil, &AttachmentError{Index: missing, Err: ErrAttachmentNotFound}
	}
	return claimed, release, nil
}

// Image 取回这个人的一张图片（JPEG）。
func (s *Service) Image(ctx context.Context, person, id string) ([]byte, error) {
	if s.images == nil {
		return nil, ErrNoImages
	}
	if _, err := s.store.AttachmentOf(ctx, person, id); errors.Is(err, conversationstore.ErrAttachmentNotFound) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	return s.readImage(id, ErrNotFound)
}

// readImage 读一张图片的文件；记录在、文件没了（例如还原了旧的库）时返回 missing，留一条警告。
func (s *Service) readImage(id string, missing error) ([]byte, error) {
	data, err := s.images.Read(id)
	if errors.Is(err, fs.ErrNotExist) {
		s.logger.Warn("图片的记录在、文件没了：当成没有这张图", "image", id)
		return nil, missing
	}
	return data, err
}

// picturesIn 占住、取出这条对话里传的几张图片，按 ids 的顺序；那一句最后没有收下时调 release 放开。有一张不行就都不要（也放开了），
// 返回 *AttachmentError 写明是第几张、为什么。
func (s *Service) picturesIn(ctx context.Context, person, thread string, ids []string) (pictures []brain.Picture, release func(), err error) {
	if len(ids) == 0 {
		return nil, func() {}, nil
	}
	if s.images == nil {
		return nil, nil, ErrNoImages
	}
	claimed, release, err := s.claim(ctx, person, thread, ids, func(attachment conversationstore.Attachment) bool { return attachment.Kind == "" })
	if err != nil {
		return nil, nil, err
	}
	for i, found := range claimed {
		data, err := s.readImage(found.ID, ErrAttachmentGone)
		if err != nil {
			release()
			if errors.Is(err, ErrAttachmentGone) {
				err = &AttachmentError{Index: i, Err: err}
			}
			return nil, nil, err
		}
		pictures = append(pictures, brain.Picture{JPEG: data,
			Attachment: brain.Attachment{ID: found.ID, Width: found.Width, Height: found.Height, Bytes: found.Bytes}})
	}
	return pictures, release, nil
}

// UnsentKept：传了一直没有哪一句用上的图片留这么久（来历：用户 2026-12-23 定的第 2 条，满一天删）；unsentCleanedEvery 是多久清一次：满一天的
// 一小时以内就删掉，和隐私政策写的「满一天自动删除」一致
const (
	UnsentKept         = 24 * time.Hour
	unsentCleanedEvery = time.Hour
)

// RunUnsentCleanup 现在清一次、之后隔 unsentCleanedEvery 清一次没发出去的图片，直到 ctx 结束。
func (s *Service) RunUnsentCleanup(ctx context.Context) {
	ticker := time.NewTicker(unsentCleanedEvery)
	defer ticker.Stop()
	for {
		if err := s.CleanUnsent(ctx, time.Now()); err != nil && ctx.Err() == nil {
			s.logger.Warn("清没发出去的图片出错", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CleanUnsent 删掉到 now 为止传了满 UnsentKept、没有哪一句用上的图片，文件和记录一起；没删成的记录还在，下次再删。
func (s *Service) CleanUnsent(ctx context.Context, now time.Time) error {
	if s.images == nil {
		return nil
	}
	ids, err := s.store.UnusedAttachments(ctx, now.Add(-UnsentKept))
	if err != nil || len(ids) == 0 {
		return err
	}
	var count, failed int
	for _, id := range ids {
		deleted, err := s.store.DeleteUnusedAttachment(ctx, id, now, s.images.Remove)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			failed++
			s.logger.Warn("没发出去的图片没删成：下次再删", "image", id, "err", err)
		case deleted:
			count++
		}
	}
	s.logger.Info("清掉没发出去的图片", "images", count, "failed", failed, "used", len(ids)-count-failed)
	return nil
}

// 一句带的图片为什么不行（AttachmentError.Err）。
var (
	// ErrAttachmentNotFound：不是这条对话里传的（别的对话的、别人的、没有的都一样，不说是哪一种）
	ErrAttachmentNotFound = errors.New("没有这张图片（要在这条对话里先传）")
	// ErrAttachmentGone：传过，文件已经没有了
	ErrAttachmentGone = errors.New("这张图片已经没有了，要重新传")
)

// AttachmentError 是说的一句带的图片、文件里有一张不行：Index 是第几张（从 0 起），File = 说的是文件。
type AttachmentError struct {
	Index int
	File  bool
	Err   error
}

func (e *AttachmentError) Error() string {
	return fmt.Sprintf("第 %d 张图（份文件）：%v", e.Index+1, e.Err)
}
func (e *AttachmentError) Unwrap() error { return e.Err }

// searchLimit 是搜一次最多给几轮。
const searchLimit = 20

// Search 找这个人以前的对话：按文字（子串）和按意思（长期记忆的向量）找到的合在一起，新的在前；删了的对话里的不算。
func (s *Service) Search(ctx context.Context, person, query string) ([]conversationstore.FoundTurn, error) {
	found, err := s.store.SearchTurns(ctx, person, query, searchLimit)
	if err != nil {
		return nil, err
	}
	if s.recall != nil {
		seqs, err := s.recall.RecallTurns(ctx, person, query)
		if err != nil {
			s.logger.Warn("按意思找对话出错：只给按文字找到的", "err", err)
		} else {
			byMeaning, err := s.store.TurnsBySeq(ctx, person, seqs)
			if err != nil {
				return nil, err
			}
			found = append(found, byMeaning...)
		}
	}
	seen := map[int64]bool{}
	merged := found[:0]
	for _, turn := range found {
		if !seen[turn.Seq] {
			seen[turn.Seq] = true
			merged = append(merged, turn)
		}
	}
	slices.SortFunc(merged, func(a, b conversationstore.FoundTurn) int { return cmp.Compare(b.Seq, a.Seq) })
	return merged[:min(len(merged), searchLimit)], nil
}

// randomID 是随机编号（128 位，十六进制）。
func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
