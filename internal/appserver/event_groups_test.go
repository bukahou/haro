package appserver

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

// 一张通知里的几条日程：一步里记三条，认得的客户端看到一张卡片（流里从第二条起换成它，历史里一张），每条各撤各的，撤了的还列着；
// 不认得的照旧一条一张。隔着说了话再记的不并进来；只有一条的不合。
func TestSeveralEventsMakeOneCard(t *testing.T) {
	event := func(title string, day int) brain.ToolCall {
		return brain.ToolCall{Name: "add_calendar_event", Arguments: map[string]any{"title": title, "date": fmt.Sprintf("2027-02-%02d", day)}}
	}
	first := braintest.Reply{ToolCalls: []brain.ToolCall{event("远足", 3), event("家长会", 10), event("春假开始", 20)}}
	f := newChangesFixture(t, false, first, braintest.Reply{Chunks: []string{"还有一条看不清，我先记能确定的。"}, ToolCalls: []brain.ToolCall{event("毕业式", 25)}}, braintest.Say("运动会是 5 月 8 日还是 6 月 8 日？"))
	key := f.adminKey.AccessToken
	_, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	talk := "/api/v1/conversations/" + created["conversation_id"].(string)
	_, stream := f.events(t, talk+"/messages?blocks=change&blocks=event_group", key, `{"text":"把通知里的都记上"}`)
	var shown []string
	for _, sent := range stream {
		switch sent["type"] {
		case "change":
			shown = append(shown, "单张")
		case "event_group":
			group := sent["event_group"].(map[string]any)
			shown = append(shown, fmt.Sprint(group["title"], len(group["items"].([]any))))
		}
	}
	if got, want := strings.Join(shown, "，"), "单张，记了 2 条日程2，记了 3 条日程3，单张"; got != want {
		t.Errorf("流里：%s，应是 %s", got, want)
	}
	reply := func(blocks string) (kinds []string, group map[string]any) {
		t.Helper()
		_, page := f.call(t, "GET", talk+"/turns"+blocks, key, "")
		for _, raw := range page["turns"].([]any)[0].(map[string]any)["reply"].([]any) {
			block := raw.(map[string]any)
			kinds = append(kinds, block["type"].(string))
			if block["type"] == "event_group" {
				group = block["event_group"].(map[string]any)
			}
		}
		return kinds, group
	}
	kinds, group := reply("?blocks=change&blocks=event_group")
	if got, want := strings.Join(kinds, " "), "tool tool tool event_group text tool change text"; got != want {
		t.Errorf("历史里：%s，应是 %s", got, want)
	}
	items := group["items"].([]any)
	if group["title"] != "记了 3 条日程" || group["note"] != nil || len(items) != 3 || group["group_id"] != items[0].(map[string]any)["change_id"] {
		t.Fatalf("%v", group)
	}
	if status, answer := f.call(t, "POST", "/api/v1/changes/"+items[1].(map[string]any)["change_id"].(string)+"/undo", key, `{}`); status != 200 {
		t.Fatalf("撤一条：%d %v", status, answer)
	}
	_, group = reply("?blocks=change&blocks=event_group")
	states := ""
	for _, item := range group["items"].([]any) {
		states += fmt.Sprint(item.(map[string]any)["state"], " ")
	}
	if states != "current undone current " || group["note"] != "去掉了 1 条" {
		t.Errorf("只撤了那一条：%s %v", states, group["note"])
	}
	if kinds, _ := reply("?blocks=change"); strings.Count(strings.Join(kinds, " "), "change") != 4 {
		t.Errorf("不认得的客户端照旧一条一张：%v", kinds)
	}
	if kinds, _ := reply(""); strings.Contains(strings.Join(kinds, " "), "change") {
		t.Errorf("都没写的：%v", kinds)
	}
}
