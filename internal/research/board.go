package research

import (
	"context"
	"errors"
	"fmt"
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

// Status 是某人的调查的进度和结论：给编号就是那一个，不给就是最近几个。列出了还没告诉过的结论（或失败）：
// 这一轮主人听完才标成已告诉（brain.OnDelivered；被打断就之后再附在任务板上）。
func (r *Runner) Status(ctx context.Context, person string, id *int64) (StatusReport, error) {
	var tasks []Task
	if id != nil {
		task, err := r.store.Get(ctx, *id)
		if errors.Is(err, ErrTaskNotFound) || err == nil && task.Person != person {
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
	if len(told) > 0 {
		brain.OnDelivered(ctx, func() { r.MarkReported(person, told) })
	}
	if tasks == nil {
		return StatusReport{Tasks: []Task{}, Note: "没有调查记录"}, nil
	}
	return StatusReport{Tasks: r.withProgress(brain.LanguageFrom(ctx), tasks...)}, nil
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
// 结论随时能用 research_status 问。读不出来时记警告，告诉模型这一轮不知道调查的情况。
func (r *Runner) Brief(person string) brain.Briefing {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	board, err := r.store.Board(ctx, person)
	if err != nil {
		r.logger.Warn("任务板没读出来：这一轮告诉模型不知道调查的情况", "person", person, "err", err)
		return brain.Briefing{Lines: []string{boardUnreadableNote}}
	}
	var lines []string
	var told, givenUp []int64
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
		if r.cuts.Exhausted(task.ID) { // 附上的那几轮都被打断了：当告诉过了，不再附上（结论随时能问）
			givenUp = append(givenUp, task.ID)
			continue
		}
		var line string
		switch task.Status {
		case StatusDone, StatusPartial:
			note := ""
			if task.Status == StatusPartial {
				note = "（可能不全：" + task.StopReason + "）"
			}
			line = fmt.Sprintf("后台调查 #%d「%s」查完了%s，还没告诉主人。先回答主人这次说的话，最后用一句话告诉他这个调查查完了、"+
				"问他要不要听结论；他要听再调用 %s（id 填 %d）取结论讲。", task.ID, task.Question, note, StatusTool, task.ID)
		default:
			line = fmt.Sprintf("后台调查 #%d「%s」没完成（%s：%s）。先回答主人这次说的话，再顺便告诉他一声。",
				task.ID, task.Question, task.Status.Label(), task.StopReason)
		}
		if r.cuts.Count(task.ID) > 0 {
			line += brain.CutNote
		}
		told = append(told, task.ID)
		lines = append(lines, line)
	}
	if len(givenUp) > 0 {
		r.logger.Info("调查结束的通知附上了几次都被打断：当告诉过了", "tasks", givenUp)
		r.MarkReported(person, givenUp)
	}
	briefing := brain.Briefing{Lines: lines}
	if len(told) > 0 {
		briefing.Delivered = func() { r.MarkReported(person, told) }
		briefing.Interrupted = func() { r.cuts.Add(told) }
	}
	return briefing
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
