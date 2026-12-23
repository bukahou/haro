// Package vision 是看画面的幕后专家（代理「看画面」，以子任务方式调用）：前台模型不直接看图，要看画面时
// 把画面和主人这一轮的原话交给更强的模型，拿回两段结论（直接念给主人听的一句、看到的细节）交给前台（实现 brain.FrameExpert）。
//
// 专家只看画面和主人的原话：不带性格、不带对话记录，输入小（约 1.6k token），比让更强的模型接手整轮便宜得多。
// 需要联网核对时专家自己查：只有它看得到画面，才能按「画面比搜到的资料可靠」取舍搜索结果。
// 怎么看、怎么交在它的定义里（系统提示词、能用的工具、步数，见 internal/agents）；交结论的格式（report_frame）在这里。
package vision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/agents"
	"github.com/bukahou/haro/internal/brain"
)

// Rules 是专家这个代理的规则：从「看画面」的定义得来（RulesFrom）。
type Rules struct {
	Name string // 日志、代理链里的名字
	// Prompt、OfflinePrompt 是系统提示词（已填好值）：能联网时用 Prompt，不能时用 OfflinePrompt（搜索那几句不出现）。
	// 能不能联网要到 NewExpert 才知道，两份都先填好，各自逐字不变
	Prompt        string
	OfflinePrompt string
	Tools         []string      // 能用的工具（search_web、report_frame 里的，要有 report_frame）；nil = 都能用
	MaxSteps      int           // 一次看画面最多请求模型几次
	MaxSearches   int           // 一次看画面最多联网查几次
	Timeout       time.Duration // 看一次（含联网查）最多多久；前台在等，超时就退回把画面交给前台
}

// PromptValues 是「看画面」的定义正文里可以引用的值：工具名、字数上限只在代码里定义一处，搜索次数来自定义的 max_searches，
// CanSearch 是专家能不能联网（没配搜索、或定义的 tools 里去掉了 search_web 时不能）。
func PromptValues(maxSearches int, canSearch bool) map[string]any {
	return map[string]any{"SearchTool": searchTool, "ReportTool": reportTool, "MaxSearches": maxSearches,
		"AnswerChars": brain.CameraAnswerChars, "CanSearch": canSearch}
}

// RulesFrom 由「看画面」的定义得到专家的规则（系统提示词按能不能联网各填一份）。
func RulesFrom(definition agents.Definition) (Rules, error) {
	prompt, err := definition.RenderPrompt(PromptValues(definition.MaxSearches, true))
	if err != nil {
		return Rules{}, err
	}
	offline, err := definition.RenderPrompt(PromptValues(definition.MaxSearches, false))
	if err != nil {
		return Rules{}, err
	}
	return Rules{Name: definition.Title, Prompt: prompt, OfflinePrompt: offline, Tools: definition.Tools,
		MaxSteps: definition.MaxSteps, MaxSearches: definition.MaxSearches, Timeout: definition.Timeout}, nil
}

// check 检查规则：只能用专家认识的工具，要能交结论，至少请求一次。
func (r Rules) check() error {
	if r.Tools != nil && !slices.Contains(r.Tools, reportTool) {
		return fmt.Errorf("看画面的代理要能用 %s 交结论，现在的工具：%v", reportTool, r.Tools)
	}
	for _, tool := range r.Tools {
		if tool != searchTool && tool != reportTool {
			return fmt.Errorf("看画面的代理不认识工具 %q（只有 %s、%s）", tool, searchTool, reportTool)
		}
	}
	if r.MaxSteps < 1 || strings.TrimSpace(r.Prompt) == "" || strings.TrimSpace(r.OfflinePrompt) == "" {
		return fmt.Errorf("看画面的代理要有系统提示词、步数至少 1（现在 %d）", r.MaxSteps)
	}
	if r.Timeout <= 0 || r.MaxSearches < 0 { // 前台在等它：没有期限就可能一直等下去
		return fmt.Errorf("看画面的代理要有正的 timeout、max_searches 不能是负数（现在 %s、%d）", r.Timeout, r.MaxSearches)
	}
	return nil
}

func (r Rules) allows(tool string) bool { return r.Tools == nil || slices.Contains(r.Tools, tool) }

// Search 是专家联网查一次的做法（含额度与记账）；nil = 不能联网。
type Search func(ctx context.Context, query string) (string, error)

// Expert 看画面的幕后专家。
type Expert struct {
	model     brain.ChatModel // 已按用途记账、查额度
	modelName string          // 只用于日志
	rules     Rules
	prompt    string // 系统提示词：按能不能联网选好的那份
	search    Search
	logger    *slog.Logger
}

// NewExpert 创建专家；search 为 nil 时专家不能联网（规则里也没给 search_web 时同样不能），系统提示词里也不提搜索
// （否则模型会照着名字去调用）。规则不对时报错。
func NewExpert(model brain.ChatModel, modelName string, rules Rules, search Search, logger *slog.Logger) (*Expert, error) {
	if err := rules.check(); err != nil {
		return nil, err
	}
	if !rules.allows(searchTool) {
		search = nil
	}
	prompt := rules.Prompt
	if search == nil {
		prompt = rules.OfflinePrompt
	}
	return &Expert{model: model, modelName: modelName, rules: rules, prompt: prompt, search: search,
		logger: logger.With("agent", rules.Name)}, nil
}

// AgentName 实现 brain.FrameExpert。
func (e *Expert) AgentName() string { return e.rules.Name }

var _ brain.FrameExpert = (*Expert)(nil)

const (
	searchTool = "search_web"
	reportTool = "report_frame"
)

// answerShare：整个期限里留几分之一给看完、写结论，搜索最多用到剩下这么多为止。定值：期限 25 秒时留 8 秒，专家一次请求平常几秒；
// 一次搜索最慢能到二十多秒，不留的话会搜到期限用完、一句结论都交不出来
const answerShare = 3

// searchTooSlow 是搜索来不及了时交给专家的结果。
const searchTooSlow = "搜索太慢，来不及等了：根据画面回答，spoken 里照实说没来得及上网核对。"

// searchArgs 是 search_web 的参数；reportArgs 是 report_frame 的参数。工具的参数定义由这两个结构体生成。
type searchArgs struct {
	Query string `json:"query" jsonschema:"搜索词，用外观特征加上画面里读到的字，例如「蓝色 包装盒 M.2 硬盘盒 Groovy」"`
}

type reportArgs struct {
	Spoken  string `json:"spoken"`
	Details string `json:"details" jsonschema:"看到的形状、颜色、材质、上面的字和图案，判断依据，哪些是画面上看到的、哪些是查到的（主人追问时用，不念给主人）"`
}

var (
	searchSpec = brain.ToolSpec{Name: searchTool,
		Description: "联网搜索一次，用来核对画面里的东西（例如确认产品名、型号）。",
		Parameters:  brain.ParametersFor[searchArgs]()}
	reportSpec = brain.ToolSpec{Name: reportTool,
		Description: "看完画面后调用一次，交出结论：说给主人听的话和细节分开交。",
		Parameters: brain.ParametersFor[reportArgs](map[string]string{"spoken": fmt.Sprintf("直接念给主人听的一两句，不超过 %d 个字，"+
			"只说主人问的：是什么、把握多大（确定 / 看着像 / 不确定）；看不清就说要主人怎么做（拿近一点，或者把哪一面转向镜头）",
			brain.CameraAnswerChars)})}
)

// reportReminder：专家说了判断却没调用 report_frame 时提醒它一次。
var reportReminder = fmt.Sprintf("用 %s 交出结论：spoken 一两句、不超过 %d 个字，details 写细节。", reportTool, brain.CameraAnswerChars)

// shortenRequest：交来的 spoken 超过字数上限时，让专家压短后再交一次（只看字数，不看内容）。
func shortenRequest(chars int) string {
	return fmt.Sprintf("spoken 有 %d 个字，超过了 %d 个字。意思不变，压短后再调用 %s 交一次。", chars, brain.CameraAnswerChars, reportTool)
}

// ExamineFrame 看一帧画面，回答主人这一轮的话；需要时联网查（最多 rules.MaxSearches 次）。最多请求 rules.MaxSteps 次，
// 到上限还没交结论，就把它说的话当细节交给前台。
// 结论经 report_frame 分两段交出；spoken 超过字数上限时让它压短一次，还超就照用（不截断）。
// 专家没按要求交时，它说的话放进 Details，由前台自己压短。
func (e *Expert) ExamineFrame(ctx context.Context, question brain.FrameQuestion) (brain.FrameReport, error) {
	ctx, cancel := context.WithTimeout(ctx, e.rules.Timeout)
	defer cancel()
	started := time.Now()
	searching, stopSearching := context.WithDeadline(ctx, started.Add(e.rules.Timeout-e.rules.Timeout/answerShare)) // 联网查最多到这时
	defer stopSearching()
	maxRounds := e.rules.MaxSteps
	messages := []brain.ChatMessage{{Role: brain.RoleSystem, Text: e.prompt}}
	if question.Style != "" {
		messages = append(messages, brain.ChatMessage{Role: brain.RoleUser, Text: "助手的性格（spoken 用这个口吻）：\n" + question.Style})
	}
	messages = append(messages, brain.ChatMessage{Role: brain.RoleUser, Text: "主人说：「" + question.Request + "」"})
	if question.Question != "" {
		messages = append(messages, brain.ChatMessage{Role: brain.RoleUser, Text: "助手要你看清的：" + question.Question})
	}
	messages = append(messages, brain.ChatMessage{Role: brain.RoleUser, Text: brain.CameraFrameCaption, Images: [][]byte{question.Frame}})
	searches, promptTokens, outputTokens := 0, 0, 0
	reminded := false
	var tooLong *brain.FrameReport // 超了字数、已经请它压短的那份
	finish := func(report brain.FrameReport) (brain.FrameReport, error) {
		e.logger.Info("看画面：专家看完", "model", e.modelName, "elapsed", since(started), "searches", searches,
			"spoken_chars", utf8.RuneCountInString(report.Spoken), "details_chars", utf8.RuneCountInString(report.Details),
			"prompt_tokens", promptTokens, "output_tokens", outputTokens)
		return report, nil
	}
	for round := 1; ; round++ {
		specs := []brain.ToolSpec{reportSpec}
		if e.search != nil && searches < e.rules.MaxSearches && round < maxRounds && searching.Err() == nil {
			specs = append(specs, searchSpec)
		}
		reply, err := brain.CollectReply(ctx, e.model, brain.ChatRequest{Messages: messages, Tools: specs})
		text, calls := reply.Text, reply.ToolCalls
		promptTokens, outputTokens = promptTokens+reply.Usage.PromptTokens, outputTokens+reply.Usage.OutputTokens
		if err != nil {
			e.logger.Warn("看画面的专家出错", "model", e.modelName, "elapsed", since(started), "err", err)
			return brain.FrameReport{}, err
		}
		if report, ok := reportIn(calls); ok {
			chars := utf8.RuneCountInString(report.Spoken)
			if tooLong == nil && chars > brain.CameraAnswerChars && round < maxRounds {
				tooLong = &report
				e.logger.Info("看画面：专家那句超了字数，请它压短", "chars", chars)
				messages = e.answerCalls(searching, messages, round, reply, &searches, shortenRequest(chars))
				continue
			}
			if tooLong != nil && report.Spoken == "" { // 压短时没交出那句：用压短前的
				return finish(*tooLong)
			}
			return finish(report)
		}
		if tooLong != nil { // 请它压短后没再交：用压短前的
			return finish(*tooLong)
		}
		text = strings.TrimSpace(text)
		if text == "" && len(calls) == 0 {
			return brain.FrameReport{}, errors.New("看画面的专家没有给出判断")
		}
		if round >= maxRounds || (len(calls) == 0 && reminded) {
			if text == "" {
				return brain.FrameReport{}, errors.New("看画面的专家没有给出判断")
			}
			return finish(brain.FrameReport{Details: text})
		}
		if len(calls) == 0 { // 说了判断但没交结论：提醒一次
			messages = append(messages, brain.ChatMessage{Role: brain.RoleAssistant, Text: text},
				brain.ChatMessage{Role: brain.RoleUser, Text: reportReminder})
			reminded = true
			continue
		}
		messages = e.answerCalls(searching, messages, round, reply, &searches, "")
	}
}

// answerCalls 把专家这一轮的工具调用和各自的结果接到消息后面：搜索照常执行；report_frame 的结果是 reportReply
// （请它压短时），没有时按没有这个工具处理。searching 是搜索用的 ctx（到时候就不再等）。
func (e *Expert) answerCalls(searching context.Context, messages []brain.ChatMessage, round int, reply brain.Reply, searches *int,
	reportReply string) []brain.ChatMessage {
	calls := reply.ToolCalls
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = fmt.Sprintf("v%d-%d", round, i)
		}
	}
	messages = append(messages, brain.ChatMessage{Role: brain.RoleAssistant, Text: strings.TrimSpace(reply.Text), ToolCalls: calls,
		Replay: reply.Replay}) // 开着思考时，上一步的思考原样带回，不用从头想
	for _, call := range calls {
		result := reportReply
		if call.Name != reportTool || reportReply == "" {
			result = e.runTool(searching, call, searches)
		}
		messages = append(messages, brain.ChatMessage{Role: brain.RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: result})
	}
	return messages
}

// decodeReport 解出 report_frame 交的结论：参数按定义校验（缺了必填的、类型不对都报错，不落成空的照收），两段都空也算没交。
func decodeReport(call brain.ToolCall) (brain.FrameReport, error) {
	args, err := brain.DecodeArguments[reportArgs](call.Arguments)
	if err != nil {
		return brain.FrameReport{}, err
	}
	report := brain.FrameReport{Spoken: strings.TrimSpace(args.Spoken), Details: strings.TrimSpace(args.Details)}
	if report.Spoken == "" && report.Details == "" {
		return brain.FrameReport{}, errors.New("spoken 和 details 都是空的")
	}
	return report, nil
}

// reportIn 从这一轮的工具调用里取出 report_frame 交的结论（第一份交对了的）；没有交对的时 ok = false，
// 哪里不对由 runTool 交回给专家。
func reportIn(calls []brain.ToolCall) (brain.FrameReport, bool) {
	for _, call := range calls {
		if call.Name != reportTool {
			continue
		}
		if report, err := decodeReport(call); err == nil {
			return report, true
		}
	}
	return brain.FrameReport{}, false
}

// runTool 执行专家的一次工具调用；出错也作为文字交给专家，让它根据画面回答。参数不对时把哪里不对原样交回去。
func (e *Expert) runTool(searching context.Context, call brain.ToolCall, searches *int) string {
	if call.Name == reportTool {
		if _, err := decodeReport(call); err != nil {
			return "交来的结论不对（" + err.Error() + "）：按说明重新调用 " + reportTool + "。"
		}
		return "结论收到了。"
	}
	if call.Name != searchTool || e.search == nil { // 没给它搜索时照着名字调用：不执行
		return "没有叫 " + call.Name + " 的工具"
	}
	if *searches >= e.rules.MaxSearches {
		return fmt.Sprintf("搜索次数已经用完（上限 %d 次）。根据画面和已有资料回答。", e.rules.MaxSearches)
	}
	args, err := brain.DecodeArguments[searchArgs](call.Arguments)
	if err != nil {
		return "搜索的参数不对（" + err.Error() + "）：按说明重新调用 " + searchTool + "。"
	}
	query := args.Query
	if strings.TrimSpace(query) == "" {
		return "query 不能为空"
	}
	if searching.Err() != nil {
		return searchTooSlow
	}
	*searches++
	result, err := e.search(searching, query)
	if errors.Is(searching.Err(), context.DeadlineExceeded) && err != nil {
		e.logger.Warn("看画面：搜索太慢，不等了，照画面回答", "err", err)
		return searchTooSlow
	}
	if err != nil {
		return "搜索失败：" + err.Error() + "。根据画面回答，并说没能核对。"
	}
	return result
}

// complete 请求模型一次，收齐文字、工具调用与用量；被截断、没交代为什么停都按失败（退回把画面交给前台）。

func since(started time.Time) time.Duration { return time.Since(started).Round(time.Millisecond) }
