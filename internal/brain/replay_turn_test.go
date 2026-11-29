package brain_test

import (
	"encoding/json"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

// 前台开着思考时，调完工具的下一次请求带回刚才那次回答的思考块；对话历史里不带（下一轮的请求里没有）。
func TestFrontCarriesThinkingWithinTurn(t *testing.T) {
	thinking := &brain.ProviderReplay{Provider: "test", Data: json.RawMessage(`[{"type":"thinking"}]`)}
	call := braintest.Call("report", nil)
	call.Replay = thinking
	model := braintest.NewModel(t, call, braintest.Say("结论是 A。"), braintest.Say("好。"))
	k := newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Tools: &deliveringToolbox{}},
		brain.Options{MaxHistoryTurn: 6})
	k.say("调查有结果了吗")
	k.say("嗯")

	requests := model.Requests()
	if len(requests) != 3 {
		t.Fatalf("三次请求：%d", len(requests))
	}
	replayed := func(request braintest.Request) int {
		n := 0
		for _, message := range request.Messages {
			if message.Replay != nil {
				n++
			}
		}
		return n
	}
	if got := replayed(requests[1]); got != 1 {
		t.Errorf("调完工具的下一次请求带回思考块：%d 条", got)
	}
	if got := replayed(requests[2]); got != 0 {
		t.Errorf("下一轮（历史）不带思考块：%d 条", got)
	}
}
