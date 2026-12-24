package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 任务板与状态：每轮告诉主对话的模型调查的情况（Brief），以及主对话的 research_status 查到的内容（Status）。

// 主对话里几个调查工具的名字（工具注册在 internal/tools；任务板、说明里提到它们时引用这里）。
const (
	StartTool     = "start_research"
	StatusTool    = "research_status"
	ConditionTool = "add_research_condition"
	CancelTool    = "cancel_research"
	DepthTool     = "change_research_depth" // 有仔细的那种时才有
)

// statusRecent 是 research_status 不给编号时列出最近几个调查。不开放成配置：是给模型挑的，盖得住同时进行的上限
// （maxPending）再加最近查完的两个；多了只是每次多带几个旧结论。
const statusRecent = 5

// StatusReport 是 research_status 交给模型的结果：调查（新的在前）和附注。
type StatusReport struct {
	Tasks []Task `json:"tasks"`
	Note  string `json:"note,omitempty"`
}

// Status 是某人的调查的进度和结论：给编号就是那一个，不给就是最近几个。后来重新查过的只给最新那次的结论，旧的写明是哪天的、新的是哪个
// （不然它把旧结论当现在的说）；earlier = 主人明说要以前那次的：两份都给。列出了还没告诉过的结论（或失败）：
// 这一轮主人听完才标成已告诉（brain.OnDelivered；被打断就之后再附在任务板上）。
func (r *Runner) Status(ctx context.Context, person string, id *int64, earlier bool) (StatusReport, error) {
	var tasks []Task
	if id != nil {
		task, err := r.taskOf(ctx, person, max(*id, 1))
		if errors.Is(err, ErrTaskNotFound) {
			return StatusReport{Tasks: []Task{}, Note: "没有这个编号的调查"}, nil
		}
		if err != nil {
			return StatusReport{}, err
		}
		tasks = []Task{task}
	} else {
		recent, err := r.store.Recent(ctx, person, statusRecent)
		if err != nil {
			return StatusReport{}, err
		}
		tasks = recent
	}
	var told []int64
	for _, task := range tasks {
		if task.Status.Finished() && !task.Reported {
			told = append(told, task.ID)
		}
	}
	tasks, err := r.withRechecks(ctx, tasks, earlier)
	if err != nil {
		return StatusReport{}, err
	}
	for _, task := range tasks {
		if task.Status.Finished() && !task.Reported && !slices.Contains(told, task.ID) {
			told = append(told, task.ID)
		}
	}
	if len(told) > 0 {
		brain.OnDelivered(ctx, func() { r.MarkReported(person, told) })
	}
	if len(tasks) == 0 {
		return StatusReport{Tasks: []Task{}, Note: "没有调查记录"}, nil
	}
	return StatusReport{Tasks: r.withProgress(brain.LanguageFrom(ctx), tasks...)}, nil
}

// withRechecks 给后来重新查过的写明新的是哪个、去掉旧结论；新的不在里面时补上，排在旧的前面（earlier 时旧的在前、结论留着）。
func (r *Runner) withRechecks(ctx context.Context, tasks []Task, earlier bool) ([]Task, error) {
	var out []Task
	has := func(id int64) bool {
		same := func(task Task) bool { return task.ID == id }
		return slices.ContainsFunc(tasks, same) || slices.ContainsFunc(out, same)
	}
	for _, task := range tasks {
		if task.NextID == 0 {
			out = append(out, task)
			continue
		}
		later, err := r.store.Rechecks(ctx, task.ID)
		if err != nil {
			return nil, err
		}
		latest := -1 // 最后一次有结论的
		for i, next := range later {
			if next.Conclusion != "" {
				latest = i
			}
		}
		last, when := later[len(later)-1], brain.DateText(task.CreatedAt)+task.CreatedAt.Format("15:04")
		switch {
		case latest < 0 && !last.Status.Finished():
			task.RecheckNote = fmt.Sprintf("这是%s查的；正在重新查（#%d），还没查完", when, last.ID)
		case latest < 0:
			task.RecheckNote = fmt.Sprintf("这是%s查的；后来重新查过（#%d），没查成", when, last.ID)
		case earlier:
			task.RecheckNote = fmt.Sprintf("这是%s查的，已经重新查过，新的是 #%d：说的时候写明是那时候的", when, later[latest].ID)
		default:
			task.RecheckNote = fmt.Sprintf("这是%s查的，已经重新查过，新的是 #%d：照新的说。主人明说要以前那次的，再带 earlier 取一次", when, later[latest].ID)
			task.Conclusion, task.Sources, task.Compared = "", nil, nil
		}
		if latest >= 0 && !has(later[latest].ID) {
			if earlier {
				out = append(out, task, later[latest])
				continue
			}
			out = append(out, later[latest])
		}
		out = append(out, task)
	}
	return out, nil
}

// MarkReported 把这个人的这些调查标成已告诉（之后不再附在任务板上）：在那一轮结束之后、或者他在 App 里看过之后调用，用自己的期限。
func (r *Runner) MarkReported(person string, ids []int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.store.MarkReported(ctx, ids...); err != nil {
		r.logger.Warn("标记调查已汇报失败：之后会再说一次", "tasks", ids, "err", err)
		return
	}
	r.cuts.Forget(ids)
	r.mu.Lock()
	callback := r.reported
	r.mu.Unlock()
	if callback != nil {
		callback(person, ids)
	}
}

// boardUnreadableNote 是任务板这一轮没读出来时给模型的附注（不知道有没有查完的调查，不能当成没有）。
const boardUnreadableNote = "后台调查的任务板这一轮没读出来（存储出错）：不知道有没有查完的调查，不用主动提；" +
	"主人问起时照实说，可以用 " + StatusTool + " 再查一次。"

// Brief 实现 brain.Briefer：任务板。在查的列出来；查完还没告诉的，让模型先回答主人这次说的话，再用一句话告诉他查完了、
// 问要不要听（他要听再用 research_status 取结论讲；2026-11-26 用户裁定，原来是先念结论）；没完成的，原因短，直接附上。
// 主人听完这一轮就算告诉了（Delivered）；附上的那一轮被打断，最多再附上一次（brain.BriefingCuts），之后当告诉过了——
// 结论随时能用 research_status 问。再查一次的查完了，只附新的那一个（写明和上次比变了什么），旧的当说过了；还在再查的，旧的先不提；
// 再查的没查成，旧的照旧。读不出来时记警告，告诉模型这一轮不知道调查的情况。
func (r *Runner) Brief(person string) brain.Briefing {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	board, err := r.store.Board(ctx, person)
	if err != nil {
		r.logger.Warn("任务板没读出来：这一轮告诉模型不知道调查的情况", "person", person, "err", err)
		return brain.Briefing{Lines: []string{boardUnreadableNote}}
	}
	var lines, basis []string
	var told, givenUp, replaced []int64
	fromOutside := false
	for _, task := range r.withProgress("", board...) {
		if !task.Status.Finished() {
			step := task.Status.Label()
			if task.ProgressText != "" { // 和 App 里显示的是同一句
				step = task.ProgressText
			}
			if task.DepthText != "" {
				step = task.DepthText + "，" + step
			}
			lines = append(lines, fmt.Sprintf("后台调查 #%d「%s」还没查完（%s；派出 %s 了），不用主动提。",
				task.ID, task.FullQuestion(), step, since(task.CreatedAt)))
			continue
		}
		if task.NextID != 0 {
			switch answered, pending := r.recheckOf(ctx, task); {
			case answered:
				replaced = append(replaced, task.ID)
				continue
			case pending:
				continue
			}
		}
		if r.cuts.Exhausted(task.ID) { // 附上的那几轮都被打断了：当告诉过了，不再附上（结论随时能问）
			givenUp = append(givenUp, task.ID)
			continue
		}
		var fact, how string
		switch task.Status {
		case StatusDone, StatusPartial:
			note := ""
			if task.Status == StatusPartial {
				note = "（可能不全：" + task.StopReason + "）"
			}
			what := "这个调查查完了"
			if task.PreviousID != 0 {
				again, quoted := r.againNote(ctx, task)
				note, what, fromOutside = note+again, "那个调查重新查完了、和上次比变没变", fromOutside || quoted
			}
			fact = fmt.Sprintf("后台调查 #%d「%s」查完了%s", task.ID, task.Question, note)
			how = fmt.Sprintf("，还没告诉主人。先回答主人这次说的话，最后用一句话告诉他%s、问他要不要听结论；他要听再调用 %s（id 填 %d）取结论讲。只提这一次。", what, StatusTool, task.ID)
		default:
			again := ""
			if task.PreviousID != 0 {
				again = fmt.Sprintf("（把 #%d 再查一次的）", task.PreviousID)
			}
			fact = fmt.Sprintf("后台调查 #%d「%s」%s没完成（%s：%s）", task.ID, task.Question, again, task.Status.Label(), task.StopReason)
			how = "。先回答主人这次说的话，再顺便告诉他一声。"
		}
		line := fact + how
		if r.cuts.Count(task.ID) > 0 {
			line += brain.CutNote
		}
		told = append(told, task.ID)
		lines, basis = append(lines, line), append(basis, fact)
	}
	if len(givenUp) > 0 {
		r.logger.Info("调查结束的通知附上了几次都被打断：当告诉过了", "tasks", givenUp)
		r.MarkReported(person, givenUp)
	}
	if len(replaced) > 0 {
		r.MarkReported(person, replaced)
	}
	briefing := brain.Briefing{Lines: lines, Basis: basis, FromOutside: fromOutside}
	if len(told) > 0 {
		briefing.Delivered = func() { r.MarkReported(person, told) }
		briefing.Interrupted = func() { r.cuts.Add(told) }
	}
	return briefing
}

// recheckOf 是后来再查 task 的那几次怎么样了：answered 有一次查出了结论，pending 还有在查的。读不出来时当没有再查过：宁可多说一次。
func (r *Runner) recheckOf(ctx context.Context, task Task) (answered, pending bool) {
	later, err := r.store.Rechecks(ctx, task.ID)
	if err != nil {
		r.logger.Warn("读不出后来再查的：旧的照旧告诉主人", "id", task.ID, "err", err)
		return false, false
	}
	for _, next := range later {
		answered = answered || next.Status == StatusDone || next.Status == StatusPartial
		pending = pending || !next.Status.Finished()
	}
	return answered, pending
}

// againNote 写明 task 是哪一条的再查、和上次比变了什么；quoted 是里面有没有照资料写的字。
func (r *Runner) againNote(ctx context.Context, task Task) (note string, quoted bool) {
	compared := "没比成，不知道变没变"
	if _, ok := r.previousOf(ctx, task); !ok {
		compared = "上次没有结论，没得比"
	} else if task.Compared != nil && len(task.Compared.Changes) == 0 {
		compared = "要紧的都没变"
	} else if task.Compared != nil {
		quoted = true
		changes, _ := json.Marshal(task.Compared.Changes)
		compared = "变了的（" + externalContentNote + "）：" + string(changes)
	}
	return fmt.Sprintf("（是把 #%d 再查一次的，#%d 不用再提；和上次比：%s）", task.PreviousID, task.PreviousID, compared), quoted
}

func since(t time.Time) string {
	elapsed := time.Since(t).Round(time.Second)
	if elapsed < time.Minute {
		return fmt.Sprintf("%d 秒", int(elapsed.Seconds()))
	}
	return fmt.Sprintf("%d 分钟", int(elapsed.Minutes()))
}

// Tasks 是某人最近的调查（新的在前，最多 limit 个）：只读（App 里查看），不标「已告诉」。
func (r *Runner) Tasks(ctx context.Context, person string, limit int) ([]Task, error) {
	tasks, err := r.store.Recent(ctx, person, limit)
	return r.withProgress(brain.LanguageFrom(ctx), tasks...), err
}

// Task 是某人的一个调查：只读；不是这个人的当成没有（ErrTaskNotFound）。
func (r *Runner) Task(ctx context.Context, person string, id int64) (Task, error) {
	task, err := r.store.Get(ctx, id)
	if err == nil && task.Person != person {
		return Task{}, ErrTaskNotFound
	}
	if err != nil {
		return Task{}, err
	}
	return r.withProgress(brain.LanguageFrom(ctx), task)[0], nil
}
