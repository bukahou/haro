package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
)

// ModelSearcher 用模型服务自己的联网工具搜索、读网页（实现 WebSearcher）：每次是单独的一次请求，不带对话的内容，结果写成和别的搜索
// 一样的样子 —— 调用它的地方、「给过的网址」、「看过的网页」、核对结论都不用知道换了谁搜。按钱算（由模型外面那层记账），不用积分。
//
// 用不了时（整个没开、被拒收）今天不再试，一时出错的过一阵再试：每试一次主人都在等。
type ModelSearcher struct {
	search, read brain.Agent
	outage       *SearchOutage
	logger       *slog.Logger
}

// NewModelSearcher 创建：search、read 是两个代理（agents.WebSearch、agents.WebRead，模型开着各自的联网工具）。
// outage 由快查和后台调查共用：一边发现用不了，另一边也不再试。
func NewModelSearcher(search, read brain.Agent, outage *SearchOutage, logger *slog.Logger) *ModelSearcher {
	return &ModelSearcher{search: search, read: read, outage: outage, logger: logger}
}

// ModelSearchPromptValues 是两个代理的正文里引用的值。
func ModelSearchPromptValues() map[string]any {
	return map[string]any{"Results": modelSearchResults, "PageRunes": DefaultWebSearchLimits().PageRunes}
}

const (
	// modelSearchResults 是写几个网页的摘要。定值：和后台调查每次要的条数一样，写得越多越慢
	modelSearchResults = 5
	// maxSnippetRunes 是一个网页的摘要最多留多少字。定值：平常一两句
	maxSnippetRunes = 1000
	// searchRetryAfter 是一时出错（限流、超时、连不上）以后隔多久再试。定值
	searchRetryAfter = 10 * time.Minute
)

// SearchOutage 记着模型自己的联网搜索、读网页现在用不了、到什么时候（两样分开记：读不了网页时照样能搜）。零值可用。
type SearchOutage struct {
	mu    sync.Mutex
	until map[webUse]time.Time
	now   func() time.Time // 空 = time.Now
}

// webUse 是联网做哪一样。
type webUse int

const (
	searching webUse = iota
	reading
)

func (o *SearchOutage) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// webUnusable 是免费的次数用完、按钱算的也用不了。它能直接念给主人（brain.SpokenError）：对话那层据此不叫模型过会儿再试。
type webUnusable struct{ text, phrase string }

func (e webUnusable) Error() string                       { return e.text }
func (e webUnusable) Phrase() (string, map[string]string) { return e.phrase, nil }

var (
	errSearchUnusable = webUnusable{"今天免费的搜索次数用完了，改用的联网搜索现在也用不了：照实告诉主人今天搜不了，不要再试", brain.PhraseSearchUnusable}
	errReadUnusable   = webUnusable{"今天免费的搜索次数用完了，改用的读网页现在也用不了：照搜到的摘要回答，说明没有打开网页，不要再读", brain.PhraseReadUnusable}
)

// usable 判断 use 现在能不能用；不能用时返回照实说的话。
func (o *SearchOutage) usable(use webUse) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case !o.clock().Before(o.until[use]):
		return nil
	case use == reading:
		return errReadUnusable
	}
	return errSearchUnusable
}

// note 按这次的错误记下多久不再试。主人自己打断的、额度不放行的、只是这一次请求不对的，不记。
func (o *SearchOutage) note(ctx context.Context, use webUse, err error) {
	var until time.Time
	now := o.clock()
	switch {
	case err == nil || ctx.Err() != nil || errors.Is(err, errOnlyThisSearch):
		return
	case errors.Is(err, brain.ErrRequestRejected), errors.Is(err, brain.ErrModelRefused): // 没开、这套设置不收：今天都不会好
		until = time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	default:
		until = now.Add(searchRetryAfter)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.until == nil {
		o.until = map[webUse]time.Time{}
	}
	o.until[use] = until
}

// errOnlyThisSearch 表示只是这一次没搜成、没读到（搜索词不对、那个网页打不开）：下一次照样试。
var errOnlyThisSearch = errors.New("这一次没做成")

// ask 请求一次代理；服务用不了时记下来。
func (m *ModelSearcher) ask(ctx context.Context, use webUse, text string) (brain.Reply, error) {
	agent := m.search
	if use == reading {
		agent = m.read
	}
	if err := m.outage.usable(use); err != nil {
		return brain.Reply{}, err
	}
	askCtx, cancel := context.WithTimeout(ctx, agent.Timeout)
	defer cancel()
	reply, err := brain.CollectReply(askCtx, agent.Model, brain.ChatRequest{Messages: []brain.ChatMessage{
		{Role: brain.RoleSystem, Text: agent.Instructions}, {Role: brain.RoleUser, Text: text}}})
	if errors.Is(err, brain.ErrTruncated) { // 摘要写长了：写出来的照用
		err = nil
	}
	var blocked brain.SpokenError
	switch {
	case use == reading && err != nil && errors.Is(askCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil: // 多半是那个网页慢
		err = fmt.Errorf("%w：打开得太慢（等了 %v）", errOnlyThisSearch, agent.Timeout)
	case errors.As(err, &blocked): // 额度到了、账本用不了：不是搜索的问题，照原样说
		return reply, err
	case err == nil && (reply.Web == nil || !reply.Web.Asked):
		err = fmt.Errorf("%w：模型没用联网工具", errOnlyThisSearch)
	case err == nil && slices.Contains(serviceFailures, reply.Web.Failure):
		err = fmt.Errorf("联网工具没做成：%s", reply.Web.Failure)
	case err == nil && reply.Web.Failure != "" && len(reply.Web.Hits)+len(reply.Web.Pages) == 0:
		err = fmt.Errorf("%w：%s", errOnlyThisSearch, reply.Web.Failure)
	}
	if err != nil {
		m.outage.note(ctx, use, err)
		m.logger.Warn("自带的联网搜索没做成", "agent", agent.Name, "err", brain.LogError(ctx, err))
		if usable := m.outage.usable(use); usable != nil {
			return reply, fmt.Errorf("%w（%w）", usable, err)
		}
	}
	return reply, err
}

// serviceFailures 是服务那边一时用不了的错误码；别的（搜索词不对、网页打不开……）只是这一次的事。
var serviceFailures = []string{"too_many_requests", "unavailable"}

// Search 实现 WebSearcher：网址、标题是服务商给的，摘要是模型依据它写的那几句。
func (m *ModelSearcher) Search(ctx context.Context, query string, maxResults int, _ SearchRecorder) ([]SearchResult, error) {
	return m.searchOnce(ctx, query, maxResults, "")
}

// SearchRecent 实现 RecentSearcher：这种搜索没有按时间筛的参数，写给模型。
func (m *ModelSearcher) SearchRecent(ctx context.Context, query string, maxResults int, _ SearchRecorder) ([]SearchResult, error) {
	return m.searchOnce(ctx, query, maxResults, fmt.Sprintf("\n只要最近 %d 天发布、更新的网页，早的不写。", recentDays))
}

func (m *ModelSearcher) searchOnce(ctx context.Context, query string, maxResults int, wish string) ([]SearchResult, error) {
	reply, err := m.ask(ctx, searching, "现在是 "+brain.DateText(m.outage.clock())+"。\n搜索词："+brain.HeadRunes(query, maxModelQueryRunes)+wish)
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(reply.Web.Hits))
	quoted := false
	for _, hit := range reply.Web.Hits {
		quoted = quoted || hit.Text != ""
		results = append(results, SearchResult{Title: hit.Title, URL: hit.URL, Snippet: truncateRunes(hit.Text, maxSnippetRunes)})
	}
	slices.SortStableFunc(results, func(a, b SearchResult) int { // 写了内容的在前，其余照搜到的顺序
		return cmp.Compare(min(len(b.Snippet), 1), min(len(a.Snippet), 1))
	})
	results = results[:min(len(results), maxResults)]
	if text := strings.TrimSpace(reply.Text); !quoted && text != "" && len(results) > 0 { // 没标出自哪里：写的内容照样交，写明不知道是哪个网页的
		results = append([]SearchResult{{Title: "摘要（没写明出自下面哪个网页）", Snippet: truncateRunes(text, maxSnippetRunes)}}, results...)
	}
	return results, nil
}

// maxModelQueryRunes 是交给模型的搜索词、要找的内容最多多少字。定值
const maxModelQueryRunes = 1000

// ReadPages 实现 WebSearcher：每页单独请求，同时读。短的页面用读到的正文；长的、PDF 用模型照要找的内容摘出来的。
func (m *ModelSearcher) ReadPages(ctx context.Context, urls []string, maxRunesPerPage int, focus string, _ SearchRecorder) ([]PageContent, error) {
	if err := m.outage.usable(reading); err != nil {
		return nil, err
	}
	pages, failures := make([]PageContent, len(urls)), make([]error, len(urls))
	var underway sync.WaitGroup
	for i, address := range urls {
		underway.Go(func() {
			text := "要读的网页：" + address
			if focus != "" {
				text += "\n要找的内容：" + brain.HeadRunes(focus, maxModelQueryRunes)
			}
			reply, err := m.ask(ctx, reading, text)
			pages[i], failures[i] = PageContent{URL: address}, err
			if err != nil {
				pages[i].Error = "没读到：" + err.Error()
				return
			}
			whole := ""
			for _, page := range reply.Web.Pages {
				whole = strings.TrimSpace(whole + "\n" + page.Text)
			}
			if excerpt := strings.TrimSpace(reply.Text); excerpt != "" && (whole == "" || utf8.RuneCountInString(whole) > maxRunesPerPage) {
				whole = excerpt
			}
			if pages[i].Content = truncateRunes(whole, maxRunesPerPage); whole == "" {
				pages[i].Error = "没读到：页面里没有文字"
			}
		})
	}
	underway.Wait()
	for _, err := range failures { // 有一页读到了就照样交；一页都没有、又不是网页本身的问题，整个算没做成
		if err == nil || errors.Is(err, errOnlyThisSearch) {
			return pages, nil
		}
	}
	return nil, failures[0]
}

// SearchCredits、ReadCredits 实现 WebSearcher：不用积分。
func (m *ModelSearcher) SearchCredits() int  { return 0 }
func (m *ModelSearcher) ReadCredits(int) int { return 0 }

// OverflowSearch 平常用免费的搜索，今天的次数用完以后改用按钱算的：两边都是 WebSearcher，换的时候对话、工具清单、结果的样子都不变。
// 它同时是额度的那一头（SearchMeter）：免费的用完了、按钱算的能用，就照样放行。
type OverflowSearch struct {
	free        WebSearcher
	meter       SearchMeter // 免费的那个的额度与记账
	paid        *ModelSearcher
	freeTimeout time.Duration
}

// NewOverflowSearch 创建；freeTimeout 是免费的那个一次最多等多久（换了以后工具的时限放宽了，它照旧）。
func NewOverflowSearch(free WebSearcher, meter SearchMeter, paid *ModelSearcher, freeTimeout time.Duration) *OverflowSearch {
	return &OverflowSearch{free: free, meter: meter, paid: paid, freeTimeout: freeTimeout}
}

// AllowSearch 实现 SearchMeter。按钱算的那边每次请求前自己查每月的上限，这里不查。
func (o *OverflowSearch) AllowSearch(ctx context.Context, credits int) error {
	err := o.meter.AllowSearch(ctx, credits)
	if !errors.Is(err, brain.ErrFreeSearchesUsed) {
		return err
	}
	return o.paid.outage.usable(searching) // 读不了网页的，读的时候自己说
}

// RecordSearch 实现 SearchRecorder。
func (o *OverflowSearch) RecordSearch(ctx context.Context, credits int, incomplete bool) error {
	return o.meter.RecordSearch(ctx, credits, incomplete)
}

// with 用现在该用的那个搜索做事。
func (o *OverflowSearch) with(ctx context.Context, credits int, use func(context.Context, WebSearcher) error) error {
	switch err := o.meter.AllowSearch(ctx, credits); {
	case errors.Is(err, brain.ErrFreeSearchesUsed):
		return use(ctx, o.paid)
	case err != nil:
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, o.freeTimeout)
	defer cancel()
	return use(ctx, o.free)
}

// Search 实现 WebSearcher。
func (o *OverflowSearch) Search(ctx context.Context, query string, maxResults int, record SearchRecorder) (results []SearchResult, err error) {
	err = o.with(ctx, o.free.SearchCredits(), func(ctx context.Context, searcher WebSearcher) (err error) {
		results, err = searcher.Search(ctx, query, maxResults, record)
		return err
	})
	return results, err
}

// SearchRecent 实现 RecentSearcher。
func (o *OverflowSearch) SearchRecent(ctx context.Context, query string, maxResults int, record SearchRecorder) (results []SearchResult, err error) {
	err = o.with(ctx, o.free.SearchCredits(), func(ctx context.Context, searcher WebSearcher) (err error) {
		results, err = SearchRecentWith(ctx, searcher, query, maxResults, record)
		return err
	})
	return results, err
}

// ReadPages 实现 WebSearcher。
func (o *OverflowSearch) ReadPages(ctx context.Context, urls []string, maxRunesPerPage int, focus string, record SearchRecorder) (pages []PageContent, err error) {
	err = o.with(ctx, o.free.ReadCredits(len(urls)), func(ctx context.Context, searcher WebSearcher) (err error) {
		pages, err = searcher.ReadPages(ctx, urls, maxRunesPerPage, focus, record)
		return err
	})
	return pages, err
}

// SearchCredits、ReadCredits 实现 WebSearcher：按免费的那个查额度。
func (o *OverflowSearch) SearchCredits() int        { return o.free.SearchCredits() }
func (o *OverflowSearch) ReadCredits(pages int) int { return o.free.ReadCredits(pages) }

// CallTimeout 是搜一次、读一次最多要多久（工具的时限按它定）。
func (o *OverflowSearch) CallTimeout() time.Duration {
	return max(o.freeTimeout, o.paid.search.Timeout, o.paid.read.Timeout) + time.Second
}

// callTimeoutOf 是这个搜索一次最多要多久；没有特别说明的为 0（照会话的上限）。
func callTimeoutOf(searcher WebSearcher) time.Duration {
	if slow, ok := searcher.(interface{ CallTimeout() time.Duration }); ok {
		return slow.CallTimeout()
	}
	return 0
}
