package research

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 仔细的那种：谁查、谁写、谁核对，花费算哪一档，不给用时怎么办，中途改查法，前面查到的收起来，重启后接着写。

// tierRecorder 记下每次请求算哪一档。
type tierRecorder struct {
	brain.ChatModel
	mu    sync.Mutex
	tiers []brain.AnswerTier
}

func (m *tierRecorder) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	m.mu.Lock()
	m.tiers = append(m.tiers, brain.TierFrom(ctx))
	m.mu.Unlock()
	return m.ChatModel.StreamReply(ctx, request)
}

// fakeGate 是难题那一档的门；err 不为 nil 时不给用。
type fakeGate struct {
	mu    sync.Mutex
	err   error
	asked int
	after int // 问过这么多次以后才用 err
}

func (g *fakeGate) AllowHard(context.Context, string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.asked++; g.asked > g.after {
		return g.err
	}
	return nil
}

var overHard = &brain.TierError{Block: brain.TierBudgetReached, Values: map[string]string{"spent": "12010", "limit": "12000", brain.PhraseCurrency: "JPY"}}

type carefulRig struct {
	*researchRig
	cheap            *scriptedModel
	writer, reviewer *reviewerModel
	tiers            *tierRecorder
	gate             *fakeGate
}

func newCarefulRig(t *testing.T, cheap *scriptedModel, limits Limits) *carefulRig {
	t.Helper()
	rig := &carefulRig{cheap: cheap, writer: &reviewerModel{reply: submit("更强的模型写的结论。", "https://example.com/a")},
		reviewer: &reviewerModel{reply: call("submit_review", map[string]any{"verdict": "pass"})}, gate: &fakeGate{}, tiers: &tierRecorder{ChatModel: cheap}}
	rig.researchRig = newRig(t, rig.tiers, rigSetup{})
	rig.offer(t, rig.runner, limits)
	return rig
}

func (rig *carefulRig) offer(t *testing.T, runner *Runner, limits Limits) {
	t.Helper()
	if err := runner.OfferCareful(Careful{Gate: rig.gate, Limits: limits,
		Investigator: brain.Agent{Name: "仔细调查", Model: rig.tiers, Instructions: "（仔细的）", MaxSteps: 40},
		Writer:       brain.Agent{Name: "写结论", Model: rig.writer, Instructions: "（写结论的）", MaxSteps: 1},
		Reviewer:     brain.Agent{Name: "核对", Model: rig.reviewer, Instructions: "（核对的）", MaxSteps: 1, Timeout: 5 * time.Second}}); err != nil {
		t.Fatal(err)
	}
}

func (rig *carefulRig) careful(t *testing.T) Task {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rig.run(ctx)
	task, _, err := rig.runner.Start(ctx, NewTask{Person: "主人", Question: "A 和 B 哪个好", Depth: DepthCareful})
	if err != nil {
		t.Fatal(err)
	}
	return rig.waitFinished(t, task.ID)
}

var (
	searchA = call("search_web", map[string]any{"query": "A"})
	readA   = call("read_pages", map[string]any{"urls": []any{"https://example.com/a"}})
)

// 便宜的模型查、交要点，更强的模型只看问题、要点和资料写结论，再由更强的模型核对；整个任务的花费都算难题，资料用完就清。
func TestCarefulIsWrittenAndCheckedByStrongerModel(t *testing.T) {
	rig := newCarefulRig(t, &scriptedModel{replies: []brain.ReplyDelta{searchA, readA, submit("要点：A 便宜")}}, DefaultCarefulLimits)
	task := rig.careful(t)
	if task.Status != StatusDone || task.Conclusion != "更强的模型写的结论。" || task.StopReason != "" || task.Depth != DepthCareful ||
		len(task.Sources) != 1 || task.Sources[0] != "https://example.com/a" {
		t.Fatalf("%+v", task)
	}
	var material writerMaterial
	if err := json.Unmarshal([]byte(rig.writer.seen()[0].Messages[1].Text), &material); err != nil {
		t.Fatal(err)
	}
	if material.Findings != "要点：A 便宜" || !strings.Contains(material.Question, "A 和 B 哪个好") || len(material.Sources) != 1 || material.Sources[0].From != fromPage {
		t.Errorf("交给写结论的：%+v", material)
	}
	if len(rig.reviewer.seen()) != 1 || !strings.Contains(rig.reviewer.seen()[0].Messages[1].Text, "更强的模型写的结论") {
		t.Errorf("核对的是它写的结论：%+v", rig.reviewer.seen())
	}
	if rig.cheap.seen[0][0].Text != "（仔细的）" {
		t.Errorf("查资料的要用仔细的那份说明：%q", rig.cheap.seen[0][0].Text)
	}
	for i, tier := range rig.tiers.tiers {
		if tier != brain.TierHard {
			t.Errorf("第 %d 次请求没算难题：%s", i+1, tier)
		}
	}
	if notes, err := rig.store.Notes(t.Context(), task.ID); err != nil || len(notes) != 0 {
		t.Errorf("查完了资料要清掉：%+v %v", notes, err)
	}
}

// 核对出疑点：便宜的补查，更强的按疑点和新查到的改，交一份完整的；没补查成也由它改。
func TestCarefulDoubtsAreFixedByWriter(t *testing.T) {
	doubts := call("submit_review", map[string]any{"verdict": "doubts", "doubts": []any{map[string]any{"claim": "A 便宜", "kind": "unsupported", "evidence": "没写"}}})
	for name, broken := range map[string]map[int]error{"补查到了": nil, "没补查成": {3: errors.New("出错")}} {
		rig := newCarefulRig(t, &scriptedModel{replies: []brain.ReplyDelta{searchA, submit("要点"), readA, submit("补查：是 90 元")}, failures: broken}, DefaultCarefulLimits)
		rig.reviewer.reply = doubts
		task := rig.careful(t)
		if task.Status != StatusDone || len(rig.writer.seen()) != 2 {
			t.Fatalf("%s：要改一次：%+v，写了 %d 次", name, task, len(rig.writer.seen()))
		}
		again := rig.writer.seen()[1].Messages
		asked := again[len(again)-1].Text
		if !strings.Contains(asked, "A 便宜") || strings.Contains(asked, "补查：是 90 元") != (broken == nil) || strings.Contains(asked, `"new_sources":`) != (broken == nil) {
			t.Errorf("%s：改结论时交给它的：%s", name, asked)
		}
		if messages := rig.cheap.requestMessages()[2]; !strings.Contains(messages[len(messages)-1].Text, "更强的模型写的结论") {
			t.Errorf("%s：补查时要看得到结论：%+v", name, messages[len(messages)-1])
		}
	}
}

// 不给用时：派不出去、改不成，照实说，⛔ 不悄悄派成普通的；查到一半到了上限就停下，用查到的写，记成部分、写明原因和谁写的。
func TestCarefulRefused(t *testing.T) {
	rig := newCarefulRig(t, &scriptedModel{replies: []brain.ReplyDelta{searchA}}, DefaultCarefulLimits)
	rig.gate.err = &brain.TierError{Block: brain.TierAdminOnly}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rig.run(ctx)
	_, _, err := rig.runner.Start(ctx, NewTask{Person: "客人", Question: "x", Depth: DepthCareful})
	var refused *DepthError
	var blocked *brain.TierError
	if !errors.As(err, &refused) || !errors.As(err, &blocked) || !strings.Contains(err.Error(), "只有管理员") || !strings.Contains(err.Error(), "不要自己换") {
		t.Fatalf("不是管理员：%v", err)
	}
	if active, _ := rig.store.Active(ctx); len(active) != 0 {
		t.Errorf("没派出去就不能有任务：%+v", active)
	}
	rig.gate.err, rig.gate.after = overHard, rig.gate.asked+2 // 派出、第一轮放行，第二轮起到上限
	task, _, err := rig.runner.Start(ctx, NewTask{Person: "主人", Question: "x", Depth: DepthCareful})
	if err != nil {
		t.Fatal(err)
	}
	task = rig.waitFinished(t, task.ID)
	if task.Status != StatusPartial || task.Conclusion != limitConclusion || !strings.Contains(task.StopReason, "12,000") && !strings.Contains(task.StopReason, "12000") ||
		!strings.Contains(task.StopReason, "查资料的模型写的") || len(rig.writer.seen()) != 0 {
		t.Errorf("查到一半到上限：%+v，更强的模型写了 %d 次", task, len(rig.writer.seen()))
	}
}

// 更强的模型没写成：用查到的资料由平时的写，照实写明；不整个作废。
func TestCarefulWriterFailureIsTold(t *testing.T) {
	rig := newCarefulRig(t, &scriptedModel{replies: []brain.ReplyDelta{searchA, submit("要点")}}, DefaultCarefulLimits)
	rig.writer.err = brain.ErrModelUnavailable
	task := rig.careful(t)
	if task.Status != StatusPartial || task.Conclusion != limitConclusion || !strings.Contains(task.StopReason, "更强的模型没写成结论") {
		t.Errorf("%+v", task)
	}
}

// 在查的时候从普通改成仔细：查到的留着、上限跟着换，结论由更强的写；开始写结论以后改不了；改回普通也行。
func TestChangeDepthWhileSearching(t *testing.T) {
	cheap := &scriptedModel{replies: []brain.ReplyDelta{searchA, searchA, submit("要点")}, onRequest: map[int]func(){}}
	rig := newCarefulRig(t, cheap, DefaultCarefulLimits)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ids := make(chan int64, 1)
	var late error
	cheap.onRequest[1] = func() {
		if task, err := rig.runner.ChangeDepth(ctx, "主人", <-ids, DepthCareful); err != nil || task.Depth != DepthCareful {
			t.Errorf("在查的时候能改：%+v %v", task, err)
		}
	}
	rig.writer.hang = true
	rig.run(ctx)
	task, _, err := rig.runner.Start(ctx, NewTask{Person: "主人", Question: "A 和 B 哪个好", Depth: DepthNormal})
	if err != nil {
		t.Fatal(err)
	}
	ids <- task.ID
	for deadline := time.Now().Add(5 * time.Second); len(rig.writer.seen()) == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	_, late = rig.runner.ChangeDepth(ctx, "主人", task.ID, DepthNormal)
	var tooLate *DepthLateError
	if !errors.As(late, &tooLate) || tooLate.Block != ConditionConcluding {
		t.Errorf("开始写结论以后改不了：%v", late)
	}
	second := cheap.requestMessages()[1]
	if last := second[len(second)-1].Text; !strings.Contains(last, "仔细查") || !strings.Contains(last, "20 次") {
		t.Errorf("要告诉查资料的模型新的上限：%q", last)
	}
	if rig.tiers.tiers[0] != brain.TierDaily || rig.tiers.tiers[1] != brain.TierHard {
		t.Errorf("改了以后才算难题：%v", rig.tiers.tiers)
	}
}

// 交结论的同时改成了仔细的：那份不收，接着查；改回普通的照普通的上限收尾，由查资料的模型写。
func TestChangeDepthAsItConcludes(t *testing.T) {
	cheap := &scriptedModel{replies: []brain.ReplyDelta{searchA, submit("草稿"), searchA, submit("要点")}, onRequest: map[int]func(){}}
	rig := newCarefulRig(t, cheap, DefaultCarefulLimits)
	cheap.onRequest[2] = func() {
		if _, err := rig.runner.ChangeDepth(context.Background(), "主人", 0, DepthCareful); err != nil {
			t.Error(err)
		}
	}
	if task := rig.research(t, "x"); task.Conclusion != "更强的模型写的结论。" || cheap.requests != 4 {
		t.Errorf("%+v，查了 %d 步", task, cheap.requests)
	}
	back := &scriptedModel{repeat: &searchA, onRequest: map[int]func(){}}
	rig = newCarefulRig(t, back, DefaultCarefulLimits)
	back.onRequest[7] = func() {
		if _, err := rig.runner.ChangeDepth(context.Background(), "主人", 0, DepthNormal); err != nil {
			t.Error(err)
		}
	}
	if task := rig.careful(t); task.Status != StatusPartial || task.Conclusion != limitConclusion || task.Depth != DepthNormal || len(rig.writer.seen()) != 0 {
		t.Errorf("改回普通的：%+v", task)
	}
}

// 查得多了：前面查到的收起来接着查，思考一起去掉；写结论的模型照样看得到全文。
func TestCarefulCollapsesOldResults(t *testing.T) {
	long := strings.Repeat("字", 1500)
	rig := newCarefulRig(t, nil, DefaultCarefulLimits)
	cheap := &scriptedModel{replies: []brain.ReplyDelta{searchA, readA}, repeat: &searchA}
	limits := DefaultCarefulLimits
	limits.slimAtTokens, limits.MaxSearches = 1000, 12 // 假的模型每次都报 1000
	rig = newCarefulRig(t, cheap, limits)
	rig.searcher.pages = map[string]string{"https://example.com/a": long}
	cheap.replies = append(cheap.replies, searchA, searchA, searchA, searchA, searchA, searchA, searchA, submit("要点"))
	if task := rig.careful(t); task.Status != StatusDone {
		t.Fatalf("%+v", task)
	}
	last := cheap.messagesOfLastRequest()
	var page string
	for _, message := range last {
		if message.ToolName == "read_pages" {
			page = message.Text
		}
	}
	if strings.Contains(page, long) || !strings.Contains(page, "https://example.com/a") || !strings.Contains(page, "收起来") {
		t.Errorf("前面读到的要收起来：%s", page)
	}
	if recent := last[len(last)-1].Text; strings.Contains(recent, "收起来") {
		t.Errorf("最近的照原样：%s", recent)
	}
	if !strings.Contains(rig.writer.seen()[0].Messages[1].Text, long) {
		t.Error("写结论的模型要看得到全文")
	}
}

// 服务端重启：查到的资料还在，用它写结论，不再作废；普通的由查资料的模型写，仔细的由更强的写。重启太多次、派出太久的不再接。
func TestRestartConcludesFromSavedNotes(t *testing.T) {
	for _, depth := range Depths {
		hanging := &scriptedModel{replies: []brain.ReplyDelta{searchA, readA}, hang: true, entered: make(chan struct{}, 8)}
		rig := newCarefulRig(t, hanging, DefaultCarefulLimits)
		ctx, cancel := context.WithCancel(context.Background())
		stopped := rig.run(ctx)
		task, _, err := rig.runner.Start(brain.WithPrivateLog(ctx), NewTask{Person: "主人", Question: "A 和 B 哪个好", Depth: depth})
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			waitEntered(t, hanging.entered)
		}
		cancel()
		<-stopped
		if notes, err := rig.store.Notes(t.Context(), task.ID); err != nil || len(notes) != 1 || notes[0].Content == "" {
			t.Fatalf("查到的要存着：%+v %v", notes, err)
		}
		after := &scriptedModel{}
		rig.cheap, rig.tiers = after, &tierRecorder{ChatModel: after}
		restarted := newTestRunner(t, rig.store, rig.tiers, rig.searcher, rig.budget, rigSetup{})
		rig.offer(t, restarted, DefaultCarefulLimits)
		restarted.OnFinished(func(task Task) { rig.finished <- task })
		ctx2, cancel2 := context.WithCancel(context.Background())
		searched, _ := rig.searcher.counts()
		go restarted.Run(ctx2)
		done := rig.waitFinished(t, task.ID)
		cancel2()
		if done.Status != StatusPartial || !strings.Contains(done.StopReason, "重启") || !done.Private || len(done.Sources) != 1 {
			t.Errorf("%s：%+v", depth, done)
		}
		if again, _ := rig.searcher.counts(); again != searched {
			t.Errorf("%s：不接着搜：%d → %d", depth, searched, again)
		}
		if depth == DepthCareful {
			if done.Conclusion != "更强的模型写的结论。" || after.requests != 0 {
				t.Errorf("仔细的由更强的写：%+v，便宜的请求了 %d 次", done, after.requests)
			}
		} else if done.Conclusion != limitConclusion || after.requests != 1 || !strings.Contains(after.questions[0], "已经查到的资料") || !strings.Contains(after.questions[0], "https://example.com/a") {
			t.Errorf("普通的：%+v，请求 %d 次 %v", done, after.requests, after.questions)
		}
		if notes, _ := rig.store.Notes(t.Context(), task.ID); len(notes) != 0 {
			t.Errorf("写完了要清掉：%+v", notes)
		}
	}
}

func TestResumeActiveIsBounded(t *testing.T) {
	store := openTestStore(t).(*sqliteTaskStore)
	ctx := t.Context()
	fresh, err := store.Create(ctx, NewTask{Person: "主人", Question: "刚派的"})
	if err != nil {
		t.Fatal(err)
	}
	old, err := store.Create(ctx, NewTask{Person: "主人", Question: "很久以前派的"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE research_tasks SET created_at = ? WHERE id = ?`, time.Now().Add(-25*time.Hour).Unix(), old.ID); err != nil {
		t.Fatal(err)
	}
	for i := range maxRestarts + 1 {
		_, _ = store.MarkRunning(ctx, fresh.ID)
		resumed, interrupted, err := store.ResumeActive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if again := len(resumed) == 1 && resumed[0].ID == fresh.ID && resumed[0].Status == StatusQueued; again != (i < maxRestarts) {
			t.Errorf("第 %d 次重启：接上的 %+v，中断 %d", i+1, resumed, interrupted)
		}
	}
	for _, id := range []int64{fresh.ID, old.ID} {
		if task, _ := store.Get(ctx, id); task.Status != StatusInterrupted {
			t.Errorf("%+v", task)
		}
	}
}

// 资料有上限；任务一结束就清掉，不管怎么结束的：查完、取消、更早的版本直接改状态、删账号；结束以后再存的不收。
func TestNotesAreBoundedAndCleared(t *testing.T) {
	store := openTestStore(t).(*sqliteTaskStore)
	ctx := t.Context()
	ends := map[string]func(Task) error{
		"查完": func(task Task) error { _, err := store.Finish(ctx, task.ID, StatusDone, "x", nil, ""); return err },
		"旧版标成被中断": func(Task) error {
			_, err := store.db.ExecContext(ctx, `UPDATE research_tasks SET status = 'interrupted' WHERE status IN ('queued', 'running')`)
			return err
		},
		"删账号": func(task Task) error { return store.ErasePerson(ctx, task.Person) },
	}
	for name, end := range ends {
		task, err := store.Create(ctx, NewTask{Person: "主人", Question: name})
		if err != nil {
			t.Fatal(err)
		}
		var notes []Note
		for i := range maxNotes + 20 {
			notes = append(notes, Note{URL: "https://example.com/" + strings.Repeat("a", i+1), Title: "t"})
		}
		if err := store.SaveNotes(ctx, task.ID, notes); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveNotes(ctx, task.ID, []Note{{URL: "https://example.com/a#top", Title: "t", Content: "读到的"}}); err != nil {
			t.Fatal(err)
		}
		saved, err := store.Notes(ctx, task.ID)
		if err != nil || len(saved) != maxNotes || saved[0].Content != "读到的" {
			t.Fatalf("%s：存了 %d 份 %v", name, len(saved), err)
		}
		if err := end(task); err != nil {
			t.Fatal(err)
		}
		_ = store.SaveNotes(ctx, task.ID, notes[:1])
		var left int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM research_notes`).Scan(&left); err != nil || left != 0 {
			t.Errorf("%s：还剩 %d 份 %v", name, left, err)
		}
	}
}
