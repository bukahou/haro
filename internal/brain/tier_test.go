package brain_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// tierGate 是给不给用难题的替身：refusal 为 nil 就给用。
type tierGate struct{ refusal error }

func (g *tierGate) AllowHard(context.Context, string) error { return g.refusal }

// hardChat 是有难题那一档的打字对话：front 是平常的模型，hard 是难题的；平常的那档还配着能接手的强模型（strong，不该被难题用到）。
type hardChat struct {
	*typedChat
	hard, strong *braintest.Model
	gate         *tierGate
}

func newHardChat(t *testing.T, front []braintest.Reply, hard ...braintest.Reply) hardChat {
	t.Helper()
	c := hardChat{typedChat: newTypedChat(t, brain.Options{HardThinkingLimit: 5 * time.Minute}, front...), hard: braintest.NewModel(t, hard...),
		strong: braintest.NewModel(t), gate: &tierGate{}}
	c.adjust = func(parts *brain.Components) {
		parts.Hard = &brain.Agent{Name: "难题", Model: pricedModel{c.hard}, MaxSteps: 4}
		parts.HardGate = c.gate
		parts.Handoff = brain.Handoff{Agent: &brain.Agent{Name: "强模型", Model: c.strong, MaxSteps: 4}, OnCorrection: true}
		parts.Consulted = func(turn []brain.ChatMessage) []brain.Source {
			if slices.ContainsFunc(turn, func(m brain.ChatMessage) bool { return m.ToolName == "look" }) {
				return []brain.Source{pageA, pageB}
			}
			return nil
		}
	}
	return c
}

// ask 用一档说一句，返回结束的事件。
func (c hardChat) ask(text string, tier brain.AnswerTier) (string, realtimeproto.ResponseDone, error) {
	c.t.Helper()
	session := c.session()
	defer session.Close()
	if err := session.SubmitText(brain.TextInput{Text: text, Person: "主人", Language: "zh", Tier: tier}); err != nil {
		return "", realtimeproto.ResponseDone{}, err
	}
	said, done := finish(c.t, session)
	return said, done, nil
}

// 难题的一轮从头到尾由难题那档回答：系统提示词和平常一样（少了「请更强的模型重答」那一项），花的钱标成难题；哪一档答的跟着那一轮存，
// 重启后还在。两档来回换：历史照样带着，带给模型的历史里没有思考块。
func TestHardTierAnswersWholeTurn(t *testing.T) {
	look := braintest.Call("look", nil)
	look.Thinks, look.Replay = true, &brain.ProviderReplay{Provider: "test", Data: []byte(`{}`)}
	c := newHardChat(t, []braintest.Reply{braintest.Say("日常的。"), braintest.Say("又是日常。")}, look, citing("难题的。", "甲说的。", pageA))
	if _, _, err := c.ask("一", ""); err != nil {
		t.Fatal(err)
	}
	said, done, err := c.ask("二", brain.TierHard)
	if err != nil || done.Status != realtimeproto.StatusCompleted || said != "难题的。甲说的。" {
		t.Fatalf("难题的一轮：%q %+v %v", said, done, err)
	}
	c.open() // 重启
	if _, _, err := c.ask("三", brain.TierDaily); err != nil {
		t.Fatal(err)
	}
	var tiers []brain.AnswerTier
	for _, turn := range c.turns() {
		tiers = append(tiers, turn.Tier)
	}
	if !reflect.DeepEqual(tiers, []brain.AnswerTier{brain.TierDaily, brain.TierHard, brain.TierDaily}) {
		t.Errorf("每一轮是哪一档答的 = %v", tiers)
	}
	front, hard := c.model.Requests(), c.hard.Requests()
	if len(front) != 2 || len(hard) != 2 || len(c.strong.Requests()) != 0 {
		t.Fatalf("请求次数：平常 %d、难题 %d、强模型 %d", len(front), len(hard), len(c.strong.Requests()))
	}
	if !slices.Contains(front[0].ToolNames(), "ask_stronger_model") || slices.Contains(hard[0].ToolNames(), "ask_stronger_model") {
		t.Errorf("难题不该有「请更强的模型重答」：%v", hard[0].ToolNames())
	}
	if replay := hard[1].Messages[len(hard[1].Messages)-2].Replay; replay == nil {
		t.Error("同一轮里下一步要带回思考块")
	}
	for _, message := range front[1].Messages {
		if message.Replay != nil {
			t.Error("换了档以后，历史里不该带着思考块")
		}
	}
	if !reflect.DeepEqual(c.activity.thinking, []bool{true, false}) {
		t.Errorf("告诉 App 在想 = %v", c.activity.thinking)
	}
}

// 平常那档在回答下面列这一轮查到、读过的网页，不是逐句的；难题那档只列模型真引用了的。没查东西的都没有。
func TestSourcesByTier(t *testing.T) {
	look := braintest.Call("look", nil)
	c := newHardChat(t, []braintest.Reply{look, braintest.Say("平常的。"), braintest.Say("没查。")},
		look, citing("难题的。", "甲说的。", pageA), look, braintest.Say("没引用。"))
	for _, tier := range []brain.AnswerTier{brain.TierDaily, brain.TierHard, brain.TierHard, brain.TierDaily} {
		if _, _, err := c.ask("问", tier); err != nil {
			t.Fatal(err)
		}
	}
	want := []brain.TurnSources{{List: []brain.Source{pageA, pageB}}, {List: []brain.Source{pageA}, Cited: true}}
	if !reflect.DeepEqual(c.activity.sources, want) {
		t.Errorf("告诉 App 的 = %+v", c.activity.sources)
	}
	turns := c.turns()
	if got := brain.SourcesOf(turns[0].Messages); !reflect.DeepEqual(got, want[0]) {
		t.Errorf("存下的 = %+v", got)
	}
}

// 不给用难题时什么都没开始：不记进对话、不问任何模型；重新回答时原来的还在，能接着换。
func TestHardTierRefusedBeforeStarting(t *testing.T) {
	c := newHardChat(t, []braintest.Reply{braintest.Say("旧的。"), braintest.Say("新的。")})
	if _, _, err := c.ask("一", ""); err != nil {
		t.Fatal(err)
	}
	c.gate.refusal = &brain.TierError{Block: brain.TierAdminOnly}
	var refused *brain.TierError
	if _, _, err := c.ask("二", brain.TierHard); !errors.As(err, &refused) || refused.Block != brain.TierAdminOnly {
		t.Fatalf("不是管理员：%v", err)
	}
	session := c.session()
	if err := session.SubmitText(brain.TextInput{Person: "主人", Language: "zh", Tier: brain.TierHard,
		Revision: &brain.RevisionRequest{Kind: brain.Regenerate, Seq: 1}}); !errors.As(err, &refused) {
		t.Fatalf("重新回答：%v", err)
	}
	_ = session.Close()
	if text, _, outcome := c.revise(brain.Regenerate, 1); !outcome.Changed || text != "新的。" {
		t.Errorf("被拒之后那一轮应还能换：%q %+v", text, outcome)
	}
	if turns := c.turns(); len(turns) != 1 || len(c.hard.Requests()) != 0 {
		t.Errorf("应只有一轮、没问过难题的模型：%d 轮、%d 次", len(turns), len(c.hard.Requests()))
	}
	// 没有这一档
	c.adjust = nil
	if _, _, err := c.ask("三", brain.TierHard); !errors.As(err, &refused) || refused.Block != brain.TierClosed {
		t.Errorf("没有这一档：%v", err)
	}
}

// 难题出错就是出错：照失败记，原因和一句说明交给 App，平常的模型、强模型都不替它答，也不把固定的话当成回答。
func TestHardTierFailures(t *testing.T) {
	overHard := &brain.TierError{Block: brain.TierBudgetReached, Values: map[string]string{"spent": "12000", "limit": "12000", "currency": "JPY"}}
	cases := []struct {
		name  string
		reply braintest.Reply
		code  brain.FailureCode
		said  string
	}{
		{"连不上", braintest.Reply{Err: fmt.Errorf("%w：断了", brain.ErrModelUnavailable)}, brain.FailureHardUnavailable,
			"难题用的模型现在连不上，这一句没有答成。过一会儿再试，或者换成日常。"},
		{"想得太久", braintest.Reply{Thinks: true, Err: fmt.Errorf("%w：%w", brain.ErrModelUnavailable, brain.ErrThinkingTimeout)},
			brain.FailureThinkingTimeout, "想了 5 分钟还没开始回答，先停下了，没有答成。可以再试一次，或者把问题拆小一点。"},
		{"答到一半到了上限", braintest.Reply{Chunks: []string{"先说"}, Err: overHard}, brain.FailureHardBudget,
			"难题这个月已经花了约 12,000 日元，到了它的上限 12,000 日元，下个月一号恢复。换回日常可以接着聊。"},
		{"想完了没写", braintest.Reply{Truncated: true}, brain.FailureGeneration,
			"想完了，但没有写出回答（可能把输出的上限用在思考上了）。可以再试一次，或者把问题拆小一点。"},
		{"模型不收", braintest.Reply{Err: brain.ErrModelRefused}, brain.FailureGeneration,
			"大模型那边不收我的请求，没法回答。多半是账户或者设置的问题，要去看一下。"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			c := newHardChat(t, []braintest.Reply{braintest.Say("日常的。")}, test.reply)
			said, done, err := c.ask("难", brain.TierHard)
			if err != nil || done.Status != realtimeproto.StatusFailed {
				t.Fatalf("应照失败结束：%+v %v", done, err)
			}
			if want := []brain.AnswerFailure{{Code: test.code, Said: test.said}}; !reflect.DeepEqual(c.activity.failures, want) {
				t.Errorf("告诉 App 的 = %+v", c.activity.failures)
			}
			if turn := c.turns()[0]; turn.Ending != brain.EndingFailed || len(c.model.Requests())+len(c.strong.Requests()) != 0 {
				t.Errorf("应记成出错、没换别的模型：%s（说出 %q）", turn.Ending, said)
			}
			// 换成日常重新回答
			session := c.session()
			if err := session.SubmitText(brain.TextInput{Person: "主人", Language: "zh", Tier: brain.TierDaily,
				Revision: &brain.RevisionRequest{Kind: brain.Regenerate, Seq: 1}}); err != nil {
				t.Fatal(err)
			}
			finish(t, session)
			_ = session.Close()
			if turn := c.turns()[0]; turn.Tier != brain.TierDaily || turn.Ending != brain.EndingCompleted {
				t.Errorf("换成日常重新回答以后：%s %s", turn.Tier, turn.Ending)
			}
		})
	}
}

// 重新回答、接着写照那一轮用过的那档；旧版本记着自己是哪一档答的。难题重新回答没答成时留着原来的，说明原因。
func TestRevisionsKeepTheTier(t *testing.T) {
	cut := braintest.Say("写到一半")
	cut.Truncated = true
	c := newHardChat(t, []braintest.Reply{braintest.Say("日常的。")}, cut, braintest.Say("，写完了。"),
		braintest.Reply{Err: brain.ErrModelUnavailable})
	if _, _, err := c.ask("难", brain.TierHard); err != nil {
		t.Fatal(err)
	}
	if _, _, outcome := c.revise(brain.ContinueAnswer, 1); !outcome.Changed || c.turns()[0].Tier != brain.TierHard {
		t.Fatalf("接着写：%+v %+v", outcome, c.turns()[0].Tier)
	}
	_, done, outcome := c.revise(brain.Regenerate, 1)
	if done.Status != realtimeproto.StatusFailed || outcome.Changed || outcome.Said != c.activity.failures[0].Said ||
		c.activity.failures[0].Code != brain.FailureHardUnavailable {
		t.Errorf("难题重新回答没答成：%+v %+v %+v", done, outcome, c.activity.failures)
	}
	session := c.session()
	if err := session.SubmitText(brain.TextInput{Person: "主人", Language: "zh", Tier: brain.TierDaily,
		Revision: &brain.RevisionRequest{Kind: brain.Regenerate, Seq: 1}}); err != nil {
		t.Fatal(err)
	}
	finish(t, session)
	_ = session.Close()
	if versions := c.versions(1); len(versions) != 1 || versions[0].Tier != brain.TierHard || c.turns()[0].Tier != brain.TierDaily {
		t.Errorf("旧版本是难题答的、现在是日常：%+v %s", versions, c.turns()[0].Tier)
	}
}

// 日常想得太久停下时，说的是想太久了，不说连不上（下一句照样去问）；真的连不上才说连不上。
func TestDailyThinkingTooLongIsNotUnreachable(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{{fmt.Errorf("%w：%w", brain.ErrModelUnavailable, brain.ErrThinkingTimeout), "想了太久"}, {fmt.Errorf("%w：断了", brain.ErrModelUnavailable), "连不上"}} {
		chat := newHardChat(t, []braintest.Reply{{Thinks: true, Err: c.err}})
		if said, _, err := chat.ask("数一数", brain.TierDaily); err != nil || !strings.Contains(said, c.want) {
			t.Errorf("说的是 %q（%v），应有「%s」", said, err, c.want)
		}
	}
}

// 难题已经改过东西、之后才没答成：说明里先写前面的事办好了、不要重发；没改过东西的不写。
func TestHardFailureSaysWhatIsAlreadyDone(t *testing.T) {
	down := braintest.Reply{Err: fmt.Errorf("%w：断了", brain.ErrModelUnavailable)}
	for name, c := range map[string]struct {
		replies []braintest.Reply
		done    bool
	}{"记好了才断": {[]braintest.Reply{braintest.Call("save", nil), down}, true}, "什么都没做就断": {[]braintest.Reply{down}, false}} {
		chat := newHardChat(t, []braintest.Reply{braintest.Say("日常的。")}, c.replies...)
		if _, _, err := chat.ask("帮我记一条明天三点开会", brain.TierHard); err != nil {
			t.Fatal(err)
		}
		if said := chat.activity.failures[0].Said; strings.Contains(said, "已经办好了") != c.done || !strings.Contains(said, "连不上") {
			t.Errorf("%s：说的是 %q", name, said)
		}
	}
}
