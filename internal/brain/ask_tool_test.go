package brain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

type askedNote struct {
	Title string   `json:"title"`
	Tags  []string `json:"tags,omitempty"`
}

// 交回的写法不对、没用工具交的，把哪里不对告诉代理、请它重新交；几次都不行才算没成；模型出错的不重试。
func TestAskToolLetsTheAgentFixItsAnswer(t *testing.T) {
	spec := brain.ToolSpec{Name: "save", Parameters: brain.ParametersFor[askedNote]()}
	wrong := braintest.Call("save", map[string]any{"title": "记事", "tags": "写成了一句话"})
	right := braintest.Call("save", map[string]any{"title": "记事", "tags": []any{"甲"}})
	other := braintest.Call("other", nil)
	for _, reply := range []*braintest.Reply{&wrong, &right, &other} {
		reply.ToolCalls[0].ID = "call_1" // 模型服务给的编号
	}
	down := braintest.Reply{Err: brain.ErrModelUnavailable}
	for name, c := range map[string]struct {
		replies []braintest.Reply
		asked   int
		ok      bool
		told    string // 重新请它时写明的
	}{
		"一次就对":  {[]braintest.Reply{right}, 1, true, ""},
		"写法不对":  {[]braintest.Reply{wrong, right}, 2, true, "tags"},
		"写成了文字": {[]braintest.Reply{braintest.Say("记好了"), right}, 2, true, "save"},
		"用错了工具": {[]braintest.Reply{other, right}, 2, true, "save"},
		"一直不对":  {[]braintest.Reply{wrong, wrong, wrong, right}, 3, false, "tags"},
		"模型出错":  {[]braintest.Reply{down, right}, 1, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			model := braintest.NewModel(t, c.replies...)
			messages := []brain.ChatMessage{{Role: brain.RoleSystem, Text: "记"}, {Role: brain.RoleUser, Text: "一条"}}
			got, err := brain.AskTool[askedNote](t.Context(), model, messages, spec)
			if (err == nil) != c.ok || c.ok && got.Title != "记事" || len(model.Requests()) != c.asked {
				t.Fatalf("%+v %v，请了 %d 次", got, err, len(model.Requests()))
			}
			if name == "模型出错" && !errors.Is(err, brain.ErrModelUnavailable) {
				t.Errorf("照原样交出错误：%v", err)
			}
			if c.told != "" {
				last := model.Requests()[1].Messages
				if text := last[len(last)-1].Text; !strings.Contains(text, c.told) {
					t.Errorf("要写明哪里不对：%q", text)
				}
			}
		})
	}
}

// 几次都不对时，交出的错误只写是哪种不对：里面不能有它写的内容（主人粘贴的、说的），错误会进日志。
func TestAskToolKeepsTheAnswerOutOfTheError(t *testing.T) {
	spec := brain.ToolSpec{Name: "save", Parameters: brain.ParametersFor[askedNote]()}
	wrong := braintest.Call("save", map[string]any{"title": "记事", "tags": "公司邮箱的密码是 hunter2"})
	wrong.ToolCalls[0].ID = "call_1"
	model := braintest.NewModel(t, wrong, wrong, wrong)
	_, err := brain.AskTool[askedNote](t.Context(), model, []brain.ChatMessage{{Role: brain.RoleUser, Text: "一条"}}, spec)
	if !errors.Is(err, brain.ErrUnusableAnswer) || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "save") {
		t.Errorf("%v", err)
	}
	last := model.Requests()[1].Messages
	if text := last[len(last)-1].Text; !strings.Contains(text, "tags") {
		t.Errorf("告诉代理的照样写明哪里不对：%q", text)
	}
}
