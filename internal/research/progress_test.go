package research

import (
	"context"
	"errors"
	"iter"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
)

func search() brain.ReplyDelta { return call("search_web", map[string]any{"query": "A 价格"}) }

// startAndWait 派一个调查，等它查完。
func (rig *researchRig) startAndWait(t *testing.T, question string) Task {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := rig.run(ctx)
	task, _, err := rig.runner.Start(ctx, NewTask{Person: "owner", Question: question, Depth: DepthNormal})
	if err != nil {
		t.Fatal(err)
	}
	finished := rig.waitFinished(t, task.ID)
	cancel()
	<-stopped
	return finished
}

// 走到哪一步按真的在做的事记：想怎么查 → 搜 → 看资料 → 读第几页 → 看资料 → 核对 → 复查；家里问的、App 里看的是同一句。
func TestProgressFollowsTheWork(t *testing.T) {
	var lines []string
	var rig *researchRig
	note := func() {
		tasks, err := rig.runner.Tasks(brain.WithLanguage(t.Context(), "zh"), "owner", 1)
		status, statusErr := rig.runner.Status(brain.WithLanguage(t.Context(), "zh"), "owner", nil, false)
		if err != nil || statusErr != nil || tasks[0].ProgressText != status.Tasks[0].ProgressText || tasks[0].Progress == nil {
			t.Errorf("两处说的应一样：%+v %+v %v %v", tasks, status, err, statusErr)
			return
		}
		lines = append(lines, tasks[0].ProgressText)
	}
	model := &scriptedModel{replies: []brain.ReplyDelta{search(), call("read_pages", map[string]any{"urls": []any{"https://example.com/a", "https://example.com/b"}}),
		submit("草稿", "https://example.com/a"), submit("复查后的结论", "https://example.com/a")},
		onRequest: map[int]func(){1: note, 2: note, 3: note, 4: note}}
	reviewer := hookedReviewer{&reviewerModel{reply: reviewDoubts(doubt("草稿", string(doubtKinds[0].kind), "来源里没有"))}, note}
	rig = newRig(t, model, rigSetup{reviewer: reviewer})
	rig.searcher.hits = []SearchHit{{Title: "A 的价格", URL: "https://example.com/a"}, {Title: "B", URL: "https://example.com/b"}}
	rig.runner.searcher = notingSearcher{fakeSearcher: rig.searcher, note: note}
	task := rig.startAndWait(t, "A 多少钱")
	want := []string{"在想怎么查", "在搜第 1 次", "搜了 1 次，在看查到的资料", "在读第 1～2 页", "搜了 1 次、读了 2 页，在看查到的资料", "在核对结论", "核对出了疑点，在复查"}
	if !slices.Equal(lines, want) {
		t.Errorf("走过的几步 = %q，应为 %q", lines, want)
	}
	if task.Conclusion != "复查后的结论" || !slices.Equal(task.SourceTitles, []string{"A 的价格"}) {
		t.Errorf("查完的任务：%+v", task)
	}
	if done, err := rig.runner.Task(t.Context(), "owner", task.ID); err != nil || done.Progress != nil || done.ProgressText != "" || done.ConditionBlock != ConditionFinished {
		t.Errorf("查完了就没有进度：%+v %v", done, err)
	}
}

// hookedReviewer 在审查的请求开始时做一件事。
type hookedReviewer struct {
	*reviewerModel
	hook func()
}

func (m hookedReviewer) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	m.hook()
	return m.reviewerModel.StreamReply(ctx, request)
}

// notingSearcher 在搜索、读网页开始时做一件事。
type notingSearcher struct {
	*fakeSearcher
	note func()
}

func (s notingSearcher) Search(ctx context.Context, query string, limit int, record Recorder) ([]SearchHit, error) {
	s.note()
	return s.fakeSearcher.Search(ctx, query, limit, record)
}

func (s notingSearcher) ReadPages(ctx context.Context, urls []string, limit int, focus string, record Recorder) ([]Page, error) {
	s.note()
	return s.fakeSearcher.ReadPages(ctx, urls, limit, focus, record)
}

// 每一步在三种语言里都有话；没有漏填的地方。
func TestEveryStepHasWords(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range Steps {
		for _, language := range []string{"zh", "ja", "en"} {
			for _, progress := range []Progress{{Step: step, Searches: 2, Reading: 1}, {Step: step, Searches: 2, Pages: 3, Reading: 2}} {
				if line := progress.Line(phrases, language); line == "" || strings.ContainsAny(line, "{}") || strings.Contains(line, "research.step") {
					t.Errorf("%s（%s）：%q", step, language, line)
				}
			}
		}
	}
}

// 补的条件从下一步起交给模型：查着的时候补的接在上一步的结果后面；交结论的同时补的，那份结论不收，照条件再查；审查看到的问题也带着它。
func TestConditionsReachTheNextStep(t *testing.T) {
	var rig *researchRig
	add := func(text string) func() {
		return func() {
			if task, err := rig.runner.AddCondition(t.Context(), "owner", 0, " "+text+" "); err != nil || task.Conditions[len(task.Conditions)-1] != text {
				t.Errorf("补「%s」：%+v %v", text, task, err)
			}
		}
	}
	model := &scriptedModel{replies: []brain.ReplyDelta{search(), submit("只看了价格"), submit("两万以下的是 A", "https://example.com/a")},
		onRequest: map[int]func(){1: add("只看两万以下的"), 2: add("要能寄到日本")}}
	rig = newRig(t, model, rigSetup{})
	task := rig.startAndWait(t, "买哪个")
	if task.Conclusion != "两万以下的是 A" || task.Status != StatusDone || !reflect.DeepEqual(task.Conditions, []string{"只看两万以下的", "要能寄到日本"}) {
		t.Fatalf("结论要照补的条件：%+v", task)
	}
	seen := model.requestMessages()
	last := func(request int) string { return seen[request][len(seen[request])-1].Text }
	if len(seen) != 3 || strings.Contains(last(0), "两万") || !strings.Contains(last(1), "只看两万以下的") || !strings.Contains(last(2), "要能寄到日本") {
		t.Errorf("条件应在补了以后的下一步交给模型：%q %q %q", last(0), last(1), last(2))
	}
	if refused := seen[2][len(seen[2])-2]; refused.Role != brain.RoleTool || refused.Text != instructionCame {
		t.Errorf("交上来的结论应说明没收下：%+v", refused)
	}
}

// 来不及的照实说没加上：到上限在写结论、在审查、已经结束了。写结论之前收下的照样用上。
func TestConditionTooLate(t *testing.T) {
	var rig *researchRig
	blocked := map[string]ConditionBlock{}
	try := func(when string) {
		_, err := rig.runner.AddCondition(t.Context(), "owner", 1, "再加一条")
		var refused *ConditionError
		if !errors.As(err, &refused) {
			t.Errorf("%s：应说没加上，得到 %v", when, err)
			return
		}
		blocked[when] = refused.Block
	}
	model := &scriptedModel{replies: []brain.ReplyDelta{search()}, onRequest: map[int]func(){
		1: func() {
			if _, err := rig.runner.AddCondition(t.Context(), "owner", 0, "只看两万以下的"); err != nil {
				t.Error(err)
			}
		},
		2: func() { try("在写结论") }}}
	reviewer := hookedReviewer{&reviewerModel{reply: reviewPass()}, func() { try("在审查") }}
	rig = newRig(t, model, rigSetup{rounds: 1, reviewer: reviewer})
	task := rig.startAndWait(t, "买哪个")
	try("结束了")
	if want := map[string]ConditionBlock{"在写结论": ConditionConcluding, "在审查": ConditionConcluding, "结束了": ConditionFinished}; !reflect.DeepEqual(blocked, want) {
		t.Errorf("没收下的原因 = %v，应为 %v", blocked, want)
	}
	if !reflect.DeepEqual(task.Conditions, []string{"只看两万以下的"}) || !slices.ContainsFunc(model.messagesOfLastRequest(), func(m brain.ChatMessage) bool {
		return strings.Contains(m.Text, "只看两万以下的")
	}) {
		t.Errorf("写结论之前收下的要用上：%+v", task)
	}
}

// 排队时补的，开查时就在问题里；别人的、空的、太长的、太多的都不收。
func TestConditionsWhileQueued(t *testing.T) {
	model := &scriptedModel{replies: []brain.ReplyDelta{search()}}
	rig := newRig(t, model, rigSetup{})
	close(rig.runner.ready) // 还没开始处理队列：任务一直排着
	ctx := t.Context()
	task, _, err := rig.runner.Start(ctx, NewTask{Person: "owner", Question: "买哪个", Depth: DepthNormal})
	if err != nil {
		t.Fatal(err)
	}
	if queued, err := rig.runner.Task(ctx, "owner", task.ID); err != nil || queued.Progress == nil || queued.Progress.Step != StepQueued {
		t.Errorf("排着的：%+v %v", queued, err)
	}
	if _, err := rig.runner.AddCondition(ctx, "someone", task.ID, "x"); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("别人的调查当成没有：%v", err)
	}
	for _, text := range []string{"  ", strings.Repeat("长", MaxConditionRunes+1)} {
		if _, err := rig.runner.AddCondition(ctx, "owner", task.ID, text); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%d 个字：%v", len([]rune(text)), err)
		}
	}
	for i := range MaxConditions + 1 {
		_, err := rig.runner.AddCondition(ctx, "owner", task.ID, "条件")
		var refused *ConditionError
		if full := errors.As(err, &refused) && refused.Block == ConditionFull; full != (i == MaxConditions) {
			t.Errorf("第 %d 个条件：%v", i+1, err)
		}
	}
	rig.runner.runTask(ctx, task.ID)
	if first := model.requestMessages()[0]; strings.Count(first[1].Text, "- 条件") != MaxConditions || len(first) != 2 {
		t.Errorf("排队时补的应在问题里，只交一遍：%+v", first)
	}
	if rig.runner.liveOf(task.ID) != nil {
		t.Error("结束以后内存里不该还留着")
	}
}
