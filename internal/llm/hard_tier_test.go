package llm

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/llm/llmtest"
)

var hardOptions = AnthropicOptions{Model: "claude-opus-5-6", MaxTokens: 32000, Effort: "high", Thinking: ThinkingAdaptive, CacheTTL: CacheTTL1h,
	Citable: citableForTest}

const hardStarted = `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1000,"output_tokens":1}}}`

// 同一条对话里两档来回换：上一轮是另一档答的（带着引用、查过东西），发出去的请求两档都合法 ——
//   - 平常那档：工具结果照文字交，没有引用的块；
//   - 难题那档：查到的资料都开着引用（一次请求里要么都开、要么都不开）；
//   - 之前的回答都只有文字，不带它的引用；历史里的工具调用前面没有思考块；最后一条是用户的；没有难题不收的参数。
func TestSwitchingTiersKeepsRequestsValid(t *testing.T) {
	cited := &brain.Citations{Sources: []brain.Source{{Kind: brain.SourceWeb, URL: "https://a.example/1"}},
		Passages: []brain.CitedPassage{{Start: 0, End: 4, Sources: []int{0}}}}
	history := []brain.ChatMessage{
		{Role: brain.RoleSystem, Text: "你是 haro。"},
		{Role: brain.RoleUser, Text: "天气"},
		{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "s1", Name: "web_search"}}},
		{Role: brain.RoleTool, ToolName: "web_search", ToolCallID: "s1", Text: searchedPages},
		{Role: brain.RoleAssistant, Text: "28 度。", Citations: cited, Consulted: cited.Sources},
		{Role: brain.RoleUser, Text: "再查一次"},
		{Role: brain.RoleAssistant, ToolCalls: []brain.ToolCall{{ID: "r1", Name: "read_web_pages"}}},
		{Role: brain.RoleTool, ToolName: "read_web_pages", ToolCallID: "r1", Text: readPage},
	}
	daily := AnthropicOptions{Model: "claude-haiku-5-5", MaxTokens: 16000, Effort: "low", Thinking: ThinkingAdaptive, CacheTTL: CacheTTL1h}
	for name, options := range map[string]AnthropicOptions{"日常": daily, "难题": hardOptions} {
		params, _, err := NewAnthropicChatModel(options).request(brain.ChatRequest{Messages: history,
			Tools: []brain.ToolSpec{{Name: "web_search"}, {Name: "read_web_pages"}}, ForbidToolCalls: true})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(params)
		body := string(data)
		var parsed struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string          `json:"type"`
					Citations json.RawMessage `json:"citations"`
					Content   []struct {
						Type      string `json:"type"`
						Citations struct {
							Enabled bool `json:"enabled"`
						} `json:"citations"`
					} `json:"content"`
				} `json:"content"`
			} `json:"messages"`
			ToolChoice map[string]any `json:"tool_choice"`
		}
		if err := json.Unmarshal(data, &parsed); err != nil {
			t.Fatal(err)
		}
		results := 0
		for _, message := range parsed.Messages {
			for _, block := range message.Content {
				if block.Type == "thinking" || len(block.Citations) > 0 {
					t.Errorf("%s：历史里不该有思考块、旧的引用：%s", name, body)
				}
				for _, part := range block.Content {
					results++
					if citing := part.Type == "search_result" && part.Citations.Enabled; citing != (name == "难题") {
						t.Errorf("%s：工具结果的写法 = %+v", name, part)
					}
				}
			}
		}
		if results == 0 || parsed.Messages[len(parsed.Messages)-1].Role != "user" || parsed.ToolChoice["type"] != "none" {
			t.Errorf("%s：结果 %d 块、最后一条 %s、tool_choice %v", name, results, parsed.Messages[len(parsed.Messages)-1].Role, parsed.ToolChoice)
		}
		for _, refused := range []string{"temperature", "top_p", "top_k", `"disabled"`} {
			if strings.Contains(body, refused) {
				t.Errorf("%s：不该有 %s", name, refused)
			}
		}
	}
}

// 开始想时说一声（只说一次，内容不给）；一直在想、过了时限停下：错误认得出是想得太久，熔断不打开（服务通着，下一句照样去问）。
// 阳性对照：连上了却没有动静的，是没有回应，熔断照旧打开。
func TestThinkingIsReportedAndLimited(t *testing.T) {
	thinking := `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`
	for _, c := range []struct {
		name     string
		events   []string
		thoughts int
		tooLong  bool
	}{{"一直在想", []string{hardStarted, thinking}, 1, true}, {"连上了没动静", []string{hardStarted}, 0, false}} {
		t.Run(c.name, func(t *testing.T) {
			server := llmtest.NewClaudeServer(t, llmtest.Script{Hang: true, Events: c.events})
			options := hardOptions
			options.API, options.FirstOutputTimeout = claudeAPIForTest("test-key", server.URL, server.Client()), 50*time.Millisecond
			request := brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "难"}}}
			model, thoughts := NewUnavailabilityBreaker(time.Minute, quietBreakerLogger).Guard(NewAnthropicChatModel(options)), 0
			var failure error
			for delta, err := range model.StreamReply(t.Context(), request) {
				if delta.Thinking {
					thoughts++
				}
				failure = err
			}
			if thoughts != c.thoughts || errors.Is(failure, brain.ErrThinkingTimeout) != c.tooLong || !errors.Is(failure, brain.ErrModelUnavailable) {
				t.Errorf("想了 %d 次、错误 %v", thoughts, failure)
			}
			before := server.Count()
			for range model.StreamReply(t.Context(), request) {
			}
			if asked := server.Count() > before; asked != c.tooLong {
				t.Errorf("下一句还去不去问 = %v，应为 %v", asked, c.tooLong)
			}
		})
	}
}

// 没正常结束的请求往多了估一份用量：
//   - 开始答了才断：输入用报了的，输出按时间估、不超过上限；
//   - 发出去了、没有回应就停下：输入按文字估、当成写进缓存；
//   - 服务明说没收、根本没发出去：不收钱，不估。正常结束的也不估。
func TestInterruptedRequestsAreEstimated(t *testing.T) {
	question := brain.ChatRequest{Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: strings.Repeat("难", 100)}}}
	run := func(options AnthropicOptions, script llmtest.Script, wait time.Duration) *brain.ReplyUsage {
		server := llmtest.NewClaudeServer(t, script)
		options.API = claudeAPIForTest("test-key", server.URL, server.Client())
		if script.Status < 0 {
			server.Close()
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		var usage *brain.ReplyUsage
		for delta := range NewAnthropicChatModel(options).StreamReply(ctx, question) {
			if delta.Usage != nil {
				usage = delta.Usage
			}
		}
		return usage
	}
	hang := func(events ...string) llmtest.Script { return llmtest.Script{Events: events, Hang: true} }

	known := run(hardOptions, hang(hardStarted), 300*time.Millisecond)
	if known == nil || known.OutputTokens != 0 || known.Estimated == nil || known.Estimated.PromptTokens != 1000 ||
		known.Estimated.OutputTokens < 50 || known.Estimated.OutputTokens > 1000 || known.Estimated.Incomplete {
		t.Errorf("答到一半停下：%+v 估 %+v", known, known.Estimated)
	}
	short := hardOptions
	short.MaxTokens = 10
	if capped := run(short, hang(hardStarted), 300*time.Millisecond); capped.Estimated == nil || capped.Estimated.OutputTokens != 10 {
		t.Errorf("估的输出不超过上限：%+v", capped.Estimated)
	}
	silent := run(hardOptions, hang(), 300*time.Millisecond)
	if silent == nil || !silent.TokensUnknown || silent.PromptTokens != 0 || silent.Estimated == nil || silent.Estimated.PromptTokens < 150 ||
		silent.Estimated.CacheWriteLongTokens != silent.Estimated.PromptTokens {
		t.Errorf("没有回应就停下：%+v 估 %+v", silent, silent.Estimated)
	}
	for name, script := range map[string]llmtest.Script{"过载": {Status: 529}, "不收": {Status: http.StatusBadRequest}, "连不上": {Status: -1}} {
		if usage := run(hardOptions, script, 2*time.Second); usage == nil || usage.Estimated != nil {
			t.Errorf("%s：不收钱，不该估：%+v", name, usage)
		}
	}
	done := llmtest.Script{Events: []string{hardStarted,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":7}}`, `{"type":"message_stop"}`}}
	if usage := run(hardOptions, done, 2*time.Second); usage.Estimated != nil || usage.OutputTokens != 7 {
		t.Errorf("正常结束的不估：%+v", usage)
	}
}

// 带着文件的对话里早早点了停：上一句已经把文件放进缓存了，按从缓存读估，只有后面的按写缓存估；文件换了、过了缓存留的时间、没有上一句，还是整份按写缓存估。
func TestEarlyStopReadsTheCachedFile(t *testing.T) {
	cachedStart := strings.Replace(hardStarted, `"input_tokens":1000`, `"input_tokens":10,"cache_creation_input_tokens":300000`, 1)
	server := llmtest.NewClaudeServer(t, llmtest.Script{Events: []string{cachedStart, `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":7}}`, `{"type":"message_stop"}`}},
		llmtest.Script{Hang: true})
	options := hardOptions
	options.API, options.CacheTTL = claudeAPIForTest("test-key", server.URL, server.Client()), CacheTTL1h
	model := NewAnthropicChatModel(options)
	carrying := func(file string, after ...brain.ChatMessage) brain.ChatRequest {
		return brain.ChatRequest{Messages: append([]brain.ChatMessage{{Role: brain.RoleSystem, Text: "你是 haro。"}, {Role: brain.RoleUser, Synthetic: true, Text: "文件",
			Documents: []brain.File{{FileAttachment: brain.FileAttachment{ID: file, Kind: brain.FilePDF, Pages: 100}, Content: contentOf([]byte("%PDF"))}}}}, after...)}
	}
	ask := func(request brain.ChatRequest) *brain.ReplyUsage {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		var usage *brain.ReplyUsage
		for delta := range model.StreamReply(ctx, request) {
			if delta.Usage != nil {
				usage = delta.Usage
			}
		}
		if usage == nil {
			t.Fatal("没有报用量")
		}
		return usage.Estimated
	}
	if estimated := ask(carrying("a", brain.ChatMessage{Role: brain.RoleUser, Text: "看看"})); estimated != nil {
		t.Fatalf("第一句答完了：%+v", estimated)
	}
	const whole = 100 * (brain.MaxPageTextTokens + brain.MaxPageImageTokens)
	next := []brain.ChatMessage{{Role: brain.RoleUser, Text: "看看"}, {Role: brain.RoleAssistant, Text: "看了"}, {Role: brain.RoleUser, Text: "发错了"}}
	if got := ask(carrying("a", next...)); got == nil || got.CacheReadTokens < whole || got.CacheWriteTokens > 1000 || got.CacheWriteTokens == 0 || got.PromptTokens != got.CacheReadTokens+got.CacheWriteTokens || got.CacheWriteLongTokens != got.CacheWriteTokens {
		t.Errorf("文件在缓存里：%+v", got)
	}
	if got := ask(carrying("b", next...)); got == nil || got.CacheReadTokens > 100 || got.CacheWriteTokens < whole {
		t.Errorf("换了一份：%+v", got)
	}
	forbidden := carrying("a", next...)
	forbidden.ForbidToolCalls = true
	if got := ask(forbidden); got == nil || got.CacheReadTokens != 0 {
		t.Errorf("不许调用工具时，前面的缓存接不上：%+v", got)
	}
	model.cached.mu.Lock()
	for key := range model.cached.until {
		model.cached.until[key] = time.Now().Add(-time.Second)
	}
	model.cached.mu.Unlock()
	if got := ask(carrying("a", next...)); got == nil || got.CacheReadTokens != 0 || got.CacheWriteTokens < whole {
		t.Errorf("过了缓存留的时间：%+v", got)
	}
}

// 断过一次以后去试的那一次，一有回音就算通了：它还在写长回答时，别人的话照样答。
func TestRecoveryDoesNotWaitForALongAnswer(t *testing.T) {
	breaker, call := NewUnavailabilityBreaker(20*time.Millisecond, quietBreakerLogger), 0
	writing, finish := make(chan struct{}), make(chan struct{})
	model := breaker.Guard(deltaFunc(func(yield func(brain.ReplyDelta, error) bool) {
		switch call++; call {
		case 1:
			yield(brain.ReplyDelta{}, brain.ErrModelUnavailable)
		case 2:
			if yield(brain.ReplyDelta{Text: "正在写很长的……"}, nil) {
				close(writing)
				<-finish
				yield(brain.ReplyDelta{Stop: brain.StopCompleted}, nil)
			}
		default:
			yield(brain.ReplyDelta{Text: "好的", Stop: brain.StopCompleted}, nil)
		}
	}))
	ask := func() (failure error) {
		for _, err := range model.StreamReply(t.Context(), brain.ChatRequest{}) {
			failure = errors.Join(failure, err)
		}
		return failure
	}
	_ = ask()
	time.Sleep(40 * time.Millisecond) // 过了该再试的时候
	done := make(chan struct{})
	go func() { _ = ask(); close(done) }()
	<-writing
	if err := ask(); err != nil {
		t.Errorf("已经通了，别的话却：%v", err)
	}
	close(finish)
	<-done
	if err := ask(); err != nil {
		t.Errorf("写完以后：%v", err)
	}
}

type deltaFunc func(yield func(brain.ReplyDelta, error) bool)

func (f deltaFunc) StreamReply(context.Context, brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) { f(yield) }
}
