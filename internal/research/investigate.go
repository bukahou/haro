package research

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 调查的过程：调查的模型决定搜什么、读哪几页，查够了交结论草稿；到上限就不再给搜索工具，逼它用已有资料写。
// 草稿交出去之前要不要审查、审查之后怎么办，见 review.go。

// investigationReport 是一次调查的经过和结果。
type investigationReport struct {
	status          Status
	conclusion      string
	sources         []string
	titles          []string // sources 各自的标题
	reason          string   // 为什么没查完 / 为什么失败；没审查成、审查的疑点没能复查时也写在这里
	rounds          int      // 搜索阶段请求了几轮（轮数的上限按它算）
	searches, reads int      // 调用了几次（没成功的也算：搜索次数的上限按它算）
	gathered        int      // 成功拿到的资料份数（搜索成功、读网页成功）：一份都没有就不交出结论
	lookupFailure   string   // 最近一次搜索、读网页为什么没成功（一份资料都没拿到时写进原因）
	tokens          int      // 调查的模型用的 token（搜索阶段、写结论、复查）
	writerTokens    int      // 更强的模型写结论、改结论用的 token
	depth           Depth    // 最后是照哪一种查的
	lastPrompt      int      // 上一次请求调查的模型时带的输入 token（模型报的；和 Limits.MaxCallTokens 比）
	// 审查（日志用）：结果、疑点几处、复查了几轮、审查用的 token
	review        reviewOutcome
	doubts        int
	recheckRounds int
	reviewTokens  int
}

// inquiry 是一个调查任务的对话与经过：调查的模型看到的消息、请求了几次、按网址记下的资料、结果。
type inquiry struct {
	r          *Runner
	live       *liveTask
	id         int64
	person     string
	agent      brain.Agent // 查资料的
	depth      Depth       // 现在照哪一种查（主人中途能改）
	question   string
	conditions []string // 主人补的条件（已经交给模型的）
	pages      int      // 读过几页
	rechecking bool     // 在复查：查资料时照样显示在复查
	messages   []brain.ChatMessage
	steps      int // 请求了调查的模型几次（给没编号的工具调用编号）
	sources    sourceNotes
	saved      int // 资料存到哪了（sourceNotes.latest）
	report     investigationReport

	// 仔细的那种
	refusal     string // 查到一半难题那一档不给用了：为什么；不再请更强的模型
	strongWrote bool   // 结论是更强的模型写的
	writing     []brain.ChatMessage
	wroteAt     int  // 写结论时资料到哪了：之后新拿到的在改结论时交给它
	slimmedTo   int  // 前面查到的收到哪一条了
	collapsed   bool // 有收起来的：再写结论要从存下的资料写
}

// investigate 查一个问题：先查资料、交草稿（gather）；有审查时草稿交给审查，有疑点就退回复查一次（settle）。
// notes 是服务端重启前查到的：有的话不再查，用它写结论。
func (r *Runner) investigate(ctx context.Context, task Task, live *liveTask, notes []Note) investigationReport {
	now := r.now()
	agent := r.agents.Investigator
	if task.Depth == DepthCareful && r.careful != nil {
		agent = r.careful.Investigator
	}
	q := &inquiry{r: r, live: live, id: task.ID, person: task.Person, agent: agent, depth: task.Depth, question: task.Question, conditions: task.Conditions,
		sources: sourceNotes{}, report: investigationReport{review: reviewNone},
		messages: []brain.ChatMessage{
			{Role: brain.RoleSystem, Text: agent.Instructions},
			{Role: brain.RoleUser, Text: taskMessage(now, task.FullQuestion()) + r.previousNote(ctx, task)},
		}}
	conclude := q.gather
	if len(notes) > 0 {
		q.sources.load(notes)
		q.saved, q.report.gathered = q.sources.latest(), len(notes)
		conclude = q.concludeAfterRestart
	}
	if draft, ok := conclude(ctx); ok {
		q.settle(ctx, draft, now)
		q.report.titles = q.sources.titlesOf(q.report.sources)
	}
	q.report.depth = q.depth
	return q.report
}

// concludeAfterRestart 用服务端重启前查到的资料写结论：查的那段往来没了，不接着查。
func (q *inquiry) concludeAfterRestart(ctx context.Context) (conclusionDraft, bool) {
	const stop = "服务端中途重启过，没查完，用重启前查到的资料写的"
	if q.depth != DepthCareful {
		return q.concludeWith(ctx, stop)
	}
	if refusal := q.refused(ctx); refusal != "" {
		return q.concludeWith(ctx, joinReasons(stop, refusal))
	}
	if err := q.restartFromNotes(); err != nil { // 核对出疑点时由它补查
		q.report.status, q.report.reason = StatusFailed, err.Error()
		return conclusionDraft{}, false
	}
	return q.writeCareful(ctx, conclusionDraft{}, stop)
}

// followDepth 主人中途改了查法时换过去：告诉查资料的模型新的上限，查到的都留着。
func (q *inquiry) followDepth() {
	depth := q.live.wantedDepth()
	if depth == q.depth {
		return
	}
	q.depth, q.refusal = depth, ""
	q.messages = append(q.messages, brain.ChatMessage{Role: brain.RoleUser, Text: depthMessage(depth, q.r.limitsFor(depth), q.maxRounds(), q.report)})
}

// maxRounds 是现在这种查法最多请求几轮。
func (q *inquiry) maxRounds() int {
	if q.depth == DepthCareful && q.r.careful != nil {
		return q.r.careful.Investigator.MaxSteps
	}
	return q.r.agents.Investigator.MaxSteps
}

// refused 是额度不放行的原因（空 = 放行）：调查的、仔细的还要看难题那一档（管理员、每月的上限、开没开着）。
func (q *inquiry) refused(ctx context.Context) string {
	if q.depth == DepthCareful {
		var refused *DepthError
		if err := q.r.AllowCareful(ctx, q.person); errors.As(err, &refused) {
			q.refusal = refused.Said()
			return q.refusal
		}
	}
	if err := q.r.budget.AllowResearch(ctx); err != nil {
		return err.Error()
	}
	return ""
}

// taskMessage 是交给调查的模型的任务：现在的日期和要调查的问题。日期每天不同，放在消息里，系统提示词逐字不变
// （不告诉日期的话，搜索词里会写成两年前的年份，搜回来的都是旧资料：实测）。
func taskMessage(now time.Time, question string) string {
	return "现在是 " + brain.DateText(now) + "。\n要调查的问题：" + question
}

// at 记下走到哪一步。复查时照样查资料：一直显示在复查。
func (q *inquiry) at(step Step, reading int) {
	if q.rechecking {
		step, reading = StepRechecking, 0
	}
	q.live.at(Progress{Step: step, Searches: q.report.searches, Pages: q.pages, Reading: reading})
}

// addConditions 把主人新补的条件交给模型（接在上一步的结果后面），之后读网页、核对也照它。
func (q *inquiry) addConditions(conditions []string) {
	if len(conditions) == 0 {
		return
	}
	q.conditions = append(slices.Clone(q.conditions), conditions...)
	q.messages = append(q.messages, brain.ChatMessage{Role: brain.RoleUser, Text: conditionsMessage(conditions)})
}

// instructionCame 是交结论的同时主人补了条件、改了查法时，给那次 submit_conclusion 的结果。
var instructionCame = "结论没收下：主人刚改了要求。照新的要求看还缺什么，需要的话再查，再用 " + submitConclusionTool + " 交结论。"

// noMaterialYet 是一份资料都没拿到就想交结论时退回给模型的话。
var noMaterialYet = "还没有拿到任何资料（搜索、读网页都还没成功过）。这是调查任务，结论必须以查到的资料为准：先用 " +
	searchWebTool + " 搜，再交结论。"

// conclusionNotTaken 是同一步里既查资料又交结论时，给那次 submit_conclusion 的结果：先看查到的，再交。
var conclusionNotTaken = "这一步同时在查资料，结论没收下：看完这一步查到的结果，再用 " + submitConclusionTool + " 交结论。"

// gather 是搜索阶段：调查的模型决定搜什么、读哪几页，直到它交出结论（草稿）；到任何一个上限就不再给搜索工具，逼它用已有资料写。
// 仔细的那种，草稿只是要点，结论由更强的模型写（writeCareful）。
// 一份资料都没拿到时不交出结论（模型凭印象的话不能当成调查结果）。ok = 有草稿；没有时 report 里记着为什么（被取消时不记）。
func (q *inquiry) gather(ctx context.Context) (conclusionDraft, bool) {
	report := &q.report
	started := time.Now()
	stop := ""
	nudged := false // 已经因为「一份资料都没有就交结论」退回过一次
search:
	for {
		q.followDepth()
		q.slim()
		limits, maxRounds := q.r.limitsFor(q.depth), q.maxRounds()
		switch {
		case report.rounds >= maxRounds:
			stop = fmt.Sprintf("已经查了 %d 轮（上限）", report.rounds)
		case report.tokens >= limits.MaxTokens:
			stop = fmt.Sprintf("用了约 %d token（上限 %d）", report.tokens, limits.MaxTokens)
		case report.lastPrompt >= limits.MaxCallTokens:
			stop = fmt.Sprintf("一次请求的上下文已经到了约 %d token（单次上限 %d）", report.lastPrompt, limits.MaxCallTokens)
		case time.Since(started) >= limits.Timeout:
			stop = fmt.Sprintf("查了 %s（时间上限）", limits.Timeout)
		}
		if stop == "" {
			stop = q.refused(ctx)
		}
		if stop != "" {
			break
		}
		report.rounds++
		q.addConditions(q.live.take())
		searchCtx, cancel := context.WithDeadline(q.paid(ctx), started.Add(limits.Timeout))
		draft, concluded, err := q.step(searchCtx, q.r.investigationSpecs, limits.MaxSearches)
		expired := searchCtx.Err() != nil
		cancel()
		switch {
		case err != nil && ctx.Err() != nil:
			return conclusionDraft{}, false
		case err != nil && expired:
			continue // 下一圈判成时间上限（中途改成仔细的，时限也跟着变长）
		case err != nil && report.gathered > 0: // 已经查到资料：不丢掉，和到上限一样用它们写结论
			q.r.logger.Warn("调查：模型出错，用已经查到的写结论", "id", q.id, "err", brain.LogModelError(ctx, err))
			stop = "调查模型出错：" + err.Error()
			break search
		case err != nil:
			q.r.logger.Warn("调查：模型出错", "id", q.id, "err", brain.LogModelError(ctx, err))
			report.status, report.reason = StatusFailed, "模型出错："+err.Error()
			return conclusionDraft{}, false
		case !concluded:
			continue
		case report.gathered == 0:
			// 一份资料都没拿到就想交差（真机上见过：云端模型凭印象 1 秒就给了结论）：退回一次，要求先搜；
			// 退回后还是没拿到资料，就按没查到资料收尾，不把凭印象的话当成调查结果
			if nudged {
				report.status, report.reason = StatusFailed, report.noMaterialReason()
				return conclusionDraft{}, false
			}
			nudged = true
			q.reply(noMaterialYet)
			continue
		case draft.Conclusion == "":
			report.status, report.reason = StatusFailed, "模型没有给出结论"
			return conclusionDraft{}, false
		}
		if late, closed := q.live.conclude(q.depth); !closed { // 交结论的同时补了条件、改了查法：照新的再查一步，再交
			q.reply(instructionCame)
			q.addConditions(late)
			continue
		}
		if q.depth == DepthCareful {
			return q.writeCareful(ctx, draft, "")
		}
		report.status = StatusDone // 模型认为查够了，交出了结论
		return draft, true
	}

	if report.gathered == 0 { // 到上限（或模型出错）时一份资料都没有：没有可写的
		report.status, report.reason = StatusFailed, stop+"；"+report.noMaterialReason()
		return conclusionDraft{}, false
	}
	switch {
	case q.depth == DepthCareful:
		return q.writeCareful(ctx, conclusionDraft{}, stop)
	case q.collapsed: // 从仔细的改回来的：前面查到的收起来了
		return q.concludeWith(ctx, stop)
	}
	return q.concludeNow(ctx, stop)
}

// concludeNow 到上限以后由查资料的模型用已有的资料写结论，记成「部分」：不再给搜索工具（写结论的时间单算；超出的这一点费用在额度上允许）。
func (q *inquiry) concludeNow(ctx context.Context, stop string) (conclusionDraft, bool) {
	report := &q.report
	draft, err := q.writeUp(ctx, stop)
	report.reason = stop
	if err != nil {
		if ctx.Err() != nil {
			return conclusionDraft{}, false
		}
		q.r.logger.Warn("调查：写结论时出错", "id", q.id, "err", brain.LogModelError(ctx, err))
		report.status, report.reason = StatusFailed, stop+"；写结论时出错："+err.Error()
		return conclusionDraft{}, false
	}
	report.status = StatusPartial
	return draft, true
}

// step 请求调查的模型一次（offer 是这一步给的工具），处理它这一步的调用：查资料的照常执行（这一步同时交的结论不算，看到结果
// 再交）；交的结论参数不对时说明哪里不对，让它重交。交出了结论时 concluded = true（没用工具、直接写了文字的整段当结论）。
// 模型这一步说的话（和调用）接在消息后面；交出结论的那次调用还没回结果，由调用方回（reply、answerCalls）。
func (q *inquiry) step(ctx context.Context, offer []brain.ToolSpec, searchCap int) (draft conclusionDraft, concluded bool, err error) {
	q.steps++
	if q.report.searches+q.report.reads > 0 {
		q.at(StepThinking, 0)
	} else {
		q.at(StepPlanning, 0)
	}
	reply, tokens, err := askModel(ctx, q.agent.Model, q.messages, offer)
	q.report.tokens += tokens
	if reply.Usage.PromptTokens > 0 {
		q.report.lastPrompt = reply.Usage.PromptTokens
	}
	if err != nil {
		return conclusionDraft{}, false, err
	}
	text, calls := reply.Text, reply.ToolCalls
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = fmt.Sprintf("r%d-%d", q.steps, i)
		}
	}
	// 开着思考时这次的思考跟着回答带到下一步（搜索和复查给的工具清单不变，见 brain.ProviderReplay）
	q.messages = append(q.messages, brain.ChatMessage{Role: brain.RoleAssistant, Text: text, ToolCalls: calls, Replay: reply.Replay})
	if hasLookup(calls) {
		for _, call := range calls {
			result := conclusionNotTaken
			if call.Name != submitConclusionTool {
				result = q.runTool(ctx, call, searchCap)
			}
			q.messages = append(q.messages, toolResult(call, result))
		}
		return conclusionDraft{}, false, nil
	}
	draft, submitted, err := submittedConclusion(calls)
	if err != nil {
		q.r.logger.Warn("submit_conclusion 的参数不对", "err", brain.LogError(ctx, err))
		q.answerCalls(failureText(err))
		return conclusionDraft{}, false, nil
	}
	if !submitted { // 没用 submit_conclusion、直接写了文字：整段当结论（没有单独的来源）
		draft = conclusionDraft{Conclusion: strings.TrimSpace(text)}
		q.r.logger.Warn("调查模型没用 submit_conclusion 交结论：整段文字当结论")
	}
	return draft, true, nil
}

// writeUp 到上限后让调查的模型用已有的资料写结论：不再给搜索工具，只给 submit_conclusion；写结论的时间单算（Limits.WriteUpTimeout）。
// 没用工具、直接写了文字的整段当结论。
// 从这时起不再收条件；还没交给模型的条件照样照着写。
func (q *inquiry) writeUp(ctx context.Context, stop string) (conclusionDraft, error) {
	q.addConditions(q.live.close())
	q.at(StepWriting, 0)
	q.messages = append(q.messages, brain.ChatMessage{Role: brain.RoleUser,
		Text: "调查到此为止（" + stop + "）。不要再搜索，根据上面已经查到的资料写结论，用 " + submitConclusionTool +
			" 交出来；没查清的地方明确说没查完。"})
	writeCtx, cancel := context.WithTimeout(q.paid(ctx), q.r.limits.WriteUpTimeout)
	defer cancel()
	q.steps++
	// 这一次只给交结论的工具，工具清单和前面不同：前面的思考块不能带（带了整个请求会被拒），这次的也不留给复查
	reply, tokens, err := askModel(writeCtx, q.agent.Model, brain.WithoutReplay(q.messages), q.r.submitSpecs)
	q.report.tokens += tokens
	if err != nil {
		return conclusionDraft{}, err
	}
	text, calls := reply.Text, reply.ToolCalls
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = fmt.Sprintf("r%d-%d", q.steps, i)
		}
	}
	q.messages = append(q.messages, brain.ChatMessage{Role: brain.RoleAssistant, Text: text, ToolCalls: calls})
	draft, submitted, decodeErr := submittedConclusion(calls)
	if decodeErr != nil {
		q.r.logger.Warn("写结论时给的 submit_conclusion 参数不对", "err", brain.LogError(ctx, decodeErr))
	}
	if submitted && draft.Conclusion != "" {
		return draft, nil
	}
	if text = strings.TrimSpace(text); text != "" {
		q.r.logger.Warn("写结论时没用 submit_conclusion：整段文字当结论")
		return conclusionDraft{Conclusion: text}, nil
	}
	return conclusionDraft{}, errors.Join(errors.New("没写出结论"), decodeErr)
}

// reply 回应调查的模型上一步：它调用了工具的，每个调用回 text；没调用工具的，回一条用户消息。
func (q *inquiry) reply(text string) {
	if last := q.messages[len(q.messages)-1]; last.Role == brain.RoleAssistant && len(last.ToolCalls) > 0 {
		q.answerCalls(text)
		return
	}
	q.messages = append(q.messages, brain.ChatMessage{Role: brain.RoleUser, Text: text})
}

// answerCalls 给上一步（最后一条助手消息）的每个工具调用回 text（每个调用后面都要紧跟着它的结果）；没有调用就什么都不回。
func (q *inquiry) answerCalls(text string) {
	last := q.messages[len(q.messages)-1]
	if last.Role != brain.RoleAssistant {
		return
	}
	for _, call := range last.ToolCalls {
		q.messages = append(q.messages, toolResult(call, text))
	}
}

// noMaterialReason 是一份资料都没拿到时的原因：带上最近一次没查成的说明（例如今天的搜索额度用完了）。
func (report *investigationReport) noMaterialReason() string {
	if report.lookupFailure == "" {
		return "没查到资料"
	}
	return "没查到资料：" + report.lookupFailure
}

// hasLookup 判断这一步有没有交结论以外的调用（搜索、读网页，或者叫错名字的工具：照样回结果，告诉模型没有这个工具）。
func hasLookup(calls []brain.ToolCall) bool {
	for _, call := range calls {
		if call.Name != submitConclusionTool {
			return true
		}
	}
	return false
}

func toolResult(call brain.ToolCall, text string) brain.ChatMessage {
	return brain.ChatMessage{Role: brain.RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: text}
}

// conclusionDraft 是模型用 submit_conclusion 交出的结论：结论会被念出来，来源只存档（有审查时，审查只看这几个来源的摘录）。
type conclusionDraft struct {
	Conclusion string   `json:"conclusion" jsonschema:"3 到 6 句口语的结论，用和问题相同的语言写（会被念出来：不要列表、表格、网址、Markdown）；有不确定或没查到的地方直接说"`
	Sources    []string `json:"sources,omitempty" jsonschema:"结论里的说法出自哪些网址（最主要的在前，一般 1 到 3 个）：具体的数字、日期、名字、价格要能在这几个来源里找到"`
}

// submittedConclusion 找出这一步里的 submit_conclusion 调用并解出参数：没有这个调用时 submitted = false；
// 参数不对时返回错误（说明哪里不对）。
func submittedConclusion(calls []brain.ToolCall) (draft conclusionDraft, submitted bool, err error) {
	for _, call := range calls {
		if call.Name != submitConclusionTool {
			continue
		}
		draft, err := brain.DecodeArguments[conclusionDraft](call.Arguments)
		if err != nil {
			return conclusionDraft{}, false, fmt.Errorf("submit_conclusion 的参数不对: %w", err)
		}
		draft.Conclusion = strings.TrimSpace(draft.Conclusion)
		return draft, true, nil
	}
	return conclusionDraft{}, false, nil
}

func failureText(err error) string {
	return "失败：" + err.Error()
}

// askModel 请求模型一次，收齐回答（文字、工具调用、要原样带回的内容）与 token 数（出错时也算上知道的用量）；
// 被截断按失败（brain.ErrTruncated）。
func askModel(ctx context.Context, model brain.ChatModel, messages []brain.ChatMessage, specs []brain.ToolSpec) (brain.Reply, int, error) {
	reply, err := brain.CollectReply(ctx, model, brain.ChatRequest{Messages: messages, Tools: specs})
	return reply, reply.Usage.PromptTokens + reply.Usage.OutputTokens, err
}

// submitConclusionSpec 是调查的代理交结论的工具（名字见 agents.go；查资料的两个见 lookup.go）。
var submitConclusionSpec = brain.ToolSpec{Name: submitConclusionTool,
	Description: "交出调查结论（结论和来源分开）。查够了就调用它，不要把结论直接写在回答里。",
	Parameters:  brain.ParametersFor[conclusionDraft]()}
