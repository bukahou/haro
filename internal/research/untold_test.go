package research

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 查完了、还没来得及告诉主人服务端就重启的：启动以后交一次，告诉成了就不再交；这次不接着查的也交，主人取消的不交。说出来了的不再附在
// 任务板上，只响了一声的还附着；派它那一轮的语言、要不要马上说都留着。
func TestUntoldTasksAreHandedAgainAfterARestart(t *testing.T) {
	ctx, store := t.Context(), openTestStore(t).(*sqliteTaskStore)
	create := func(task NewTask) int64 {
		task.Person = "主人"
		created, err := store.Create(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	finish := func(id int64, status Status) {
		if ok, err := store.Finish(ctx, id, status, "结论", nil, ""); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	aloud := create(NewTask{Question: "说出来的", TellAloud: true, Language: "ja", FromOutside: true})
	chimed, cancelled, old := create(NewTask{Question: "响一声的"}), create(NewTask{Question: "不查了"}), create(NewTask{Question: "很久以前派的"})
	finish(aloud, StatusDone)
	finish(chimed, StatusFailed)
	finish(cancelled, StatusCancelled)
	if _, err := store.db.Exec(`UPDATE research_tasks SET created_at = 1 WHERE id = ?`, old); err != nil {
		t.Fatal(err)
	}
	start := func() (*Runner, chan Task, func()) {
		runner := newTestRunner(t, store, &scriptedModel{}, &fakeSearcher{}, &fakeBudget{}, rigSetup{})
		handed := make(chan Task, 10)
		runner.OnFinished(func(task Task) { handed <- task })
		runCtx, stop := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() { defer close(stopped); runner.Run(runCtx) }()
		return runner, handed, func() { stop(); <-stopped }
	}
	collect := func(handed chan Task) (ids []int64, tasks map[int64]Task) {
		tasks = map[int64]Task{}
		for {
			select {
			case task := <-handed:
				ids, tasks[task.ID] = append(ids, task.ID), task
			case <-time.After(150 * time.Millisecond):
				slices.Sort(ids)
				return ids, tasks
			}
		}
	}
	_, handed, stop := start()
	ids, tasks := collect(handed)
	if !slices.Equal(ids, []int64{aloud, chimed, old}) || !tasks[aloud].TellAloud || tasks[aloud].Language != "ja" || !tasks[aloud].FromOutside || tasks[chimed].TellAloud {
		t.Fatalf("启动以后各交一次：%v %+v", ids, tasks[aloud])
	}
	stop() // 都还没告诉成就又重启了
	runner, handed, stop := start()
	defer stop()
	if ids, _ = collect(handed); len(ids) != 3 {
		t.Fatalf("还没告诉的再交：%v", ids)
	}
	runner.Told(aloud, true)
	runner.Told(chimed, false)
	if left, err := store.Untold(ctx); err != nil || len(left) != 1 || left[0].ID != old {
		t.Errorf("告诉成了的不再交：%+v %v", left, err)
	}
	if board, _ := store.Board(ctx, "主人"); len(board) != 2 || board[0].ID != chimed {
		t.Errorf("说出来了的不再附在任务板上：%+v", board)
	}
	var reported []int64
	runner.OnReported(func(person string, ids []int64) { reported = append(reported, ids...) })
	briefing := runner.Brief("主人")
	briefing.Delivered()
	if !slices.Equal(reported, []int64{chimed, old}) {
		t.Errorf("在对话里说过了的：%v", reported)
	}
}

// 派的那一轮看得到别人写的内容、用的什么语言，由 Start 照那一轮记下。
func TestStartRemembersTheTurn(t *testing.T) {
	store := openTestStore(t)
	runner := newTestRunner(t, store, &scriptedModel{}, &fakeSearcher{}, &fakeBudget{}, rigSetup{})
	close(runner.ready)
	for _, outside := range []bool{false, true} {
		ctx := brain.WithLanguage(brain.WithTurnGuard(t.Context(), brain.NewTurnGuard(outside)), "en")
		task, _, err := runner.Start(ctx, NewTask{Person: "主人", Question: "x", TellAloud: true})
		if err != nil || task.FromOutside != outside || task.Language != "en" || !task.TellAloud {
			t.Errorf("看得到别人写的内容 = %v：%+v %v", outside, task, err)
		}
	}
}
