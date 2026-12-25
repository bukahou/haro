package brain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bukahou/haro/internal/catchup"
	"github.com/bukahou/haro/internal/money"
)

// 对话跟着人走：历史、当前性格、等确认的操作属于「人」，不属于某一条终端连接。
// 换终端、断线重连、服务端重启，只要声纹认出是同一个人，接着的是同一段对话。
//
//	ConversationBook（服务端进程里一份，所有终端连接共用）
//	  └ Conversation（每人一份；没开声纹时全家一份 SharedPerson）
//	        ↕ ConversationStore（存盘的接口，现在存在 SQLite）

// SharedPerson 是没开声纹（或这一轮没比对）时用的对话。声纹认不出的人不回答，不会建对话。
const SharedPerson = "_shared"

// VoiceThread 是语音那条对话（每人一条，终端上说的都接在这里）。一个人还可以有别的线程（App 里新建的对话），
// 轮次编号是这个人所有线程共用的一套（完整的对话记录、长期记忆的索引都按（人, 编号）找）。
const VoiceThread = ""

// ConversationRecord 是存盘的一份对话。等确认的操作另外存（ConfirmationStore）。
type ConversationRecord struct {
	Person        string
	Thread        string // 哪一条对话：VoiceThread（""）= 语音那条；App 里新建的各是一个编号
	PersonaID     string
	History       []ConversationTurn // 最近几轮
	Summary       string             // 滚动摘要：掉出窗口的对话压成的一段话
	Unsummarized  []ConversationTurn // 已经掉出窗口、还没压进摘要的几轮
	ToolCallCount int
	ActionCount   int // 待确认操作的编号编到第几了（见 nextActionID）
	TurnCount     int // 轮次编到第几了（每一轮按它编号，完整的对话记录按编号存）
	// OpenTurns 是还没收尾的几轮（打字的一开始就有，语音的做完了工具才有；按说话的先后）：已经整理成「服务端重启、没说完」的样子。
	// 正常收尾时清掉自己那轮；读到它说明上次服务端在这一轮中途重启，照实接进历史
	OpenTurns []ConversationTurn
	UpdatedAt time.Time
}

// ConversationTurn 是历史里的一轮：主人说话的时间、这一轮的消息（主人的话、工具往来、回答）。
type ConversationTurn struct {
	At       time.Time     `json:"at,omitzero"` // 零值 = 不知道（开始记时间之前的旧记录）
	Messages []ChatMessage `json:"messages"`
	Seq      int           `json:"seq,omitempty"` // 这个人的第几轮（从 1 起；0 = 还没编号）
	// Via 是从哪来的（ViaTerminal、ViaApp；空 = 不知道，开始记之前的旧记录）；TerminalID 是哪台终端（没配对的没有编号）
	Via        string `json:"via,omitempty"`
	TerminalID string `json:"terminal_id,omitempty"`
	// ResultsWithheld：这一轮的工具结果不再带给模型（带着它们的请求被模型服务拒收过，去掉就收了）。Messages 里照样留着全文
	ResultsWithheld bool `json:"results_withheld,omitempty"`
	// PicturesWithheld：这一轮主人发的图不再带给模型（历史里的图太多了，或者带着它们的请求被拒收过）。编号照样留着
	PicturesWithheld bool `json:"pictures_withheld,omitempty"`
	// FilesWithheld：这一轮主人发的文件不再带给模型（见 limitFilesLocked、模型服务没收下）
	FilesWithheld bool `json:"files_withheld,omitempty"`
	// OutsideSeen：模型在这一轮里看没看过别人写的内容（见 SawOutsideContent）
	OutsideSeen OutsideSeen `json:"outside_seen,omitempty"`
	// Ending：这一轮怎么结束的；空 = 不知道（开始记之前的、旧版写的）
	Ending TurnEnding `json:"ending,omitempty"`
	// AnsweredAt：回答换过（重新回答、接着写）时，现在这份是什么时候定下的；零值 = 没换过。At 始终是主人说这句话的时间
	AnsweredAt time.Time `json:"answered_at,omitzero"`
	// Cost：现在这份回答花了多少；nil = 不知道（开始记之前的、旧版写的）
	Cost *money.Amount `json:"cost,omitempty"`
	// Tier：现在这份回答是哪一档答的；空 = 不知道（开始记之前的、旧版写的：都是平常的那档）
	Tier AnswerTier `json:"tier,omitempty"`
	// Continued：接着写过几次
	Continued int `json:"continued,omitempty"`
	// Revises：只有没收尾的那份（OpenTurns）才有：这是在重新回答第几轮。编号留空，旧版读到时当成单独的一轮，不会和原来的撞上
	Revises int `json:"revises,omitempty"`
	// Outreach：这一轮是 haro 来找主人的，对着哪一条消息；存这一轮时一起记进对话库。只在内存里：从库里读出来的是 nil，要找时按编号问
	// OutreachTurns
	Outreach *Outreach `json:"-"`
}

// 一轮从哪来（ConversationTurn.Via）。
const (
	ViaTerminal = "terminal" // 家里的终端上说的
	ViaApp      = "app"      // App、网页里打的
)

// ConversationStore 存取对话（Go interface，实现在 internal/conversationstore）。
type ConversationStore interface {
	// LoadConversation 读一个人的一条对话；没存过时返回 ok=false，读出错时返回 err（和「没存过」分开）。
	LoadConversation(person, thread string) (record ConversationRecord, ok bool, err error)
	// LastSeq 是这个人用过的最大轮次编号（所有线程一起算；没有时为 0）。
	LastSeq(person string) (int, error)
	// SaveConversation 整份存下一个人的对话，并把编了号的轮次写进完整的对话记录（只增不删）：
	// 记录里同一编号已经是另一轮时不覆盖它，照样存下这份对话，返回说明哪几轮没写进记录的错误。
	SaveConversation(record ConversationRecord) error
	// ReviseTurn 换掉一轮的回答：record 是换好以后的对话（编号 seq 的那一轮已经是新的），previous 是换掉的那份，存成旧版本
	// （nil = 不留）。都在一个事务里；出错时库里的还是原来的样子，包括记录里同一编号已经是另一轮时。
	ReviseTurn(record ConversationRecord, seq int, previous *ConversationTurn) error
}

// ConversationBook 管所有人的对话：第一次用到时从存储读出来，之后留在内存里；每轮结束写盘。
type ConversationBook struct {
	store  ConversationStore // nil = 只在内存里（测试 / 没配目录）
	opts   Options
	logger *slog.Logger
	mu     sync.Mutex
	byKey  map[conversationKey]*Conversation
	seqMu  sync.Mutex     // 发轮次编号（不和 mu 一起锁：给轮次编号时可能正持有 mu 或 Conversation.mu）
	seqs   map[string]int // 人 → 发出去的最大编号（第一次用到时从存储读）

	confirmations ConfirmationStore // 等主人确认的操作；默认只在内存里，见 KeepConfirmationsIn

	outreach OutreachTurns // 「haro 找你」的记录（FindOutreachIn）；nil = 只在内存里找

	pictures PictureFiles // 历史里的图从哪取（ShowPicturesFrom）；nil = 不带，只写明有几张
	files    StoredFiles  // 历史里的文件从哪取（ShowFilesFrom）；nil = 不带

	summaryAgent *Agent            // 写滚动摘要的代理（SummarizeWith）；nil = 不写摘要
	typedSummary *Agent            // 写打字对话的摘要的代理（SummarizeTypedWith）；nil = 用上面那个
	unremembered UnrememberedTurns // 主人说别记的几轮（SkipUnremembered）；nil = 没有
	forgetAgent  *Agent            // 把说过别记的从旧摘要里去掉的代理（ForgetFromSummaryWith）；nil = 不去
	// summaries 是正在写的摘要；关停（Close）时停下、等它们记完账
	summaries      sync.WaitGroup
	lifetime       context.Context
	stopBackground context.CancelFunc
}

// NewConversationBook 创建对话簿。opts 提供性格档案、默认性格与历史轮数。
func NewConversationBook(store ConversationStore, opts Options, logger *slog.Logger) *ConversationBook {
	lifetime, stop := context.WithCancel(context.Background())
	return &ConversationBook{store: store, opts: opts, logger: logger, byKey: map[conversationKey]*Conversation{}, seqs: map[string]int{},
		confirmations: NewMemoryConfirmations(), lifetime: lifetime, stopBackground: stop}
}

// PersistentConfirmations 是存盘的那份等确认的操作（对话库实现）。
type PersistentConfirmations interface {
	ConfirmationStore
	// RecoverConfirmations 启动时收好上次没了结的：家里提出、问话没说完的作废，取走了没记下结果的写明不知道；只动 started 以前的
	RecoverConfirmations(started, now time.Time) (unheard, unknown int, err error)
	// PruneConfirmations 清掉 before 之前处理完的、过期的几次里主人的内容，只留结果
	PruneConfirmations(before time.Time) (int, error)
}

// KeepConfirmationsIn 把等主人确认的操作存进 store（服务端重启以后还在），收好上次没了结的。组装时、开始接待之前调用一次。
// 没收好的（盘满了）不耽误启动：没问完的到了时效照样作废，之后再收。
func (b *ConversationBook) KeepConfirmationsIn(store PersistentConfirmations) {
	b.confirmations = store
	started := time.Now()
	catchup.Do(b.lifetime, b.logger, "上次停下时没了结的确认，收好", func(context.Context) error {
		unheard, unknown, err := store.RecoverConfirmations(started, time.Now())
		if unheard+unknown > 0 {
			b.logger.Warn("上次停下时有等确认的操作没了结", "not_asked_cancelled", unheard, "outcome_unknown", unknown)
		}
		return err
	})
}

// 处理完的、过期的要确认的操作，内容（参数、要动的几条）留 KeepConfirmationContent，之后只剩结果（隐私政策里写着）；
// 每 pruneConfirmationsEvery 清一次。定值
const (
	KeepConfirmationContent = 30 * 24 * time.Hour
	pruneConfirmationsEvery = 24 * time.Hour
)

// RunConfirmationCleanup 在后台清掉处理完、过期满 30 天的内容：开始时一次，之后每天一次，直到 ctx 结束。只在内存里的不用清。
func (b *ConversationBook) RunConfirmationCleanup(ctx context.Context) {
	store, ok := b.confirmations.(PersistentConfirmations)
	if !ok {
		return
	}
	ticker := time.NewTicker(pruneConfirmationsEvery)
	defer ticker.Stop()
	for {
		if cleared, err := store.PruneConfirmations(time.Now().Add(-KeepConfirmationContent)); err != nil {
			b.logger.Warn("清处理完的确认出错：下次再清", "err", err)
		} else if cleared > 0 {
			b.logger.Info("处理完满 30 天的确认：内容清掉了，只留结果", "cleared", cleared)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Close 关停：正在写的摘要停下（没压进去的照旧留着，下次再压），等它们收尾 —— 之后才能关账本、对话库。
func (b *ConversationBook) Close() error {
	b.mu.Lock()
	b.stopBackground()
	b.mu.Unlock()
	b.summaries.Wait()
	return nil
}

// conversationKey 是一条对话：谁的、哪一条。
type conversationKey struct{ person, thread string }

// nextSeq 给这个人发下一个轮次编号（所有线程共用一套）。known 是调用方手里这条对话已经用到的编号（存储读不出时也不会往回发）。
// 存储读出错时按内存里知道的接着发：万一和存着的撞号，完整的对话记录不会被覆盖（见 ConversationStore.SaveConversation）。
func (b *ConversationBook) nextSeq(person string, known int) int {
	b.seqMu.Lock()
	defer b.seqMu.Unlock()
	last, loaded := b.seqs[person]
	if !loaded && b.store != nil {
		stored, err := b.store.LastSeq(person)
		if err != nil { // 不记住：下一轮重读，不然会从头编、和存着的撞号
			b.logger.Warn("读这个人用过的轮次编号出错：这一轮按内存里知道的接着编", "person", person, "err", err)
			return known + 1
		}
		last = stored
	}
	last = max(last, known) + 1
	b.seqs[person] = last
	return last
}

// Conversation 返回这个人的对话（没有就建一个：先读存储，没存过就用初始性格开始）。
// 存储读出错时不当成「没存过」：交出一份只在内存里、不写盘的对话（见 Conversation.detached），不留在对话簿里，
// 下一轮重读——空对话一旦写盘，就会盖掉存着的摘要和最近几轮。
func (b *ConversationBook) Conversation(person string) *Conversation {
	return b.ConversationIn(person, VoiceThread)
}

// ConversationIn 返回这个人的某一条对话（thread 为 VoiceThread 时就是语音那条，同 Conversation）。
func (b *ConversationBook) ConversationIn(person, thread string) *Conversation {
	if person == "" {
		person = SharedPerson
	}
	key := conversationKey{person: person, thread: thread}
	b.mu.Lock()
	if conversation, ok := b.byKey[key]; ok {
		b.mu.Unlock()
		return conversation
	}
	conversation := &Conversation{person: person, thread: thread, book: b, confirmations: b.confirmations, lastUsed: time.Now()}
	recovered := false // 接上了上次中途重启没收尾的一轮：要写盘清掉那条记录
	if b.store != nil {
		record, ok, err := b.store.LoadConversation(person, thread)
		switch {
		case err != nil:
			b.mu.Unlock()
			b.logger.Warn("读取对话失败：这一轮不带之前的对话、也不写盘（存着的不会被盖掉），下一轮重读", "person", person, "err", err)
			conversation.detached, conversation.confirmations = true, NewMemoryConfirmations()
			conversation.persona = b.initialPersona(person)
			return conversation
		case ok:
			conversation.history = record.History
			conversation.summary, conversation.unsummarized = record.Summary, record.Unsummarized
			conversation.toolCallCount, conversation.turnCount, conversation.actionCount = record.ToolCallCount, record.TurnCount, record.ActionCount
			conversation.persona = findPersona(b.opts.Personas, record.PersonaID)
			b.logger.Info("接上之前的对话", "person", person, "turns", len(record.History),
				"since", record.UpdatedAt.Format(time.DateTime))
			for _, open := range record.OpenTurns { // 上次在这一轮中途重启：做过的工具照实接进历史（模型才知道自己做过）
				if open.Revises > 0 && conversation.recoverRevision(open) {
					b.logger.Warn("上次服务端在重新回答的中途重启：它已经办了事，换上它，原来的存成旧版本", "person", person, "seq", open.Revises)
					continue
				}
				b.logger.Warn("上次服务端在一轮中途重启：这一轮照实接进历史", "person", person, "at", open.At)
				open.Revises = 0
				conversation.history = append(conversation.history, open)
				recovered = true
			}
			// 还没编号的（旧的记录）补上，写盘后进完整的对话记录。窗口和攒着等压缩的轮数等记下一轮时再按上限截
			// （appendTurn）：截掉之前它们都已经编号、写进了完整的对话记录
			if conversation.numberTurnsLocked() {
				recovered = true
			}
		}
	}
	if conversation.persona == nil {
		conversation.persona = b.initialPersona(person)
	}
	b.byKey[key] = conversation
	b.mu.Unlock()
	if recovered {
		b.save(conversation)
	}
	return conversation
}

// Unsaved 是一份不存的对话（访客用）：不带之前的、不写盘、不压缩，也不留在对话簿里，用完就没了。
func (b *ConversationBook) Unsaved(person string) *Conversation {
	return &Conversation{person: person, thread: VoiceThread, book: b, detached: true, unsaved: true, persona: b.initialPersona(person),
		confirmations: NewMemoryConfirmations()}
}

// initialPersona 是 person 的新对话的性格：他的账号上次切换过的 → 默认 → 第一个。
func (b *ConversationBook) initialPersona(person string) *Persona {
	persona, err := initialPersona(b.opts, person)
	if err != nil {
		b.logger.Warn("读取上次的性格失败，用默认性格", "err", err)
		fallback := b.opts
		fallback.PersonaState = nil
		persona, _ = initialPersona(fallback, person)
	}
	return persona
}

// save 把一份对话写盘（出错只记日志：内存里的对话照常用）；不写盘的对话（detached）不写。
// 同一个人的保存一个接一个：在轮到时才取快照，后取的快照一定后写，旧的不会盖掉新的（摘要和新一轮同时保存时）。
func (b *ConversationBook) save(conversation *Conversation) {
	if b.store == nil || conversation.detached || conversation.forgotten.Load() {
		return
	}
	conversation.saveMu.Lock()
	defer conversation.saveMu.Unlock()
	err := b.store.SaveConversation(conversation.record())
	if err != nil {
		b.logger.Warn("保存对话出错", "person", conversation.person, "err", err)
	}
	conversation.saveFailed.Store(err != nil)
}

// Conversation 是一个人的一条对话。方法都自己加锁，也从不反过来锁 Session（锁顺序只有 Session.mu → Conversation.mu）。
type Conversation struct {
	person string
	thread string // VoiceThread = 语音那条
	book   *ConversationBook
	// detached：存储读这个人的对话时出错，这一份只在内存里用：不带之前的对话、不写盘、不压缩，也不留在对话簿里
	// （下一轮重读）。建好后不再改，不用加锁
	detached bool
	// unsaved：本来就不存的（见 ConversationBook.Unsaved），不是存储出错。建好后不再改
	unsaved bool
	// confirmations 存等主人确认的操作（对话簿的那份；不存盘的对话是自己的一份）。建好后不再改
	confirmations ConfirmationStore
	// forgotten：对话簿忘掉了这个人（Forget，彻底删账号时）：之后不再写盘（已经拿到这份对话的调用方可能还在用）
	forgotten atomic.Bool

	// answering 是现在有几轮正在答（几个会话可以同时在答同一条对话）
	answering atomic.Int32

	saveMu sync.Mutex // 同一个人的保存一个接一个（见 ConversationBook.save）
	// saveFailed：最近一次没存进去，内存里的比库里的新（不能从内存里拿掉）
	saveFailed atomic.Bool

	users    int       // 有几处正在用（会话、正在写的摘要）；ConversationBook.mu 管着，见 enter、leave
	lastUsed time.Time // 最近一次用完的时间；ConversationBook.mu 管着

	mu            sync.Mutex
	history       []ConversationTurn         // 每一轮：说话的时间 + 用户的话（图片只记编号）、工具往来、最终回答
	persona       *Persona                   // 当前性格（没有性格档案时为 nil）
	proposedTurns map[string]int64           // 这个进程里提出的要确认的操作（编号 → 在第几轮）
	actionCount   int                        // 待确认操作编到第几个了
	toolCallCount int                        // 用来生成对话内唯一的工具调用 ID
	turnCount     int                        // 这条对话最近一轮的编号（编号是这个人所有线程共用的一套，见 ConversationBook.nextSeq）
	summary       string                     // 滚动摘要（v5 R4）
	unsummarized  []ConversationTurn         // 掉出窗口、还没压进摘要的几轮（照常带给模型，压完再去掉）
	summarizing   bool                       // 后台正在压缩
	compacted     bool                       // 上下文太长、提前移出了窗口：不等攒够一批就压缩
	summaryFailed int                        // 摘要连着几次没写成（写成一次就清零）
	forgetSettled bool                       // 旧摘要里有没有说过别记的，看过了（从库里读出来以后还没看过、又说了别记的是 false）
	forgetAt      time.Time                  // 还没看过、没去成的，什么时候（再）看；零值 = 有机会就看
	forgetFailed  int                        // 连着几次没去成
	openTurns     map[int64]ConversationTurn // 还没收尾的几轮（几个会话可以同时在答同一条对话，按 turnRecord 的编号各记各的）
	revising      bool                       // 正在换最后一轮的回答（重新回答、接着写）
}

// Person 是这份对话属于谁。
func (c *Conversation) Person() string { return c.person }

// Thread 是哪一条对话（VoiceThread = 语音那条）。
func (c *Conversation) Thread() string { return c.thread }

// record 取一份写盘用的快照。轮次和消息都复制一份：写盘在锁外进行，期间这份对话还会被改（被打断时改回答文字），
// 快照不能和它共用底层数组。消息里的 ToolCalls、Attachments 只会整体替换、不会原地改，不必再往下复制。
func (c *Conversation) record() ConversationRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	record := ConversationRecord{Person: c.person, Thread: c.thread, History: cloneTurns(c.history), ToolCallCount: c.toolCallCount, ActionCount: c.actionCount,
		TurnCount: c.turnCount, Summary: c.summary, Unsummarized: cloneTurns(c.unsummarized), UpdatedAt: time.Now()}
	for _, turn := range c.openTurns {
		record.OpenTurns = append(record.OpenTurns, cloneTurns([]ConversationTurn{turn})...)
	}
	slices.SortFunc(record.OpenTurns, func(a, b ConversationTurn) int { return a.At.Compare(b.At) })
	if c.persona != nil {
		record.PersonaID = c.persona.ID
	}
	return record
}

// cloneTurns 复制轮次和每一轮的消息切片。
func cloneTurns(turns []ConversationTurn) []ConversationTurn {
	if turns == nil {
		return nil
	}
	cloned := make([]ConversationTurn, len(turns))
	for i, turn := range turns {
		turn.Messages = slices.Clone(turn.Messages)
		cloned[i] = turn
	}
	return cloned
}

// messages 返回历史消息的副本（不含系统提示词）。每一轮前面加一条时间标记（系统合成）：
// 模型分得清哪句是什么时候说的（隔天的「明天」、几十分钟前说的「现在几点」）；标记由存下的时间算出，每次都一样，不影响提示词缓存。
func (c *Conversation) messages() []ChatMessage {
	_, messages, _ := c.snapshot(nil, nil)
	return messages
}

// snapshot 一次取出滚动摘要和窗口里的历史：分两次取的话，后台的摘要恰好在中间写完，那几轮两边都没有。
// outside 是这些历史里有没有哪一轮看过别人写的内容。revising 是正在换的那一轮（nil = 没有）：重新回答时不带它，
// 接着写时带到断开的地方（不带系统补的那句说明）。图片、文件只有编号，由 ConversationBook.showPictures、loadFiles 读出来（不在持有锁时读文件）。
// fresh 是这一句新发的文件：一次带得下多少要算上它。
func (c *Conversation) snapshot(revising *revision, fresh []FileAttachment) (summary string, messages []ChatMessage, outside bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limitPicturesLocked()
	c.limitFilesLocked(fresh, revising)
	for _, turns := range [][]ConversationTurn{c.unsummarized, c.history} { // 还没压进摘要的，先照常带着
		for _, turn := range turns {
			carried := turn.Messages
			if revising != nil && turn.Seq == revising.Seq {
				if revising.Kind == Regenerate {
					continue
				}
				carried = withoutSystemTail(carried)
			}
			for _, message := range carried {
				if len(message.Files) == 0 {
					continue
				}
				if attached := filesMessage(message.Files); turn.FilesWithheld {
					messages = append(messages, withoutFiles(attached, filesTooMany))
				} else {
					messages = append(messages, attached)
				}
			}
			messages = append(messages, ChatMessage{Role: RoleUser, Text: turnTimeLabel(turn.At), Synthetic: true})
			if turn.ResultsWithheld {
				carried, _ = withoutToolResults(carried, 0)
			}
			for _, message := range carried {
				if turn.PicturesWithheld {
					message = withoutPictures(message)
				}
				messages = append(messages, message)
			}
			outside = outside || turn.SawOutsideContent()
		}
	}
	return c.summary, messages, outside
}

// withoutSystemTail 是去掉了最后一条回答末尾系统补的说明的一份消息（原来的不动）。
func withoutSystemTail(messages []ChatMessage) []ChatMessage {
	messages = slices.Clone(messages)
	if last := len(messages) - 1; last >= 0 {
		messages[last].Text, messages[last].SystemTail = messages[last].Text[:len(messages[last].Text)-messages[last].SystemTail], 0
	}
	return messages
}

// turnTimeLabel 是一轮前面的时间标记（本地时间，和每轮告诉模型的「现在是……」同一种写法、同一个时区：年份和星期都带上，
// 历史跨好几天时分得清「上周三说的」）；不知道时间的写明不知道。
func turnTimeLabel(at time.Time) string {
	if at.IsZero() {
		return "〔这一轮的时间不详〕"
	}
	at = at.Local()
	return "〔" + DateText(at) + at.Format("15:04") + "〕"
}

// currentSummary 是滚动摘要（没有时为空）。
func (c *Conversation) currentSummary() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.summary
}

// compactKeepTurns：上下文太长时，提前移出窗口后留下最近几轮。
const compactKeepTurns = 2

// unknownUsageTurns：不按轮数截（MaxHistoryTurn 为 0）而模型服务不报用量时，改按这么多轮截：按 token 压缩对它不起作用，
// 不截的话历史会一直变长。用的是不限轮数之前的默认窗口。
const unknownUsageTurns = 6

// appendTurn 记下一轮（编上号，只留最近 maxTurns 轮）并写盘；这一轮收尾了，「没收尾」的记录随之清掉。
// contextTokens 是这一轮请求模型时带的上下文（最大的那次请求的输入 token，模型报的）：到了 Options.CompactContextTokens，
// 最近 compactKeepTurns 轮之前的提前移出窗口、马上压缩（完整的对话记录里都还在）。contextUnknown：这一轮的用量没报，
// 不按轮数截时改按 unknownUsageTurns 截。
// open 是这一轮的编号（keepOpenTurn 用的那个）；返回它在这个人的对话里的编号（replaceAnswer 按它找）。
func (c *Conversation) appendTurn(open int64, turn ConversationTurn, contextTokens int, contextUnknown bool) int {
	summarizing := c.book.summarizer() != nil // 先取：不在持有 Conversation.mu 时去锁对话簿
	c.mu.Lock()
	c.turnCount = c.nextSeqLocked()
	turn.Seq = c.turnCount
	c.history = append(c.history, turn)
	delete(c.openTurns, open)
	c.compactLocked(contextTokens, contextUnknown, summarizing)
	c.mu.Unlock()
	c.book.save(c)
	c.book.maybeSummarize(c)
	return turn.Seq
}

// compactAfterTurn 在换了一轮的回答以后照样看要不要压缩（换回答也带着整段上下文）。
func (c *Conversation) compactAfterTurn(contextTokens int, contextUnknown bool) {
	summarizing := c.book.summarizer() != nil
	c.mu.Lock()
	before := len(c.history)
	c.compactLocked(contextTokens, contextUnknown, summarizing)
	moved := len(c.history) != before
	c.mu.Unlock()
	if moved {
		c.book.save(c)
	}
	c.book.maybeSummarize(c)
}

// compactLocked 在一轮之后把放不下的较早几轮移出窗口（打字的对话见 typed_context.go）。调用方持有 c.mu。
func (c *Conversation) compactLocked(contextTokens int, contextUnknown, summarizing bool) {
	contextTokens = c.textContextLocked(contextTokens) // 文件不算：发一份大的就会把前面的对话全压掉
	if c.typed() {
		c.makeRoomLocked(contextTokens, contextUnknown, summarizing)
		return
	}
	c.trimLocked(c.book.opts.MaxHistoryTurn, summarizing) // 窗口轮数只由对话簿持有（和重启时接上用的是同一个数）
	if c.book.opts.MaxHistoryTurn == 0 && contextUnknown && len(c.history) > unknownUsageTurns {
		c.book.logger.Info("模型服务没报用量：按 token 压缩不起作用，这一轮改按轮数截", "person", c.person, "keep_turns", unknownUsageTurns)
		c.trimLocked(unknownUsageTurns, summarizing)
	}
	if threshold := c.book.opts.CompactContextTokens; threshold > 0 && contextTokens >= threshold && len(c.history) > compactKeepTurns {
		c.book.logger.Info("上下文太长：提前移出窗口、压缩", "person", c.person, "context_tokens", contextTokens,
			"threshold", threshold, "moved_turns", len(c.history)-compactKeepTurns)
		c.trimLocked(compactKeepTurns, summarizing)
		c.compacted = summarizing
	}
}

// idleCheckEvery 是多久看一次有没有闲着的对话（RunIdleCompaction）：比闲置的门槛短得多就行，看一遍只是遍历内存里的几份对话。
const idleCheckEvery = time.Minute

// RunIdleCompaction 在后台定时把闲了 Options.IdleCompactAfter 以上的对话提前压缩，直到 ctx 结束；门槛是 0 时直接返回。
// 隔了很久再开口时，第一次请求不必带着整段旧对话：提示词缓存这时多半已经过期，整段要按没缓存的价格重新处理、开口也慢。
func (b *ConversationBook) RunIdleCompaction(ctx context.Context) {
	idle := b.opts.IdleCompactAfter
	if idle <= 0 {
		return
	}
	ticker := time.NewTicker(min(idleCheckEvery, idle))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			b.compactIdle(now)
		}
	}
}

// compactIdle 把到 now 为止闲了 Options.IdleCompactAfter 以上的对话提前压缩（压过的不再重复压）。
func (b *ConversationBook) compactIdle(now time.Time) {
	summarizing := b.summarizer() != nil
	b.mu.Lock()
	conversations := make([]*Conversation, 0, len(b.byKey))
	for _, conversation := range b.byKey {
		conversations = append(conversations, conversation)
	}
	b.mu.Unlock()
	for _, conversation := range conversations {
		moved := conversation.compactIfIdle(now, b.opts.IdleCompactAfter, summarizing)
		if moved {
			b.save(conversation)
		}
		if moved || conversation.forgetDue(now) {
			b.maybeSummarize(conversation)
		}
	}
}

// compactIfIdle 在最后一轮之后闲了 idle 以上时，把最近 compactKeepTurns 轮之前的移出窗口（和上下文太长时一样），返回移没移。
// 正在进行的一轮（有没收尾的记录、正在换回答）、不知道时间的旧记录、本来就没几轮的不动；打字的对话不因为闲着压缩。
func (c *Conversation) compactIfIdle(now time.Time, idle time.Duration, summarizing bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.typed() || c.detached || c.revising || len(c.openTurns) > 0 || len(c.history) <= compactKeepTurns {
		return false
	}
	last := c.history[len(c.history)-1].At
	if last.IsZero() || now.Sub(last) < idle {
		return false
	}
	c.book.logger.Info("对话闲了一阵：提前移出窗口、压缩", "person", c.person, "idle", now.Sub(last).Round(time.Minute),
		"moved_turns", len(c.history)-compactKeepTurns)
	c.trimLocked(compactKeepTurns, summarizing)
	c.compacted = summarizing
	return true
}

// lastTurnAt 是最近一次说话的时间（还没压进摘要的也算；没出声、只放进来的不算）；不知道或一轮都没有时是零值。
func (c *Conversation) lastTurnAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for _, turn := range slices.Backward(turns) {
			if !turn.posted() {
				return turn.At
			}
		}
	}
	return time.Time{}
}

// nextSeqLocked 是这条对话下一轮的编号：这个人所有线程共用的一套（对话簿发号）；不写盘的那份（detached）
// 只在自己手里往下数，不占共用的号（它的轮次不会存下来）。
func (c *Conversation) nextSeqLocked() int {
	if c.detached {
		return c.turnCount + 1
	}
	return c.book.nextSeq(c.person, c.turnCount)
}

// numberTurnsLocked 给还没编号的轮次补上号（按先后：掉出窗口的在前），返回补没补。调用方持有锁（或对话还没交出去）。
func (c *Conversation) numberTurnsLocked() bool {
	numbered := false
	for _, turns := range [][]ConversationTurn{c.unsummarized, c.history} {
		for i := range turns {
			if turns[i].Seq == 0 {
				c.turnCount = c.nextSeqLocked()
				turns[i].Seq, numbered = c.turnCount, true
			}
		}
	}
	return numbered
}

// 摘要连着 summaryFailuresTolerated 次没写成（拒答、写得太长、出错）以后，掉出窗口、还没压进摘要的最多攒
// maxUnsummarizedTurns 轮：它们照常带给模型，再攒下去每轮带的历史只会越来越长（费用和开口前的等待跟着涨，最后超出模型的
// 上下文）。超出的丢掉最早的几轮：完整的对话记录里都还在。摘要写得成的时候不丢：一次移出几十轮（闲置、上下文太长时）
// 也都交给它。
const (
	maxUnsummarizedTurns     = 4 * summaryBatch
	summaryFailuresTolerated = 3
)

// trimLocked 只留最近 maxTurns 轮；掉出窗口的在写摘要时攒着等压缩（摘要一直写不成时最多 maxUnsummarizedTurns 轮），否则丢掉。
// 调用方持有 c.mu。
func (c *Conversation) trimLocked(maxTurns int, summarizing bool) {
	if maxTurns > 0 && len(c.history) > maxTurns {
		dropped := c.history[:len(c.history)-maxTurns]
		c.history = c.history[len(c.history)-maxTurns:]
		if summarizing { // 写摘要时才攒（否则和以前一样直接丢掉）
			for _, turn := range dropped {
				if !turn.ToldFromOutside() {
					c.unsummarized = append(c.unsummarized, turn)
				}
			}
		}
	}
	if !summarizing {
		c.unsummarized = nil // 关掉摘要后，以前攒下的不再带
		return
	}
	if excess := len(c.unsummarized) - maxUnsummarizedTurns; excess > 0 && c.summaryFailed >= summaryFailuresTolerated {
		c.book.logger.Warn("摘要一直没写成：攒着的最早几轮不再带给模型（完整的对话记录里都有）", "person", c.person,
			"dropped_turns", excess, "kept_turns", maxUnsummarizedTurns)
		c.unsummarized = slices.Clone(c.unsummarized[excess:])
	}
}

// keepOpenTurn 记下还没收尾的这一轮（已经整理成「服务端重启、没说完」的样子）并写盘：做完了工具时调用，
// 这一轮中途服务端重启的话，下次读到它照实接进历史。open 是这一轮的编号：同一条对话里别的会话正在答的那轮不受影响。
func (c *Conversation) keepOpenTurn(open int64, turn ConversationTurn) {
	c.mu.Lock()
	if c.openTurns == nil {
		c.openTurns = map[int64]ConversationTurn{}
	}
	c.openTurns[open] = turn
	c.mu.Unlock()
	c.book.save(c)
}

// replaceAnswer 把编号为 seq 的那一轮的回答改成 text（被打断时只记听到的部分）、记成被停下的，返回改没改（本来就是 text 时不改；
// 已经压进摘要的找不到，也不改）。按编号找：说完到被打断之间，别的会话可能又往这条对话里加了一轮。
// text 为空 = 一个字都没听到。不写盘：调用方常持有 Session.mu，写盘要等别的保存、可能慢，改完后由调用方放开锁再调 persist。
func (c *Conversation) replaceAnswer(seq int, text string) bool {
	unheard := text == ""
	if unheard {
		text = interruptedBeforeSpeaking
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for i := range turns {
			if turns[i].Seq != seq {
				continue
			}
			messages := turns[i].Messages
			if last := len(messages) - 1; last >= 0 && messages[last].Role == RoleAssistant && messages[last].Text != text {
				messages[last].Citations = messages[last].Citations.movedTo(messages[last].Text, text)
				messages[last].Text, messages[last].StandIn, messages[last].SystemTail = text, unheard, 0
				turns[i].Ending = EndingStopped
				return true
			}
			return false
		}
	}
	return false
}

// withholdToolResults 从现在起不再把历史里（含还没压进摘要的）的工具结果带给模型，返回涉及几轮。
// 只改带给模型的（见 ConversationTurn.ResultsWithheld）：存着的历史和完整的对话记录都不动。
func (c *Conversation) withholdToolResults() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	withheld := 0
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for i := range turns {
			hasResults := slices.ContainsFunc(turns[i].Messages, func(message ChatMessage) bool { return message.Role == RoleTool })
			if hasResults && !turns[i].ResultsWithheld {
				turns[i].ResultsWithheld = true
				withheld++
			}
		}
	}
	return withheld
}

// persist 把这份对话写盘（见 ConversationBook.save）。
func (c *Conversation) persist() { c.book.save(c) }

func (c *Conversation) currentPersona() *Persona {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.persona
}

// setPersona 换性格并写盘。
func (c *Conversation) setPersona(persona *Persona) {
	c.mu.Lock()
	c.persona = persona
	c.mu.Unlock()
	c.book.save(c)
}

// nextToolCallID 生成对话内唯一的工具调用 ID（存盘后重启也不重复）。
func (c *Conversation) nextToolCallID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.toolCallCount++
	return fmt.Sprintf("call_%d", c.toolCallCount)
}

// nextActionID 给待确认的操作编号（这条对话里从 act_1 数起，存盘后重启也不重复：历史里旧的确认卡片不会对上新的操作）。
func (c *Conversation) nextActionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.actionCount++
	return fmt.Sprintf("act_%d", c.actionCount)
}

// propose 存下一条待确认的操作，记住是在第 turn 轮提出的（确认必须在之后的一轮）。
func (c *Conversation) propose(action ConfirmationRecord, turn int64) error {
	if c.forgotten.Load() { // 正在彻底删这个人：不再写
		return errors.New("这个人的数据正在删除")
	}
	if err := c.confirmations.AddConfirmation(action); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proposedTurns == nil {
		c.proposedTurns = map[string]int64{}
	}
	c.proposedTurns[action.ActionID] = turn
	return nil
}

// proposedIn 是这次操作在第几轮提出的；不是这个进程里提出的（服务端重启过）是 0：算以前的轮次。
func (c *Conversation) proposedIn(actionID string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.proposedTurns[actionID]
}

// confirmation 按编号找一次要确认的操作（什么状态的都算）。
func (c *Conversation) confirmation(actionID string) (ConfirmationRecord, bool, error) {
	return c.confirmations.LoadConfirmation(c.person, c.thread, actionID)
}

// take 取走一次去执行：两处同时确认时只有一处取得到，只执行一次。
func (c *Conversation) take(actionID string) (bool, error) {
	return c.confirmations.TakeConfirmation(c.person, c.thread, actionID, time.Now())
}

// Spoken 判断内存里的这条对话说没说过话（上次没存进库的，库里看不出来）、现在有没有谁在用。内存里没有它时为 false。
func (b *ConversationBook) Spoken(person, thread string) bool {
	b.mu.Lock()
	conversation := b.byKey[conversationKey{person: person, thread: thread}]
	used := conversation != nil && conversation.users > 0
	b.mu.Unlock()
	if conversation == nil || used {
		return used
	}
	conversation.mu.Lock()
	defer conversation.mu.Unlock()
	return len(conversation.history)+len(conversation.unsummarized)+len(conversation.openTurns) > 0 || conversation.summary != ""
}

// ForgetThread 把一条对话从内存里拿掉，之后不会再写盘（到期彻底删的，先忘掉再删存储里的）。
func (b *ConversationBook) ForgetThread(person, thread string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := conversationKey{person: person, thread: thread}
	if conversation := b.byKey[key]; conversation != nil {
		conversation.forgotten.Store(true)
		delete(b.byKey, key)
	}
}

// Forget 把这个人的对话（各条线程）、轮次编号从内存里拿掉，之后不会再写盘（彻底删账号时，先忘掉再删存储里的）。
// 正在进行的一轮照样结束，但它的对话已经不在簿子里：下一次用到时重新从存储读（那时已经删了）。
func (b *ConversationBook) Forget(person string) {
	b.mu.Lock()
	for key, conversation := range b.byKey {
		if key.person == person {
			conversation.forgotten.Store(true) // 已经拿到它的调用方再写也不写盘
			delete(b.byKey, key)
		}
	}
	b.mu.Unlock()
	if memory, ok := b.confirmations.(*memoryConfirmations); ok { // 存盘的那份由对话库删
		memory.forget(person)
	}
	b.seqMu.Lock()
	delete(b.seqs, person)
	b.seqMu.Unlock()
}
