package appserver

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/research"
)

// 再查一次、和上次比、搜、分享：按钮只在查完的上面有；查不了的写明原因；分享的是标题、结论、出处，没能去掉说到主人的地方时提醒。
func TestResearchAgainAndShare(t *testing.T) {
	done := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	desk := newDesk([]research.Task{
		{ID: 3, Question: "耳机多少钱", Status: research.StatusDone, Conclusion: "现在 17,800 日元。", PreviousID: 1, Compared: &research.Comparison{Changes: []string{"便宜了 2,000 日元"}}, CreatedAt: done.AddDate(0, 0, 9)},
		{ID: 2, Question: "在查的", Status: research.StatusRunning, CreatedAt: done},
		{ID: 1, Question: "耳机多少钱", Status: research.StatusDone, Conclusion: "19,800 日元。", Sources: []string{"https://a.example/1"}, NextID: 3, CreatedAt: done}})
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) {
		options.Research, options.Phrases = desk, phrasesAt(t, func() time.Time { return done })
	})
	call := func(method, path string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/research/tasks/"+path, f.adminKey.AccessToken, "")
	}
	_, old := call("GET", "1")
	if mustJSON(old["again"]) != `{"available":true,"reason":null}` || old["next_task_id"] != float64(3) || old["previous_task_id"] != nil || old["comparison"] != nil {
		t.Errorf("旧的 = %s", mustJSON(old))
	}
	if _, running := call("GET", "2"); running["again"] != nil {
		t.Errorf("在查的没有再查一次：%s", mustJSON(running["again"]))
	}
	if _, compared := call("GET", "3"); compared["previous_task_id"] != float64(1) || mustJSON(compared["comparison"]) != `{"changes":["便宜了 2,000 日元"],"note":null,"title":"和 12月1日那次比"}` {
		t.Errorf("再查的 = %s", mustJSON(compared))
	}
	desk.tasks[0].Compared.Changes = nil
	if _, same := call("GET", "3"); mustJSON(same["comparison"]) != `{"changes":[],"note":"要紧的都没变","title":"和 12月1日那次比"}` {
		t.Errorf("没变的 = %s", mustJSON(same["comparison"]))
	}
	desk.tasks[0].Compared = nil
	if _, failed := call("GET", "3"); mustJSON(failed["comparison"]) != `{"changes":[],"note":"这次没比成，不知道变没变：和上次的结论自己对一下。","title":"和 12月1日那次比"}` {
		t.Errorf("没比成的 = %s", mustJSON(failed["comparison"]))
	}
	noon := time.Date(2026, 12, 1, 12, 28, 0, 0, time.Local)
	desk.tasks[2].CreatedAt, desk.tasks[0].CreatedAt = noon, noon.Add(time.Hour)
	if _, same := call("GET", "3"); mustJSON(same["comparison"].(map[string]any)["title"]) != `"和 12月1日 12:28 那次比"` {
		t.Errorf("同一天查的两次写到几点：%s", mustJSON(same["comparison"]))
	}
	today := time.Now().Truncate(time.Minute)
	desk.tasks[2].CreatedAt, desk.tasks[0].CreatedAt = today, today
	if _, same := call("GET", "3"); mustJSON(same["comparison"].(map[string]any)["title"]) != `"和今天 `+today.Format("15:04")+` 那次比"` {
		t.Errorf("今天查的写今天几点：%s", mustJSON(same["comparison"]))
	}
	desk.tasks[2].Conclusion = ""
	if _, nothing := call("GET", "3"); nothing["comparison"] != nil {
		t.Errorf("上次没有结论，没得比：%s", mustJSON(nothing["comparison"]))
	}
	desk.tasks[2].Conclusion = "19,800 日元。"
	if status, again := call("POST", "1/again"); status != 201 || again["task_id"] != float64(9) || again["previous_task_id"] != float64(1) || again["status"] != "queued" {
		t.Errorf("再查一次：%d %s", status, mustJSON(again))
	}
	if status, _ := call("POST", "8/again"); status != 404 {
		t.Errorf("没有的：%d", status)
	}
	if status, refused := call("POST", "2/again"); status != 409 || refused["detail"] != "这个还没查完，查完再重新查。" {
		t.Errorf("还没查完：%d %v", status, refused)
	}
	for refuse, said := range map[error]string{research.ErrAlreadyAgain: "已经在重新查了。", research.ErrBusy: "同时最多查 3 件：等有一件查完再来。"} {
		desk.refuse = refuse
		if status, refused := call("POST", "1/again"); status != 409 || refused["detail"] != said {
			t.Errorf("%v：%d %v", refuse, status, refused)
		}
	}
	desk.refuse = nil
	if status, shared := call("POST", "1/share"); status != 200 || shared["text"] != "标题\n\n结论。\n\n出处：\n- 甲的价格 https://a.example/1" || shared["note"] != nil {
		t.Errorf("分享：%d %s", status, mustJSON(shared))
	}
	desk.refuse = research.ErrBusy // 借它当「没能去掉」
	if _, shared := call("POST", "1/share"); shared["note"] != "没能去掉说到你的地方，发之前自己看一眼。" {
		t.Errorf("没能去掉的要提醒：%s", mustJSON(shared))
	}
	if status, refused := call("POST", "2/share"); status != 409 || refused["detail"] != "这个调查没有结论，没有能分享的。" {
		t.Errorf("没有结论：%d %v", status, refused)
	}
	found := f.list(t, "/api/v1/research/tasks?q=%E8%80%B3%E6%9C%BA", "zh")
	var ids []float64
	for _, task := range found {
		ids = append(ids, task["task_id"].(float64))
	}
	if !slices.Equal(ids, []float64{3, 1}) {
		t.Errorf("按字找：%v", ids)
	}
	if _, config := f.call(t, "GET", "/api/v1/client-config", "", ""); config["limits"].(map[string]any)["research_max_running"] != float64(research.MaxRunning) {
		t.Errorf("同时最多几件：%s", strings.TrimSpace(mustJSON(config["limits"])))
	}
}
