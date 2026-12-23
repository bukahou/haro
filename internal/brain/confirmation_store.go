package brain

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
)

// 等主人确认的操作存在哪：存盘的在对话库（internal/conversationstore），服务端重启以后还在；没配对话库、不存盘的对话
// （访客、读对话出错的那份）用只在内存里的这一份。两份跑同一组契约测试。

// ConfirmationState 是一次要确认的操作现在怎样。
type ConfirmationState string

const (
	ConfirmationOpen      ConfirmationState = "open"      // 等主人确认（过了 ExpiresAt 就算过期，见 ConfirmationRecord.StateAt）
	ConfirmationConfirmed ConfirmationState = "confirmed" // 主人确认了、执行了（FinishedAt 是零值 = 正在执行）
	ConfirmationCancelled ConfirmationState = "cancelled" // 主人说不要，或者作废了
	ConfirmationExpired   ConfirmationState = "expired"   // 没等到确认
	ConfirmationFailed    ConfirmationState = "failed"    // 主人确认了，没做成
)

// ConfirmationReason 是为什么成了现在这样（稳定的代号，给人看的话按语言另写）；空 = 没有特别的原因。
type ConfirmationReason string

const (
	ReasonExecutionFailed ConfirmationReason = "execution_failed" // 执行出错
	ReasonOutcomeUnknown  ConfirmationReason = "outcome_unknown"  // 开始做了、没等到结果：可能做成了（状态是 confirmed）
	ReasonContentChanged  ConfirmationReason = "content_changed"  // 要动的东西在主人确认之前变了：没有做，另外重新问
	ReasonUnavailable     ConfirmationReason = "unavailable"      // 那个工具现在用不了、参数的定义变了
	ReasonNotAsked        ConfirmationReason = "not_asked"        // 问话没说完就被打断、服务端重启了：主人没听到，作废
	ReasonThreadDeleted   ConfirmationReason = "thread_deleted"   // 那条对话删掉了
)

// ConfirmationRecord 是一次要主人确认的操作。
type ConfirmationRecord struct {
	Person, Thread, ActionID string // 编号只在一条对话里不重复
	Source                   string // 在哪提出的（ViaTerminal、ViaApp）
	TerminalID               string // 哪台终端；没配对的、App 里提出的为空
	Tool                     string
	Arguments                json.RawMessage // 当初的参数：执行用的就是它；清掉以后是 nil
	Items                    []ActionItem    // 要动的几条（给主人看的、念的就是它）；清掉以后是 nil
	AppOnly                  bool            // 只能在 App 里点，家里说的不算
	Asked                    bool            // 问过主人了（家里的：问话说完了）
	ProposedAt, ExpiresAt    time.Time
	State                    ConfirmationState
	Reason                   ConfirmationReason
	DecidedAt                time.Time // 确认、取消、作废的时间；零值 = 还没有
	FinishedAt               time.Time // 执行完的时间；零值 = 没有执行、还没执行完
}

// StateAt 是到 now 为止的状态：过了时效、没人确认的是过期。
func (r ConfirmationRecord) StateAt(now time.Time) ConfirmationState {
	if r.State == ConfirmationOpen && !now.Before(r.ExpiresAt) {
		return ConfirmationExpired
	}
	return r.State
}

// CanRetryAt 判断过期的这一次能不能重新提出来（内容清掉以后不能）。
func (r ConfirmationRecord) CanRetryAt(now time.Time) bool {
	return r.StateAt(now) == ConfirmationExpired && r.Arguments != nil
}

// ErrConfirmationExists 表示这条对话里已经有这个编号了。
var ErrConfirmationExists = errors.New("这个编号的操作已经有了")

// ConfirmationStore 存等主人确认的操作（实现：对话库、只在内存里的）。编号按（人、对话、编号）找。
type ConfirmationStore interface {
	// AddConfirmation 存下新的一次（状态是等确认）；编号有了时 ErrConfirmationExists。
	AddConfirmation(record ConfirmationRecord) error
	// LoadConfirmation 读一次；没有时 ok=false。
	LoadConfirmation(person, thread, actionID string) (record ConfirmationRecord, ok bool, err error)
	// OpenConfirmations 是这条对话里到 now 还在等确认的，先提出的在前。
	OpenConfirmations(person, thread string, now time.Time) ([]ConfirmationRecord, error)
	// AllOpenConfirmations 是这个人每条对话里到 now 还在等确认的，先提出的在前。
	AllOpenConfirmations(person string, now time.Time) ([]ConfirmationRecord, error)
	// TakeConfirmation 取走一次去执行：还在等确认、没过期的才取得到，取到后状态是 confirmed。同时取的只有一处取得到。
	TakeConfirmation(person, thread, actionID string, now time.Time) (bool, error)
	// FinishConfirmation 记下取走的那次执行得怎样（confirmed、failed）。
	FinishConfirmation(person, thread, actionID string, state ConfirmationState, reason ConfirmationReason, now time.Time) error
	// CancelConfirmations 作废还在等确认的几次，返回作废了几次。
	CancelConfirmations(person, thread string, actionIDs []string, reason ConfirmationReason, now time.Time) (int, error)
	// MarkConfirmationsAsked 记下这几次问过主人了。
	MarkConfirmationsAsked(person, thread string, actionIDs []string) error
	// ReopenConfirmation 让过期了、内容还在的一次重新等确认（要动的几条换成 items，算在 App 里提出的）；已经不是过期的返回 false。
	ReopenConfirmation(person, thread, actionID string, items []ActionItem, now, expiresAt time.Time) (bool, error)
}

// confirmationKey 是一次操作：谁的、哪条对话、编号。
type confirmationKey struct{ person, thread, action string }

func (r ConfirmationRecord) key() confirmationKey {
	return confirmationKey{person: r.Person, thread: r.Thread, action: r.ActionID}
}

// memoryConfirmations 是只在内存里的一份。
type memoryConfirmations struct {
	mu      sync.Mutex
	records []ConfirmationRecord // 按提出的先后
}

// NewMemoryConfirmations 建一份只在内存里的（没配对话库时用）。
func NewMemoryConfirmations() ConfirmationStore { return &memoryConfirmations{} }

// maxRememberedConfirmations 是内存里最多留几次（多了丢掉最早的）。定值：远多于 10 分钟里会等着的
const maxRememberedConfirmations = 200

func (m *memoryConfirmations) AddConfirmation(record ConfirmationRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.findLocked(record.key()) != nil {
		return ErrConfirmationExists
	}
	record.State = ConfirmationOpen
	m.records = append(m.records, record)
	if excess := len(m.records) - maxRememberedConfirmations; excess > 0 {
		m.records = slices.Clone(m.records[excess:])
	}
	return nil
}

// findLocked 找一次；没有时为 nil。调用方持有锁。
func (m *memoryConfirmations) findLocked(key confirmationKey) *ConfirmationRecord {
	index := slices.IndexFunc(m.records, func(record ConfirmationRecord) bool { return record.key() == key })
	if index < 0 {
		return nil
	}
	return &m.records[index]
}

func (m *memoryConfirmations) LoadConfirmation(person, thread, actionID string) (ConfirmationRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if found := m.findLocked(confirmationKey{person, thread, actionID}); found != nil {
		return *found, true, nil
	}
	return ConfirmationRecord{}, false, nil
}

func (m *memoryConfirmations) OpenConfirmations(person, thread string, now time.Time) ([]ConfirmationRecord, error) {
	open, err := m.AllOpenConfirmations(person, now)
	return slices.DeleteFunc(open, func(record ConfirmationRecord) bool { return record.Thread != thread }), err
}

func (m *memoryConfirmations) AllOpenConfirmations(person string, now time.Time) ([]ConfirmationRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var open []ConfirmationRecord
	for _, record := range m.records {
		if record.Person == person && record.StateAt(now) == ConfirmationOpen {
			open = append(open, record)
		}
	}
	return open, nil
}

func (m *memoryConfirmations) TakeConfirmation(person, thread, actionID string, now time.Time) (bool, error) {
	return m.change(person, thread, actionID, func(record *ConfirmationRecord) bool {
		if record.StateAt(now) != ConfirmationOpen {
			return false
		}
		record.State, record.DecidedAt = ConfirmationConfirmed, now
		return true
	}), nil
}

func (m *memoryConfirmations) FinishConfirmation(person, thread, actionID string, state ConfirmationState, reason ConfirmationReason, now time.Time) error {
	m.change(person, thread, actionID, func(record *ConfirmationRecord) bool {
		record.State, record.Reason, record.FinishedAt = state, reason, now
		return true
	})
	return nil
}

func (m *memoryConfirmations) CancelConfirmations(person, thread string, actionIDs []string, reason ConfirmationReason, now time.Time) (int, error) {
	cancelled := 0
	for _, id := range actionIDs {
		if m.change(person, thread, id, func(record *ConfirmationRecord) bool {
			if record.StateAt(now) != ConfirmationOpen {
				return false
			}
			record.State, record.Reason, record.DecidedAt = ConfirmationCancelled, reason, now
			return true
		}) {
			cancelled++
		}
	}
	return cancelled, nil
}

func (m *memoryConfirmations) MarkConfirmationsAsked(person, thread string, actionIDs []string) error {
	for _, id := range actionIDs {
		m.change(person, thread, id, func(record *ConfirmationRecord) bool { record.Asked = true; return true })
	}
	return nil
}

func (m *memoryConfirmations) ReopenConfirmation(person, thread, actionID string, items []ActionItem, now, expiresAt time.Time) (bool, error) {
	return m.change(person, thread, actionID, func(record *ConfirmationRecord) bool {
		if !record.CanRetryAt(now) {
			return false
		}
		record.State, record.Items, record.ProposedAt, record.ExpiresAt = ConfirmationOpen, items, now, expiresAt
		record.DecidedAt, record.Source, record.TerminalID = time.Time{}, ViaApp, ""
		return true
	}), nil
}

// change 改一次；没有这一次、apply 说不改时返回 false。
func (m *memoryConfirmations) change(person, thread, actionID string, apply func(*ConfirmationRecord) bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := m.findLocked(confirmationKey{person, thread, actionID})
	return found != nil && apply(found)
}

// forget 丢掉这个人的全部（彻底删账号时）。
func (m *memoryConfirmations) forget(person string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = slices.DeleteFunc(m.records, func(record ConfirmationRecord) bool { return record.Person == person })
}
