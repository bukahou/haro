package brain_test

import (
	"context"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

// outsideToolbox 有三种查东西的工具：每次都带别人写的内容的、看结果的（参数说这次带不带）、都是主人自己的。
type outsideToolbox struct{}

func (outsideToolbox) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "read_page", Parameters: []byte(`{}`), ReadOnly: true, Outside: brain.OutsideAlways},
		{Name: "list_events", Parameters: []byte(`{}`), ReadOnly: true, Outside: brain.OutsideSometimes},
		{Name: "list_notes", Parameters: []byte(`{}`), ReadOnly: true}}
}

func (outsideToolbox) Call(ctx context.Context, call brain.ToolCall) (string, error) {
	if call.Arguments["invited"] == true {
		brain.NoteOutsideContent(ctx)
	}
	return "{}", nil
}

// 每一轮记下模型看没看过别人写的内容：工具标了每次都带的、这次真的带了的、主人发的图片；只记这一轮自己看的。
func TestTurnsRecordOutsideContent(t *testing.T) {
	store := openTestConversations(t)
	book := brain.NewConversationBook(store, brain.Options{}, quiet)
	for _, c := range []struct {
		label string
		reply braintest.Reply
		image []byte
		want  brain.OutsideSeen
	}{
		{"读网页", braintest.Call("read_page", nil), nil, brain.OutsideWasSeen},
		{"日程里有别人的邀请", braintest.Call("list_events", map[string]any{"invited": true}), nil, brain.OutsideWasSeen},
		{"都是自己的日程", braintest.Call("list_events", nil), nil, brain.OutsideNotSeen},
		{"看记下的事", braintest.Call("list_notes", nil), nil, brain.OutsideNotSeen},
		{"图片", braintest.Call("list_notes", nil), []byte("jpeg"), brain.OutsideWasSeen},
	} {
		session := newTextSession(t, book, braintest.NewModel(t, c.reply, braintest.Say("好。")), "", outsideToolbox{}, nil)
		textInput(t, session, brain.TextInput{Text: c.label, Person: "主人", Language: "zh", Image: c.image})
		record, _, err := store.LoadConversation("主人", "")
		if err != nil {
			t.Fatal(err)
		}
		if got := record.History[len(record.History)-1].OutsideSeen; got != c.want {
			t.Errorf("%s：记的是 %q，应是 %q", c.label, got, c.want)
		}
	}
}

// 不知道看没看过的（开始记之前的、旧版写的）从严：有工具结果、有图片的当成看过。
func TestUnknownTurnsCountAsOutside(t *testing.T) {
	said, result := brain.ChatMessage{Role: brain.RoleUser, Text: "在吗"}, brain.ChatMessage{Role: brain.RoleTool, Text: "{}"}
	for _, c := range []struct {
		turn brain.ConversationTurn
		want bool
	}{
		{brain.ConversationTurn{Messages: []brain.ChatMessage{said}}, false},
		{brain.ConversationTurn{Messages: []brain.ChatMessage{said, result}}, true},
		{brain.ConversationTurn{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Attachment: "a1"}}}, true},
		{brain.ConversationTurn{Messages: []brain.ChatMessage{said, result}, OutsideSeen: brain.OutsideNotSeen}, false},
		{brain.ConversationTurn{Messages: []brain.ChatMessage{said}, OutsideSeen: brain.OutsideWasSeen}, true},
	} {
		if got := c.turn.SawOutsideContent(); got != c.want {
			t.Errorf("%+v：%v", c.turn, got)
		}
	}
}
