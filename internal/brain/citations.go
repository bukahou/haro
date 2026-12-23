package brain

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/webaddress"
)

// 出处：回答的哪一段引用了哪几条资料。由模型服务随回答一起交出（适配层填 ReplyDelta.Cited），不从回答的文字里找。
// 跟着那条回答存（ChatMessage.Citations），不交给模型；位置按那条消息的文字记，文字变短、接上时一起对。

// SourceKind 是出处的种类。
type SourceKind string

const (
	SourceWeb      SourceKind = "web"      // 网页（搜索的摘要、读到的正文）
	SourceResearch SourceKind = "research" // 一次后台调查的结论
)

// Source 是一条出处。网址只来自工具结果里专门放网址的字段（见 CitableResults）。
type Source struct {
	Kind   SourceKind `json:"kind"`
	Title  string     `json:"title,omitempty"`
	URL    string     `json:"url,omitempty"`     // web
	TaskID int64      `json:"task_id,omitempty"` // research：调查的编号
}

// Label 是不是网页的出处的稳定的写法，例如 research:12。
func (s Source) Label() string { return string(s.Kind) + ":" + strconv.FormatInt(s.TaskID, 10) }

// key 是两条出处是不是同一条的判断：网页看网址，调查看编号。
func (s Source) key() string {
	if s.Kind == SourceWeb {
		return webaddress.Key(s.URL)
	}
	return s.Label()
}

// CitableResult 是一次工具结果里能当出处的一份资料。
type CitableResult struct {
	Source Source
	Text   string // 交给模型的内容（不为空）
	// Note 是跟着这份资料一起交给模型的说明，不是它的内容（例如哪几页没读到）：引用了它不算引用这份资料
	Note string
}

// CitableResults 从一段对话里找出能当出处的工具结果：键是消息的下标，没列出的照原来的文字交给模型。工具结果的格式只有工具
// 那一层知道，所以由那一层实现；同一段开头每次给的结果要一样（提示词缓存按前缀命中）。
type CitableResults func(messages []ChatMessage) map[int][]CitableResult

// CitedText 是模型服务说的一处引用：刚交出的最后 Bytes 个字节的文字，依据是这几份资料。
type CitedText struct {
	Bytes   int
	Sources []Source
}

// Citations 是一段文字的出处。建好以后不改（几份历史的副本共用一份）。
type Citations struct {
	Sources  []Source       `json:"sources"` // 按第一次引用的先后，同一个网址一条
	Passages []CitedPassage `json:"passages"`
}

// CitedPassage 是文字里 [Start, End) 这一段（字节）引用了 Sources 里的哪几条（下标）。
type CitedPassage struct {
	Start   int   `json:"start"`
	End     int   `json:"end"`
	Sources []int `json:"sources"`
}

// add 接上一段引用。
func (c *Citations) add(start, end int, sources []Source) {
	if start >= end || len(sources) == 0 {
		return
	}
	passage := CitedPassage{Start: start, End: end}
	for _, source := range sources {
		var index int
		if c.Sources, index = addSource(c.Sources, source); !slices.Contains(passage.Sources, index) {
			passage.Sources = append(passage.Sources, index)
		}
	}
	c.Passages = append(c.Passages, passage)
}

// addSource 把一条出处放进清单，返回它的下标；已经有的不重复放（原来没有标题的补上）。
func addSource(list []Source, source Source) ([]Source, int) {
	key := source.key()
	index := slices.IndexFunc(list, func(listed Source) bool { return listed.key() == key })
	if index < 0 {
		return append(list, source), len(list)
	}
	if list[index].Title == "" {
		list[index].Title = source.Title
	}
	return list, index
}

func (c *Citations) sourcesOf(passage CitedPassage) []Source {
	sources := make([]Source, 0, len(passage.Sources))
	for _, index := range passage.Sources {
		if index >= 0 && index < len(c.Sources) {
			sources = append(sources, c.Sources[index])
		}
	}
	return sources
}

// orNil：一处引用都没有时是 nil（不存空的）。
func (c *Citations) orNil() *Citations {
	if c == nil || len(c.Passages) == 0 {
		return nil
	}
	return c
}

// movedTo 把 raw 上的出处对到 text 上：text 是 raw 去掉情绪标记、空白，或者只剩前面一截（被打断、后面接了系统的说明）。
// 对不上的那几处不要；一处都不剩时为 nil。
func (c *Citations) movedTo(raw, text string) *Citations {
	if c.orNil() == nil || raw == text {
		return c.orNil()
	}
	type match struct{ raw, text, size int }
	var matches []match
	for i, j := 0, 0; i < len(raw) && j < len(text); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		shown, shownSize := utf8.DecodeRuneInString(text[j:])
		switch {
		case r == shown && size == shownSize:
			matches = append(matches, match{raw: i, text: j, size: size})
			i, j = i+size, j+size
			continue
		case unicode.IsSpace(r):
			i += size
			continue
		case unicode.IsSpace(shown):
			j += shownSize
			continue
		}
		tag := emotionTagPattern.FindStringIndex(raw[i:min(len(raw), i+maxTagRunes*utf8.UTFMax)])
		if tag == nil || tag[0] != 0 { // 从这里起不一样了
			break
		}
		i += tag[1]
	}
	moved := &Citations{}
	for _, passage := range c.Passages {
		first, _ := slices.BinarySearchFunc(matches, passage.Start, func(m match, at int) int { return m.raw - at })
		after, _ := slices.BinarySearchFunc(matches, passage.End, func(m match, at int) int { return m.raw - at })
		if first < after {
			last := matches[after-1]
			moved.add(matches[first].text, last.text+last.size, c.sourcesOf(passage))
		}
	}
	return moved.orNil()
}

// joined 是后面又接了一段文字以后的出处：next 的位置从 offset 算起。
func (c *Citations) joined(next *Citations, offset int) *Citations {
	joined := &Citations{}
	for _, part := range []struct {
		citations *Citations
		offset    int
	}{{c, 0}, {next, offset}} {
		if part.citations == nil {
			continue
		}
		for _, passage := range part.citations.Passages {
			joined.add(passage.Start+part.offset, passage.End+part.offset, part.citations.sourcesOf(passage))
		}
	}
	return joined.orNil()
}

// CitedSources 是一份回答（messages）引用到的全部资料：同一个网址合成一条，按第一次引用的先后。
func CitedSources(messages []ChatMessage) []Source {
	var sources []Source
	for _, message := range messages {
		if message.Citations == nil {
			continue
		}
		for _, passage := range message.Citations.Passages {
			for _, source := range message.Citations.sourcesOf(passage) {
				sources, _ = addSource(sources, source)
			}
		}
	}
	return sources
}

// TurnSources 是一份回答下面列的资料。Cited 为 true：模型标了哪一段引用了哪几条（PassagesOf）；为 false：只是这一轮查到、读过的网页，不是逐句的。
type TurnSources struct {
	List  []Source
	Cited bool
}

// SourcesOf 是一份回答（messages）下面列的资料：有引用就是引用到的，没有就是查到、读过的网页（ChatMessage.Consulted）。
func SourcesOf(messages []ChatMessage) TurnSources {
	if cited := CitedSources(messages); len(cited) > 0 {
		return TurnSources{List: cited, Cited: true}
	}
	var consulted []Source
	for _, message := range messages {
		for _, source := range message.Consulted {
			consulted, _ = addSource(consulted, source)
		}
	}
	return TurnSources{List: consulted}
}

// TextPassage 是回答里的一段文字和它引用的资料（在 CitedSources 的清单里的下标，从小到大；空 = 没引用）。
type TextPassage struct {
	Text    string
	Sources []int
}

// PassagesOf 把给人看的文字 shown（message.Text 去掉情绪标记以后的）按引用分成几段，接起来就是 shown；sources 是整份回答的清单。
// 没有引用时为空。
func PassagesOf(message ChatMessage, shown string, sources []Source) []TextPassage {
	citations := message.Citations.movedTo(message.Text, shown)
	if citations == nil {
		return nil
	}
	var passages []TextPassage
	at := 0
	for _, passage := range citations.Passages {
		if passage.Start < at || passage.End > len(shown) {
			continue
		}
		if passage.Start > at {
			passages = append(passages, TextPassage{Text: shown[at:passage.Start]})
		}
		var numbers []int
		for _, source := range citations.sourcesOf(passage) {
			if index := slices.IndexFunc(sources, func(listed Source) bool { return listed.key() == source.key() }); index >= 0 {
				numbers = append(numbers, index)
			}
		}
		slices.Sort(numbers)
		passages = append(passages, TextPassage{Text: shown[passage.Start:passage.End], Sources: slices.Compact(numbers)})
		at = passage.End
	}
	if at < len(shown) {
		passages = append(passages, TextPassage{Text: shown[at:]})
	}
	return passages
}

// roundDraft 是模型正在写的一段：原话和里面的引用。被打断、出错时，已经说出去的那部分的出处从这里对。
type roundDraft struct {
	text      strings.Builder
	citations Citations
}

// cite 记下一处引用：刚写的最后几个字节。
func (d *roundDraft) cite(cited CitedText) {
	end := d.text.Len()
	d.citations.add(max(end-cited.Bytes, 0), end, cited.Sources)
}
