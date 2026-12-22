package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/llm"
	"github.com/bukahou/haro/internal/llm/llmtest"
)

// HARO_CITATIONS 是唯一的开关：关着时哪个模型的请求里都没有引用；开着时只有回答主人的两个（前台、接手的强模型）换写法，
// 调查、摘要这些照旧。
func TestCitationsSwitch(t *testing.T) {
	question := []brain.ChatMessage{{Role: brain.RoleUser, Text: "天气"},
		{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "s1", Name: "web_search"}}},
		{Role: brain.RoleTool, ToolName: "web_search", ToolCallID: "s1", Text: `{"results":[{"title":"甲","url":"https://a.example","snippet":"28 度"}]}`}}
	for _, on := range []bool{false, true} {
		answer := llmtest.Script{Events: []string{
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`}}
		names := []string{"front", "strong", "summary", "research"}
		server := llmtest.NewClaudeServer(t, answer, answer, answer, answer)
		claude, err := llm.NewClaudeAPI("test-key", server.URL, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		settings := cloudSettings([]string{"correction"}, "")
		settings.Citations, settings.CloudLLMAPI = on, "anthropic"
		assembly := testAssembly(t, settings, nil)
		assembly.claude = claude
		for i, name := range names {
			model, _, err := assembly.metered(assembly.catalog[name])
			if err != nil {
				t.Fatalf("%s：%v", name, err)
			}
			for _, err := range model.StreamReply(t.Context(), brain.ChatRequest{Messages: question}) {
				if err != nil {
					t.Fatalf("%s：%v", name, err)
				}
			}
			body, _ := json.Marshal(server.Request(i))
			if cited, want := strings.Contains(string(body), "search_result"), on && i < 2; cited != want {
				t.Errorf("开关 %v、%s：请求里有没有引用 = %v，应为 %v", on, name, cited, want)
			}
		}
	}
}
