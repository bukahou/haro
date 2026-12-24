package brain_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/money"
)

// capReached 是额度那一层交出的「这个月到上限了」（能念给主人，能认出是月度上限）。
type capReached struct{}

func (capReached) Error() string        { return "这个月到上限了" }
func (capReached) Is(target error) bool { return target == brain.ErrMonthlyCapReached }
func (capReached) Phrase() (string, map[string]string) {
	return brain.PhraseOverMonthlyBudgetRaisable, map[string]string{"spent": "3001", "limit": "3000", "raise": "500"}
}

// fakeCap 记下被提高了几次、每次带的主人的确认。
type fakeCap struct {
	mu            sync.Mutex
	raises        []string
	confirmations []brain.Confirmation
}

func (f *fakeCap) RaiseMonthlyCap(ctx context.Context, person string) (money.Amount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	confirmation, _ := brain.ConfirmationFrom(ctx)
	f.raises = append(f.raises, person)
	f.confirmations = append(f.confirmations, confirmation)
	return money.Of(3000+500*float64(len(f.raises)), "JPY"), nil
}

func (f *fakeCap) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.raises) }

// judgeInstructions 是测试里代理「额度判断」的正文。
const judgeInstructions = "只判断要不要提高上限、同不同意。"

func newCapTalker(t *testing.T, model, judge brain.ChatModel, cap brain.MonthlyCap) *talker {
	t.Helper()
	return newCapTalkerWith(t, model, &brain.Agent{Name: "额度判断", Model: judge, Instructions: judgeInstructions}, cap)
}

func newCapTalkerWith(t *testing.T, model brain.ChatModel, overBudget *brain.Agent, cap brain.MonthlyCap) *talker {
	t.Helper()
	return newTalker(t, brain.Components{Front: brain.Agent{Model: model}, Synthesizer: fakeSynthesizer{}, MonthlyCap: cap, OverBudget: overBudget},
		brain.Options{MaxHistoryTurn: 6, MonthlyRaise: money.Of(500, "JPY")})
}

// 上限到了、主人说的不是要提高：不回答，念固定的话（到上限了、怎么提高）；判断用的模型说了话也不念。
func TestOverBudgetSpeaksFixedPhrase(t *testing.T) {
	model := braintest.NewModel(t, braintest.Reply{Err: capReached{}})
	judge := braintest.NewModel(t, braintest.Say("今天东京晴天，最高 18 度。"))
	cap := &fakeCap{}
	k := newCapTalker(t, model, judge, cap)
	spoken := braintest.Spoken(k.owner("今天天气怎么样"))
	if !strings.Contains(spoken, "到上限") || !strings.Contains(spoken, "500") || strings.Contains(spoken, "晴天") {
		t.Errorf("应只念固定的话（判断用的模型说的不念）：%q", spoken)
	}
	request := judge.LastRequest()
	if len(request.Messages) != 2 || request.Messages[0].Text != judgeInstructions || request.Last().Text != "今天天气怎么样" ||
		!slicesContains(request.ToolNames(), "raise_monthly_cap") {
		t.Errorf("判断用的调用用代理的正文、不带历史，只给提高上限的工具：%+v %v", request.Messages, request.ToolNames())
	}
	if cap.count() != 0 {
		t.Error("没要提高就不该提高")
	}
}

// 判断用的调用只给代理允许名单里的工具（覆盖目录里的定义去掉了提高上限：就不给它）。
func TestOverBudgetOffersOnlyAllowedTools(t *testing.T) {
	model := braintest.NewModel(t, braintest.Reply{Err: capReached{}})
	judge := braintest.NewModel(t, braintest.Say(""))
	k := newCapTalkerWith(t, model, &brain.Agent{Name: "额度判断", Model: judge, Instructions: judgeInstructions,
		Tools: []string{"confirm_action", "cancel_action"}}, &fakeCap{})
	k.owner("把上限提高一点")
	if names := judge.LastRequest().ToolNames(); slicesContains(names, "raise_monthly_cap") {
		t.Errorf("允许名单里没有提高上限：不该给它 %v", names)
	}
}

// 判断用的模型调用了没给它的工具（允许名单里没有提高上限）：不执行——不存待确认的操作，下一句确认那个编号也提高不了。
func TestOverBudgetIgnoresToolsNotOffered(t *testing.T) {
	model := braintest.NewModel(t, braintest.Reply{Err: capReached{}}, braintest.Reply{Err: capReached{}})
	judge := braintest.NewModel(t, braintest.Call("raise_monthly_cap", nil),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}))
	cap := &fakeCap{}
	k := newCapTalkerWith(t, model, &brain.Agent{Name: "额度判断", Model: judge, Instructions: judgeInstructions,
		Tools: []string{"confirm_action", "cancel_action"}}, cap)
	k.owner("把上限提高一点")
	k.owner("可以")
	if cap.count() != 0 {
		t.Errorf("没交给它的工具不该执行：提高了 %d 次", cap.count())
	}
}

// 额度判断的正文里引用的工具名只填它允许名单里有的（nil = 全部）。
func TestOverBudgetPromptValuesFollowAllowList(t *testing.T) {
	all := brain.OverBudgetPromptValues(nil)
	if all["RaiseTool"] != "raise_monthly_cap" || all["ConfirmTool"] != "confirm_action" || all["CancelTool"] != "cancel_action" {
		t.Errorf("不限名单时三个都填：%v", all)
	}
	if only := brain.OverBudgetPromptValues([]string{"raise_monthly_cap"}); len(only) != 1 || only["RaiseTool"] != "raise_monthly_cap" {
		t.Errorf("只填名单里有的：%v", only)
	}
}

// 主人在家里要提高：告诉他去 App 里点（固定的话），他说「可以」也不提高，再告诉他一遍；在 App 里点了才提高，带着他的确认。
func TestOverBudgetRaiseIsConfirmedInTheApp(t *testing.T) {
	model := braintest.NewModel(t, braintest.Reply{Err: capReached{}}, braintest.Reply{Err: capReached{}})
	judge := braintest.NewModel(t, braintest.Call("raise_monthly_cap", nil),
		braintest.Call("confirm_action", map[string]any{"action_id": "act_1"}))
	cap := &fakeCap{}
	k := newCapTalker(t, model, judge, cap)
	for _, said := range []string{"帮我把额度提高一点", "可以"} {
		if spoken := braintest.Spoken(k.owner(said)); !strings.Contains(spoken, "500") || !strings.Contains(spoken, "App 里点") || cap.count() != 0 {
			t.Fatalf("%s：应告诉他去 App 里点（没有提高）：%q 提高了 %d 次", said, spoken, cap.count())
		}
	}
	second := judge.Requests()[1]
	if !slicesContains(second.ToolNames(), "confirm_action") || !strings.Contains(second.Messages[1].Text, "act_1") || !strings.Contains(second.Messages[1].Text, "家里口头同意不算") ||
		!strings.HasSuffix(second.Messages[1].Text, "\n</situation>") {
		t.Errorf("第二句的判断要看得到等着的操作：%+v %v", second.Messages, second.ToolNames())
	}
}

// 上限到了以后提出来的也有卡片能点：家里说的记在历史里（「等你处理」点进去就是它），打字的当场就出、说清在卡片上点；点了就提高。
func TestOverBudgetRaiseLeavesACard(t *testing.T) {
	for name, typed := range map[string]bool{"家里": false, "打字": true} {
		t.Run(name, func(t *testing.T) {
			store, err := conversationstore.OpenSQLite(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			options := brain.Options{MaxHistoryTurn: 6, MonthlyRaise: money.Of(500, "JPY")}
			book := brain.NewConversationBook(store, options, quiet)
			if err := book.KeepConfirmationsIn(store); err != nil {
				t.Fatal(err)
			}
			model := braintest.NewModel(t, braintest.Reply{Err: capReached{}}, braintest.Say("提高了。"))
			cap := &fakeCap{}
			activity := &activityRecorder{}
			parts := brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Synthesizer: fakeSynthesizer{}, MonthlyCap: cap, Conversations: book,
				OverBudget: &brain.Agent{Name: "额度判断", Model: braintest.NewModel(t, braintest.Call("raise_monthly_cap", nil)), Instructions: judgeInstructions}}
			thread, typedParts := "", parts
			typedParts.TextOnly, typedParts.Activity = true, activity
			if typed {
				thread = "t1"
				typedParts.Thread = thread
				session := brain.NewSession(typedParts, options, quiet)
				t.Cleanup(func() { _ = session.Close() })
				textInput(t, session, brain.TextInput{Text: "把上限提高一点", Person: "主人", Language: "zh"})
				record, _, _ := store.LoadConversation("主人", thread)
				said := record.History[0].Messages[len(record.History[0].Messages)-1].Text
				if _, cards := activity.snapshot(); len(cards) != 1 || cards[0].Kind != brain.CardConfirmation || cards[0].Tool != "raise_monthly_cap" || !strings.Contains(said, "卡片") || !strings.Contains(said, "500") || strings.Contains(said, "跟我说一声") {
					t.Errorf("当场出卡片、说清在卡片上点：%q %+v", said, cards)
				}
			} else {
				newTalker(t, parts, options).owner("把上限提高一点")
			}
			record, ok, _ := store.LoadConversation("主人", thread)
			if !ok {
				t.Fatal("没记进历史")
			}
			var carded *brain.Card
			for _, message := range record.History[0].Messages {
				if message.Card != nil {
					carded = message.Card
				}
			}
			if carded == nil || carded.Kind != brain.CardConfirmation || carded.Tool != "raise_monthly_cap" || !actionOpen(t, book, "主人", thread, carded.ActionID) || cap.count() != 0 {
				t.Fatalf("历史里要有那张确认卡片：%+v %+v", carded, record.History[0].Messages)
			}
			typedParts.Thread = thread
			clicking := brain.NewSession(typedParts, options, quiet)
			t.Cleanup(func() { _ = clicking.Close() })
			textInput(t, clicking, brain.TextInput{Person: "主人", Language: "zh", Decision: &brain.Decision{ActionID: carded.ActionID, Confirm: true}})
			if cap.count() != 1 {
				t.Errorf("在卡片上点了：提高了 %d 次", cap.count())
			}
		})
	}
}

// 不是登记过声纹的人：不能提高（照样念到上限的话）。
func TestOverBudgetRaiseNeedsRegisteredVoice(t *testing.T) {
	model := braintest.NewModel(t, braintest.Reply{Err: capReached{}})
	judge := braintest.NewModel(t, braintest.Call("raise_monthly_cap", nil))
	cap := &fakeCap{}
	k := newCapTalker(t, model, judge, cap)
	spoken := braintest.Spoken(k.ask("把额度提高一点"))
	if !strings.Contains(spoken, "到上限") || cap.count() != 0 {
		t.Errorf("没认出是登记的人：不提高，念到上限的话：%q", spoken)
	}
}

// 平时（没到上限）也能提出来要提高：工具在清单里，照样过确认闸、在 App 里点。
func TestRaiseToolOfferedNormally(t *testing.T) {
	model := braintest.NewModel(t, braintest.Say("好的。"))
	k := newCapTalker(t, model, braintest.NewModel(t), &fakeCap{})
	k.say("你好")
	if names := model.LastRequest().ToolNames(); !slicesContains(names, "raise_monthly_cap") {
		t.Errorf("接了上限时平时也该有提高上限的工具：%v", names)
	}
}

func slicesContains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}
