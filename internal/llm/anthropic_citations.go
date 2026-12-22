package llm

import (
	"slices"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/bukahou/haro/internal/brain"
)

// 引用（https://platform.claude.com/docs/en/build-with-claude/search-results）：工具结果用 search_result 块交、开着 citations，
// 回答里依据了它们的文字单独成一个文字块，带着引用了哪几块。规则：
//   - 一次请求里的 search_result 要么都开引用、要么都不开；同一个 tool_result 里有一块是 search_result，就得全是；
//   - 块里的文字不能是空的；引用按整块算（一份资料放一块，说明另放一块）；
//   - 引用的 search_result_index 从 0 数请求里全部的 search_result 块，跨消息；cited_text 不算输出的 token；
//   - 不能和 output_config.format 一起用（这里不用它）；
//   - 对话里第一次出现开着引用的块时，系统提示词和之前对话的缓存失效一次（工具定义的不失效）。
//
// 之前几步、几轮的回答照文字带回，不带它们的引用：编号是按那次请求数的，去掉工具结果重试、压缩历史以后就对不上了。

// searchResultsBlock 是一次工具结果：每份资料一个 search_result 块。
func searchResultsBlock(id string, results []brain.CitableResult) anthropic.ContentBlockParamUnion {
	content := make([]anthropic.ToolResultBlockParamContentUnion, 0, len(results))
	for _, result := range results {
		block := &anthropic.SearchResultBlockParam{Source: citationSource(result.Source), Title: result.Source.Title,
			Content:   []anthropic.TextBlockParam{{Text: toolResultText(result.Text)}},
			Citations: anthropic.CitationsConfigParam{Enabled: anthropic.Bool(true)}}
		if result.Note != "" {
			block.Content = append(block.Content, anthropic.TextBlockParam{Text: result.Note})
		}
		content = append(content, anthropic.ToolResultBlockParamContentUnion{OfSearchResult: block})
	}
	return anthropic.ContentBlockParamUnion{OfToolResult: &anthropic.ToolResultBlockParam{ToolUseID: id, Content: content,
		IsError: anthropic.Bool(false)}}
}

// citationSource 是一份资料在 search_result 里的 source：网页写网址，调查写编号。
func citationSource(source brain.Source) string {
	if source.Kind == brain.SourceWeb {
		return source.URL
	}
	return source.Label()
}

// citationReader 从流里收引用：一个文字块写完时，它引用了的资料对着这一块的文字交出。
type citationReader struct {
	sent    []brain.CitableResult
	bytes   int // 这一块写了多少
	sources []brain.Source
}

func (r *citationReader) begin() { r.bytes, r.sources = 0, nil }

func (r *citationReader) wrote(text string) { r.bytes += len(text) }

// add 记下一处引用。是哪一份资料按编号从发出去的里面取（网址用我们自己的那份）；编号对不上、只引用了说明的不算。
func (r *citationReader) add(citation anthropic.CitationsDeltaCitationUnion) {
	location, ok := citation.AsAny().(anthropic.CitationsSearchResultLocation)
	if !ok || location.SearchResultIndex < 0 || location.SearchResultIndex >= int64(len(r.sent)) || location.StartBlockIndex > 0 {
		return
	}
	result := r.sent[location.SearchResultIndex]
	if location.Source != citationSource(result.Source) || slices.Contains(r.sources, result.Source) {
		return
	}
	r.sources = append(r.sources, result.Source)
}

func (r *citationReader) end() *brain.CitedText {
	if r.bytes == 0 || len(r.sources) == 0 {
		return nil
	}
	return &brain.CitedText{Bytes: r.bytes, Sources: r.sources}
}
