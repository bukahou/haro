package research

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// 调查执行器的队列与生命周期：派任务、排队、一个一个查、取消、查完通知。查的过程见 investigate.go（查资料的工具 lookup.go，
// 审查与复查 review.go），任务板见 board.go。

// Limits 是每个调查任务的硬上限（R2）：由程序强制，不靠模型自己停。先到先停。配置可以改（HARO_RESEARCH_*）。
// 轮数也是上限之一，是调查的代理的步数（Agents.Investigator.MaxSteps：默认在代理定义 research.md 里）。
type Limits struct {
	Timeout     time.Duration // 搜索阶段最多多久（默认 3 分钟）
	MaxSearches int           // 最多搜几次（默认 5；没搜成的也算一次）
	// MaxTokens 是累计 token 上限（默认 30 万）：开着思考（xhigh）时每一轮都带着前面的思考和读到的网页，
	// 对比试验里一个任务平均 8–9 万、最多 22 万；不开思考时最多 7 万
	MaxTokens int
	// MaxCallTokens 是一次请求带的上下文上限（默认 8 万）：上一次请求的输入到了这么多，就不再查（复查也停下），用已有资料写结论。
	// 累计上限管不住单次：一轮比一轮长，最后几轮的单次可能很大；输入超过 10 万时 Claude Haiku 的单价翻五倍，留出写结论的余量
	MaxCallTokens int
	// WriteUpTimeout 是到上限后写结论最多多久（不算在搜索阶段里）：一次不带搜索工具的请求。默认 90 秒按开着思考定
	// （不开思考时一般几秒就完）
	WriteUpTimeout time.Duration
	// RecheckTimeout 是审查提出疑点后复查最多多久：默认 2 分钟按开着思考定（复查最多四轮，开着思考一轮十几秒；
	// 不开思考时一分钟够用）
	RecheckTimeout time.Duration

	// 下面几项只有仔细的才设（零值 = 普通的做法），不开放成配置
	// slimAtTokens：一次请求的输入到了这么多，前面查到的只留标题和开头（全文存着，写结论时看得到），接着查；0 = 不收
	slimAtTokens int
	// recheckSearches、recheckRounds 是复查时最多再搜几次、请求几轮；0 = 平常的（recheckSearches、recheckRounds 常数）
	recheckSearches, recheckRounds int
	// reviewRunes 是给审查的摘录一共最多多少字；0 = 平常的（maxReviewSourceRunes）
	reviewRunes int
}

// DefaultLimits 是默认值（R2 裁定；服务端没设 HARO_RESEARCH_* 时用它，默认值只写在这里）。按配置的默认（两个代理开着思考）定。
var DefaultLimits = Limits{Timeout: 3 * time.Minute, MaxSearches: 5, MaxTokens: 300_000, MaxCallTokens: 80_000,
	WriteUpTimeout: 90 * time.Second, RecheckTimeout: 2 * time.Minute}

// check 检查上限：都要大于 0（配置里没设的，装配处已经换成默认值）。
func (l Limits) check() error {
	if l.Timeout <= 0 || l.MaxSearches <= 0 || l.MaxTokens <= 0 || l.MaxCallTokens <= 0 || l.WriteUpTimeout <= 0 || l.RecheckTimeout <= 0 {
		return fmt.Errorf("调查的上限都要大于 0：时限 %v、搜索 %d 次、累计 %d token、单次 %d token、写结论 %v、复查 %v",
			l.Timeout, l.MaxSearches, l.MaxTokens, l.MaxCallTokens, l.WriteUpTimeout, l.RecheckTimeout)
	}
	return nil
}

const (
	// MaxRunning 是全家同时最多查几件（来历：App 第 11 批，最多 3 件）；都在查，不排队，再派的要等有一件查完。花费的上限（每天、每月）不变，每一步之前都查。
	MaxRunning = 3
	maxPending = MaxRunning
	// queueCapacity 是排队的队列能放几个。排队时被取消的任务还占着队列里的位置（Run 取到时才跳过），所以要比 maxPending
	// 大得多；满了（一个任务查着的时候连着派了又取消几十次）时先不派，不建任务（见 Start）。
	queueCapacity = 64
)

// Runner 执行调查任务：全家同时最多 MaxRunning 个。
type Runner struct {
	store    TaskStore
	agents   Agents // 调查、审查的代理（模型已按 research 用途记账）
	searcher Searcher
	meter    Meter // 按 research 用途查额度、记账
	budget   Budget
	limits   Limits
	logger   *slog.Logger
	now      func() time.Time // 告诉模型的现在的日期按它（测试可以换）

	// 交给调查的模型的工具（按它的允许名单筛好）：调查时的、到上限写结论时的（只有交结论）
	investigationSpecs, submitSpecs []brain.ToolSpec

	queue chan int64
	ready chan struct{} // Run 做完启动清理（把上次没查完的标成被中断）后关闭；Start 等它，免得新任务被误标

	// creating 让「数在查的任务」和「建新任务」连在一起做：并发派调查时不会都看到还没满、一起建出来超过 maxPending；
	// 往队列里放也只在它锁着时做（见 Start）
	creating sync.Mutex

	mu       sync.Mutex
	cancels  map[int64]context.CancelFunc // 在查的任务 → 取消它
	live     map[int64]*liveTask          // 排队中、在查的任务：走到哪一步、补的条件
	sharing  sync.Mutex                   // 写能发给别人的一份时锁着（见 Share）
	finished func(Task)                   // 任务结束（查完 / 没查完 / 失败）时调用；主人取消的不调用
	handed   map[int64]bool               // 已经交给 finished 的：一个进程里只交一次
	reported func(person string, ids []int64)

	phrases brain.Phrases // 查到哪一步的那句话（UsePhrases 可以换）

	careful *Careful                                   // 仔细的那种；nil = 没有
	cost    func(Depth) (amount money.Amount, ok bool) // 一次大约多少钱；nil = 不知道

	cuts brain.BriefingCuts[int64] // 任务板附上「查完了」的那一轮被主人打断了几次：被打断后最多再附上一次
}

// OnFinished 设置任务结束时的回调（去告诉主人）；随时可以设置。告诉成了要调用 Told：没调用的，下次启动时再交一遍（上次结束了、
// 没来得及告诉就重启的，设置好就马上补交）。
func (r *Runner) OnFinished(callback func(Task)) {
	r.mu.Lock()
	r.finished = callback
	r.mu.Unlock()
	r.handUntold(context.Background())
}

// OnReported 设置在对话里说过了（已汇报）以后的回调；组装时设置。
func (r *Runner) OnReported(callback func(person string, ids []int64)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reported = callback
}

// Told 记下结束的这个去告诉过主人了；aloud = 说出来了：他知道查完了，之后不再附在任务板上（结论随时能问）。
func (r *Runner) Told(id int64, aloud bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.store.MarkTold(ctx, id, aloud); err != nil {
		r.logger.Warn("记下调查告诉过主人了失败：下次启动会再告诉一遍", "id", id, "err", err)
	}
}

// handUntold 把结束了、还没去告诉的交给 OnFinished 的回调。
func (r *Runner) handUntold(ctx context.Context) {
	untold, err := r.store.Untold(ctx)
	if err != nil {
		r.logger.Warn("读不出结束了还没告诉主人的调查", "err", err)
		return
	}
	for _, task := range untold {
		r.hand(task)
	}
}

func (r *Runner) hand(task Task) {
	r.mu.Lock()
	callback := r.finished
	if callback == nil || r.handed[task.ID] {
		r.mu.Unlock()
		return
	}
	r.handed[task.ID] = true
	r.mu.Unlock()
	callback(task)
}

// UsePhrases 换掉「查到哪一步」用的固定的话（组装时、开始接待之前调用一次）。
func (r *Runner) UsePhrases(phrases brain.Phrases) { r.phrases = phrases }

// NewRunner 创建调查执行器；要再调用 Run 才开始干活。代理（见 Agents.check）、上限不对时报错。
func NewRunner(store TaskStore, agents Agents, searcher Searcher, meter Meter, budget Budget, limits Limits,
	logger *slog.Logger) (*Runner, error) {
	if err := errors.Join(agents.check(), limits.check()); err != nil {
		return nil, err
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		return nil, err
	}
	r := &Runner{store: store, agents: agents, searcher: searcher, meter: meter, budget: budget, limits: limits,
		logger: logger.With("component", "research"), now: time.Now,
		investigationSpecs: offered(agents.Investigator, searchWebSpec, readPagesSpec, submitConclusionSpec),
		submitSpecs:        offered(agents.Investigator, submitConclusionSpec),
		queue:              make(chan int64, queueCapacity), ready: make(chan struct{}), cancels: map[int64]context.CancelFunc{},
		live: map[int64]*liveTask{}, handed: map[int64]bool{}, phrases: phrases}
	return r, nil
}

// LongestWait 是派出后最长要等多久：搜索阶段的时限加上到上限后写结论的时间；有审查时再加审查一次和复查的时限
// （到时限就用已经查到的资料收尾）；仔细的复查完还要改一次结论。
func (r *Runner) LongestWait(depth Depth) time.Duration {
	if depth == DepthCareful && r.careful != nil {
		limits := r.careful.Limits
		return limits.Timeout + 2*limits.WriteUpTimeout + limits.RecheckTimeout + r.careful.Reviewer.Timeout
	}
	longest := r.limits.Timeout + r.limits.WriteUpTimeout
	if r.agents.Reviewer != nil {
		longest += r.agents.Reviewer.Timeout + r.limits.RecheckTimeout
	}
	return longest
}

// Run 处理队列，直到 ctx 取消。启动时把上次没查完的接上：有资料的用它写结论，还没查到什么的从头查；重启过太多次、派出太久的
// 标成被中断（下次对话时告诉主人）。
func (r *Runner) Run(ctx context.Context) {
	resumed, interrupted, err := r.store.ResumeActive(ctx)
	if err != nil {
		r.logger.Warn("上次没查完的调查没接上", "err", err)
	}
	for _, task := range resumed {
		r.mu.Lock()
		r.live[task.ID] = newLiveTask(task.Depth)
		r.mu.Unlock()
		select {
		case r.queue <- task.ID:
		default: // 同时最多三个，放得下；放不下的下次启动再接
			r.logger.Warn("上次没查完的调查放不进队列", "id", task.ID)
		}
	}
	if len(resumed)+interrupted > 0 {
		r.logger.Info("上次服务端停止时没查完的调查", "resumed", len(resumed), "interrupted", interrupted)
	}
	close(r.ready)
	r.handUntold(ctx) // 上次结束了、没来得及告诉的；这次不接着查的
	var working sync.WaitGroup
	for range MaxRunning {
		working.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case id := <-r.queue:
					r.runTask(ctx, id)
				}
			}
		})
	}
	working.Wait()
}

// Start 派一个调查任务（主对话的 start_research 调用）；立刻返回，任务在后台排队执行。仔细的不给用时不派（*DepthError）。
func (r *Runner) Start(ctx context.Context, request NewTask) (Task, int, error) {
	select {
	case <-r.ready:
	case <-ctx.Done():
		return Task{}, 0, ctx.Err()
	}
	if err := r.budget.AllowResearch(ctx); err != nil {
		return Task{}, 0, err
	}
	if request.Depth == DepthCareful {
		if err := r.AllowCareful(ctx, request.Person); err != nil {
			return Task{}, 0, err
		}
	}
	r.creating.Lock()
	defer r.creating.Unlock()
	active, err := r.store.Active(ctx)
	if err != nil {
		return Task{}, 0, err
	}
	if len(active) >= maxPending {
		return Task{}, 0, fmt.Errorf("%w：现在已经有 %d 个在查，等有一个查完再派", ErrBusy, len(active))
	}
	if request.PreviousID != 0 {
		if err := r.followPrevious(ctx, &request, active); err != nil {
			return Task{}, 0, err
		}
	}
	if len(r.queue) == cap(r.queue) { // 先看有没有位置再建任务：放不进队列的任务不建（建了再记失败，主人会听到两次）
		r.logger.Warn("调查队列满了（排队时取消的还占着位置）：这次不派", "capacity", cap(r.queue))
		return Task{}, 0, errQueueFull
	}
	request.Private, request.Language, request.FromOutside = request.Private || brain.PrivateLogFrom(ctx), brain.LanguageFrom(ctx), request.FromOutside || brain.SeesOutsideContent(ctx)
	task, err := r.store.Create(ctx, request)
	if err != nil {
		return Task{}, 0, err
	}
	r.mu.Lock()
	r.live[task.ID] = newLiveTask(task.Depth)
	r.mu.Unlock()
	r.queue <- task.ID // 接待以后只有这里往队列里放（creating 锁着），上面看过有位置：不会等
	r.logger.Info("派出调查", "id", task.ID, "person", task.Person, "question", brain.LogText(logContext(ctx, task), task.Question), "tell_aloud", task.TellAloud, "depth", task.Depth, "ahead", len(active))
	return task, max(len(active)-MaxRunning+1, 0), nil
}

// errQueueFull 是排队的队列满了、这次没派（没建任务）。
var errQueueFull = errors.New("调查队列满了（刚才取消的调查还没清掉），过一会儿再派")

// taskOf 是某人的一个调查（别人的当成没有）；id 为 0 时是他最近一个没结束的。
func (r *Runner) taskOf(ctx context.Context, person string, id int64) (Task, error) {
	if id == 0 {
		recent, err := r.store.Recent(ctx, person, 10)
		if err != nil {
			return Task{}, err
		}
		for _, task := range recent {
			if !task.Status.Finished() {
				id = task.ID
				break
			}
		}
		if id == 0 {
			return Task{}, errors.New("现在没有在查的调查")
		}
	}
	task, err := r.store.Get(ctx, id)
	if err != nil {
		return Task{}, err
	}
	if task.Person != person {
		return Task{}, ErrTaskNotFound
	}
	return task, nil
}

// AddCondition 给某人的一个在排队、在查的调查补一个条件（id 为 0 = 他最近一个没结束的）：存进任务账本，查的模型从下一步起照它查，
// 结论也照它。已经开始写结论、核对的不收，返回 *ConditionError：主人要知道没加上。
func (r *Runner) AddCondition(ctx context.Context, person string, id int64, condition string) (Task, error) {
	condition = strings.TrimSpace(condition)
	if length := utf8.RuneCountInString(condition); length == 0 || length > MaxConditionRunes {
		return Task{}, brain.InvalidArguments(fmt.Errorf("condition 不能为空、最多 %d 个字", MaxConditionRunes))
	}
	task, err := r.taskOf(ctx, person, id)
	if err != nil {
		return Task{}, err
	}
	id = task.ID
	live := r.liveOf(id)
	if live == nil {
		return Task{}, &ConditionError{Block: ConditionFinished, ID: id}
	}
	live.mu.Lock() // 看能不能收、存进账本、交给在查的那一步，连在一起做：收下了的一定用得上
	defer live.mu.Unlock()
	if live.closed {
		return Task{}, &ConditionError{Block: ConditionConcluding, ID: id}
	}
	if task, err = r.store.Get(ctx, id); err != nil {
		return Task{}, err
	}
	if len(task.Conditions) >= MaxConditions {
		return Task{}, &ConditionError{Block: ConditionFull, ID: id}
	}
	added, err := r.store.AddCondition(ctx, id, condition)
	if err != nil {
		return Task{}, err
	}
	if !added {
		return Task{}, &ConditionError{Block: ConditionFinished, ID: id}
	}
	live.pending = append(live.pending, condition)
	r.logger.Info("调查补了条件", "id", id, "chars", utf8.RuneCountInString(condition), "step", live.progress.Step)
	task.Conditions = append(task.Conditions, condition)
	task.Progress = new(live.progress)
	return task, nil
}

func (r *Runner) liveOf(id int64) *liveTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live[id]
}

// withProgress 给在排队、在查的任务填上查到哪一步、还能不能补条件。
func (r *Runner) withProgress(language string, tasks ...Task) []Task {
	for i := range tasks {
		task := &tasks[i]
		if task.Status.Finished() {
			task.ConditionBlock = ConditionFinished
			continue
		}
		live := r.liveOf(task.ID)
		if live == nil { // 刚好结束，或者上次没查完、还没标成被中断
			task.ConditionBlock = ConditionFinished
			continue
		}
		live.mu.Lock()
		task.Progress = new(live.progress)
		switch {
		case live.closed:
			task.ConditionBlock = ConditionConcluding
		case len(task.Conditions) >= MaxConditions:
			task.ConditionBlock = ConditionFull
		}
		live.mu.Unlock()
		task.ProgressText = task.Progress.Line(r.phrases, language)
	}
	return tasks
}

// Cancel 取消某人的一个调查；id 为 0 时取消他最近一个没结束的。已经结束的返回 *FinishedError。
func (r *Runner) Cancel(ctx context.Context, person string, id int64) (Task, error) {
	task, err := r.taskOf(ctx, person, id)
	if err != nil {
		return Task{}, err
	}
	id = task.ID
	if task.Status.Finished() {
		return task, &FinishedError{ID: id, Status: task.Status}
	}
	cancelled, err := r.store.Finish(ctx, id, StatusCancelled, "", nil, "主人说不查了")
	if err != nil { // 没记上就不停：停了又没记上的话，它会一直算「在查」、占着名额
		return Task{}, err
	}
	r.mu.Lock()
	cancel := r.cancels[id]
	r.mu.Unlock()
	if cancel != nil {
		cancel() // 在查：让它停下
	}
	if !cancelled { // 刚好在这之前查完了：以查完的为准
		task, err := r.store.Get(ctx, id)
		if err != nil {
			return Task{}, err
		}
		return task, &FinishedError{ID: id, Status: task.Status}
	}
	_ = r.store.MarkReported(ctx, id)
	r.logger.Info("取消调查", "id", id)
	return r.store.Get(ctx, id)
}

// CancelAll 停掉这个人排队中、在查的全部调查（注销账号时）。
func (r *Runner) CancelAll(ctx context.Context, person string) error {
	active, err := r.store.Active(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, task := range active {
		var finished *FinishedError
		if task.Person != person {
			continue
		} else if _, err := r.Cancel(ctx, person, task.ID); err != nil && !errors.As(err, &finished) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

func (r *Runner) runTask(ctx context.Context, id int64) {
	defer func() {
		r.mu.Lock()
		delete(r.live, id)
		r.mu.Unlock()
	}()
	live := r.liveOf(id)
	if live == nil { // 不是 Start 派的（现在没有）：照样查，只是没人补得了条件
		live = newLiveTask(DepthNormal)
	}
	live.mu.Lock() // 排队时补的条件都在账本里了：和读任务连在一起，不会再交一遍
	task, err := r.store.Get(ctx, id)
	live.pending = nil
	live.mu.Unlock()
	switch {
	case errors.Is(err, ErrTaskNotFound):
		r.logger.Warn("排队的调查在任务账本里找不到了：跳过", "id", id)
		return
	case err != nil:
		if ctx.Err() != nil { // 服务端在关：下次启动时接着查
			return
		}
		// 读不出来就查不了：记成失败（任务板上告诉主人），不让它一直「排队中」、占着名额
		r.logger.Error("读不出排队的调查：记成失败", "id", id, "err", err)
		r.finishFailed(ctx, id, "读不出这个调查任务："+err.Error())
		return
	case task.Status != StatusQueued: // 排队时被取消了（Cancel 已经记过）
		r.logger.Info("排队时已经结束的调查：跳过", "id", id, "status", task.Status)
		return
	}
	taskCtx, cancel := context.WithCancel(logContext(brain.WithBillingPerson(ctx, task.Person), task)) // 花费算派出调查的人
	defer cancel()
	r.mu.Lock()
	r.cancels[id] = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.cancels, id)
		r.mu.Unlock()
	}()
	running, err := r.store.MarkRunning(ctx, id)
	switch {
	case err != nil: // 状态没改成在查（任务板会说还在排队），照样开查：Finish 对排队中的也认
		r.logger.Warn("标记在查失败：照样开查", "id", id, "err", err)
	case !running: // 读到任务之后、登记取消之前被取消了（Cancel 已经记过）：不开查，不白花调查的额度
		r.logger.Info("开查之前被取消了", "id", id)
		return
	}
	notes, err := r.store.Notes(ctx, id) // 服务端重启前查到的；新的任务没有
	if err != nil {
		r.logger.Warn("读不出重启前查到的资料：从头查", "id", id, "err", err)
	}
	started := time.Now()
	report := r.investigate(taskCtx, task, live, notes)
	if taskCtx.Err() != nil && ctx.Err() == nil { // 主人取消了：Cancel 已经记过
		r.logger.Info("调查已取消", "id", id, "elapsed", time.Since(started).Round(time.Second))
		return
	}
	if ctx.Err() != nil { // 服务端在关：下次启动时接着查
		return
	}
	status := report.status
	if len(report.sources) > 0 {
		if err := r.store.SaveSourceTitles(context.WithoutCancel(ctx), id, report.titles); err != nil {
			r.logger.Warn("来源的标题没存上：只给网址", "id", id, "err", err)
		}
	}
	if compared := r.compare(taskCtx, task, report.conclusion); compared != nil {
		if err := r.store.SaveComparison(context.WithoutCancel(ctx), id, *compared); err != nil {
			r.logger.Warn("和上一次比的没存上：只给这次的结论", "id", id, "err", err)
		}
	}
	finished, err := r.store.Finish(context.WithoutCancel(ctx), id, status, report.conclusion, report.sources, report.reason)
	if err != nil {
		// 结论没存上就不报「查完了」（任务板上没有它）：改记成失败（只写原因，写得进的可能大些），记上了才通知，
		// 主人能从任务板听到；也记不上时不通知（重启后标成被中断）
		r.logger.Error("调查结果没存上：改记成失败", "id", id, "status", status, "err", err)
		status = StatusFailed
		if finished, err = r.store.Finish(context.WithoutCancel(ctx), id, status, "", nil, "调查结果没存上："+err.Error()); err != nil {
			r.logger.Error("调查结果没存上，也没能记成失败：不通知", "id", id, "err", err)
			return
		}
	}
	if !finished { // 查完的同时主人取消了：以取消为准，不报查完
		r.logger.Info("调查已取消（结果作废）", "id", id)
		return
	}
	r.logger.Info("调查结束", "id", id, "depth", report.depth, "status", status, "reason", brain.LogText(taskCtx, report.reason), "rounds", report.rounds,
		"searches", report.searches, "reads", report.reads, "gathered", report.gathered, "tokens", report.tokens,
		"writer_tokens", report.writerTokens, "review", report.review, "doubts", report.doubts, "recheck_rounds", report.recheckRounds, "review_tokens", report.reviewTokens,
		"elapsed", time.Since(started).Round(time.Second))
	r.notifyFinished(ctx, id)
}

// finishFailed 把还没开查的任务记成失败；记上了就通知（任务板上告诉主人）。
func (r *Runner) finishFailed(ctx context.Context, id int64, reason string) {
	finished, err := r.store.Finish(context.WithoutCancel(ctx), id, StatusFailed, "", nil, reason)
	switch {
	case err != nil:
		r.logger.Error("调查也没能记成失败：不通知", "id", id, "err", err)
	case finished:
		r.notifyFinished(ctx, id)
	}
}

// notifyFinished 把结束的任务（按账本里存下的样子）交给 OnFinished 的回调。
func (r *Runner) notifyFinished(ctx context.Context, id int64) {
	task, err := r.store.Get(context.WithoutCancel(ctx), id)
	if err != nil {
		r.logger.Warn("调查结束了，但读不出这个任务：没去告诉主人，下次启动再说", "id", id, "err", err)
		return
	}
	r.hand(task)
}

// Running 是 person 排队中、在查的调查有几个（App 的概览用）。
func (r *Runner) Running(ctx context.Context, person string) (int, error) {
	active, err := r.store.Active(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, task := range active {
		if task.Person == person {
			count++
		}
	}
	return count, nil
}

// ErasePerson 删掉这个人的全部调查任务（彻底删账号时用；软删除 30 天后，那时不会有在查的）。
func (r *Runner) ErasePerson(ctx context.Context, person string) error {
	return r.store.ErasePerson(ctx, person)
}

// logContext 是写这个任务的日志用的 ctx：标了不写内容的（无痕对话、别的账号派的，和它们再查的）照样不写，不管这次是从哪儿叫的。
func logContext(ctx context.Context, task Task) context.Context {
	if task.Private {
		return brain.WithPrivateLog(ctx)
	}
	return ctx
}
