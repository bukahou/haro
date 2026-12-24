package servicealerts

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
)

// 怎么说（定值）：念的标题最多多宽（一个汉字算 2、一个英文字母算 1：40 个汉字左右，再长就听不进去了）、念几件；写在主对话里的，几件并成一条时每件最多几个字、列几件。
const (
	spokenWidth  = 80
	spokenTitles = 3
	listedRunes  = 60
	listedTitles = 10
	// unspokenToken：连着这么多个英文字母、数字、符号的（容器的名字、哈希）不念
	unspokenToken = 24
)

// Words 按主人的语言把几件事拼成话（固定的句子在 phrases.json 里）。
type Words struct{ Phrases brain.Phrases }

// 句子的键接在 brain.PhraseService 后面：一件、几件（_many）。
const (
	sayProblem   = "problem"   // 严重的，出事了
	sayMinor     = "minor"     // 不严重的
	sayWorse     = "worse"     // 从不严重变严重
	sayAgain     = "again"     // 恢复以后又出事了
	sayRecovered = "recovered" // 恢复了
	sayPassed    = "passed"    // 出过事，告诉他的时候已经恢复了
)

// sayings 是全部，说的先后也照它。
var sayings = []string{sayWorse, sayProblem, sayAgain, sayMinor, sayRecovered, sayPassed}

// saying 是一件现在该怎么说；空 = 不用说了（说恢复的时候又坏了、说的是以前那一次）。
func (i item) saying() string {
	open := i.alert.State == StateOpen
	switch {
	case i.telling == tellRecovered && !open:
		return sayRecovered
	case i.telling == tellRecovered:
		return ""
	case i.alert.Occurrence != i.occurrence: // 告诉他之前好过、又坏了：那一次另说
		return ""
	case !open:
		return sayPassed
	case i.telling == tellWorse:
		return sayWorse
	case i.alert.Occurrence > 1:
		return sayAgain
	case i.alert.Severity.severe():
		return sayProblem
	}
	return sayMinor
}

// tell 把几件拼成一条：text 写在主对话里，aloud 是念的（标题短）；没有要说的是空的。
func (w Words) tell(items []item, language string) (text, aloud string) {
	var written, spoken []string
	for _, saying := range sayings {
		for _, source := range sourcesOf(items) {
			var titles []string
			for _, item := range items {
				if item.alert.Source == source && item.saying() == saying {
					titles = append(titles, item.alert.Title)
				}
			}
			if len(titles) == 0 {
				continue
			}
			short := titles
			if len(titles) > 1 {
				short = make([]string, len(titles))
				for i, title := range titles {
					short[i] = cutRunes(title, listedRunes)
				}
			}
			written = append(written, w.sentence(language, saying, source, short, listedTitles))
			said := make([]string, len(titles))
			for i, title := range titles {
				if said[i] = speakable(title); said[i] == "" {
					said[i] = w.say(language, "unreadable", nil)
				}
			}
			spoken = append(spoken, w.sentence(language, saying, source, said, spokenTitles))
		}
	}
	return strings.Join(written, "\n"), strings.Join(spoken, " ")
}

func (w Words) say(language, key string, values map[string]string) string {
	return w.Phrases.Say(language, brain.PhraseService+key, values)
}

// sentence 是一个来源的同一种事说成一句；多于 atMost 件的只说前几件、还有几件。
func (w Words) sentence(language, saying, source string, titles []string, atMost int) string {
	values := map[string]string{"source": source, "title": trimStop(titles[0]), "count": strconv.Itoa(len(titles))}
	if len(titles) == 1 {
		return w.say(language, saying, values)
	}
	left := len(titles) - atMost
	if left > 0 {
		titles = titles[:atMost]
	}
	for i := range titles {
		titles[i] = trimStop(titles[i])
	}
	values["titles"] = strings.Join(titles, w.say(language, "separator", nil))
	if left > 0 {
		values["titles"] = w.say(language, "more", map[string]string{"titles": values["titles"], "count": strconv.Itoa(left)})
	}
	return w.say(language, saying+"_many", values)
}

// State 是一件现在怎样，一句（App 里看）：还没恢复、几点恢复了。
func (w Words) State(language string, a Alert) string {
	if a.State == StateRecovered {
		return w.say(language, "state_recovered", map[string]string{"time": w.Phrases.TimeText(language, a.RecoveredAt, a.RecoveredAt, false)})
	}
	return w.say(language, "state_open", nil)
}

// sourcesOf 是几件里的来源，照出现的先后。
func sourcesOf(items []item) []string {
	var sources []string
	seen := map[string]bool{}
	for _, item := range items {
		if !seen[item.alert.Source] {
			seen[item.alert.Source] = true
			sources = append(sources, item.alert.Source)
		}
	}
	return sources
}

// trimStop 去掉末尾的句号之类：句子自己带。整个都是标点的照原样。
func trimStop(title string) string {
	if trimmed := strings.TrimRightFunc(title, func(r rune) bool { return strings.ContainsRune("。.．!！;；,，、", r) || unicode.IsSpace(r) }); trimmed != "" {
		return trimmed
	}
	return title
}

func cutRunes(text string, most int) string {
	if utf8.RuneCountInString(text) <= most {
		return text
	}
	return string([]rune(text)[:most]) + "…"
}

// readPunctuation 是念的时候留着的标点，别的符号换成空格（合成会把它们一个个念出来）。
const readPunctuation = "。，、；：？！…·「」『』（）《》—～,.;:?!'%&()+-°℃"

// speakable 是标题念出来的样子：网址、连成一长串的（容器的名字、哈希）去掉，符号换成空格，太长的截短；没有念得出来的字是空的。
func speakable(title string) string {
	var tokens []string
	for _, token := range strings.Fields(title) {
		if strings.Contains(token, "://") || longCode(token) {
			continue
		}
		cleaned := strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || strings.ContainsRune(readPunctuation, r) {
				return r
			}
			return ' '
		}, token)
		tokens = append(tokens, strings.Fields(cleaned)...)
	}
	text := strings.Join(tokens, " ")
	if !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
		return ""
	}
	return cutWidth(text, spokenWidth)
}

// longCode 判断这一串是不是又长又没有空格的英文、数字、符号。
func longCode(token string) bool {
	return len(token) > unspokenToken && !strings.ContainsFunc(token, func(r rune) bool { return r > unicode.MaxASCII })
}

// cutWidth 截到这么宽（ASCII 算 1，别的算 2）；断在英文词中间的退到上一个空格。
func cutWidth(text string, most int) string {
	width, end := 0, len(text)
	for at, r := range text {
		if width++; r > unicode.MaxASCII {
			width++
		}
		if width > most {
			end = at
			break
		}
	}
	if end == len(text) {
		return text
	}
	cut, next := text[:end], text[end]
	if next < utf8.RuneSelf && next != ' ' {
		if space := strings.LastIndexByte(cut, ' '); space > 0 && isASCII(cut[space:]) {
			cut = cut[:space]
		}
	}
	return strings.TrimSpace(cut) + "…"
}

func isASCII(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r > unicode.MaxASCII })
}
