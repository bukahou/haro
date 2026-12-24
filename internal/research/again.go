package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 再查一次、分享结论。
//
// 再查一次：同一个问题另派一个，旧的留着能看。查的时候给它看上一次的结论（只用来知道要重新核对什么，不当依据）；结论定下来以后（核对、复查过了的那一份），
// 另用一次小调用和上一次的比，写明变了什么。没比成不影响结论。
//
// 分享：给一份能发给别人的（标题、结论、出处）。问题、结论里可能写着主人的事（住哪一带、家人、预算），第一次要的时候请模型去掉，存下来之后照用；
// 代码核对它没有多写数字，核对不过、没写成的给原来的，写明没去掉过。

// 再查、分享用的工具名。
const (
	compareTool = "report_changes"
	shareTool   = "submit_share"
)

// briefTimeout 是这两种小调用最多等多久。定值
const briefTimeout = 60 * time.Second

// ComparePromptValues、SharePromptValues 是代理「和上次比」「分享调查」正文里引用的值。
func ComparePromptValues() map[string]any { return map[string]any{"Tool": compareTool} }
func SharePromptValues() map[string]any   { return map[string]any{"Tool": shareTool} }

// Comparison 是和上一次的结论比：Changes 是变了的，一条一句；空的 = 要紧的都没变。
type Comparison struct {
	Changes []string `json:"changes"`
}

type comparedInput struct {
	Changes []string `json:"changes" jsonschema:"变了的，一条一句，写明原来是什么、现在是什么，用结论的语言；最要紧的在前，最多 6 条。要紧的都没变就给空的"`
}

type shareInput struct {
	Title      string `json:"title" jsonschema:"标题：一句话说清查的是什么，不超过 40 个字"`
	Conclusion string `json:"conclusion" jsonschema:"能发给别人的结论全文"`
}

var (
	compareSpec = brain.ToolSpec{Name: compareTool, Parameters: brain.ParametersFor[comparedInput](), Description: "交回和上一次比的结果。看完一定要调用一次。"}
	shareSpec   = brain.ToolSpec{Name: shareTool, Parameters: brain.ParametersFor[shareInput](), Description: "交出能发给别人的一份。一定要调用一次。"}
)

// 再查不了的原因（errors.Is 判断）；没有这个调查是 ErrTaskNotFound。
var (
	ErrStillRunning = errors.New("这个调查还没查完")
	ErrAlreadyAgain = errors.New("这个调查已经在重新查了")
	// ErrBusy：同时在查的已经到上限了
	ErrBusy = errors.New("同时在查的调查已经到上限了")
	// ErrNoConclusion：没有结论可以分享
	ErrNoConclusion = errors.New("这个调查没有结论")
)

// Again 把 person 的一个结束了的调查再查一次：问题、补过的条件、查法都照旧，旧的留着。
func (r *Runner) Again(ctx context.Context, person string, id int64) (Task, error) {
	previous, err := r.taskOf(ctx, person, max(id, 1))
	if err != nil {
		return Task{}, err
	}
	task, _, err := r.Start(ctx, NewTask{Person: person, Depth: previous.Depth, PreviousID: previous.ID})
	return task, err
}

// followPrevious 填好再查的那一个要查什么；上一次的还没查完、已经在再查的不派。调用方锁着 creating，active 是现在在查的。
func (r *Runner) followPrevious(ctx context.Context, request *NewTask, active []Task) error {
	previous, err := r.taskOf(ctx, request.Person, request.PreviousID)
	switch {
	case err != nil:
		return err
	case !previous.Status.Finished():
		return ErrStillRunning
	case slices.ContainsFunc(active, func(task Task) bool { return task.PreviousID == previous.ID }):
		return ErrAlreadyAgain
	}
	request.Question, request.Conditions = previous.Question, previous.Conditions
	request.FromOutside, request.Private = request.FromOutside || previous.FromOutside, previous.Private
	return nil
}

// previousNote 是告诉查资料的模型上一次查到了什么；不是再查的、上一次没有结论时为空。
func (r *Runner) previousNote(ctx context.Context, task Task) string {
	previous, ok := r.previousOf(ctx, task)
	if !ok {
		return ""
	}
	data, _ := json.Marshal(map[string]string{"when": brain.DateText(previous.CreatedAt), "conclusion": previous.Conclusion})
	return "\n\n这个问题以前查过，主人要看现在变了没有。上一次的结论（" + externalContentNote + "；只用来知道哪些要重新核对，⛔ 不当依据，每一点都重新查，查到的和它不一样就照现在的写）：\n" + string(data)
}

func (r *Runner) previousOf(ctx context.Context, task Task) (Task, bool) {
	if task.PreviousID == 0 {
		return Task{}, false
	}
	previous, err := r.taskOf(ctx, task.Person, task.PreviousID)
	if err != nil {
		r.logger.Warn("读不出上一次的结论：当成没查过", "id", task.ID, "previous", task.PreviousID, "err", err)
		return Task{}, false
	}
	return previous, previous.Conclusion != ""
}

// compare 把刚定下的结论和上一次的比；不是再查的、没比成的为 nil。
func (r *Runner) compare(ctx context.Context, task Task, conclusion string) *Comparison {
	previous, ok := r.previousOf(ctx, task)
	if !ok || conclusion == "" || r.agents.Comparer == nil || r.budget.AllowResearch(ctx) != nil {
		return nil
	}
	data, _ := json.Marshal(map[string]string{"question": task.FullQuestion(), "before": previous.Conclusion, "before_date": brain.DateText(previous.CreatedAt), "now": conclusion, "now_date": brain.DateText(r.now())})
	input, err := askBriefly[comparedInput](ctx, *r.agents.Comparer, string(data), compareSpec)
	if err != nil {
		r.logger.Warn("没和上一次的结论比成：只给这次的结论", "id", task.ID, "err", brain.LogModelError(ctx, err))
		return nil
	}
	compared := Comparison{Changes: []string{}}
	for _, change := range input.Changes {
		if change = brain.VisibleLine(change); change != "" && len(compared.Changes) < maxChanges {
			compared.Changes = append(compared.Changes, change)
		}
	}
	return &compared
}

// maxChanges 是最多列几条变了的。定值
const maxChanges = 6

func askBriefly[T any](ctx context.Context, agent brain.Agent, content string, spec brain.ToolSpec) (T, error) {
	limited, cancel := context.WithTimeout(ctx, briefTimeout)
	defer cancel()
	return brain.AskTool[T](limited, agent.Model, []brain.ChatMessage{{Role: brain.RoleSystem, Text: agent.Instructions}, {Role: brain.RoleUser, Text: content}}, spec)
}

// Shared 是能发给别人的一份。Cleaned = 去掉过说到主人的地方；false = 没能去掉，是原来的。
type Shared struct {
	Task              Task
	Title, Conclusion string
	Cleaned           bool
}

// Share 给出 person 的一个调查能发给别人的一份：第一次请模型写，存下来，之后照用。
func (r *Runner) Share(ctx context.Context, person string, id int64) (Shared, error) {
	task, err := r.taskOf(ctx, person, max(id, 1))
	if err != nil {
		return Shared{}, err
	}
	if task.Conclusion == "" || !task.Status.Finished() {
		return Shared{}, ErrNoConclusion
	}
	r.sharing.Lock() // 连点两下只写一次
	defer r.sharing.Unlock()
	title, text, err := r.store.SharedText(ctx, task.ID)
	if err != nil {
		return Shared{}, err
	}
	if text != "" {
		return Shared{Task: task, Title: title, Conclusion: text, Cleaned: true}, nil
	}
	original := Shared{Task: task, Title: task.Question, Conclusion: task.Conclusion}
	if r.agents.Sharer == nil || r.budget.AllowResearch(ctx) != nil {
		return original, nil
	}
	data, _ := json.Marshal(map[string]string{"question": task.FullQuestion(), "conclusion": task.Conclusion})
	ctx = logContext(ctx, task)
	input, err := askBriefly[shareInput](brain.WithBillingPerson(ctx, task.Person), *r.agents.Sharer, string(data), shareSpec)
	title, text = brain.VisibleLine(input.Title), strings.TrimSpace(input.Conclusion)
	switch {
	case err != nil:
		r.logger.Warn("能发给别人的一份没写成：给原来的", "id", task.ID, "err", brain.LogModelError(ctx, err))
		return original, nil
	case title == "" || text == "" || !sameNumbers(text+" "+title, task.Conclusion+" "+task.FullQuestion()):
		r.logger.Warn("能发给别人的一份多写了数字、或者是空的：不用，给原来的", "id", task.ID)
		return original, nil
	}
	if err := r.store.SaveShared(ctx, task.ID, title, text); err != nil {
		r.logger.Warn("能发给别人的一份没存上：下次再写", "id", task.ID, "err", err)
	}
	return Shared{Task: task, Title: title, Conclusion: text, Cleaned: true}, nil
}

var numberPattern = regexp.MustCompile(`[0-9０-９]+`)

// sameNumbers 判断 text 里的数字原来都有：只许去掉，不许改、不许多。
func sameNumbers(text, original string) bool {
	known := numberPattern.FindAllString(original, -1)
	return !slices.ContainsFunc(numberPattern.FindAllString(text, -1), func(number string) bool { return !slices.Contains(known, number) })
}

// Search 在 person 的调查里按文字找（问题、补的条件、结论里含着 query 的，不分大小写），新的在前，最多 limit 个。
func (r *Runner) Search(ctx context.Context, person, query string, limit int) ([]Task, error) {
	tasks, err := r.store.Search(ctx, person, query, limit)
	if err != nil {
		return nil, fmt.Errorf("找调查: %w", err)
	}
	return r.withProgress(brain.LanguageFrom(ctx), tasks...), nil
}
