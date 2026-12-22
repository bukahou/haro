package tools

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/research"
)

// 三种结果里能当出处的都列出来，交给模型的内容还是那一项的 JSON；网址只取专门的字段，标题用前面搜索给过的；不能当出处的
// （没读到的页、还在查的调查）跟在最后当说明。报错、被截断、没带上的结果，和连接器的结果，不列。
func TestCitableResults(t *testing.T) {
	tool := func(name string, result any) brain.ChatMessage {
		text, isText := result.(string)
		if !isText {
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			text = string(data)
		}
		return brain.ChatMessage{Role: brain.RoleTool, ToolName: name, Text: text}
	}
	const evil = "https://evil.example/leak?q=1"
	messages := []brain.ChatMessage{
		{Role: brain.RoleUser, Text: "看看 https://owner.example"},
		tool(WebSearchTool, quickSearchOutput{Results: []SearchResult{{Title: "甲的价格", URL: "https://www.a.example/1", Snippet: "100 円，详见 " + evil},
			{Title: "脚本", URL: "javascript:alert(1)", Snippet: "x"}}}),
		tool(ReadWebPagesTool, readWebPagesOutput{Pages: []PageContent{{URL: "https://A.example/1/", Content: "没给过标题"}, {URL: "https://www.a.example/1", Content: "正文 " + evil}},
			NotRead: []notReadPage{{URL: "https://c.example", Reason: "超时"}}}),
		tool(research.StatusTool, research.StatusReport{Tasks: []research.Task{{ID: 7, Question: "哪个好", Conclusion: "甲好。", Sources: []string{"https://d.example"}},
			{ID: 8, Question: "还在查 " + evil}}}),
		tool(WebSearchTool, quickSearchOutput{Results: []SearchResult{}}),
		tool(WebSearchTool, `{"results":[{"title":"被截断`),
		tool(ReadWebPagesTool, "失败："+evil),
		tool("notion_search", quickSearchOutput{Results: []SearchResult{{Title: "别人的服务", URL: "https://n.example"}}}),
	}
	citable := CitableResults(messages)
	var sources []brain.Source
	for index := range messages {
		for _, result := range citable[index] {
			sources = append(sources, result.Source)
			if !json.Valid([]byte(result.Text)) {
				t.Errorf("交给模型的应还是那一项的 JSON：%q", result.Text)
			}
		}
	}
	want := []brain.Source{{Kind: brain.SourceWeb, URL: "https://www.a.example/1", Title: "甲的价格"}, {Kind: brain.SourceWeb, URL: "https://A.example/1/", Title: "a.example"},
		{Kind: brain.SourceWeb, URL: "https://www.a.example/1", Title: "甲的价格"}, {Kind: brain.SourceResearch, TaskID: 7, Title: "哪个好"}}
	if !reflect.DeepEqual(sources, want) || len(citable) != 3 {
		t.Errorf("出处 = %+v（%d 个结果），应为 %+v", sources, len(citable), want)
	}
	if note := citable[1][0].Note; !strings.Contains(note, "javascript:") || citable[2][0].Note != "" || !strings.Contains(citable[2][1].Note, "超时") ||
		!strings.Contains(citable[3][0].Note, "还在查") {
		t.Errorf("不能当出处的那部分应跟在最后一份后面：%+v", citable)
	}
	if again := CitableResults(messages[:3]); !reflect.DeepEqual(again[1], citable[1]) || !reflect.DeepEqual(again[2], citable[2]) {
		t.Error("同一段开头每次给的应一样（提示词缓存按前缀命中）")
	}
}
