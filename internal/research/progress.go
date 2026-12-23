package research

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 在查的调查走到哪一步、主人查到一半补的条件。走到哪一步按真的在做的事记（发请求、搜索、读网页、写结论、核对之前各记一次），
// 不靠模型说；只在内存里。条件存进任务账本（它是问题的一部分）。

// Step 是在查的调查正在做什么。以后加了种类（例如查得更细的那种），旧的客户端照样显示写好的那句话。
type Step string

const (
	StepQueued     Step = "queued"     // 在排队
	StepPlanning   Step = "planning"   // 还没查过：在想怎么查
	StepSearching  Step = "searching"  // 在搜
	StepReading    Step = "reading"    // 在读网页
	StepThinking   Step = "thinking"   // 看查到的资料，想下一步（或者交结论）
	StepWriting    Step = "writing"    // 到了上限，用已有的资料写结论
	StepChecking   Step = "checking"   // 核对结论
	StepRechecking Step = "rechecking" // 核对出了疑点，在复查
)

// Steps 是全部（顺序和契约一样）。
var Steps = []Step{StepQueued, StepPlanning, StepSearching, StepReading, StepThinking, StepWriting, StepChecking, StepRechecking}

// Progress 是查到哪一步。
type Progress struct {
	Step     Step
	Searches int       // 搜了几次（含正在搜的这一次）
	Pages    int       // 读过几页（不含正在读的）
	Reading  int       // StepReading：正在读几页
	At       time.Time // 走到这一步的时间
}

// Line 是给人看的一句（固定的话 research.step.*）：App 的卡片、对话里问「查得怎样了」都用它。
func (p Progress) Line(phrases brain.Phrases, language string) string {
	key := "research.step." + string(p.Step)
	switch {
	case p.Step == StepReading && p.Reading > 1:
		key += "_pages"
	case p.Step == StepThinking && p.Pages > 0:
		key += "_pages"
	}
	return phrases.Say(language, key, map[string]string{"searches": strconv.Itoa(p.Searches), "pages": strconv.Itoa(p.Pages),
		"from": strconv.Itoa(p.Pages + 1), "to": strconv.Itoa(p.Pages + p.Reading)})
}

// 补条件的上限。定值：再多就是另一个问题了。
const (
	MaxConditions     = 5
	MaxConditionRunes = 500
)

// ConditionBlock 是现在不能补条件的原因。
type ConditionBlock string

const (
	ConditionFinished   ConditionBlock = "finished"   // 已经结束了
	ConditionConcluding ConditionBlock = "concluding" // 已经在写结论、在核对了：来不及
	ConditionFull       ConditionBlock = "full"       // 补得太多
)

// ConditionBlocks 是全部（接口那层每一个都要有说明）。
var ConditionBlocks = []ConditionBlock{ConditionFinished, ConditionConcluding, ConditionFull}

// ConditionError 是这个条件没收下：调查还照原来的查，主人要知道。
type ConditionError struct {
	Block ConditionBlock
	ID    int64
}

func (e *ConditionError) Error() string {
	const next = "这个条件没有加上，照实告诉主人；可以等结论出来接着问，或者带着这个条件重新派一个"
	switch e.Block {
	case ConditionConcluding:
		return fmt.Sprintf("调查 #%d 已经在写结论、核对了，来不及改：%s", e.ID, next)
	case ConditionFull:
		return fmt.Sprintf("调查 #%d 已经补了 %d 个条件，不能再加：%s", e.ID, MaxConditions, next)
	}
	return fmt.Sprintf("调查 #%d 已经结束了：%s", e.ID, next)
}

// FinishedError 是要取消的调查已经结束了。
type FinishedError struct {
	ID     int64
	Status Status
}

func (e *FinishedError) Error() string {
	return fmt.Sprintf("调查 #%d 已经%s，不用取消", e.ID, e.Status.Label())
}

// liveTask 是排队中、在查的一个任务在内存里的那部分。
type liveTask struct {
	mu       sync.Mutex
	progress Progress
	pending  []string // 收下了、还没交给模型的条件（已经存进账本）
	closed   bool     // 开始写结论、定下草稿了：不再收
	depth    Depth    // 查得多细：主人中途能改，查的那一边每一步之前看一眼
}

func newLiveTask(depth Depth) *liveTask {
	return &liveTask{progress: Progress{Step: StepQueued, At: time.Now()}, depth: depthOf(depth)}
}

// wantedDepth 是现在该查多细。
func (l *liveTask) wantedDepth() Depth {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.depth
}

// at 记下走到哪一步。
func (l *liveTask) at(progress Progress) {
	l.mu.Lock()
	defer l.mu.Unlock()
	progress.At = time.Now()
	l.progress = progress
}

// take 取走还没交给模型的条件。
func (l *liveTask) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	pending := l.pending
	l.pending = nil
	return pending
}

// close 从现在起不再收条件、不再改查法，交回还没交给模型的条件。
func (l *liveTask) close() (pending []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	pending, l.pending, l.closed = l.pending, nil, true
	return pending
}

// conclude 是查资料的模型交了结论、准备定下来时：没有新补的条件、查法也还是 depth 就关上（同 close），返回 true；有就不关，要照新的再查一步。
func (l *liveTask) conclude(depth Depth) (pending []string, closed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	pending, l.pending = l.pending, nil
	l.closed = len(pending) == 0 && l.depth == depth
	return pending, l.closed
}

// questionWith 是带上补的条件的问题。
func questionWith(question string, conditions []string) string {
	if len(conditions) == 0 {
		return question
	}
	return question + "\n主人后来补的条件（和上面有出入时照补的）：\n- " + strings.Join(conditions, "\n- ")
}

// conditionsMessage 是查到一半把新补的条件交给模型的话。
func conditionsMessage(conditions []string) string {
	return "主人刚补了条件，从这一步起照它查，结论也要照它：\n- " + strings.Join(conditions, "\n- ")
}
