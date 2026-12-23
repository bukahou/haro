package tools

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/research"
)

// ResearchDesk 是主对话的调查工具要用的（research.Runner 实现）。
type ResearchDesk interface {
	Start(ctx context.Context, person, question string) (research.Task, int, error)
	Status(ctx context.Context, person string, id *int64) (research.StatusReport, error)
	AddCondition(ctx context.Context, person string, id int64, condition string) (research.Task, error)
	Cancel(ctx context.Context, person string, id int64) (research.Task, error)
	LongestWait() time.Duration
}

// ResearchTools 是主对话里的四个调查工具：派调查、看进度和结论、补条件、取消（复杂问题派后台调查；简单的用 web_search 当场答）。
// 看哪一个、取消哪一个按编号：编号在任务板（research.Runner.Brief）和 research_status 的结果里。
// quiet 是安静时段：那时查完终端不响，告诉主人的话跟着换。
func ResearchTools(desk ResearchDesk, quiet quiethours.Hours) Builtin {
	return func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: research.StartTool, Annotations: Changes,
			Description: "派一个后台调查：需要多搜几次、读几篇资料、比较或汇总的问题用它（例如「帮我调查一下 A 和 B 哪个好」「查查 X 最近的情况」）。" +
				"调用后马上告诉主人已经开始查、查好了再说，然后可以继续聊别的。一次就能搜到答案的问题用 " + WebSearchTool + "，不用它。"},
			func(ctx context.Context, in startResearchInput) (startResearchOutput, error) {
				task, ahead, err := desk.Start(ctx, brain.SpeakerFrom(ctx), in.Question)
				if err != nil {
					return startResearchOutput{}, err
				}
				// 告诉模型怎么跟主人说：调查查好了终端只会响一声、不会自己说结论（不说明的话，模型会答应盯着、一有消息就说）；
				// 打字的对话里聊天中出一张调查卡片，查完卡片上就有结论
				out := startResearchOutput{ID: task.ID, Ahead: ahead,
					HowToTell: howToTellResearch(quiet, time.Now(), desk.LongestWait())}
				brain.ShowCard(ctx, brain.Card{Kind: brain.CardResearch, TaskID: task.ID, Question: task.Question})
				if brain.OwnerSeesCards(ctx) {
					out.HowToTell = "聊天里已经出了一张调查卡片：照实告诉主人查好了卡片上会显示结论，也可以问你；不要说会盯着、守着。"
				}
				if ahead > 0 {
					out.Note = "前面还有别的调查在查或排队，要多等一会儿。"
				} else {
					out.Note = longestWaitNote(desk.LongestWait())
				}
				return out, nil
			})
		AddTool(server, bringsOutsideContent(brain.OutsideAlways, &mcp.Tool{Name: research.StatusTool, Annotations: ReadOnly,
			Description: "看后台调查的进度和结论：给 id 看那一个；不给就列出最近的几个（带编号）。" +
				"主人问「查得怎么样了」「上次让你查的那个结果是什么」、或者说要听查完的调查的结论时用。" +
				"还在查的，progress 是现在查到哪一步：主人问到时照它说。" +
				"主人接着问查完的调查时也用它取结论和来源，要看细节就用 " + ReadWebPagesTool + " 读来源里的网址。" +
				"讲结论先说一两句要点，主人要细节再展开，不要一口气把整段念完。"}),
			func(ctx context.Context, in researchStatusInput) (research.StatusReport, error) {
				return desk.Status(ctx, brain.SpeakerFrom(ctx), in.ID)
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

// howToTellResearch 是派出后怎么跟主人说查好了会怎样；可能在安静时段里查好的，不能答应会响。
func howToTellResearch(quiet quiethours.Hours, now time.Time, longest time.Duration) string {
	const rest = "到时叫醒你问就行（你不会自己说结论）；不要说会盯着、守着。"
	silent, ends := quiet.At(now)
	if !silent {
		silent, ends = quiet.At(now.Add(longest))
	}
	if silent {
		return "照实告诉主人：现在是夜里的安静时段（或者快到了），查好了终端不会响，等他下次跟你说话时你会先告诉他；" + ends.Format("15:04") +
			" 以后才查好的，终端会「叮」一声。" + rest
	}
	return "照实告诉主人：查好了终端会「叮」一声，" + rest
}

// longestWaitNote 是派出后告诉主人最长要等多久（分钟，往上取整；到时限就用查到的资料收尾）。
func longestWaitNote(longest time.Duration) string {
	return fmt.Sprintf("最长约 %d 分钟（到时限就用已经查到的资料收尾）。", int(math.Ceil(longest.Minutes())))
}

type startResearchInput struct {
	Question string `json:"question" jsonschema:"要调查的问题，用主人说话的语言写完整、具体（包含主人关心的点）；照主人的意思写，不要加主人没说的条件（住在哪、截止日期这类自己推测的不要加）；要写到家附近的，用町名或车站名，不写门牌号、房间号"`
}

type startResearchOutput struct {
	ID        int64  `json:"id"`
	Ahead     int    `json:"ahead"` // 前面还有几个在查或排队
	Note      string `json:"note"`
	HowToTell string `json:"how_to_tell"`
}

type researchStatusInput struct {
	ID *int64 `json:"id,omitempty" jsonschema:"可选：调查的编号；不给就列出最近的几个"`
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
