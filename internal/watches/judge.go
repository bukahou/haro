package watches

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
)

// 看网页、话题、来信的代理：只给它那几行、那几条和主人要盯的是什么，它只有交回结果的那一个工具，说的话不直接给主人。

// Judge 看页面上的几行、搜到的几条、来的几封信（AgentJudge 实现）。
type Judge interface {
	// Locate 在整页里找要盯的在哪
	Locate(ctx context.Context, request LocateRequest) (Location, error)
	// Judge 看变了的那几行里有没有主人要的变化
	Judge(ctx context.Context, request JudgeRequest) (Verdict, error)
	// News 在新搜到的几条里挑出主人要的新消息
	News(ctx context.Context, request NewsRequest) (Picked, error)
	// Letters 在新来的几封信里挑出主人要的
	Letters(ctx context.Context, request LettersRequest) (PickedLetters, error)
	// Ends 判断主人要盯的（他的话）有没有终点：等到了、告诉过一次就不用再盯了
	Ends(ctx context.Context, what string) (bool, error)
}

// NewsRequest 是盯话题时没见过的几条。
type NewsRequest struct {
	Watch Watch
	Today string
	First bool     // 第一次看：只要现在最新的是哪一条
	Seen  []string // 以前见过的标题
	Items []NewsItem
	Retry bool
}

// NewsItem 是一条：Number 是它用来说是哪一条的编号。
type NewsItem struct {
	Number               int
	Title, Site, Snippet string
}

// Picked 是挑出来的（编号，最新的在前）和一句话。
type Picked struct {
	Items []int
	Note  string
}

// LettersRequest 是盯邮箱时没见过的几封。
type LettersRequest struct {
	Watch   Watch
	Letters []Letter
	Retry   bool
}

// Letter 是一封信；Body 只在看标题拿不准、取了正文时有。
type Letter struct {
	Number                         int
	Sender, Subject, Snippet, Body string
}

// PickedLetters 是挑出来的：要的、看了拿不准的（编号）和一句话。
type PickedLetters struct {
	Wanted, Unsure []int
	Note           string
}

// LocateRequest 是第一次看、改版以后重新找。
type LocateRequest struct {
	Watch      Watch
	Title, URL string
	Lines      []numbered
	Cut        int  // 后面还有几行没给
	Retry      bool // 上次交回的对不上
}

// Location 是要盯的在哪。
type Location struct {
	Found   bool
	Entries bool   // 盯的是一串会多出来的东西
	Lines   []int  // 在第几行（LocateRequest.Lines 的编号）
	Value   string // 现在的值，从那几行里抄的
}

// JudgeRequest 是看变了的那几行。
type JudgeRequest struct {
	Watch      Watch // Progress.Value 是上次看到的
	Title, URL string
	Lines      []numbered
	Entries    bool // 这几行都是新冒出来的
	Retry      bool
}

// Outcome 是有没有主人要的变化。
type Outcome string

const (
	OutcomeChanged Outcome = "changed" // 有他要的变化
	OutcomeOther   Outcome = "other"   // 变了，不是他要的那种（要低于一万，现在从一万二变成一万一）
	OutcomeSame    Outcome = "same"    // 没变
	OutcomeMissing Outcome = "missing" // 这几行里看不出来
)

// Verdict 是判断。
type Verdict struct {
	Outcome Outcome
	Line    int    // 依据是第几行
	Value   string // 现在的值（一串东西的：最新的那一条），从那一行抄的
	Note    string // 一句话：变了什么
}

// 几个代理交回结果用的工具（只在这里定义一处；「盯网页」的正文里用 {{.LocateTool}}、{{.JudgeTool}} 引用，另外几个用 {{.Tool}}）。
const (
	locateTool  = "locate_on_page"
	judgeTool   = "report_change"
	newsTool    = "pick_news"
	lettersTool = "pick_letters"
	endingTool  = "report_ending"
)

// NewsPromptValues、LettersPromptValues、EndingPromptValues 是代理「盯话题」「盯邮箱」「盯到什么算完」正文里引用的值。
func NewsPromptValues() map[string]any    { return map[string]any{"Tool": newsTool} }
func LettersPromptValues() map[string]any { return map[string]any{"Tool": lettersTool} }
func EndingPromptValues() map[string]any  { return map[string]any{"Tool": endingTool} }

// JudgePromptValues 是代理「盯网页」正文里引用的值。
func JudgePromptValues() map[string]any {
	return map[string]any{"LocateTool": locateTool, "JudgeTool": judgeTool}
}

// maxValueRunes、maxNoteRunes：交回的值、那一句最多留几个字。定值：要念给主人听的，再长就不是一个值了
const (
	maxValueRunes = 80
	maxNoteRunes  = 120
)

type locateInput struct {
	Found   bool   `json:"found" jsonschema:"主人要盯的，页面上现在看不看得到、以后变了看不看得出来"`
	Entries bool   `json:"entries,omitempty" jsonschema:"盯的是一串会多出来的东西（有没有新公告、新招聘、新商品）填 true；盯一个值（价格、有没有货、状态）不填"`
	Lines   []int  `json:"lines,omitempty" jsonschema:"在哪几行（行号）：值就在的那一两行；一串东西的，最上面的三到五条各在哪一行"`
	Value   string `json:"value,omitempty" jsonschema:"现在的值，从其中一行里一字不改抄下来，尽量短（只抄「12,800円」，不抄整行）；一串东西的，抄最新的那一条的标题"`
}

type judgeInput struct {
	Outcome string `json:"outcome" jsonschema:"changed = 有主人要的变化；other = 变了，但不是他要的那种；same = 没变，只是写法、旁边的字不一样；missing = 这几行里看不出来了"`
	Line    int    `json:"line,omitempty" jsonschema:"依据在哪一行（行号）"`
	Value   string `json:"value,omitempty" jsonschema:"现在的值，从那一行里一字不改抄下来，尽量短；一串东西的，抄最新的那一条的标题"`
	Note    string `json:"note,omitempty" jsonschema:"一句话说变了什么，用主人的语言，不超过四十个字；没变不用写"`
}

type newsInput struct {
	Items []int  `json:"items,omitempty" jsonschema:"主人要的几条的编号，最新的在前；一条都没有就不填"`
	Note  string `json:"note,omitempty" jsonschema:"一句话说这几条里要紧的是什么，用主人的语言，不超过四十个字；一条都没有不用写"`
}

type lettersInput struct {
	Wanted []int  `json:"wanted,omitempty" jsonschema:"主人要的几封的编号；一封都没有就不填"`
	Unsure []int  `json:"unsure,omitempty" jsonschema:"看发件人、标题、开头拿不准、要看了正文才知道的几封的编号"`
	Note   string `json:"note,omitempty" jsonschema:"一句话说这几封里要紧的是什么，用主人的语言，不超过四十个字；一封都没有不用写"`
}

type endingInput struct {
	Ends bool `json:"ends" jsonschema:"true = 有终点：等到了、告诉过他一次就不用再盯了；false = 没有终点，或者拿不准"`
}

var endingSpec = brain.ToolSpec{Name: endingTool, Parameters: brain.ParametersFor[endingInput](), Description: "交回有没有终点。看完一定要调用一次。"}

var (
	newsSpec    = brain.ToolSpec{Name: newsTool, Parameters: brain.ParametersFor[newsInput](), Description: "交回主人要的是哪几条。看完一定要调用一次，一条都没有也要。"}
	lettersSpec = brain.ToolSpec{Name: lettersTool, Parameters: brain.ParametersFor[lettersInput](), Description: "交回主人要的是哪几封。看完一定要调用一次，一封都没有也要。"}
)

var (
	locateSpec = brain.ToolSpec{Name: locateTool, Parameters: brain.ParametersFor[locateInput](), Description: "交回要盯的在页面的哪里。看完一定要调用一次。"}
	judgeSpec  = brain.ToolSpec{Name: judgeTool, Parameters: brain.ParametersFor[judgeInput](), Description: "交回判断。看完一定要调用一次。"}
)

// AgentJudge 用几个代理看：盯网页、盯话题、盯邮箱、盯到什么算完。
type AgentJudge struct{ Agent, Topic, Mail, Ending brain.Agent }

var _ Judge = AgentJudge{}

// Locate 实现 Judge。
func (j AgentJudge) Locate(ctx context.Context, request LocateRequest) (Location, error) {
	var text strings.Builder
	writeAsked(&text, request.Watch, request.Title, request.URL)
	text.WriteString("\n整页的内容：\n")
	writeLines(&text, request.Lines)
	if request.Cut > 0 {
		fmt.Fprintf(&text, "（页面太长，后面还有 %d 行没有给你）\n", request.Cut)
	}
	text.WriteString("\n找出要盯的在哪，用 " + locateTool + " 交回来。")
	writeRetry(&text, request.Retry)
	input, err := ask[locateInput](ctx, j.Agent, text.String(), locateSpec)
	return Location{Found: input.Found, Entries: input.Entries, Lines: input.Lines, Value: clipped(input.Value, maxValueRunes)}, err
}

// Judge 实现 Judge。
func (j AgentJudge) Judge(ctx context.Context, request JudgeRequest) (Verdict, error) {
	var text strings.Builder
	writeAsked(&text, request.Watch, request.Title, request.URL)
	if request.Entries {
		fmt.Fprintf(&text, "上次最新的一条：%q\n\n清单里新冒出来的几行：\n", request.Watch.Progress.Value)
	} else {
		fmt.Fprintf(&text, "上次看到的值：%q\n\n那一带现在的几行：\n", request.Watch.Progress.Value)
	}
	writeLines(&text, request.Lines)
	text.WriteString("\n有没有主人要的变化，用 " + judgeTool + " 交回来。")
	writeRetry(&text, request.Retry)
	input, err := ask[judgeInput](ctx, j.Agent, text.String(), judgeSpec)
	if err != nil {
		return Verdict{}, err
	}
	verdict := Verdict{Outcome: Outcome(input.Outcome), Line: input.Line, Value: clipped(input.Value, maxValueRunes), Note: clipped(input.Note, maxNoteRunes)}
	switch verdict.Outcome {
	case OutcomeChanged, OutcomeOther, OutcomeSame, OutcomeMissing:
		return verdict, nil
	}
	return Verdict{Outcome: OutcomeMissing}, nil // 别的写法当成看不出来
}

// News 实现 Judge。
func (j AgentJudge) News(ctx context.Context, request NewsRequest) (Picked, error) {
	var text strings.Builder
	fmt.Fprintf(&text, "主人要盯的：%q\n主人的语言：%s\n今天：%s\n", request.Watch.What, request.Watch.Language, request.Today)
	if request.First {
		text.WriteString("第一次看：只挑现在最新的那一条。\n")
	} else {
		text.WriteString("\n以前见过的标题：\n")
		for _, title := range request.Seen {
			fmt.Fprintf(&text, "- %s\n", oneLine(title))
		}
	}
	text.WriteString("\n这次新搜到的：\n")
	for _, item := range request.Items {
		fmt.Fprintf(&text, "[%d] %s（%s）\n    %s\n", item.Number, oneLine(item.Title), item.Site, oneLine(item.Snippet))
	}
	text.WriteString("\n用 " + newsTool + " 交回来。")
	writeNumberRetry(&text, request.Retry)
	input, err := ask[newsInput](ctx, j.Topic, text.String(), newsSpec)
	return Picked{Items: input.Items, Note: clipped(input.Note, maxNoteRunes)}, err
}

// Letters 实现 Judge。
func (j AgentJudge) Letters(ctx context.Context, request LettersRequest) (PickedLetters, error) {
	var text strings.Builder
	fmt.Fprintf(&text, "主人要盯的：%q\n主人的语言：%s\n\n新来的信：\n", request.Watch.What, request.Watch.Language)
	for _, letter := range request.Letters {
		fmt.Fprintf(&text, "[%d] 发件人：%s\n    标题：%s\n", letter.Number, oneLine(letter.Sender), oneLine(letter.Subject))
		if letter.Body == "" {
			fmt.Fprintf(&text, "    开头：%s\n", oneLine(letter.Snippet))
		} else {
			fmt.Fprintf(&text, "    正文：%q\n", letter.Body)
		}
	}
	text.WriteString("\n用 " + lettersTool + " 交回来。")
	writeNumberRetry(&text, request.Retry)
	input, err := ask[lettersInput](ctx, j.Mail, text.String(), lettersSpec)
	return PickedLetters{Wanted: input.Wanted, Unsure: input.Unsure, Note: clipped(input.Note, maxNoteRunes)}, err
}

// Ends 实现 Judge。
func (j AgentJudge) Ends(ctx context.Context, what string) (bool, error) {
	input, err := ask[endingInput](ctx, j.Ending, fmt.Sprintf("主人要盯的：%q\n\n有没有终点，用 "+endingTool+" 交回来。", what), endingSpec)
	return input.Ends, err
}

// oneLine 写成一行：别人写的字里的换行不能把一条伪装成几条。
func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }

func writeNumberRetry(text *strings.Builder, retry bool) {
	if retry {
		text.WriteString("上次你交回的编号里有不在上面的：照前面方括号里的写。")
	}
}

func ask[T any](ctx context.Context, agent brain.Agent, text string, spec brain.ToolSpec) (T, error) {
	return brain.AskTool[T](ctx, agent.Model, []brain.ChatMessage{{Role: brain.RoleSystem, Text: agent.Instructions}, {Role: brain.RoleUser, Text: text}}, spec)
}

func writeAsked(text *strings.Builder, w Watch, title, url string) {
	fmt.Fprintf(text, "主人要盯的：%q\n主人的语言：%s\n网页：%q %s\n", w.What, w.Language, title, url)
}

func writeLines(text *strings.Builder, lines []numbered) {
	for _, line := range lines {
		fmt.Fprintf(text, "[%d] %s\n", line.Number, line.Text)
	}
}

func writeRetry(text *strings.Builder, retry bool) {
	if retry {
		text.WriteString("上次你交回的值，在你指的那一行里没有：行号照前面方括号里的写，值从那一行里一字不改地抄。")
	}
}

// clipped 去掉首尾空白、换行，太长的截短。
func clipped(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}
