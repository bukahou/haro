package appserver

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/tools"
)

// oldClientsGolden 是 0.27.0 那一版的程序对同样的问法给的（编号、时刻换成了占位）。
const oldClientsGolden = "testdata/old-clients-0.27.json"

// 照 0.27.0 和更早的写法来问（没写 blocks=change_todo、没写 kind=todo、没要手机清单里的要办的），主人有要办的也看不出来：流里、历史里、搜到的、
// 最近的改动、手机的提醒清单都和那一版的程序给的一样，只许多出字段。
func TestOldClientsNeverSeeTodos(t *testing.T) {
	data, err := os.ReadFile(oldClientsGolden)
	if err != nil {
		t.Fatal(err)
	}
	var golden any
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	limits := golden.(map[string]any)["/api/v1/client-config"].(map[string]any)["limits"].(map[string]any)
	limits["message_max_chars"] = float64(maxMessageRunes) // 上限由服务端下发，会变：客户端照着用
	var got any
	answers, _ := json.Marshal(oldClientAnswers(t))
	_ = json.Unmarshal(answers, &got)
	if where := firstDifference(golden, got, ""); where != "" {
		t.Errorf("旧的客户端看到的变了：%s", where)
	}
}

// oldClientAnswers 记几件要办的、一条日程、一条记忆（对话里、接口里都有），再照旧的写法问一遍。
func oldClientAnswers(t *testing.T) map[string]any {
	t.Helper()
	f := newChangesFixture(t, false,
		braintest.Call(tools.AddTodoTool, map[string]any{"title": "交电费", "due": time.Now().Format(time.DateOnly)}),
		braintest.Call(tools.AddCalendarEventTool, map[string]any{"title": "体检", "date": "2099-01-05"}),
		braintest.Call(tools.RememberTool, map[string]any{"content": "不吃香菜", "source": "owner"}),
		braintest.Say("都记下了。"))
	answers := map[string]any{}
	_, events := f.events(t, "/api/v1/conversations/voice/messages", f.adminKey.AccessToken, `{"text":"记一下交电费、体检，还有我不吃香菜"}`)
	var spoken []map[string]any // 文字怎么切成几段每次不一样，合成一段
	for _, event := range events {
		if last := len(spoken) - 1; event["type"] == "text" && last >= 0 && spoken[last]["type"] == "text" {
			spoken[last]["text"] = spoken[last]["text"].(string) + event["text"].(string)
			continue
		}
		spoken = append(spoken, event)
	}
	answers["stream"] = steady(spoken)
	kept, err := f.todos.Open(t.Context(), "主人")
	if err != nil || len(kept) != 1 {
		t.Fatalf("对照：要办的真的记下了：%v %v", kept, err)
	}
	if _, err := f.todos.Complete(t.Context(), "主人", kept[0].ID); err != nil {
		t.Fatal(err)
	}
	ask := func(name, path string) {
		t.Helper()
		status, _, body := f.raw(t, "GET", path, "", nil)
		var answer any
		if err := json.Unmarshal(body, &answer); err != nil || status != 200 {
			t.Fatalf("%s：%d %s", path, status, body)
		}
		answers[name] = steady(answer)
	}
	for _, path := range []string{"/api/v1/conversations/voice/turns", "/api/v1/conversations/voice/turns?blocks=change", "/api/v1/turns/search?q=体检&blocks=change",
		"/api/v1/changes", "/api/v1/changes?action=created", "/api/v1/changes?kind=event&kind=reminder&kind=expense&kind=memory", "/api/v1/memory/notes",
		"/api/v1/client-config"} {
		ask(path, path)
	}
	tomorrow := time.Now().AddDate(0, 0, 1)
	if _, err := f.todos.Add(t.Context(), "主人", todos.Input{Title: "还书", Due: todos.OnDate(tomorrow)}); err != nil {
		t.Fatal(err)
	}
	event, _ := json.Marshal(map[string]any{"title": "看牙医", "start": tomorrow.Add(time.Hour), "end": tomorrow.Add(2 * time.Hour), "all_day": false, "alerts": []int{0, 600},
		"alert_terminal": false, "alert_phone": true})
	if status, body := f.owner(t, "POST", "/api/v1/calendar/events", string(event)); status != 201 {
		t.Fatalf("%d %v", status, body)
	}
	ask("/api/v1/me/overview", "/api/v1/me/overview")
	ask("/api/v1/calendar/alerts", "/api/v1/calendar/alerts?until="+tomorrow.AddDate(0, 0, 2).UTC().Format(time.RFC3339))
	return answers
}

// steady 把每次不一样的（编号、时刻、版本）换成占位。
func steady(value any) any {
	data, _ := json.Marshal(value)
	var plain any
	_ = json.Unmarshal(data, &plain)
	return settled(plain, "")
}

func settled(value any, key string) any {
	switch value := value.(type) {
	case map[string]any:
		for name, inner := range value {
			value[name] = settled(inner, name)
		}
	case []any:
		for i := range value {
			value[i] = settled(value[i], key)
		}
	case string:
		if _, err := time.Parse(time.RFC3339, value); err == nil {
			return "<时刻>"
		}
		if value != "" && (strings.HasSuffix(key, "_id") || key == "next_before") {
			return "<编号>"
		}
		if strings.HasSuffix(key, "_version") {
			return "<版本>"
		}
	}
	return value
}
