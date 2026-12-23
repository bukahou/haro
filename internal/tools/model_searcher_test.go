package tools

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// webModel 是假的带联网工具的模型：每次交出 answer 那一份，记下收到的话。
type webModel struct {
	answer func(asked string) (brain.ReplyDelta, error)
	mu     sync.Mutex
	asked  []string
}

func (m *webModel) StreamReply(_ context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	asked := request.Messages[len(request.Messages)-1].Text
	m.mu.Lock()
	m.asked = append(m.asked, asked)
	m.mu.Unlock()
	delta, err := m.answer(asked)
	return func(yield func(brain.ReplyDelta, error) bool) { yield(delta, err) }
}

func foundBy(text string, findings brain.WebFindings) (brain.ReplyDelta, error) {
	findings.Asked = true
	return brain.ReplyDelta{Text: text, Stop: brain.StopCompleted, Web: &findings}, nil
}

func modelSearcherOf(model *webModel, outage *SearchOutage) *ModelSearcher {
	agent := brain.Agent{Name: "搜", Model: model, Instructions: "搜", Timeout: time.Minute}
	return NewModelSearcher(agent, agent, outage, quietLogger)
}

// 今天免费的次数用完以后改用模型自己的：对话里看到的工具、结果的样子不变；搜到的网址算「给过的」、读得了，也列进「看过的网页」。
func TestOverflowSearchKeepsSameResults(t *testing.T) {
	free, meter := &pageReader{}, &countingMeter{}
	model := &webModel{answer: func(asked string) (brain.ReplyDelta, error) {
		if strings.Contains(asked, "要读的网页") {
			return foundBy("摘出来的", brain.WebFindings{Pages: []brain.WebPage{{URL: "https://b.example/2", Title: "乙", Text: strings.Repeat("长", 3000)}}})
		}
		return foundBy("9 点开门。", brain.WebFindings{Hits: []brain.WebHit{{URL: "https://a.example/1", Title: "甲"},
			{URL: "https://b.example/2", Title: "乙", Text: "9 点开门。"}}})
	}}
	overflow := NewOverflowSearch(free, meter, modelSearcherOf(model, &SearchOutage{}), time.Second)
	box, err := NewToolbox(t.Context(), quietLogger, WebSearchTools(overflow, overflow, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	for _, spec := range box.Specs() {
		if spec.Timeout != time.Minute+time.Second {
			t.Errorf("%s 的时限要够模型搜一次：%v", spec.Name, spec.Timeout)
		}
	}
	if _, err := box.Call(t.Context(), brain.ToolCall{Name: WebSearchTool, Arguments: map[string]any{"query": "几点开门"}}); err != nil || len(model.asked) != 0 || free.searchResults == 0 {
		t.Fatalf("免费的没用完时照旧：%v，请求了模型 %d 次", err, len(model.asked))
	}
	meter.refuse(brain.ErrFreeSearchesUsed)
	result, err := box.Call(t.Context(), brain.ToolCall{Name: WebSearchTool, Arguments: map[string]any{"query": "几点开门"}})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"results":[{"title":"乙","url":"https://b.example/2","snippet":"9 点开门。"},{"title":"甲","url":"https://a.example/1","snippet":""}]}`
	if result != want || !strings.Contains(model.asked[0], "几点开门") || !strings.Contains(model.asked[0], "现在是") {
		t.Errorf("结果 %s\n问的 %q", result, model.asked)
	}
	turn := []brain.ChatMessage{{Role: brain.RoleTool, ToolName: WebSearchTool, Text: result}}
	ctx := brain.WithTranscript(t.Context(), turn)
	text, err := box.Call(ctx, brain.ToolCall{Name: ReadWebPagesTool, Arguments: map[string]any{"urls": []any{"https://b.example/2", "https://c.example/?q=secret"}, "focus": "开门"}})
	var read readWebPagesOutput
	if err != nil || json.Unmarshal([]byte(text), &read) != nil {
		t.Fatalf("%v %s", err, text)
	}
	if len(read.Pages) != 1 || read.Pages[0].Content != "摘出来的" || len(read.NotRead) != 1 || len(model.asked) != 2 {
		t.Errorf("搜到的读得了、没给过的不打开：%+v，请求了 %d 次", read, len(model.asked))
	}
	if pages := ConsultedPages(turn); len(pages) != 2 || pages[0].Title != "乙" {
		t.Errorf("看过的网页：%+v", pages)
	}
	if len(meter.charges) != 0 {
		t.Errorf("模型搜的不记积分：%+v", meter.charges)
	}
}

// 用不了时照实说今天搜不了，不反复试：没开的到明天，一时出错的过十分钟；只是这一次没做成的、额度到了的，下次照样试。
func TestModelSearchStopsTrying(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.Local)
	overBudget := spokenTestError{}
	for name, c := range map[string]struct {
		delta  brain.ReplyDelta
		err    error
		resume time.Duration // 多久以后又会试；0 = 一直照样试
	}{
		"没开":    {err: brain.ErrRequestRejected, resume: 9 * time.Hour},
		"连不上":   {err: brain.ErrModelUnavailable, resume: searchRetryAfter},
		"限流":    {delta: brain.ReplyDelta{Stop: brain.StopCompleted, Web: &brain.WebFindings{Asked: true, Failure: "too_many_requests"}}, resume: searchRetryAfter},
		"词不对":   {delta: brain.ReplyDelta{Stop: brain.StopCompleted, Web: &brain.WebFindings{Asked: true, Failure: "query_too_long"}}},
		"没搜就写了": {delta: brain.ReplyDelta{Text: "不用搜", Stop: brain.StopCompleted, Web: &brain.WebFindings{}}},
		"额度到了":  {err: overBudget},
	} {
		at := now
		outage := &SearchOutage{now: func() time.Time { return at }}
		model := &webModel{answer: func(string) (brain.ReplyDelta, error) { return c.delta, c.err }}
		overflow := NewOverflowSearch(&pageReader{}, &countingMeter{allowErr: brain.ErrFreeSearchesUsed}, modelSearcherOf(model, outage), time.Second)
		_, err := overflow.Search(t.Context(), "q", 3, overflow)
		if err == nil || errors.Is(err, errSearchUnusable) != (c.resume > 0) {
			t.Errorf("%s：%v", name, err)
		}
		if name == "额度到了" && !errors.Is(err, overBudget) {
			t.Errorf("额度到了要照原样说：%v", err)
		}
		_, _ = overflow.Search(t.Context(), "q", 3, overflow)
		if again := len(model.asked) == 2; again != (c.resume == 0) {
			t.Errorf("%s：又试了 %v", name, again)
		}
		if blocked := overflow.AllowSearch(t.Context(), 1); (blocked != nil) != (c.resume > 0) {
			t.Errorf("%s：放不放行 %v", name, blocked)
		}
		at = now.Add(c.resume)
		if err := overflow.AllowSearch(t.Context(), 1); err != nil {
			t.Errorf("%s：过了 %v 要能再试：%v", name, c.resume, err)
		}
	}
	// 主人打断的不算用不了
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	outage := &SearchOutage{}
	model := &webModel{answer: func(string) (brain.ReplyDelta, error) { return brain.ReplyDelta{}, context.Canceled }}
	if _, err := modelSearcherOf(model, outage).Search(cancelled, "q", 3, nil); err == nil || outage.usable(searching) != nil {
		t.Errorf("打断：%v %v", err, outage.usable(searching))
	}
}

type spokenTestError struct{}

func (spokenTestError) Error() string                       { return "额度用完了" }
func (spokenTestError) Phrase() (string, map[string]string) { return "x", nil }

// 没标出自哪个网页的摘要照样交，写明不知道是哪个的；短的页面用正文、不用摘的；读不到的那页写原因、别的照样给。
func TestModelSearchFallbacks(t *testing.T) {
	model := &webModel{answer: func(asked string) (brain.ReplyDelta, error) {
		switch {
		case strings.Contains(asked, "gone.example"):
			return foundBy("打不开", brain.WebFindings{Failure: "url_not_accessible"})
		case strings.Contains(asked, "要读的网页"):
			return foundBy("摘的", brain.WebFindings{Pages: []brain.WebPage{{URL: "https://a.example", Text: "短的正文"}}})
		}
		return foundBy("写了一段", brain.WebFindings{Hits: []brain.WebHit{{URL: "https://a.example", Title: "甲"}}})
	}}
	searcher := modelSearcherOf(model, &SearchOutage{})
	results, err := searcher.Search(t.Context(), "q", 1, nil)
	if err != nil || len(results) != 2 || results[0].Snippet != "写了一段" || results[0].URL != "" || results[1].URL != "https://a.example" {
		t.Errorf("%+v %v", results, err)
	}
	pages, err := searcher.ReadPages(t.Context(), []string{"https://a.example", "https://gone.example"}, 100, "", nil)
	if err != nil || len(pages) != 2 || pages[0].Content != "短的正文" || pages[1].Error == "" || pages[1].URL != "https://gone.example" {
		t.Errorf("%+v %v", pages, err)
	}
}

// 一个网页打开得慢，只算那一页没读到；读网页整个用不了，只停读网页、照实说，搜索照样能用。
func TestReadingTroubleDoesNotStopSearching(t *testing.T) {
	found := brain.WebFindings{Asked: true, Hits: []brain.WebHit{{URL: "https://a.example", Title: "甲", Text: "有"}}, Pages: []brain.WebPage{{URL: "https://a.example", Text: "正文"}}}
	for name, c := range map[string]struct {
		read    func(ctx context.Context, asked string) error
		reading error // 之后再读
	}{
		"一页打开得慢": {read: func(ctx context.Context, asked string) error {
			if !strings.Contains(asked, "slow.example") {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}},
		"读网页被拒": {read: func(context.Context, string) error { return brain.ErrRequestRejected }, reading: errReadUnusable},
	} {
		t.Run(name, func(t *testing.T) {
			model := streamFunc(func(ctx context.Context, request brain.ChatRequest) (brain.ReplyDelta, error) {
				asked := request.Messages[len(request.Messages)-1].Text
				if strings.Contains(asked, "要读的网页") {
					if err := c.read(ctx, asked); err != nil {
						return brain.ReplyDelta{}, err
					}
				}
				return brain.ReplyDelta{Text: "有", Stop: brain.StopCompleted, Web: &found}, nil
			})
			agent := brain.Agent{Name: "搜", Model: model, Instructions: "搜", Timeout: 50 * time.Millisecond}
			searcher := NewModelSearcher(agent, agent, &SearchOutage{}, quietLogger)
			_, _ = searcher.ReadPages(t.Context(), []string{"https://slow.example"}, 100, "", nil)
			if _, err := searcher.Search(t.Context(), "别的", 3, nil); err != nil {
				t.Errorf("搜索应照样能用：%v", err)
			}
			if _, err := searcher.ReadPages(t.Context(), []string{"https://a.example"}, 100, "", nil); !errors.Is(err, c.reading) {
				t.Errorf("之后再读：%v，应为 %v", err, c.reading)
			}
		})
	}
}

// streamFunc 是只回一段的假模型。
type streamFunc func(ctx context.Context, request brain.ChatRequest) (brain.ReplyDelta, error)

func (f streamFunc) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) { yield(f(ctx, request)) }
}
