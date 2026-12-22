package appserver

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/bukahou/haro/internal/brain/braintest"
)

// oldChatGolden 是 0.28.0 那一版的程序对同样的问法给的（编号、时刻换成了占位）。
const oldChatGolden = "testdata/old-clients-0.28.json"

// 不认得「重新回答」「接着写」的客户端：换过回答的一轮和一次就答成这样的一轮给的一样，没写完、出错的一轮、流里的事件都和那一版的程序一样，
// 只许多出字段。
func TestOldClientsSeeRevisedTurnsAsPlainOnes(t *testing.T) {
	data, err := os.ReadFile(oldChatGolden)
	if err != nil {
		t.Fatal(err)
	}
	var golden, got any
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	answers, _ := json.Marshal(oldChatAnswers(t, true))
	_ = json.Unmarshal(answers, &got)
	if where := firstDifference(golden, got, ""); where != "" {
		t.Errorf("旧的客户端看到的变了：%s", where)
	}
	events := got.(map[string]any)
	for _, name := range []string{"stream", "stream_cut", "stream_failed"} { // 平常的流里连字段都不多
		if want, now := len(mustJSON(golden.(map[string]any)[name])), len(mustJSON(events[name])); want != now {
			t.Errorf("%s：多了字段：%s", name, mustJSON(events[name]))
		}
	}
}

func mustJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// oldChatAnswers 聊几句再照旧的写法问一遍。revised = 其中两轮是换出来的（接着写、重新回答），否则一次就答成那样。
func oldChatAnswers(t *testing.T, revised bool) map[string]any {
	t.Helper()
	cut := func(text string) braintest.Reply { return braintest.Reply{Chunks: []string{text}, Truncated: true} }
	replies := []braintest.Reply{braintest.Say("一。")}
	if revised {
		replies = append(replies, cut("第一段"), braintest.Say("第二段。"))
	} else {
		replies = append(replies, braintest.Say("第一段第二段。"))
	}
	replies = append(replies, cut("没写完"), braintest.Reply{Chunks: []string{"说了一半"}, Err: errors.New("断了")})
	if revised {
		replies = append(replies, braintest.Say("旧的。"))
	}
	f := newChangesFixture(t, false, append(replies, braintest.Say("新的回答。"))...)
	status, created := f.owner(t, "POST", "/api/v1/conversations", `{}`)
	if status != 201 {
		t.Fatalf("%d %v", status, created)
	}
	base := "/api/v1/conversations/" + created["conversation_id"].(string)
	answers := map[string]any{}
	post := func(path, body string) any {
		t.Helper()
		status, events := f.events(t, base+path, f.adminKey.AccessToken, body)
		if status != 200 {
			t.Fatalf("%s：%d %v", path, status, events)
		}
		return steady(events)
	}
	answers["stream"] = post("/messages", `{"text":"第一句"}`)
	post("/messages", `{"text":"写长一点"}`)
	if revised {
		post("/turns/2/continue", "")
	}
	answers["stream_cut"] = post("/messages", `{"text":"再写长一点"}`)
	answers["stream_failed"] = post("/messages", `{"text":"会出错的"}`)
	post("/messages", `{"text":"最后一句"}`)
	if revised {
		post("/turns/5/regenerate", "")
	}
	for name, path := range map[string]string{"turns": base + "/turns", "turns_change": base + "/turns?blocks=change", "turns_after": base + "/turns?after=3",
		"search": "/api/v1/turns/search?q=回答", "conversations": "/api/v1/conversations"} {
		status, _, body := f.raw(t, "GET", path, "", nil)
		var answer any
		if err := json.Unmarshal(body, &answer); err != nil || status != 200 {
			t.Fatalf("%s：%d %s", path, status, body)
		}
		answers[name] = steady(answer)
	}
	return answers
}
