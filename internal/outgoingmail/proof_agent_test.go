package outgoingmail

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

// 交给代理的：今天、前后两个月的星期几、两边说的话、上一版和标过的几处、要核对的这一版；主人自己改的写明不用看「没说过」，也不带对话。
// 交回的照样换成 Findings，写不对的日期、星期几当没说。
func TestAgentProofreader(t *testing.T) {
	model := braintest.NewModel(t, braintest.Call(proofTool, map[string]any{"unsaid": []string{"会交接好"}, "blanks": []string{"○○"}, "clashes": []map[string]any{{"one": "三点", "other": "两点"}},
		"dates": []map[string]any{{"quote": "1月10日（土）", "date": "2027-01-10", "weekday": "sat"}, {"quote": "x", "date": "一月十日", "weekday": "Sat"}, {"quote": "y", "date": "2027-01-10", "weekday": "土"}}}),
		braintest.Call(proofTool, map[string]any{"unsaid": []string{}, "blanks": []string{}, "clashes": []any{}, "dates": []any{}}))
	reader := AgentProofreader{Agent: brain.Agent{Model: model, Instructions: "规则"}}
	now := time.Date(2026, 12, 24, 23, 0, 0, 0, time.FixedZone("JST", 9*3600))
	found, err := reader.Proofread(t.Context(), Proof{Subject: "请假", Body: "正文", Talk: []Line{{true, "帮我请假"}, {false, "好的"}}, Previous: "上一版的正文", PreviousUnsaid: []string{"标过的"}, Now: now,
		Reply: &Reply{From: &Address{"boss@example.com", "田中"}}})
	want := Findings{Unsaid: []string{"会交接好"}, Blanks: []string{"○○"}, Clashes: []Clash{{"三点", "两点"}}, Weekdays: []WeekdayClaim{{"1月10日（土）", time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC), time.Saturday}}}
	if err != nil || !reflect.DeepEqual(found, want) {
		t.Errorf("%+v %v", found, err)
	}
	asked := func(i int) string { messages := model.Requests()[i].Messages; return messages[len(messages)-1].Text }
	for _, part := range []string{"今天是 2026-12-24（Thu）", "2026-10： 24Sat", "2027-01： 1Fri 2Sat", "2027-02：", " 24Wed", "主人：帮我请假\nharo：好的", "<上一版>\n上一版的正文", "- 标过的", "田中 写的", "<主题>\n请假", "<正文>\n正文"} {
		if !strings.Contains(asked(0), part) {
			t.Errorf("没有「%s」：%s", part, asked(0))
		}
	}
	if _, err := reader.Proofread(t.Context(), Proof{Subject: "s", Body: "b", ByOwner: true, Talk: []Line{{true, "说过的"}}, Now: now}); err != nil || !strings.Contains(asked(1), "主人自己改的字") || strings.Contains(asked(1), "说过的") {
		t.Errorf("%v %s", err, asked(1))
	}
	long := []Line{{true, strings.Repeat("旧", maxTalkRunes)}, {false, "近的"}, {true, "最近的"}}
	if kept := RecentTalk(long); len(kept) != 2 || kept[0].Text != "近的" {
		data, _ := json.Marshal(len(kept))
		t.Errorf("太长时只留最近的：%s", data)
	}
}
