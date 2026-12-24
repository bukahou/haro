package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
)

// 仔细的那种怎么写结论：便宜的模型查资料、交要点，更强的模型只看存下的资料写结论，核对出疑点时补查以后由它自己改。
// 更强的模型不给用、没写成时，由查资料的模型照同样的资料写，记成「部分」并写明是谁写的、为什么。
// 只看资料写结论的还有一种情况：服务端重启过，查资料的那段往来没了，资料还在。

const (
	// maxWriterRunes 是给写结论的模型的摘录一共最多多少字：按先后（列出的、读过正文的、只有摘要的）放，放不下的不附。
	// 定值：日文、中文约一个字一个 token，这么多约是单价跳档的一半，一次几十日元
	maxWriterRunes = 45_000
	// keptResults 是收起前面查到的时，最近几次查找的结果照原样留着。定值：两三步之内的多半还在用
	keptResults = 6
	// keptPageRunes 是收起的网页正文留多少字的开头。定值：认得出是哪一页就行
	keptPageRunes = 200
)

// writerMaterial 是交给写结论的模型的全部内容（编成 JSON 放在一条消息里）。
type writerMaterial struct {
	Today    string          `json:"today"`
	Question string          `json:"question"`
	Findings string          `json:"findings,omitempty"` // 查资料的助手交的要点
	Stopped  string          `json:"stopped,omitempty"`  // 没查完时，为什么停
	Sources  []sourceExcerpt `json:"sources"`
}

// writtenConclusion 是写结论的模型用 submit_conclusion 交的：和查资料的模型交的是同样两项，写法不同。
type writtenConclusion struct {
	Conclusion string   `json:"conclusion" jsonschema:"结论，用和问题相同的语言写。先用两三句话回答问题，空一行，再写依据和细节：可以分段、用短的列表，一共最多约 800 字；来源说法不一的写明各是怎么说的，没查到、不确定的直接说。不写网址"`
	Sources    []string `json:"sources" jsonschema:"结论里的说法出自哪些网址（只能是给你的来源里的，最主要的在前，最多 10 个）：具体的数字、日期、名字、价格要能在这几个来源的摘录里找到"`
}

var submitWrittenSpec = brain.ToolSpec{Name: submitConclusionTool, Description: "交出调查结论（结论和来源分开）。不要把结论直接写在回答里。",
	Parameters: brain.ParametersFor[writtenConclusion]()}

// WriterTools 是写结论的代理能用的工具名：装配处按它检查定义的允许名单。
func WriterTools() []string { return []string{submitConclusionTool} }

// WriterPromptValues 是写结论的代理正文里引用的值（工具名只填允许名单里有的）。
func WriterPromptValues(allowed []string) map[string]any {
	values := map[string]any{}
	addToolNames(values, allowed, map[string]string{"SubmitTool": submitConclusionTool})
	return values
}

// writeCareful 由更强的模型写结论；findings 是查资料的模型交的要点（到上限停下时没有），stop 是为什么没查完（查够了是空的）。
func (q *inquiry) writeCareful(ctx context.Context, findings conclusionDraft, stop string) (conclusionDraft, bool) {
	report := &q.report
	if q.refusal == "" {
		draft, err := q.compose(ctx, findings, stop)
		switch {
		case err == nil:
			q.strongWrote = true
			if report.status, report.reason = StatusDone, stop; stop != "" {
				report.status = StatusPartial
			}
			return draft, true
		case ctx.Err() != nil:
			return conclusionDraft{}, false
		}
		q.r.logger.Warn("更强的模型没写成结论：由查资料的模型写", "err", brain.LogModelError(ctx, err))
		stop = joinReasons(stop, "更强的模型没写成结论："+q.r.carefulReason("", err))
	}
	return q.concludeWith(ctx, joinReasons(stop, "结论是查资料的模型写的"))
}

// concludeWith 由查资料的模型只看存下的资料写结论，记成「部分」。
func (q *inquiry) concludeWith(ctx context.Context, stop string) (conclusionDraft, bool) {
	if err := q.restartFromNotes(); err != nil {
		q.report.status, q.report.reason = StatusFailed, err.Error()
		return conclusionDraft{}, false
	}
	return q.concludeNow(ctx, stop)
}

// restartFromNotes 换掉查资料的那段往来：只剩问题和存下的资料。
func (q *inquiry) restartFromNotes() error {
	question := questionWith(q.question, q.conditions)
	material, err := json.Marshal(q.sources.excerptsFor(q.sources.ranked(nil, 0), maxWriterRunes))
	if err != nil {
		return fmt.Errorf("编不出查到的资料: %w", err)
	}
	q.messages = []brain.ChatMessage{{Role: brain.RoleSystem, Text: q.agent.Instructions},
		{Role: brain.RoleUser, Text: taskMessage(q.r.now(), question) + "\n\n已经查到的资料（" + externalContentNote + "）：\n" + string(material)}}
	q.report.lastPrompt, q.slimmedTo, q.collapsed = 0, 0, false
	return nil
}

// compose 请更强的模型写结论：它只看问题、要点和按先后排好的摘录，不看查的过程。从这时起不再收条件、不再改查法。
func (q *inquiry) compose(ctx context.Context, findings conclusionDraft, stop string) (conclusionDraft, error) {
	q.conditions = append(slices.Clone(q.conditions), q.live.close()...)
	q.at(StepWriting, 0)
	excerpts := q.sources.excerptsFor(q.sources.ranked(findings.Sources, 0), maxWriterRunes)
	material, err := json.Marshal(writerMaterial{Today: brain.DateText(q.r.now()), Question: questionWith(q.question, q.conditions),
		Findings: findings.Conclusion, Stopped: stop, Sources: attached(excerpts)})
	if err != nil {
		return conclusionDraft{}, err
	}
	q.writing = []brain.ChatMessage{{Role: brain.RoleSystem, Text: q.r.careful.Writer.Instructions}, {Role: brain.RoleUser, Text: string(material)}}
	return q.askWriter(ctx)
}

// attached 去掉放不下、没附上内容的来源：写结论的模型看不到内容的不能引用。
func attached(excerpts []sourceExcerpt) []sourceExcerpt {
	return slices.DeleteFunc(excerpts, func(excerpt sourceExcerpt) bool { return excerpt.Excerpt == "" })
}

// revision 是核对出疑点、补查以后交回给写结论的模型的。
type revision struct {
	Doubts     []recheckDoubt  `json:"doubts"`
	Findings   string          `json:"findings,omitempty"` // 补查的结果
	NewSources []sourceExcerpt `json:"new_sources,omitempty"`
}

// revise 请更强的模型按疑点和补查到的改结论，重新交一份完整的。
func (q *inquiry) revise(ctx context.Context, doubts []reviewDoubt, findings conclusionDraft) (conclusionDraft, error) {
	data, err := json.Marshal(revision{Doubts: recheckDoubts(doubts), Findings: findings.Conclusion,
		NewSources: attached(q.sources.excerptsFor(q.sources.ranked(findings.Sources, q.wroteAt), maxWriterRunes))})
	if err != nil {
		return conclusionDraft{}, err
	}
	last := q.writing[len(q.writing)-1]
	for _, call := range last.ToolCalls {
		q.writing = append(q.writing, toolResult(call, draftReceived))
	}
	q.writing = append(q.writing, brain.ChatMessage{Role: brain.RoleUser, Text: "核对结论时发现了下面这些疑点（doubts），补查到的在 findings、new_sources 里。" +
		"逐条改：有依据的保留并补上来源；查不到依据的删掉，或者写明不确定。改完用 " + submitConclusionTool +
		" 交一份完整的结论，直接给主人看：不提之前的结论、核对和改了什么。\n" + string(data)})
	return q.askWriter(ctx)
}

// askWriter 请求写结论的模型一次。
func (q *inquiry) askWriter(ctx context.Context) (conclusionDraft, error) {
	careful := q.r.careful
	writeCtx, cancel := context.WithTimeout(q.paid(ctx), careful.Limits.WriteUpTimeout)
	defer cancel()
	q.wroteAt = q.sources.latest()
	reply, tokens, err := askModel(writeCtx, careful.Writer.Model, q.writing, offered(careful.Writer, submitWrittenSpec))
	q.report.writerTokens += tokens
	if err != nil {
		if writeCtx.Err() != nil && ctx.Err() == nil {
			return conclusionDraft{}, fmt.Errorf("写结论超过了 %s", careful.Limits.WriteUpTimeout)
		}
		return conclusionDraft{}, err
	}
	for i := range reply.ToolCalls {
		if reply.ToolCalls[i].ID == "" {
			reply.ToolCalls[i].ID = fmt.Sprintf("w%d-%d", len(q.writing), i)
		}
	}
	q.writing = append(q.writing, brain.ChatMessage{Role: brain.RoleAssistant, Text: reply.Text, ToolCalls: reply.ToolCalls, Replay: reply.Replay})
	draft, submitted, err := submittedConclusion(reply.ToolCalls)
	switch text := strings.TrimSpace(reply.Text); {
	case submitted && draft.Conclusion != "":
		return draft, nil
	case text != "" && err == nil:
		q.r.logger.Warn("写结论的模型没用 submit_conclusion：整段文字当结论")
		return conclusionDraft{Conclusion: text}, nil
	}
	return conclusionDraft{}, errors.Join(errors.New("没写出结论"), err)
}

// paid 标明 ctx 里花的钱算哪一档：仔细的整个都算难题的。
func (q *inquiry) paid(ctx context.Context) context.Context {
	if q.depth == DepthCareful {
		return brain.WithTier(ctx, brain.TierHard)
	}
	return ctx
}

// slim 把前面查到的收起来（只留标题、网址和开头）：仔细的查得多，全带着的话后面每一步都贵，还没查完就到单次的上限。全文存着，
// 写结论时看得到。改过前文，之前的思考就带不回来了，一起去掉。
func (q *inquiry) slim() {
	if limit := q.r.limitsFor(q.depth).slimAtTokens; limit == 0 || q.report.lastPrompt < limit {
		return
	}
	results := []int{}
	for i, message := range q.messages {
		if message.Role == brain.RoleTool {
			results = append(results, i)
		}
	}
	messages, collapsed := brain.WithoutReplay(q.messages), 0
	for _, i := range results[:max(len(results)-keptResults, 0)] {
		if i < q.slimmedTo {
			continue
		}
		if brief, ok := collapse(messages[i]); ok {
			messages[i].Text = brief
			collapsed++
		}
		q.slimmedTo = i + 1
	}
	if collapsed == 0 { // 没有能收的了：照平常到单次的上限就停
		return
	}
	q.r.logger.Info("调查：前面查到的收起来，接着查", "results", collapsed, "prompt_tokens", q.report.lastPrompt)
	q.messages, q.collapsed, q.report.lastPrompt = messages, true, 0
}

const collapsedNote = "前面查到的收起来了，全文存着，写结论时看得到。"

// collapse 是一次查找的结果收起来以后的样子；认不出的（报错的）不收。
func collapse(message brain.ChatMessage) (string, bool) {
	var short any
	switch message.ToolName {
	case searchWebTool:
		var found searchOutput
		if json.Unmarshal([]byte(message.Text), &found) != nil {
			return "", false
		}
		for i := range found.Results {
			found.Results[i].Snippet = ""
		}
		found.Note, short = collapsedNote, &found
	case readPagesTool:
		var read readPagesOutput
		if json.Unmarshal([]byte(message.Text), &read) != nil {
			return "", false
		}
		for i, page := range read.Pages {
			if head, cut := truncateRunes(page.Content, keptPageRunes); cut {
				read.Pages[i].Content = head + "…"
			}
		}
		read.Note, short = collapsedNote, &read
	default:
		return "", false
	}
	text, err := json.Marshal(short)
	return string(text), err == nil && utf8.RuneCount(text) < utf8.RuneCountInString(message.Text)
}
