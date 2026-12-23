package chat_test

import (
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/chat"
)

// 交给起标题的代理时，聊天前后有标记、要做的事写在最后：聊天的最后一句（常是 haro 的反问）不能是整条消息的结尾。
func TestTitleKeepsTheChatApartFromTheRequest(t *testing.T) {
	model := braintest.NewModel(t, braintest.Say("新年的末班电车"))
	title, err := chat.AgentTitler{Agent: brain.Agent{Name: "起标题", Instructions: "起标题", Model: model}}.Title(t.Context(), "几点还有电车？", "要不要派一个后台调查？")
	if err != nil || title != "新年的末班电车" {
		t.Fatalf("%q %v", title, err)
	}
	messages := model.Requests()[0].Messages
	sent := messages[len(messages)-1].Text
	chatText, request, ok := strings.Cut(sent, "\n</chat>\n")
	if !ok || !strings.HasPrefix(chatText, "<chat>\n") || !strings.HasSuffix(chatText, "要不要派一个后台调查？") || request == "" {
		t.Errorf("聊天和要做的事要分开：%q", sent)
	}
}
