package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

func contentOf(data []byte) func() ([]byte, error) {
	return func() ([]byte, error) { return data, nil }
}

// 主人发的文件用 Claude 的文件块交，最后一份后面有缓存断点；下一轮从历史里带时，到文件为止和刚发的那次一个字节都不差（读得到缓存）。
func TestAnthropicSendsDocuments(t *testing.T) {
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", "", nil), Model: "claude-haiku-5-5", MaxTokens: 100, CacheTTL: CacheTTL1h})
	pdf, text := []byte("%PDF-1.7 内容"), []byte("氏名,金額\n山田,1200")
	attached := brain.ChatMessage{Role: brain.RoleUser, Synthetic: true, Text: "主人接下来的这一句带着的文件", Documents: []brain.File{
		{FileAttachment: brain.FileAttachment{ID: "a", Kind: brain.FilePDF, Name: "合同.pdf", Pages: 3}, Content: contentOf(pdf)}, {FileAttachment: brain.FileAttachment{ID: "b", Kind: brain.FileText, Name: "表.csv"}, Content: contentOf(text)}}}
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
	if shown, err := withDocuments(attached); err != nil || !strings.Contains(shown, "不认 PDF") || !strings.Contains(shown, "山田,1200") || strings.Contains(shown, "%PDF") {
		t.Errorf("别家的接口：%q", shown)
	}
}

// 带着文件的几次请求加起来太大时排队：前面的答完才轮到；不带文件的、只带着小的不受影响；等着时取消了马上回来。带着文件时等它开始响应也等得久一些。
func TestDocumentsQueue(t *testing.T) {
	carrying := func(bytes int) brain.ChatRequest {
		return brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Documents: []brain.File{{FileAttachment: brain.FileAttachment{Bytes: bytes}}}}}}
	}
	var releases []func()
	for range 2 {
		release, err := holdDocuments(t.Context(), carrying(10<<20))
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := holdDocuments(short, carrying(documentsUnqueued+1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("满了要等：%v", err)
	}
	for name, request := range map[string]brain.ChatRequest{"不带文件的": {}, "只带着小的": carrying(documentsUnqueued)} {
		if release, err := holdDocuments(short, request); err != nil {
			t.Errorf("%s不排：%v", name, err)
		} else {
			release()
		}
	}
	releases[0]()
	release, err := holdDocuments(t.Context(), carrying(10<<20))
	if err != nil {
		t.Errorf("前面的答完了：%v", err)
	}
	for _, release := range append(releases[1:], release) {
		release()
	}
	if release, err := holdDocuments(t.Context(), carrying(documentsInFlight+1)); err != nil { // 比上限还大的独占，不会永远等着
		t.Error(err)
	} else {
		release()
	}
	if longerWith(carrying(1), 4*time.Second) != 4*time.Second+documentsWait || longerWith(brain.ChatRequest{}, 4*time.Second) != 4*time.Second || longerWith(carrying(1), 0) != 0 {
		t.Error("只有带着文件时放宽，不限的照旧不限")
	}
}

// 排着队等的时候不读内容（几句大的同时等着会把内存占满）；轮到了才读，读不出来的照实报错。
func TestQueuedDocumentsAreNotRead(t *testing.T) {
	release, err := holdDocuments(t.Context(), brain.ChatRequest{Messages: []brain.ChatMessage{{Documents: []brain.File{{FileAttachment: brain.FileAttachment{Bytes: documentsInFlight}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	reads, gone := 0, errors.New("没有了")
	request := brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "看看", Documents: []brain.File{{FileAttachment: brain.FileAttachment{Kind: brain.FilePDF, Bytes: 10 << 20},
		Content: func() ([]byte, error) { reads++; return nil, gone }}}}}}
	model := NewAnthropicChatModel(AnthropicOptions{API: claudeAPIForTest("test-key", "http://127.0.0.1:9", nil), Model: "claude-haiku-5-5", MaxTokens: 100})
	ask := func(ctx context.Context) error {
		_, err := brain.CollectReply(ctx, model, request)
		return err
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := ask(short); !errors.Is(err, context.DeadlineExceeded) || reads != 0 {
		t.Errorf("还在排队：%v，读了 %d 次", err, reads)
	}
	release()
	if err := ask(t.Context()); !errors.Is(err, gone) || reads != 1 {
		t.Errorf("轮到了：%v，读了 %d 次", err, reads)
	}
}
