package research

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// 查得多细：普通的几分钟、搜几次；仔细的几分钟到十几分钟、搜二十次左右、读几十页，便宜的模型查、更强的模型写结论和核对。
// 仔细的整个任务都算难题那一档的花费（brain.TierHard），只有管理员能用。

// Depth 是一个调查查得多细。
type Depth string

const (
	DepthNormal  Depth = "normal"  // 普通
	DepthCareful Depth = "careful" // 仔细
)

// Depths 是全部（契约里每一个都要有）。
var Depths = []Depth{DepthNormal, DepthCareful}

// depthOf 把不认识的（以后的版本写的）、空的当成普通。
func depthOf(depth Depth) Depth {
	if depth == DepthCareful {
		return depth
	}
	return DepthNormal
}

// Careful 是仔细的那种要的东西；没有它就只有普通的。
type Careful struct {
	// Investigator 查资料、交要点，和普通的一样三个工具；Writer 只看存下的资料写结论；Reviewer 核对结论。后两个是更强的模型
	Investigator, Writer, Reviewer brain.Agent
	Limits                         Limits
	// Gate 判断这个人现在能不能用：派出、改成仔细的、每一轮之前都问一次
	Gate brain.TierGate
}

// DefaultCarefulLimits 是仔细的那种的上限。
var DefaultCarefulLimits = Limits{Timeout: 10 * time.Minute, MaxSearches: 20, MaxTokens: 3_000_000, MaxCallTokens: 85_000,
	// 写满输出上限约要四分半
	WriteUpTimeout: 6 * time.Minute, RecheckTimeout: 3 * time.Minute, slimAtTokens: 60_000, recheckSearches: 4, recheckRounds: 6,
	reviewRunes: 24_000}

// check 检查代理和上限（执行的一方自己守门）。
func (c Careful) check() error {
	if c.Gate == nil {
		return errors.New("仔细的调查没有守门的")
	}
	if c.Writer.Model == nil || strings.TrimSpace(c.Writer.Instructions) == "" || !allows(c.Writer, submitConclusionTool) || c.Writer.MaxSteps != 1 {
		return fmt.Errorf("写结论的代理要有模型和系统提示词、能用 %s、只请求一次", submitConclusionTool)
	}
	return errors.Join(Agents{Investigator: c.Investigator, Reviewer: &c.Reviewer}.check(), c.Limits.check())
}

// OfferCareful 让主人能选仔细的（组装时、Run 之前调用一次）。
func (r *Runner) OfferCareful(careful Careful) error {
	if err := careful.check(); err != nil {
		return err
	}
	r.careful = &careful
	return nil
}

// CarefulOffered 判断有没有仔细的那种（没配难题那一档时没有）；现在能不能用要问 AllowCareful。
func (r *Runner) CarefulOffered() bool { return r.careful != nil }

// DepthError 是仔细的现在用不了：照实说，不悄悄改成普通的。Unwrap 是守门的那一层给的原因（*brain.TierError、每月总上限……）。
type DepthError struct {
	err  error
	said string
}

func (e *DepthError) Error() string {
	return e.said + " 仔细的没有派、也没有改成：照实告诉主人，问他要不要查普通的，不要自己换。"
}
func (e *DepthError) Unwrap() error { return e.err }

// Said 是给人看的一句。
func (e *DepthError) Said() string { return e.said }

// DepthLateError 是来不及改查法了：调查照原来的查完。
type DepthLateError struct {
	Block ConditionBlock // ConditionFinished、ConditionConcluding
	ID    int64
}

func (e *DepthLateError) Error() string {
	if e.Block == ConditionConcluding {
		return fmt.Sprintf("调查 #%d 已经在写结论、核对了，来不及改：照实告诉主人", e.ID)
	}
	return fmt.Sprintf("调查 #%d 已经结束了，改不了：照实告诉主人", e.ID)
}

// AllowCareful 判断这个人现在能不能用仔细的；不能时返回 *DepthError。
func (r *Runner) AllowCareful(ctx context.Context, person string) error {
	err := error(&brain.TierError{Block: brain.TierClosed})
	if r.careful != nil {
		err = r.careful.Gate.AllowHard(ctx, person)
	}
	if err == nil {
		return nil
	}
	return &DepthError{err: err, said: r.carefulReason(brain.LanguageFrom(ctx), err)}
}

// carefulReason 是仔细的用不了的原因，写成给人看的一句。
func (r *Runner) carefulReason(language string, err error) string {
	var blocked *brain.TierError
	var spoken brain.SpokenError
	switch {
	case errors.As(err, &blocked):
		return r.phrases.Say(language, "research.careful."+string(blocked.Block), blocked.Values)
	case errors.As(err, &spoken): // 每月总上限、账本用不了
		key, values := spoken.Phrase()
		return r.phrases.Say(language, key, values)
	}
	return err.Error()
}

// UseCosts 接上「一次大约多少钱」（组装时调用一次）；算不出来时 ok 为 false，只说多久。
func (r *Runner) UseCosts(cost func(Depth) (amount money.Amount, ok bool)) { r.cost = cost }

// Estimate 是开始之前给主人看的一句：大约多久、多少钱。
func (r *Runner) Estimate(language string, depth Depth) string {
	depth = depthOf(depth)
	values := map[string]string{"minutes": strconv.Itoa(int(math.Ceil(r.limitsFor(depth).Timeout.Minutes())))}
	key := "research.depth." + string(depth) + ".estimate"
	if r.cost != nil {
		if amount, ok := r.cost(depth); ok {
			values["cost"], values[brain.PhraseCurrency] = amount.Rounded(), amount.Currency
			key += "_cost"
		}
	}
	return r.phrases.Say(language, key, values)
}

// limitsFor 是一种查法的上限。
func (r *Runner) limitsFor(depth Depth) Limits {
	if depth == DepthCareful && r.careful != nil {
		return r.careful.Limits
	}
	return r.limits
}

// ChangeDepth 把某人的一个在排队、在查的调查改成 depth（id 为 0 = 他最近一个没结束的）：从下一步起按新的上限查，查到的都留着。
// 已经开始写结论、核对的来不及，返回 *DepthLateError；改成仔细的要给用才行，不给用返回 *DepthError，调查照原来的查。
func (r *Runner) ChangeDepth(ctx context.Context, person string, id int64, depth Depth) (Task, error) {
	if depth != depthOf(depth) {
		return Task{}, brain.InvalidArguments(fmt.Errorf("depth 只能是 %s 或 %s", DepthNormal, DepthCareful))
	}
	task, err := r.taskOf(ctx, person, id)
	if err != nil {
		return Task{}, err
	}
	if depth == DepthCareful {
		if err := r.AllowCareful(ctx, person); err != nil {
			return Task{}, err
		}
	}
	live := r.liveOf(task.ID)
	if live == nil {
		return Task{}, &DepthLateError{Block: ConditionFinished, ID: task.ID}
	}
	live.mu.Lock()
	defer live.mu.Unlock()
	if live.closed {
		return Task{}, &DepthLateError{Block: ConditionConcluding, ID: task.ID}
	}
	changed, err := r.store.SetDepth(ctx, task.ID, depth)
	if err != nil {
		return Task{}, err
	}
	if !changed {
		return Task{}, &DepthLateError{Block: ConditionFinished, ID: task.ID}
	}
	r.logger.Info("调查改了查法", "id", task.ID, "from", live.depth, "to", depth, "step", live.progress.Step)
	live.depth = depth
	if task, err = r.store.Get(ctx, task.ID); err != nil {
		return Task{}, err
	}
	task.Progress = new(live.progress)
	return task, nil
}

// depthMessage 是查到一半改了查法时交给查资料的模型的话。
func depthMessage(depth Depth, limits Limits, maxRounds int, report investigationReport) string {
	if depth == DepthCareful {
		return fmt.Sprintf("主人把这次改成了仔细查：从现在起一共最多搜 %d 次（已经搜了 %d 次）、最多 %d 轮（已经 %d 轮）。多找几个来源，重要的读正文，"+
			"说法不一样的查清楚是为什么；查够了照样用 %s 交。", limits.MaxSearches, report.searches, maxRounds, report.rounds, submitConclusionTool)
	}
	return fmt.Sprintf("主人把这次改成了普通的查法：不用查那么细，现有的资料够回答就用 %s 交结论（一共最多搜 %d 次、最多 %d 轮）。",
		submitConclusionTool, limits.MaxSearches, maxRounds)
}
