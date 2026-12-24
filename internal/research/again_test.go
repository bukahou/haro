package research

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

// 再查一次：问题、补过的条件照旧，给它看上一次的结论（只当要核对的）；结论定下来以后写明变了什么；旧的留着、指得到新的。
func TestCheckAgain(t *testing.T) {
	model := &scriptedModel{steady: true}
	rig := newRig(t, model, rigSetup{})
	comparer := braintest.NewModel(t, braintest.Call(compareTool, map[string]any{"changes": []string{"原来 19,800 日元，现在 17,800 日元", " "}}), braintest.Reply{Err: errors.New("连不上")})
	rig.runner.agents.Comparer = &brain.Agent{Model: comparer, Instructions: "比"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go rig.runner.Run(ctx)
	first, _, err := rig.runner.Start(ctx, NewTask{Person: "主人", Question: "耳机多少钱", Conditions: []string{"只看降噪的"}, Depth: DepthNormal})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rig.runner.Again(ctx, "主人", first.ID); !errors.Is(err, ErrStillRunning) && rig.waitFinished(t, first.ID).ID == 0 {
		t.Errorf("还没查完：%v", err)
	} else if errors.Is(err, ErrStillRunning) {
		rig.waitFinished(t, first.ID)
	}
	if _, err := rig.runner.Again(ctx, "别人", first.ID); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("别人的：%v", err)
	}
	again, err := rig.runner.Again(ctx, "主人", first.ID)
	if err != nil || again.PreviousID != first.ID || again.Question != "耳机多少钱" || !slices.Equal(again.Conditions, []string{"只看降噪的"}) {
		t.Fatalf("%+v %v", again, err)
	}
	done := rig.waitFinished(t, again.ID)
	if done.Compared == nil || !slices.Equal(done.Compared.Changes, []string{"原来 19,800 日元，现在 17,800 日元"}) {
		t.Errorf("变了什么：%+v", done.Compared)
	}
	model.mu.Lock()
	asked := model.questions[len(model.questions)-1]
	model.mu.Unlock()
	if !strings.Contains(asked, "只看降噪的") || !strings.Contains(asked, scriptedConclusion) || !strings.Contains(asked, "不当依据") {
		t.Errorf("给它看上一次的结论：%s", asked)
	}
	if compared := comparer.Requests()[0].Last().Text; !strings.Contains(compared, `"before"`) || !strings.Contains(compared, scriptedConclusion) {
		t.Errorf("比的是两份结论：%s", compared)
	}
	old, err := rig.runner.Task(ctx, "主人", first.ID)
	if err != nil || old.Conclusion != scriptedConclusion || old.NextID != again.ID || old.Compared != nil {
		t.Errorf("旧的留着、指得到新的：%+v %v", old, err)
	}
	third, err := rig.runner.Again(ctx, "主人", again.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done := rig.waitFinished(t, third.ID); done.Status != StatusDone || done.Conclusion == "" || done.Compared != nil {
		t.Errorf("没比成照样有结论：%+v", done)
	}
}

// 再查一次以后只附新的那一个，写明是哪一条的再查、变了什么（别人写的字，这一轮算看过别人写的内容）；旧的当说过了。还在再查的先不提旧的，
// 再查的没查成时旧的照旧说；没比成的、没变的各有说法。
func TestBoardTellsOnlyTheRecheck(t *testing.T) {
	rig := newRig(t, &scriptedModel{}, rigSetup{})
	store, now := rig.store, t.Context()
	create := func(previous int64) int64 {
		t.Helper()
		task, err := store.Create(now, NewTask{Person: "主人", Question: "耳机多少钱", PreviousID: previous})
		if err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	finish := func(id int64, status Status, compared *Comparison) {
		t.Helper()
		conclusion := map[bool]string{true: "19,800 日元。"}[status == StatusDone]
		if compared != nil {
			if err := store.SaveComparison(now, id, *compared); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.Finish(now, id, status, conclusion, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	board := func(want ...string) brain.Briefing {
		t.Helper()
		briefing := rig.runner.Brief("主人")
		if len(briefing.Lines) != len(want) {
			t.Fatalf("应有 %d 行：%q", len(want), briefing.Lines)
		}
		for i, words := range want {
			if !strings.Contains(briefing.Lines[i], words) {
				t.Errorf("第 %d 行没写「%s」：%s", i, words, briefing.Lines[i])
			}
		}
		return briefing
	}
	first := create(0)
	finish(first, StatusDone, nil)
	board("查完了，还没告诉主人")
	second := create(first)
	board("还没查完")
	finish(second, StatusFailed, nil)
	board("#1「耳机多少钱」查完了，还没告诉主人", "（把 #1 再查一次的）没完成")
	third := create(second)
	finish(third, StatusDone, &Comparison{Changes: []string{"便宜了 2,000 日元"}})
	if briefing := board("和上次比：上次没有结论"); briefing.FromOutside {
		t.Errorf("没写变了什么：%+v", briefing)
	}
	for _, id := range []int64{first, second} {
		if old, err := store.Get(now, id); err != nil || !old.Reported {
			t.Errorf("旧的当说过了：%+v %v", old, err)
		}
	}
	fourth := create(third)
	finish(fourth, StatusDone, &Comparison{Changes: []string{"便宜了 2,000 日元"}})
	briefing := board(`便宜了 2,000 日元`)
	if !briefing.FromOutside || !strings.Contains(briefing.Lines[0], "把 #3 再查一次的") || !strings.Contains(briefing.Lines[0], "只提这一次") || strings.Contains(briefing.Lines[0], "19,800") {
		t.Errorf("%+v", briefing)
	}
	if len(briefing.Basis) != 1 || !strings.Contains(briefing.Basis[0], "便宜了 2,000 日元") || strings.Contains(briefing.Basis[0], "告诉") {
		t.Errorf("留在历史里的依据只写是什么事：%q", briefing.Basis)
	}
	briefing.Delivered()
	board()
	finish(create(fourth), StatusDone, &Comparison{Changes: []string{}})
	if briefing := board("要紧的都没变"); briefing.FromOutside {
		t.Error("没变的那句里没有别人写的字")
	}
	finish(create(5), StatusDone, nil)
	board("没比成")
}

// 问一个已经重新查过的：给最新的那次，旧的只写是哪天的、被哪个换掉了，不给旧结论；主人明说要旧的才两份都给。列最近几个时一样。
// 还在重新查、重新查了没查成的：旧的照旧给，写明。
func TestStatusOfARecheckedTask(t *testing.T) {
	rig := newRig(t, &scriptedModel{}, rigSetup{})
	store, ctx := rig.store, t.Context()
	add := func(previous int64, status Status, conclusion string, compared *Comparison) int64 {
		t.Helper()
		task, err := store.Create(ctx, NewTask{Person: "主人", Question: "耳机多少钱", PreviousID: previous})
		if err == nil && compared != nil {
			err = store.SaveComparison(ctx, task.ID, *compared)
		}
		if err == nil && status != StatusQueued {
			_, err = store.Finish(ctx, task.ID, status, conclusion, nil, "")
		}
		if err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	status := func(id int64, earlier bool) StatusReport {
		t.Helper()
		var asked *int64
		if id != 0 {
			asked = &id
		}
		report, err := rig.runner.Status(ctx, "主人", asked, earlier)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	conclusions := func(report StatusReport) (list []string) {
		for _, task := range report.Tasks {
			list = append(list, fmt.Sprintf("#%d %s", task.ID, task.Conclusion))
		}
		return list
	}
	today := brain.DateText(time.Now())
	first := add(0, StatusDone, "乐天 49,800", nil)
	add(first, StatusQueued, "", nil)
	if report := status(first, false); !slices.Equal(conclusions(report), []string{"#1 乐天 49,800"}) || !strings.Contains(report.Tasks[0].RecheckNote, "正在重新查（#2）") {
		t.Errorf("还在重新查：%+v", report)
	}
	if _, err := store.Finish(ctx, 2, StatusFailed, "", nil, "连不上"); err != nil {
		t.Fatal(err)
	}
	if report := status(first, false); !slices.Equal(conclusions(report), []string{"#1 乐天 49,800"}) || !strings.Contains(report.Tasks[0].RecheckNote, "#2") || !strings.Contains(report.Tasks[0].RecheckNote, "没查成") {
		t.Errorf("重新查了没查成：%+v", report)
	}
	add(2, StatusDone, "亚马逊 51,000", &Comparison{Changes: []string{"最便宜的换成亚马逊"}})
	report := status(first, false)
	if !slices.Equal(conclusions(report), []string{"#3 亚马逊 51,000", "#1 "}) || report.Tasks[0].Compared == nil {
		t.Errorf("先给最新的，旧的不给结论：%+v", report.Tasks)
	}
	if note := report.Tasks[1].RecheckNote; !strings.Contains(note, "#3") || !strings.Contains(note, today) {
		t.Errorf("写明旧的是哪天的、新的是哪个：%q", note)
	}
	if report := status(first, true); !slices.Equal(conclusions(report), []string{"#1 乐天 49,800", "#3 亚马逊 51,000"}) || !strings.Contains(report.Tasks[0].RecheckNote, "新的是 #3") {
		t.Errorf("明说要旧的，两份都给：%+v", report)
	}
	if report := status(3, false); !slices.Equal(conclusions(report), []string{"#3 亚马逊 51,000"}) || report.Tasks[0].RecheckNote != "" {
		t.Errorf("问的就是最新的：%+v", report)
	}
	if report := status(0, false); !slices.Equal(conclusions(report), []string{"#3 亚马逊 51,000", "#2 ", "#1 "}) || !strings.Contains(report.Tasks[2].RecheckNote, "#3") {
		t.Errorf("最近几个：%+v", report)
	}
}

// 已经在重新查的不另派一个；同时最多三件，再派的说满了。
func TestCheckAgainOnce(t *testing.T) {
	model := &scriptedModel{steady: true}
	rig := newRig(t, model, rigSetup{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go rig.runner.Run(ctx)
	first, _, err := rig.runner.Start(ctx, NewTask{Person: "主人", Question: "甲", Depth: DepthNormal})
	if err != nil {
		t.Fatal(err)
	}
	rig.waitFinished(t, first.ID)
	model.mu.Lock()
	model.gate = make(chan struct{}) // 之后的一直在查
	model.mu.Unlock()
	if _, err := rig.runner.Again(ctx, "主人", first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.runner.Again(ctx, "主人", first.ID); !errors.Is(err, ErrAlreadyAgain) {
		t.Errorf("再点一次：%v", err)
	}
	for _, question := range []string{"乙", "丙"} {
		if _, _, err := rig.runner.Start(ctx, NewTask{Person: "主人", Question: question, Depth: DepthNormal}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rig.runner.Again(ctx, "主人", first.ID); !errors.Is(err, ErrBusy) {
		t.Errorf("满了：%v", err)
	}
}

// 分享的一份：去掉说到主人的地方，写一次、之后照用；多写了数字的、没写成的给原来的，写明没去掉过；没有结论的不给。
func TestShare(t *testing.T) {
	rig := newRig(t, &scriptedModel{}, rigSetup{})
	store := rig.store
	const conclusion = "离你家走路五分钟的甲店最便宜，17,800 日元。"
	task, err := store.Create(t.Context(), NewTask{Person: "主人", Question: "我家附近哪里买耳机便宜"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rig.runner.Share(t.Context(), "主人", task.ID); !errors.Is(err, ErrNoConclusion) {
		t.Errorf("还没查完：%v", err)
	}
	if _, err := store.Finish(t.Context(), task.ID, StatusDone, conclusion, []string{"https://a.example/1"}, ""); err != nil {
		t.Fatal(err)
	}
	sharer := braintest.NewModel(t, braintest.Reply{Err: errors.New("连不上")}, braintest.Call(shareTool, map[string]any{"title": "哪里买耳机便宜", "conclusion": "甲店最便宜，16,800 日元。"}),
		braintest.Call(shareTool, map[string]any{"title": "哪里买耳机便宜", "conclusion": "甲店最便宜，17,800 日元。"}))
	rig.runner.agents.Sharer = &brain.Agent{Model: sharer, Instructions: "写"}
	for _, why := range []string{"没写成", "数字不一样"} {
		if shared, err := rig.runner.Share(t.Context(), "主人", task.ID); err != nil || shared.Cleaned || shared.Conclusion != conclusion || shared.Title != task.Question {
			t.Errorf("%s：%+v %v", why, shared, err)
		}
	}
	for range 2 {
		if shared, err := rig.runner.Share(t.Context(), "主人", task.ID); err != nil || !shared.Cleaned || shared.Title != "哪里买耳机便宜" || shared.Conclusion != "甲店最便宜，17,800 日元。" {
			t.Errorf("%+v %v", shared, err)
		}
	}
	if asked := len(sharer.Requests()); asked != 3 {
		t.Errorf("写好了就照用：请了模型 %d 次", asked)
	}
	if _, err := rig.runner.Share(t.Context(), "别人", task.ID); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("别人的：%v", err)
	}
}

// 按文字找：问题、补的条件、结论里有的都算，新的在前；别人的找不到，通配符照字面。
func TestSearchTasks(t *testing.T) {
	rig := newRig(t, &scriptedModel{}, rigSetup{})
	add := func(person, question, conclusion string, conditions ...string) int64 {
		task, err := rig.store.Create(t.Context(), NewTask{Person: person, Question: question, Conditions: conditions})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rig.store.Finish(t.Context(), task.ID, StatusDone, conclusion, nil, ""); err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	a, b, c := add("主人", "Headphone 推荐", "甲"), add("主人", "别的", "也说到 headphone"), add("主人", "100% 棉", "乙", "只看 headphone 的")
	add("别人", "headphone", "")
	for query, want := range map[string][]int64{"HEADPHONE": {c, b, a}, "100%": {c}, "%": {c}, "没有": nil} {
		found, err := rig.runner.Search(t.Context(), "主人", query, 10)
		var ids []int64
		for _, task := range found {
			ids = append(ids, task.ID)
		}
		if err != nil || !slices.Equal(ids, want) {
			t.Errorf("%s：%v %v，应是 %v", query, ids, err, want)
		}
	}
}
