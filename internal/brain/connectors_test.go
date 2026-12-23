package brain_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

// fakeConnectors 是一个人接了谷歌邮箱：记下执行时拿到的人、期限、是不是本人。
type fakeConnectors struct {
	owner   string
	refused string // NotAccepted 报的是谁

	mu       sync.Mutex
	person   string
	verified bool
	language string
	deadline time.Duration
}

func (f *fakeConnectors) SpecsFor(person string) []brain.ToolSpec {
	if person != f.owner {
		return nil
	}
	return []brain.ToolSpec{{Name: "gmail_search_threads", Description: "搜邮件", Parameters: []byte(`{"type":"object"}`),
		Timeout: 30 * time.Second}}
}

func (f *fakeConnectors) NotAccepted(person string) { f.refused = person }

func (f *fakeConnectors) CallFor(ctx context.Context, person string, _ brain.ToolCall) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.person, f.verified, f.language = person, brain.VoiceVerifiedFrom(ctx), brain.LanguageFrom(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(deadline)
	}
	return `{"threads":[{"from":"银行"}]}`, nil
}

// 打字的本人：连接器的工具和自带的一起给、系统提示词里也介绍；执行交给连接器（带着这个人、本人、他说的语言、工具自己的期限）。
func TestConnectorToolsInTextSession(t *testing.T) {
	model := braintest.NewModel(t, braintest.Call("gmail_search_threads", map[string]any{}), braintest.Say("这周有一封银行来的。"))
	connectors := &fakeConnectors{owner: "主人"}
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &fakeToolbox{},
		Connectors: connectors, Thread: "t1", TextOnly: true}, brain.Options{MaxHistoryTurn: 6, ToolTimeout: 5 * time.Second}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	textInput(t, session, brain.TextInput{Text: "今週、銀行からメールは来てる？", Person: "主人", Language: "ja"})
	first := model.Requests()[0]
	if !slices.Contains(first.ToolNames(), "gmail_search_threads") || !strings.Contains(first.System(), "gmail_search_threads") {
		t.Errorf("给模型的工具：%v", first.ToolNames())
	}
	connectors.mu.Lock()
	defer connectors.mu.Unlock()
	if connectors.person != "主人" || !connectors.verified || connectors.language != "ja" || connectors.deadline <= 5*time.Second {
		t.Errorf("执行：%q %v %q %v", connectors.person, connectors.verified, connectors.language, connectors.deadline)
	}
}

// personalToolbox 的工具说明按人补一段（PersonalTools）。
type personalToolbox struct{ fakeToolbox }

func (p *personalToolbox) SpecsFor(person string) []brain.ToolSpec {
	specs := p.Specs()
	for i := range specs {
		specs[i].Description += "（" + person + " 的分类）"
	}
	return specs
}

// 按人补的工具说明只给认出的本人（打字的本人）；全家共用（没认出是谁）时给大家共用的说明。没接连接器也照样补。
func TestPersonalToolDescriptions(t *testing.T) {
	for _, c := range []struct {
		person string
		want   string
	}{{"主人", "（主人 的分类）"}, {brain.SharedPerson, ""}} {
		model := braintest.NewModel(t, braintest.Say("好的。"))
		session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &personalToolbox{},
			Thread: "t1", TextOnly: true}, brain.Options{MaxHistoryTurn: 6, ToolTimeout: 5 * time.Second}, quiet)
		textInput(t, session, brain.TextInput{Text: "记一下午饭 1200", Person: c.person, Language: "zh"})
		_ = session.Close()
		tools := model.Requests()[0].Tools
		if len(tools) == 0 || tools[0].Description != c.want {
			t.Errorf("%s 看到的说明：%+v", c.person, tools)
		}
	}
}

// 连接器的工具交给模型的定义换过写法、松一些：问主人之前按它原来的核对，参数不对就不问。
func TestConnectorArgumentsAreCheckedBeforeAsking(t *testing.T) {
	model := braintest.NewModel(t, braintest.Call("mail_send", map[string]any{}), braintest.Say("发给谁？"),
		braintest.Call("mail_send", map[string]any{"to": "a@example.com"}), braintest.Say("要发吗？"))
	connectors := &strictConnectors{fakeConnectors{owner: "主人"}}
	session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &fakeToolbox{},
		Connectors: connectors, Thread: "t1", TextOnly: true}, brain.Options{MaxHistoryTurn: 6, ToolTimeout: 5 * time.Second}, quiet)
	t.Cleanup(func() { _ = session.Close() })
	textInput(t, session, brain.TextInput{Text: "发封信", Person: "主人"})
	if result := toolResultOf(t, model.Requests()[1]); result["status"] != "invalid_arguments" {
		t.Errorf("参数不对，不问主人：%v", result)
	}
	textInput(t, session, brain.TextInput{Text: "给 a", Person: "主人"})
	if result := toolResultOf(t, model.Requests()[3]); result["status"] != "needs_confirmation" {
		t.Errorf("参数对了，问主人：%v", result)
	}
}

type strictConnectors struct{ fakeConnectors }

func (s *strictConnectors) SpecsFor(string) []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "mail_send", Description: "发信", Parameters: []byte(`{"type":"object"}`), RequiresConfirmation: true, Outside: brain.OutsideAlways,
		CheckArguments: func(arguments map[string]any) error {
			if arguments["to"] == nil {
				return errors.New("要写发给谁")
			}
			return nil
		}}}
}
