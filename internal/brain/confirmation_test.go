package brain_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// owner 让登记过声纹的主人说一句（确认闸只认这样的话）。
func (k *talker) owner(text string) []realtimeproto.ServerEvent {
	k.t.Helper()
	return braintest.Ask(k.t, k.session, k.stream, braintest.Utterance{Text: text, Speaker: "主人", SpeakerChecked: true})
}

// toolResultOf 解出这次请求里最后一条工具结果（确认闸交给模型的 JSON）。
func toolResultOf(t *testing.T, request braintest.Request) map[string]any {
	t.Helper()
	last := request.Last()
	var result map[string]any
	if last.Role != brain.RoleTool || json.Unmarshal([]byte(last.Text), &result) != nil {
		t.Fatalf("最后一条应是确认闸的结果（JSON）：%+v", last)
	}
	return result
}

var deleteNoteThree = braintest.Call("delete_note", map[string]any{"ids": []any{3}})

func newGateTalker(t *testing.T, model brain.ChatModel, toolbox brain.Toolbox, timeout time.Duration) *talker {
	t.Helper()
	return newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, Tools: toolbox},
		brain.Options{MaxHistoryTurn: 6, ConfirmationTimeout: timeout})
}

// 同意：会破坏的调用先存下，由代码念给主人、问他；主人回答后，算不算同意由模型判断（测试直接指定它调用 confirm_action），
// 用当初存下的参数执行。有会破坏的工具时确认、取消的定义一直带着：每次请求的工具清单都一样（提示词缓存不失效）。
func TestConfirmationGateExecutesStoredCallOnConfirm(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("这个要你点头。"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("删好了。"),
		braintest.Say("好的。"))
	toolbox := &fakeToolbox{}
	k := newGateTalker(t, model, toolbox, 0)

	spoken := braintest.Spoken(k.owner("把那条删了"))
	if own, asked, found := strings.Cut(spoken, "这件事要你点头："); !found || own != "这个要你点头。" || !strings.Contains(asked, "参数 ids，「[3]」。要做吗？") {
		t.Fatalf("模型说完自己的话以后，由代码把要做的事原样念出来问：%q", spoken)
	}
	if len(toolbox.called()) != 0 {
		t.Fatal("确认之前不应执行")
	}
	held := toolResultOf(t, model.Requests()[1])
	if held["status"] != "needs_confirmation" || held["action_id"] != "act_1" || held["tool"] != "delete_note" || held["arguments"] == nil {
		t.Errorf("交给模型的应是待确认的要点（来自参数）：%v", held)
	}

	k.owner("嗯，删吧")
	if names := model.Requests()[0].ToolNames(); !slices.Contains(names, "confirm_action") || !slices.Contains(names, "cancel_action") {
		t.Errorf("有会破坏的工具时，第一轮就带着确认、取消两个工具：%v", names)
	}
	if got := toolbox.called(); !slices.Equal(got, []string{"delete_note"}) {
		t.Fatalf("确认后应执行：%v", got)
	}
	if ids := toolbox.argumentsOf(0)["ids"]; fmt.Sprint(ids) != "[3]" {
		t.Errorf("应按当初存下的参数执行：%v", ids)
	}
	if done := toolResultOf(t, model.Requests()[3]); done["status"] != "done" || done["result"] != `{"deleted":true}` {
		t.Errorf("执行结果应交回模型：%v", done)
	}

	k.owner("谢谢")
	for i, request := range model.Requests() {
		if names := request.ToolNames(); !slices.Equal(names, model.Requests()[0].ToolNames()) {
			t.Errorf("第 %d 次请求的工具清单变了（提示词缓存会失效）：%v", i+1, names)
		}
	}
}

// 拒绝：模型调用 cancel_action，作废、不执行；作废之后再确认那个编号也不执行。
func TestConfirmationGateCancel(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("要删掉第 3 条吗？"),
		braintest.Call("cancel_action", map[string]any{"action_id": "act_1"}), braintest.Say("好，不删了。"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("已经取消了。"))
	toolbox := &fakeToolbox{}
	k := newGateTalker(t, model, toolbox, 0)
	k.owner("把那条删了")
	k.owner("还是别删了")
	if len(toolbox.called()) != 0 {
		t.Errorf("取消了不应执行：%v", toolbox.called())
	}
	if result := toolResultOf(t, model.Requests()[3]); result["status"] != "cancelled" {
		t.Errorf("取消的结果：%v", result)
	}
	k.owner("嗯，删吧")
	if result := toolResultOf(t, model.Requests()[5]); result["status"] != "refused" || len(toolbox.called()) != 0 {
		t.Errorf("作废了的编号再确认也不执行：%v %v", result, toolbox.called())
	}
}

// 过期：问了之后超过时效才确认，不执行，告诉模型已经过期。
func TestConfirmationGateExpires(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("要删掉第 3 条吗？"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("已经过期了。"))
	toolbox := &fakeToolbox{}
	k := newGateTalker(t, model, toolbox, time.Nanosecond)
	k.owner("把那条删了")
	k.owner("可以")
	if len(toolbox.called()) != 0 {
		t.Errorf("过期了不应执行：%v", toolbox.called())
	}
	if result := toolResultOf(t, model.Requests()[3]); result["status"] != "refused" {
		t.Errorf("过期的确认应被拒：%v", result)
	}
}

// 不是登记过的人说的（没认出声纹）：会破坏的操作不做，也不存下等确认（之后主人确认那个编号也没有可执行的）。
func TestConfirmationGateDeniesUnverifiedVoice(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("这个我不能帮你删。"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("好的。"))
	toolbox := &fakeToolbox{}
	k := newGateTalker(t, model, toolbox, 0)
	k.say("把那条删了")
	if result := toolResultOf(t, model.Requests()[1]); result["status"] != "denied" {
		t.Errorf("没认出声纹：应直接不做：%v", result)
	}
	k.owner("嗯，删吧")
	if result := toolResultOf(t, model.Requests()[3]); result["status"] != "refused" || len(toolbox.called()) != 0 {
		t.Errorf("不应存下待确认的操作、不应执行：%v %v", result, toolbox.called())
	}
}

// 同一轮就确认（主人还没回答）：不执行。
func TestConfirmationGateRefusesSameTurn(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}),
		braintest.Say("要删掉第 3 条吗？"))
	toolbox := &fakeToolbox{}
	k := newGateTalker(t, model, toolbox, 0)
	k.owner("把那条删了")
	if len(toolbox.called()) != 0 {
		t.Errorf("同一轮自己确认不应执行：%v", toolbox.called())
	}
	if result := toolResultOf(t, model.Requests()[2]); result["status"] != "refused" {
		t.Errorf("同一轮的确认应被拒：%v", result)
	}
}

// 确认时塞了别的参数：不认（不按模型这次给的执行）；之后好好确认，执行的仍是当初存下的参数。
func TestConfirmationGateIgnoresChangedArguments(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("要删掉第 3 条吗？"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1", "ids": []any{9}}), braintest.Say("嗯？"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("删好了。"))
	toolbox := &fakeToolbox{}
	k := newGateTalker(t, model, toolbox, 0)
	k.owner("把那条删了")
	k.owner("删第 9 条吧")
	if len(toolbox.called()) != 0 {
		t.Fatalf("带了别的参数的确认不应执行：%v", toolbox.called())
	}
	k.owner("就删刚才那条")
	if got := toolbox.called(); len(got) != 1 || fmt.Sprint(toolbox.argumentsOf(0)["ids"]) != "[3]" {
		t.Errorf("执行的应是当初存下的参数：%v %v", got, toolbox.arguments)
	}
}

// deleteNotesArguments 是 delete_note 的参数（定义和内置工具一样由结构体生成）。
type deleteNotesArguments struct {
	IDs []int64 `json:"ids" jsonschema:"要删的记录的编号"`
}

// strictToolbox 的 delete_note 带着真正的参数定义；fail 不为 nil 时执行出错。记下每次调用带的主人的确认。
type strictToolbox struct {
	mu            sync.Mutex
	fail          error
	confirmations []brain.Confirmation
}

func (b *strictToolbox) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "delete_note", Parameters: brain.ParametersFor[deleteNotesArguments](), RequiresConfirmation: true}}
}

func (b *strictToolbox) Call(ctx context.Context, _ brain.ToolCall) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	confirmation, _ := brain.ConfirmationFrom(ctx)
	b.confirmations = append(b.confirmations, confirmation)
	if b.fail != nil {
		return "", b.fail
	}
	return `{"deleted":true}`, nil
}

func (b *strictToolbox) calls() []brain.Confirmation {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.confirmations)
}

// 参数不合工具的定义（编号写成了字符串）：问主人之前就交回哪里不对，不存下待确认的操作（之后确认那个编号也没有可执行的）。
func TestConfirmationGateRejectsInvalidArgumentsBeforeAsking(t *testing.T) {
	model := braintest.NewModel(t, braintest.Call("delete_note", map[string]any{"ids": "3"}), braintest.Say("编号不对，我再看看。"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("好的。"))
	toolbox := &strictToolbox{}
	k := newGateTalker(t, model, toolbox, 0)
	k.owner("把 3 号删了")
	if result := toolResultOf(t, model.Requests()[1]); result["status"] != "invalid_arguments" || result["action_id"] != nil {
		t.Errorf("参数不对：应交回哪里不对、不存下：%v", result)
	}
	k.owner("删吧")
	if result := toolResultOf(t, model.Requests()[3]); result["status"] != "refused" || len(toolbox.calls()) != 0 {
		t.Errorf("没存下的操作不能确认、不执行：%v（执行了 %d 次）", result, len(toolbox.calls()))
	}
}

// 主人确认后执行：带上主人的确认（编号、工具、谁确认的）交给工具箱；执行失败时交回 failed（不是 done），模型不会说「删好了」。
func TestConfirmedExecutionCarriesConfirmationAndReportsFailure(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("要删掉第 3 条吗？"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("没删成。"))
	toolbox := &strictToolbox{fail: errors.New("记事本数据库写不进去")}
	k := newGateTalker(t, model, toolbox, 0)
	k.owner("把 3 号删了")
	k.owner("删吧")
	if got := toolbox.calls(); len(got) != 1 || got[0].ActionID != "act_1" || got[0].Tool != "delete_note" || got[0].Person != "主人" || len(got[0].Items) == 0 {
		t.Fatalf("执行时要带上主人的确认：%+v", got)
	}
	result := toolResultOf(t, model.Requests()[3])
	if result["status"] != "failed" || !strings.Contains(result["result"].(string), "写不进去") {
		t.Errorf("确认后执行失败：应交回 failed 和出错的原因：%v", result)
	}
}

// requestMentions 判断这次请求的消息里有没有出现 text（看历史里带着哪一轮）。
func requestMentions(request braintest.Request, text string) bool {
	return slices.ContainsFunc(request.Messages, func(message brain.ChatMessage) bool { return strings.Contains(message.Text, text) })
}

// 开着声纹、这句却算不出来（很短的话常这样）：沿用这次醒着期间最近认出的人的对话，但不算声纹确认——
// 接得上刚才问到一半的事，确认不了会破坏的操作。
func TestUncheckableSpeakerContinuesButCannotConfirm(t *testing.T) {
	model := braintest.NewModel(t, deleteNoteThree, braintest.Say("要删第 3 条吗？"),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}), braintest.Say("好的。"))
	toolbox := &fakeToolbox{}
	k := newGateTalker(t, model, toolbox, 0)
	k.owner("把第 3 条删了")
	braintest.Ask(t, k.session, k.stream, braintest.Utterance{Text: "删吧", CheckFailed: true})
	requests := model.Requests()
	if len(requests) != 4 || !requestMentions(requests[2], "把第 3 条删了") {
		t.Fatalf("算不出声纹的这句应接着主人的对话（历史里有主人刚才那轮）：%d 次请求", len(requests))
	}
	if result := toolResultOf(t, requests[3]); result["status"] != "refused" || len(toolbox.called()) != 0 {
		t.Errorf("沿用的人不算声纹确认：不应执行 %v %v", result, toolbox.called())
	}
}
