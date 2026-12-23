package briefing

import (
	"cmp"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/ledgercare"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/todos"
)

// 把一份简报写成字：都由固定的话拼（internal/brain 的 phrases.json，按语言），不经模型。同样的内容有四种写法：
//   - App 里打开看的（Shown.Sections）：每节最多 shownLines 行，全的；
//   - 主对话里的那一轮（text）：同样的几行；
//   - 到点念出来的（aloud）、附给模型让它带出来的（carried）：短，每节最多 spokenLines 件。
//
// 标题是别人写的（手机日历同步来的、照网页和邮件记的）：App 里、念出来的照原样；主对话里那一轮和附给模型的不写（Line.Safe）：
// 写了的话，每天早上都算看过别人写的内容，之后一整天让它记点什么都要先确认。

const (
	shownLines  = 5 // 一节最多列几行，再多的只说还有几件。定值
	spokenLines = 2 // 念的时候一节最多几件：加起来不超过半分钟（render_test.go 按每种语言量过）。定值
	// 标题最多多宽：汉字、假名、谚文这类一个字算 2，字母、数字算 1（念起来大约也是这个比例）。定值
	shownTitle  = 120
	spokenTitle = 20
)

// SectionKind 是简报里的一节（契约的 BriefingSection.kind）。
type SectionKind string

const (
	SectionSchedule  SectionKind = "schedule"
	SectionTodos     SectionKind = "todos"
	SectionWeather   SectionKind = "weather"
	SectionOvernight SectionKind = "overnight"
	SectionReceipts  SectionKind = "receipts"
	SectionLedger    SectionKind = "ledger"
)

// SectionKinds 是全部，照给主人看的顺序。
var SectionKinds = []SectionKind{SectionSchedule, SectionTodos, SectionWeather, SectionOvernight, SectionReceipts, SectionLedger}

// Section 是一节：有几行，More 是没列出来的几件。
type Section struct {
	Kind  SectionKind
	Label string
	Lines []Line
	More  int
}

// Line 是一行。
type Line struct {
	Text   string
	Safe   string               // 标题是别人写的时，不带标题的写法；空 = 就是 Text
	Target brain.OutreachTarget // 点开去哪；Screen 为空 = 点不了
	notice bool                 // 不是内容，只是说明（天气没查到）：只有它的不算有东西可说，也不念
}

// writer 按一种语言写一份简报；titleWidth、lines 是标题最多多宽、一节最多几行；aloud 是写来念的。
type writer struct {
	facts
	phrases    brain.Phrases
	language   string
	location   *time.Location
	titleWidth int
	lines      int
	spoken     bool
	outside    string // 标题是别人写的时代替标题的；空 = 固定的话里的那句（写给人看的）
}

func (w writer) say(key string, values map[string]string) string {
	return w.phrases.Say(w.language, key, values)
}

// forEdition 是早上、晚上说法不同的一句。
func (w writer) forEdition(key string, values map[string]string) string {
	return w.say(key+"_"+string(w.edition), values)
}

// title 把标题截到放得下。
func (w writer) title(text string) string {
	text = brain.VisibleLine(text)
	width := 0
	for i, r := range text {
		if width++; r >= firstWideRune {
			width++
		}
		if width > w.titleWidth {
			return text[:i] + "…"
		}
	}
	return text
}

// firstWideRune 往后的字（汉字、假名、谚文、全角标点）算宽的。
const firstWideRune = 0x2E80

// line 是带标题的一行：key 那句话里的 {title} 填上标题；outside 时另给一份不带标题的。
func (w writer) line(key, title string, outside bool, values map[string]string, target brain.OutreachTarget) Line {
	fill := func(title string) string {
		all := map[string]string{"title": title}
		for name, value := range values {
			all[name] = value
		}
		return w.say(key, all)
	}
	line := Line{Text: fill(w.title(title)), Target: target}
	if outside {
		line.Safe = fill(cmp.Or(w.outside, w.say(brain.PhraseBriefingOutside, nil)))
	}
	return line
}

// sections 是有东西可说的几节。
func (w writer) sections() []Section {
	var sections []Section
	for _, kind := range SectionKinds {
		lines := map[SectionKind]func() []Line{SectionSchedule: w.schedule, SectionTodos: w.todos, SectionWeather: w.weatherLines,
			SectionOvernight: w.leftOvernight, SectionReceipts: w.receiptLines, SectionLedger: w.ledgerLines}[kind]()
		if len(lines) == 0 {
			continue
		}
		section := Section{Kind: kind, Label: w.forEdition(brain.PhraseBriefingSection+string(kind), nil), Lines: lines}
		if len(lines) > w.lines {
			section.Lines, section.More = lines[:w.lines], len(lines)-w.lines
		}
		sections = append(sections, section)
	}
	return sections
}

func (w writer) schedule() []Line {
	var lines []Line
	ends := w.about.AddDate(0, 0, 1)
	for _, occurrence := range w.events {
		event := occurrence.Event
		key, values := brain.PhraseBriefingAt, map[string]string{"time": occurrence.Start.In(w.location).Format("15:04")}
		switch {
		case event.AllDay, occurrence.Start.Before(w.about) && !occurrence.End.Before(ends):
			key, values = brain.PhraseBriefingAllDay, nil
		case occurrence.Start.Before(w.about): // 前一天开始的，这天才结束
			key, values = brain.PhraseBriefingUntil, map[string]string{"time": occurrence.End.In(w.location).Format("15:04")}
		}
		outside := event.FromOutside || event.Source == calendar.SourceSystem
		lines = append(lines, w.line(key, event.Title, outside, values, eventTarget(occurrence)))
	}
	return lines
}

func (w writer) todos() []Line {
	var lines []Line
	add := func(list []todos.Todo, dated, timed string) {
		for _, todo := range list {
			key, values := dated, map[string]string{"date": w.phrases.TimeText(w.language, todo.Due.Day(w.location), todo.Due.Day(w.location).AddDate(0, 0, 1), true)}
			switch {
			case w.spoken: // 念的时候只说是什么：短
				key, values = brain.PhraseBriefingLeft, nil
			case !todo.Due.DateOnly && timed != "":
				key, values = timed, map[string]string{"time": todo.Due.At.In(w.location).Format("15:04")}
			}
			lines = append(lines, w.line(key, todo.Title, todo.FromOutside, values, brain.OutreachTarget{Screen: outreach.ScreenTodos, ID: strconv.FormatInt(todo.ID, 10)}))
		}
	}
	add(w.due.Today, brain.PhraseBriefingDueToday, brain.PhraseBriefingDueTodayBy)
	if w.edition == outreach.EditionMorning {
		add(w.due.Overdue, brain.PhraseBriefingOverdue, "")
	} else {
		add(w.due.Tomorrow, brain.PhraseBriefingDueTomorrow, brain.PhraseTodoNagByTomorrow)
	}
	return lines
}

func (w writer) weatherLines() []Line {
	if w.weather.unknown {
		return []Line{{Text: w.say(brain.PhraseBriefingWeatherUnknown, nil), notice: true}}
	}
	var lines []Line
	if w.weather.umbrella {
		if w.weather.chance != nil {
			lines = append(lines, Line{Text: w.say(brain.PhraseBriefingUmbrella, map[string]string{"chance": strconv.Itoa(int(math.Round(*w.weather.chance)))})})
		} else {
			lines = append(lines, Line{Text: w.say(brain.PhraseBriefingUmbrellaAmount, map[string]string{"amount": strconv.Itoa(int(math.Round(*w.weather.amount)))})})
		}
	}
	if change := w.weather.change; change != 0 {
		key := brain.PhraseBriefingWarmer
		if change < 0 {
			key = brain.PhraseBriefingColder
		}
		text := w.forEdition(key, map[string]string{"degrees": strconv.Itoa(int(math.Abs(change)))})
		if !w.spoken {
			text = w.say(brain.PhraseBriefingDegrees, map[string]string{"change": text, "range": w.temperatures()})
		}
		lines = append(lines, Line{Text: text})
	}
	return lines
}

// temperatures 是那天的最高、最低温，来源给了哪个写哪个。
func (w writer) temperatures() string {
	degrees := func(value *float64) string { return strconv.Itoa(int(math.Round(*value))) }
	switch high, low := w.weather.high, w.weather.low; {
	case high != nil && low != nil:
		return w.say(brain.PhraseBriefingHighLow, map[string]string{"high": degrees(high), "low": degrees(low)})
	case high != nil:
		return w.say(brain.PhraseBriefingHigh, map[string]string{"high": degrees(high)})
	default:
		return w.say(brain.PhraseBriefingLow, map[string]string{"low": degrees(low)})
	}
}

func (w writer) leftOvernight() []Line {
	var lines []Line
	for _, message := range w.overnight {
		key := brain.PhraseBriefingLeft
		if message.Answer.Unconfirmed() {
			key = brain.PhraseBriefingUnconfirmed
		}
		lines = append(lines, w.line(key, brain.WithoutEmotionTags(message.Text), message.FromOutside, nil, message.Target))
	}
	return lines
}

func (w writer) receiptLines() []Line {
	if w.receipts == 0 {
		return nil
	}
	return []Line{{Text: w.say(brain.PhraseBriefingReceipts, map[string]string{"count": strconv.Itoa(w.receipts)}), Target: brain.OutreachTarget{Screen: outreach.ScreenReceipts}}}
}

// ledgerLines 是上月小结出来的那天带的一句；数字在小结里，这里不念。
func (w writer) ledgerLines() []Line {
	if w.statement.IsZero() {
		return nil
	}
	return []Line{{Text: ledgercare.Words{Phrases: w.phrases}.StatementReady(w.language, w.statement),
		Target: brain.OutreachTarget{Screen: outreach.ScreenExpenseSummary, ID: w.statement.Format("2006-01")}}}
}

// worthSaying 判断有没有东西可说：只有「天气没查到」的不算。
func worthSaying(sections []Section) bool {
	for _, section := range sections {
		for _, line := range section.Lines {
			if !line.notice {
				return true
			}
		}
	}
	return false
}

// joined 把一节连成一行；safe 时别人写的标题不写。
func (w writer) joined(section Section, safe bool) string {
	texts := make([]string, 0, len(section.Lines)+1)
	for _, line := range section.Lines {
		if safe {
			texts = append(texts, cmp.Or(line.Safe, line.Text))
		} else {
			texts = append(texts, line.Text)
		}
	}
	if section.More > 0 {
		texts = append(texts, w.more(section))
	}
	return strings.Join(texts, w.say(brain.PhraseBriefingSeparator, nil))
}

func (w writer) more(section Section) string {
	return w.say(brain.PhraseBriefingMore, map[string]string{"count": strconv.Itoa(section.More)})
}

// text 是主对话里的那一轮：名字、哪天，每节一行。
func (w writer) text() string {
	day := w.phrases.TimeText(w.language, w.day, w.day, true)
	lines := []string{w.say(brain.PhraseBriefingHeading, map[string]string{"title": w.say(brain.PhraseBriefingTitle+string(w.edition), nil), "date": day})}
	for _, section := range w.sections() {
		lines = append(lines, w.say(brain.PhraseBriefingRow, map[string]string{"label": section.Label, "items": w.joined(section, true)}))
	}
	return strings.Join(lines, "\n")
}

// aloud 是到点念出来的：短的写法，昨晚留下的只说几件（一件件说太长，也多半在别处说过）。
func (w writer) aloud() string {
	w.titleWidth, w.lines, w.spoken = spokenTitle, spokenLines, true
	said := []string{w.say(brain.PhraseBriefingAloud, map[string]string{"title": w.say(brain.PhraseBriefingTitle+string(w.edition), nil)})}
	for _, section := range w.sections() {
		if section.Lines[0].notice {
			continue
		}
		items := w.joined(section, false)
		if section.Kind == SectionOvernight {
			items = w.say(brain.PhraseBriefingLeftCount, map[string]string{"count": strconv.Itoa(len(section.Lines) + section.More)})
		}
		said = append(said, w.say(brain.PhraseBriefingAloudRow, map[string]string{"label": section.Label, "items": items}))
	}
	return strings.TrimSpace(strings.Join(said, ""))
}
