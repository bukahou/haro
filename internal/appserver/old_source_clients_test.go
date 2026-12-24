package appserver

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/research"
)

// oldSourcesGolden 是有出处、调查进度之前的那一版程序对同样的问法给的（编号、时刻换成了占位）。
const oldSourcesGolden = "testdata/old-clients-0.29a.json"

// 没写认得出处的客户端：引用了资料的几轮（平常的、换过的、旧版本）、流、搜索，和调查的清单，都和那一版的程序给的一样，只许多出字段；
// 对话那几样，除了后来不分客户端都给的 tier、tier_label、attachments、files、about、remembering，连字段都不多。
func TestOldClientsDoNotSeeSources(t *testing.T) {
	data, err := os.ReadFile(oldSourcesGolden)
	if err != nil {
		t.Fatal(err)
	}
	var golden, got map[string]any
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(mustJSON(oldSourceAnswers(t))), &got)
	if where := firstDifference(golden, got, ""); where != "" {
		t.Errorf("旧的客户端看到的变了：%s", where)
	}
	dropFields(got, "tier", "tier_label", "attachments", "files", "about", "remembering")
	for name := range golden {
		if name != "tasks" && name != "running_task" && mustJSON(golden[name]) != mustJSON(got[name]) {
			t.Errorf("%s：多了字段：%s", name, mustJSON(got[name]))
		}
	}
}

// dropFields 去掉 value 里各层的这几个字段。
func dropFields(value any, fields ...string) {
	switch value := value.(type) {
	case map[string]any:
		for _, field := range fields {
			delete(value, field)
		}
		for _, inner := range value {
			dropFields(inner, fields...)
		}
	case []any:
		for _, inner := range value {
			dropFields(inner, fields...)
		}
	}
}

// oldTasks 是那一版也有的几个调查。
func oldTasks() []research.Task {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	return []research.Task{
		{ID: 2, Question: "还在查的", Status: research.StatusRunning, CreatedAt: at},
		{ID: 1, Question: "查完的", Status: research.StatusDone, Conclusion: "甲好。", Sources: []string{"https://a.example/1"}, CreatedAt: at},
	}
}

// oldSourceAnswers 聊几句（回答里引用了资料）再照旧的写法问一遍。
func oldSourceAnswers(t *testing.T) map[string]any {
	t.Helper()
	desk := newDesk(oldTasks())
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t, citedReply("旧的。"), citedReply("第二句的回答。"), citedReply("新的回答。"))}, nil,
		func(options *Options) { options.Research = desk })
	ask := func(method, path, body string) any {
		t.Helper()
		status, answer := f.call(t, method, path, f.adminKey.AccessToken, body)
		if status >= 300 {
			t.Fatalf("%s：%d %v", path, status, answer)
		}
		return steady(answer)
	}
	base := "/api/v1/conversations/" + ask0(t, f, "/api/v1/conversations")
	answers := map[string]any{}
	post := func(path, body string) any {
		t.Helper()
		status, events := f.events(t, base+path, f.adminKey.AccessToken, body)
		if status != 200 {
			t.Fatalf("%s：%d %v", path, status, events)
		}
		return steady(events)
	}
	answers["stream"] = post("/messages?blocks=change_todo", `{"text":"第一句"}`)
	post("/messages", `{"text":"第二句"}`)
	post("/turns/2/regenerate", "")
	answers["turns"] = ask("GET", base+"/turns", "")
	answers["turns_change"] = ask("GET", base+"/turns?blocks=change&blocks=change_todo", "")
	answers["versions"] = ask("GET", base+"/turns/2/versions", "")
	answers["running_task"] = ask("GET", "/api/v1/research/tasks/2", "")
	status, _, body := f.raw(t, "GET", "/api/v1/research/tasks", "", nil)
	var tasks any
	if err := json.Unmarshal(body, &tasks); err != nil || status != 200 {
		t.Fatalf("%d %s", status, body)
	}
	answers["tasks"] = steady(tasks)
	return answers
}

func ask0(t *testing.T, f fixture, path string) string {
	t.Helper()
	status, created := f.call(t, "POST", path, f.adminKey.AccessToken, `{}`)
	if status != 201 {
		t.Fatalf("%d %v", status, created)
	}
	return created["conversation_id"].(string)
}

// deskReads 是调查桌里只看的那几样。
type deskReads struct{ tasks []research.Task }

func (d *deskReads) Running(context.Context, string) (int, error) { return 1, nil }

func (d *deskReads) Tasks(context.Context, string, int) ([]research.Task, error) { return d.tasks, nil }

func (d *deskReads) Task(_ context.Context, _ string, id int64) (research.Task, error) {
	for _, task := range d.tasks {
		if task.ID == id {
			return task, nil
		}
	}
	return research.Task{}, research.ErrTaskNotFound
}
