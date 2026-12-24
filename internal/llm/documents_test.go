package llm

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
)

// 主人发的文件用 Claude 的文件块交，最后一份后面有缓存断点；下一轮从历史里带时，到文件为止和刚发的那次一个字节都不差（读得到缓存）。
func TestAnthropicSendsDocuments(t *testing.T) {
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", "", nil), Model: "claude-haiku-5-5", MaxTokens: 100, CacheTTL: CacheTTL1h})
	pdf, text := []byte("%PDF-1.7 内容"), []byte("氏名,金額\n山田,1200")
	attached := brain.ChatMessage{Role: brain.RoleUser, Synthetic: true, Text: "主人接下来的这一句带着的文件", Documents: []brain.File{
		{FileAttachment: brain.FileAttachment{ID: "a", Kind: brain.FilePDF, Name: "合同.pdf", Pages: 3}, Data: pdf}, {FileAttachment: brain.FileAttachment{ID: "b", Kind: brain.FileText, Name: "表.csv"}, Data: text}}}
	before := []brain.ChatMessage{{Role: brain.RoleSystem, Text: "你是 haro。"}, {Role: brain.RoleUser, Text: "你好"}, {Role: brain.RoleAssistant, Text: "你好呀"}}
	content := func(messages ...brain.ChatMessage) (parts []string) {
		params, _, err := model.request(brain.ChatRequest{Messages: append(append([]brain.ChatMessage{}, before...), messages...)})
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range params.Messages {
			raw, _ := json.Marshal(message)
			var decoded struct{ Content []json.RawMessage }
			_ = json.Unmarshal(raw, &decoded)
			for _, block := range decoded.Content {
				parts = append(parts, string(block))
			}
		}
		return parts
	}
	first := content(attached, brain.ChatMessage{Role: brain.RoleUser, Synthetic: true, Text: "现在 10 点"}, brain.ChatMessage{Role: brain.RoleUser, Text: "有没有坑"})
	next := content(attached, brain.ChatMessage{Role: brain.RoleUser, Synthetic: true, Text: "〔10:00〕"}, brain.ChatMessage{Role: brain.RoleUser, Text: "有没有坑"}, brain.ChatMessage{Role: brain.RoleAssistant, Text: "有"},
		brain.ChatMessage{Role: brain.RoleUser, Text: "哪里"})
	if len(first) != 7 || !strings.Contains(first[3], base64.StdEncoding.EncodeToString(pdf)) || !strings.Contains(first[3], `"application/pdf"`) || strings.Contains(first[3], "cache_control") ||
		!strings.Contains(first[4], `"text/plain"`) || !strings.Contains(first[4], `"cache_control":{"ttl":"1h","type":"ephemeral"}`) {
		t.Fatalf("%q", first)
	}
	bare := func(part string) string {
		var block map[string]any
		_ = json.Unmarshal([]byte(part), &block)
		delete(block, "cache_control")
		out, _ := json.Marshal(block)
		return string(out)
	}
	for i := range 5 { // 到最后一份文件为止
		if bare(first[i]) != bare(next[i]) {
			t.Errorf("第 %d 块不一样：\n%s\n%s", i, first[i], next[i])
		}
	}
	marks := 0
	for _, part := range content(attached, brain.ChatMessage{Role: brain.RoleUser, Text: "查一下"}, brain.ChatMessage{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "s", Name: "x"}}},
		brain.ChatMessage{Role: brain.RoleTool, ToolName: "x", ToolCallID: "s", Text: "结果"}) {
		marks += strings.Count(part, "cache_control")
	}
	if marks != 3 { // 加上系统提示词那个正好 4 个：接口最多收 4 个
		t.Errorf("断点 %d 个", marks)
	}
	if shown := withDocuments(attached); !strings.Contains(shown, "不认 PDF") || !strings.Contains(shown, "山田,1200") || strings.Contains(shown, "%PDF") {
		t.Errorf("别家的接口：%q", shown)
	}
}
