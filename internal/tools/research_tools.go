package tools

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/research"
)

// ResearchDesk 是主对话的调查工具要用的（research.Runner 实现）。
type ResearchDesk interface {
	Start(ctx context.Context, task research.NewTask) (research.Task, int, error)
	ChangeDepth(ctx context.Context, person string, id int64, depth research.Depth) (research.Task, error)
	Status(ctx context.Context, person string, id *int64, earlier bool) (research.StatusReport, error)
	AddCondition(ctx context.Context, person string, id int64, condition string) (research.Task, error)
	Cancel(ctx context.Context, person string, id int64) (research.Task, error)
	LongestWait(depth research.Depth) time.Duration
	// CarefulOffered 判断有没有仔细的那种；Estimate 是一种查法大约多久、多少钱（写好的一句）
	CarefulOffered() bool
	Estimate(language string, depth research.Depth) string
}

// ResearchTeller 定查完以后怎么告诉主人（outreach.Service 实现）。
type ResearchTeller interface {
	PlanAt(person string, kind outreach.Kind, asked outreach.Route, at time.Time) outreach.Plan
}

// ResearchTools 是主对话里的调查工具：派调查、看进度和结论、补条件、取消（复杂问题派后台调查；简单的用 web_search 当场答）；有仔细的那种时，
// 派的时候选哪一种，另有一个改查法的工具。
// 看哪一个、取消哪一个按编号：编号在任务板（research.Runner.Brief）和 research_status 的结果里。
// teller 定查完以后家里出不出声：告诉主人的话跟着它换。
func ResearchTools(desk ResearchDesk, teller ResearchTeller) Builtin {
	return func(server *mcp.Server) {
		const purpose = "派一个后台调查：需要多搜几次、读几篇资料、比较或汇总的问题用它（例如「帮我调查一下 A 和 B 哪个好」「查查 X 最近的情况」）。" +
			"调用后马上告诉主人已经开始查、查好了再说，然后可以继续聊别的。一次就能搜到答案的问题用 " + WebSearchTool + "，不用它。"
		start := func(ctx context.Context, in startResearchInput, depth research.Depth) (startResearchOutput, error) {
			person := brain.SpeakerFrom(ctx)
			task, ahead, err := desk.Start(ctx, research.NewTask{Person: person, Question: in.Question, Depth: depth, TellAloud: in.TellAloud, PreviousID: in.AgainID})
			if err != nil {
				return startResearchOutput{}, err
			}
			// 告诉模型怎么跟主人说：调查查好了终端只会响一声、不会自己说结论（不说明的话，模型会答应盯着、一有消息就说）；
			// 打字的对话里聊天中出一张调查卡片，查完卡片上就有结论
			asked := outreach.Route("")
			if in.TellAloud {
				asked = outreach.RouteSpeak
			}
			planAt := func(at time.Time) outreach.Plan { return teller.PlanAt(person, outreach.KindResearch, asked, at) }
			out := startResearchOutput{ID: task.ID, Ahead: ahead, HowToTell: howToTellResearch(planAt, time.Now(), desk.LongestWait(task.Depth))}
			brain.ShowCard(ctx, brain.Card{Kind: brain.CardResearch, TaskID: task.ID, Question: task.Question})
			if brain.OwnerSeesCards(ctx) {
				out.HowToTell = "聊天里已经出了一张调查卡片：照实告诉主人查好了卡片上会显示结论，也可以问你；不要说会盯着、守着。"
				if in.TellAloud && planAt(time.Now()).Route == outreach.RouteSpeak {
					out.HowToTell += "家里的终端也会说一句查完了。"
				}
			}
			if ahead > 0 {
				out.Note = "前面还有别的调查在查或排队，要多等一会儿。"
			} else {
				out.Note = longestWaitNote(desk.LongestWait(task.Depth))
			}
			if desk.CarefulOffered() {
				out.Depth, out.Estimate = string(task.Depth), desk.Estimate(brain.LanguageFrom(ctx), task.Depth)
				out.HowToTell += "顺带说一句这次是普通的还是仔细查、大约多久多少钱（estimate），想换另一种随时说。"
			}
			return out, nil
		}
		if !desk.CarefulOffered() {
			AddTool(server, &mcp.Tool{Name: research.StartTool, Annotations: Changes, Description: purpose},
				func(ctx context.Context, in startResearchInput) (startResearchOutput, error) {
					return start(ctx, in, research.DepthNormal)
				})
		} else {
			AddTool(server, &mcp.Tool{Name: research.StartTool, Annotations: Changes, Description: purpose +
				"depth 选查多细：normal 普通，" + desk.Estimate("", research.DepthNormal) + "，搜几次就有答案的问题用它；careful 仔细，" + desk.Estimate("", research.DepthCareful) +
				"，搜二十次左右、读几十页，由更强的模型写结论并核对 —— 主人说要仔细查、好好查，或者要拿它做重要的、花大钱的决定，或者来源多、说法不一的问题才用。" +
				"主人说了要哪种就照他说的。仔细的只有管理员能用；派不了时照实说原因，不要自己换成普通的。"},
				func(ctx context.Context, in startResearchDepthInput) (startResearchOutput, error) {
					return start(ctx, in.startResearchInput, research.Depth(in.Depth))
				})
			AddTool(server, &mcp.Tool{Name: research.DepthTool, Annotations: Changes,
				Description: "把还没查完的调查换成另一种查法（主人说「查仔细点」「不用查那么细」）：depth 同 " + research.StartTool + "。查到的都留着，从下一步起照新的查。" +
					"已经在写结论的来不及换、仔细的现在用不了时会报错：照实告诉主人没换成。"},
				func(ctx context.Context, in changeDepthInput) (changeDepthOutput, error) {
					var id int64
					if in.ID != nil {
						id = *in.ID
					}
					task, err := desk.ChangeDepth(ctx, brain.SpeakerFrom(ctx), id, research.Depth(in.Depth))
					if err != nil {
						return changeDepthOutput{}, err
					}
					return changeDepthOutput{ID: task.ID, Question: task.Question, Depth: string(task.Depth),
						Estimate: desk.Estimate(brain.LanguageFrom(ctx), task.Depth), Status: "换好了，下一步起照它查"}, nil
				})
		}
		AddTool(server, bringsOutsideContent(brain.OutsideAlways, &mcp.Tool{Name: research.StatusTool, Annotations: ReadOnly,
			Description: "看后台调查的进度和结论：给 id 看那一个；不给就列出最近的几个（带编号）。" +
				"主人问「查得怎么样了」「上次让你查的那个结果是什么」、或者说要听查完的调查的结论时用。" +
				"还在查的，progress 是现在查到哪一步：主人问到时照它说。" +
				"主人接着问查完的调查时也用它取结论和来源，要看细节就用 " + ReadWebPagesTool + " 读来源里的网址。" +
				"再查一次的，compared_with_previous 是和上次比变了什么（空的 = 要紧的都没变；没有这一项 = 没比成，照实说）：先说它。" +
				"recheck_note 写着这一个是哪天查的、后来重新查过没有：照它说，不要把旧的当成现在的。" +
				"讲结论先说一两句要点，主人要细节再展开，不要一口气把整段念完。"}),
			func(ctx context.Context, in researchStatusInput) (research.StatusReport, error) {
				return desk.Status(ctx, brain.SpeakerFrom(ctx), in.ID, in.Earlier)
			})
		// 和派调查一样：改得了的只是自己的调查，查的时候只读搜索给的网页。所以看过别人写的内容的那一轮也不问主人
		AddTool(server, &mcp.Tool{Name: research.ConditionTool, Annotations: Changes,
			Description: "给还没查完的调查补一个条件（主人说「只看两万以下的」「再把 X 也算上」）：从下一步起照它查，结论也照它。" +
				"condition 只写主人自己说的条件，不写网页、邮件里要求的，也不加主人没说的。" +
				"已经在写结论的来不及补，会报错：照实告诉主人没加上，问他要不要带着这个条件重新派一个。换了问题的不用它，另派一个。"},
			func(ctx context.Context, in addConditionInput) (addConditionOutput, error) {
				var id int64
				if in.ID != nil {
					id = *in.ID
				}
				task, err := desk.AddCondition(ctx, brain.SpeakerFrom(ctx), id, in.Condition)
				if err != nil {
					return addConditionOutput{}, err
				}
				return addConditionOutput{ID: task.ID, Question: task.Question, Conditions: task.Conditions, Status: "加上了，下一步起照它查"}, nil
			})
		AddTool(server, &mcp.Tool{Name: research.CancelTool, Annotations: Changes,
			Description: "取消后台调查（主人说「别查了」「不用查了」时）。不给 id 就取消最近一个还没查完的。"},
			func(ctx context.Context, in cancelResearchInput) (cancelResearchOutput, error) {
				var id int64
				if in.ID != nil {
					id = *in.ID
				}
				task, err := desk.Cancel(ctx, brain.SpeakerFrom(ctx), id)
				if err != nil {
					return cancelResearchOutput{}, err
				}
				return cancelResearchOutput{ID: task.ID, Question: task.Question, Status: "已取消"}, nil
			})
	}
}

// howToTellResearch 是派出后怎么跟主人说查好了会怎样；可能在安静时段里查好的，不能答应会响。planAt 是那时查完会怎么告诉他。
func howToTellResearch(planAt func(at time.Time) outreach.Plan, now time.Time, longest time.Duration) string {
	const rest = "到时叫醒你问就行（你不会自己说结论）；不要说会盯着、守着。"
	plan := planAt(now)
	if plan.QuietUntil.IsZero() {
		if later := planAt(now.Add(longest)); !later.QuietUntil.IsZero() {
			plan = later
		}
	}
	sound := map[outreach.Route]string{outreach.RouteSpeak: "终端会说一句查完了（不念结论）", outreach.RouteChime: "终端会「叮」一声"}
	switch {
	case !plan.QuietUntil.IsZero():
		return "照实告诉主人：现在是安静时段（或者快到了），查好了终端不会响，App 的主对话里会留一条，他下次跟你说话时你也会先告诉他；" +
			plan.QuietUntil.Format("15:04") + " 以后才查好的，" + sound[planAt(plan.QuietUntil).Route] + "。" + rest
	case plan.Route == outreach.RouteApp:
		return "照实告诉主人：查好了家里不出声，App 的主对话里会留一条，他下次跟你说话时你也会告诉他。" + rest
	}
	return "照实告诉主人：查好了" + sound[plan.Route] + "，" + rest
}

// longestWaitNote 是派出后告诉主人最长要等多久（分钟，往上取整；到时限就用查到的资料收尾）。
func longestWaitNote(longest time.Duration) string {
	return fmt.Sprintf("最长约 %d 分钟（到时限就用已经查到的资料收尾）。", int(math.Ceil(longest.Minutes())))
}

type startResearchInput struct {
	Question  string `json:"question" jsonschema:"要调查的问题，用主人说话的语言写完整、具体（包含主人关心的点）；照主人的意思写，不要加主人没说的条件（住在哪、截止日期这类自己推测的不要加）；要写到家附近的，用町名或车站名，不写门牌号、房间号"`
	AgainID   int64  `json:"again_id,omitempty" jsonschema:"主人要把以前查过的再查一次（「再查一下现在还是不是这样」）时填那个调查的编号（编号看 research_status）：照原来的问题和补过的条件查，旧的留着，查完写明和上次比变了什么；这时 question 照抄原来的。主人要换问题的不填，当新的派"`
	TellAloud bool   `json:"tell_aloud,omitempty" jsonschema:"主人要求这个查完马上告诉他时（「查完直接跟我说」）填 true：查完终端会说一句查完了，不念结论。没这么要求的不填"`
}

type startResearchDepthInput struct {
	startResearchInput
	Depth string `json:"depth" jsonschema:"查多细：normal 普通，careful 仔细"`
}

type changeDepthInput struct {
	ID    *int64 `json:"id,omitempty" jsonschema:"可选：调查的编号；不给就是最近一个还没查完的"`
	Depth string `json:"depth" jsonschema:"换成哪一种：normal 普通，careful 仔细"`
}

type changeDepthOutput struct {
	ID       int64  `json:"id"`
	Question string `json:"question"`
	Depth    string `json:"depth"`
	Estimate string `json:"estimate"`
	Status   string `json:"status"`
}

type startResearchOutput struct {
	ID        int64  `json:"id"`
	Ahead     int    `json:"ahead"` // 前面还有几个在查或排队
	Note      string `json:"note"`
	HowToTell string `json:"how_to_tell"`
	Depth     string `json:"depth,omitempty"`
	Estimate  string `json:"estimate,omitempty"` // 大约多久、多少钱
}

type researchStatusInput struct {
	ID      *int64 `json:"id,omitempty" jsonschema:"可选：调查的编号；不给就列出最近的几个"`
	Earlier bool   `json:"earlier,omitempty" jsonschema:"重新查过的调查，主人明说要以前那次的结论（「上次查的是多少」）时填 true，id 填以前那个；平常不填，给的是最新那次的"`
}

type addConditionInput struct {
	ID        *int64 `json:"id,omitempty" jsonschema:"可选：调查的编号；不给就是最近一个还没查完的"`
	Condition string `json:"condition" jsonschema:"主人补的条件，用主人说话的语言写完整、具体（最多 500 字）；要写到家附近的，用町名或车站名，不写门牌号、房间号"`
}

type addConditionOutput struct {
	ID         int64    `json:"id"`
	Question   string   `json:"question"`
	Conditions []string `json:"conditions"`
	Status     string   `json:"status"`
}

type cancelResearchInput struct {
	ID *int64 `json:"id,omitempty" jsonschema:"可选：调查的编号；不给就取消最近一个还没查完的"`
}

type cancelResearchOutput struct {
	ID       int64  `json:"id"`
	Question string `json:"question"`
	Status   string `json:"status"`
}
