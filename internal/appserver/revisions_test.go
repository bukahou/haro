package appserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/tools"
)

// lastTurn 是这条对话的最后一轮，照这种语言写的。
func (f *changesFixture) lastTurn(t *testing.T, conversation, language string) map[string]any {
	t.Helper()
	status, page := f.owner(t, "GET", "/api/v1/conversations/"+conversation+"/turns", "", "Accept-Language", language)
	turns, _ := page["turns"].([]any)
	if status != 200 || len(turns) == 0 {
		t.Fatalf("%d %v", status, page)
	}
	for _, turn := range turns[:len(turns)-1] {
		if turn := turn.(map[string]any); turn["regenerate"] != nil || turn["continue_writing"] != nil {
			t.Errorf("不是最后一轮的不给按钮：%v", turn)
		}
	}
	return turns[len(turns)-1].(map[string]any)
}

func (f *changesFixture) newThread(t *testing.T) string {
	t.Helper()
	status, created := f.owner(t, "POST", "/api/v1/conversations", `{}`)
	if status != 201 {
		t.Fatalf("%d %v", status, created)
	}
	return created["conversation_id"].(string)
}

// revise 换一轮，返回流里的事件（最后一个是结束）。
func (f *changesFixture) revise(t *testing.T, conversation string, seq int, action string) []map[string]any {
	t.Helper()
	status, events := f.events(t, fmt.Sprintf("/api/v1/conversations/%s/turns/%d/%s", conversation, seq, action), f.adminKey.AccessToken, "")
	if status != 200 || len(events) == 0 {
		t.Fatalf("%s：%d %v", action, status, events)
	}
	return events
}

// 重新回答：按钮由服务端给；流和说一句的一样，最后写明换没换成；换掉的那份取得到；没答成时说清原来的还在。
func TestRegenerateOverTheAPI(t *testing.T) {
	f := newChangesFixture(t, false, braintest.Say("旧的。"), braintest.Say("新的。"), braintest.Reply{Chunks: []string{"半句"}, Err: errors.New("断了")})
	thread := f.newThread(t)
	if status, _ := f.events(t, "/api/v1/conversations/"+thread+"/messages", f.adminKey.AccessToken, `{"text":"问一句"}`); status != 200 {
		t.Fatal(status)
	}
	turn := f.lastTurn(t, thread, "zh")
	if action := turn["regenerate"].(map[string]any); action["available"] != true || action["reason"] != nil || turn["continue_writing"] != nil ||
		turn["versions"] != float64(0) || turn["answered_at"] != nil {
		t.Errorf("%v", turn)
	}
	events := f.revise(t, thread, 1, "regenerate")
	if last := events[len(events)-1]; events[0]["type"] != "started" || events[0]["turn_id"] == "" || last["type"] != "done" || last["status"] != "completed" || last["turn_changed"] != true {
		t.Errorf("%v", events)
	}
	turn = f.lastTurn(t, thread, "zh")
	if text := turn["reply"].([]any)[0].(map[string]any)["text"]; text != "新的。" || turn["versions"] != float64(1) || turn["answered_at"] == nil || turn["seq"] != float64(1) {
		t.Errorf("%v", turn)
	}
	events = f.revise(t, thread, 1, "regenerate")
	if last := events[len(events)-1]; last["type"] != "failed" || last["turn_changed"] != false || last["message"] != "没答成，原来的回答还在：可以再试一次" {
		t.Errorf("%v", last)
	}
	status, page := f.owner(t, "GET", "/api/v1/conversations/"+thread+"/turns/1/versions", "")
	versions, _ := page["versions"].([]any)
	if status != 200 || len(versions) != 1 || page["kept_max"] != float64(brain.MaxAnswerVersions) {
		t.Fatalf("%d %v", status, page)
	}
	if version := versions[0].(map[string]any); version["version"] != float64(1) || version["reply"].([]any)[0].(map[string]any)["text"] != "旧的。" ||
		version["ending"] != "completed" || version["at"] == nil {
		t.Errorf("%v", version)
	}
	for path, want := range map[string]int{"/turns/9/versions": 404, "/turns/0/versions": 400} {
		if status, body := f.owner(t, "GET", "/api/v1/conversations/"+thread+path, ""); status != want {
			t.Errorf("%s：%d %v", path, status, body)
		}
	}
	for _, path := range []string{"/turns/9/regenerate", "/turns/x/regenerate", "/turns/9/continue"} {
		if status, body := f.owner(t, "POST", "/api/v1/conversations/"+thread+path, ""); status != 404 {
			t.Errorf("%s：%d %v", path, status, body)
		}
	}
	for _, action := range []string{"/turns/1/regenerate", "/turns/1/continue", "/turns/1/versions"} { // 别人的
		method := map[bool]string{true: "GET", false: "POST"}[strings.HasSuffix(action, "versions")]
		if status, body := f.call(t, method, "/api/v1/conversations/"+thread+action, f.guest, ""); status != 404 {
			t.Errorf("别人的 %s：%d %v", action, status, body)
		}
		if status, _ := f.call(t, method, "/api/v1/conversations/"+thread+action, "", ""); status != 401 {
			t.Errorf("没登录 %s：%d", action, status)
		}
	}
}

// 接着写：没写完的那句说明单独标出来；接好了按钮就没有了。
func TestContinueOverTheAPI(t *testing.T) {
	f := newChangesFixture(t, false, braintest.Reply{Chunks: []string{"第一段"}, Truncated: true}, braintest.Say("，第二段。"))
	thread := f.newThread(t)
	f.events(t, "/api/v1/conversations/"+thread+"/messages", f.adminKey.AccessToken, `{"text":"写长一点"}`)
	turn := f.lastTurn(t, thread, "zh")
	block := turn["reply"].([]any)[0].(map[string]any)
	if note, _ := block["tail_note"].(string); note == "" || block["text"] != "第一段"+note || turn["continue_writing"].(map[string]any)["available"] != true ||
		turn["regenerate"].(map[string]any)["available"] != true {
		t.Fatalf("%v", turn)
	}
	events := f.revise(t, thread, 1, "continue")
	if last := events[len(events)-1]; events[1]["text"] != "，第二段。" || last["status"] != "completed" || last["turn_changed"] != true {
		t.Errorf("%v", events)
	}
	turn = f.lastTurn(t, thread, "zh")
	block = turn["reply"].([]any)[0].(map[string]any)
	if block["text"] != "第一段，第二段。" || block["tail_note"] != nil || turn["continue_writing"] != nil || turn["ending"] != "completed" {
		t.Errorf("%v", turn)
	}
	if status, body := f.owner(t, "POST", "/api/v1/conversations/"+thread+"/turns/1/continue", ""); status != 409 || body["detail"] != "这一轮不是写到一半停下的，不用接着写" {
		t.Errorf("%d %v", status, body)
	}
}

// 不能换的：按钮上写明原因（三种语言），真的点了回 409、同一句话；换掉的回答在，别的什么都没动。
func TestRevisionReasons(t *testing.T) {
	f := newChangesFixture(t, false, braintest.Say("一。"), braintest.Call(tools.RememberTool, map[string]any{"content": "不吃香菜", "source": "owner"}), braintest.Say("记住了。"))
	thread := f.newThread(t)
	for _, text := range []string{"第一句", "记住我不吃香菜"} {
		f.events(t, "/api/v1/conversations/"+thread+"/messages", f.adminKey.AccessToken, fmt.Sprintf(`{"text":%q}`, text))
	}
	seen := map[string]bool{}
	for _, language := range []string{"zh", "ja", "en"} {
		action := f.lastTurn(t, thread, language)["regenerate"].(map[string]any)
		reason, _ := action["reason"].(string)
		status, body := f.owner(t, "POST", "/api/v1/conversations/"+thread+"/turns/2/regenerate", "", "Accept-Language", language)
		if action["available"] != false || reason == "" || seen[reason] || status != 409 || body["code"] != "conflict" || body["detail"] != reason {
			t.Errorf("%s：%v %d %v", language, action, status, body)
		}
		seen[reason] = true
	}
	if status, body := f.owner(t, "POST", "/api/v1/conversations/"+thread+"/turns/1/regenerate", "", "Accept-Language", "zh"); status != 409 || !strings.Contains(body["detail"].(string), "只能换最后一轮") {
		t.Errorf("%d %v", status, body)
	}
	loaded, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	for _, language := range []string{"zh", "ja", "en"} {
		for _, key := range append(slices.Clone(brain.RevisionBlocks), "partial", "failed", "kept") {
			if text := loaded.say(language, "turn.revision."+string(key), map[string]string{"limit": "5"}); text == "" || strings.Contains(text, "turn.revision") || strings.Contains(text, "{") {
				t.Errorf("%s %s 没有说明：%q", language, key, text)
			}
		}
	}
}

// 一句最多三万字：正好三万字（写成 \uXXXX 的也算）收，多一个字、请求体太大都回 400，写明是哪一项、最多几个字。
func TestLongMessages(t *testing.T) {
	f := newChangesFixture(t, false, braintest.Say("看完了。"), braintest.Say("看完了。"), braintest.Say("看完了。"))
	thread := f.newThread(t)
	send := func(body string) (int, map[string]any) {
		status, _, data := f.raw(t, "POST", "/api/v1/conversations/"+thread+"/messages", "application/json", []byte(body))
		var problem map[string]any
		_ = json.Unmarshal(data, &problem)
		return status, problem
	}
	for name, body := range map[string]string{"中文": strings.Repeat("字", maxMessageRunes), "转义的": strings.Repeat(`\u5b57`, maxMessageRunes),
		"表情（两个 \\u）": strings.Repeat(`\ud83d\ude00`, maxMessageRunes)} {
		if status, problem := send(`{"text":"` + body + `"}`); status != 200 {
			t.Errorf("%s：%d %v", name, status, problem)
		}
	}
	if said := []rune(f.lastTurn(t, thread, "zh")["said"].(string)); len(said) != maxMessageRunes {
		t.Errorf("存下 %d 字", len(said))
	}
	for name, body := range map[string]string{"多一个字": strings.Repeat("字", maxMessageRunes+1), "请求体太大": strings.Repeat("字", messageMaxBytes)} {
		status, problem := send(`{"text":"` + body + `"}`)
		if status != 400 || problem["code"] != "validation_failed" {
			t.Fatalf("%s：%d %v", name, status, problem)
		}
		if issue := problem["errors"].([]any)[0].(map[string]any); issue["pointer"] != "#/text" || issue["detail"] != "最多 30000 个字" {
			t.Errorf("%s：%v", name, problem)
		}
	}
	spec, err := appapi.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	if limit := spec.Components.Schemas["MessageSend"].Value.Properties["text"].Value.MaxLength; limit == nil || *limit != maxMessageRunes {
		t.Error("和契约 MessageSend.text 的 maxLength 对不上")
	}
}

// 很小的金额留两位有效数字，不写成 0。
func TestSmallAmounts(t *testing.T) {
	for value, want := range map[float64]string{0.04951: "0.05", 0.000312: "0.00031", 0: "0", 1.4: "1", 12.6: "13", 0.999: "1"} {
		if got := smallAmount(money.Of(value, "JPY")); got != want {
			t.Errorf("%v：%s，应 %s", value, got, want)
		}
	}
}
