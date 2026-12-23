package briefing

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/todos"
)

var tokyo = time.FixedZone("JST", 9*3600)

func loadPhrases(t *testing.T) brain.Phrases {
	t.Helper()
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	return phrases
}

// 念出来的不超过半分钟：每节都有、件数和标题都多得放不下时，按每种语言平常的语速估。语速是往慢里取的：中文、日文一秒 5 个字，英语一秒 15 个字母。
func TestSpokenBriefingFitsHalfAMinute(t *testing.T) {
	phrases, day := loadPhrases(t), time.Date(2026, 12, 23, 0, 0, 0, 0, tokyo)
	long := map[string]string{"zh": strings.Repeat("和客户开项目进度会", 5), "ja": strings.Repeat("進捗確認ミーティング", 5), "en": strings.Repeat("Project review ", 8)}
	perSecond := map[string]int{"zh": 5, "ja": 5, "en": 15}
	degree := func(value float64) *float64 { return &value }
	for language, title := range long {
		for _, edition := range outreach.Editions() {
			found := facts{edition: edition, day: day, about: day, receipts: 12, weather: weatherFacts{umbrella: true, chance: degree(90), change: -12, high: degree(-3), low: degree(-10)}}
			for i := range 9 {
				start := day.Add(time.Duration(10+i) * time.Hour)
				found.events = append(found.events, calendar.Occurrence{Event: calendar.Event{Title: title}, Start: start, End: start.Add(time.Hour)})
				due := todos.Todo{ID: int64(i), Title: title, Due: todos.At(start)}
				found.due.Today, found.due.Overdue, found.due.Tomorrow = append(found.due.Today, due), append(found.due.Overdue, due), append(found.due.Tomorrow, due)
				if edition == outreach.EditionMorning {
					found.overnight = append(found.overnight, conversationstore.OutreachMessage{Text: title})
				}
			}
			said := writer{facts: found, phrases: phrases, language: language, location: tokyo}.aloud()
			if seconds := float64(utf8.RuneCountInString(said)) / float64(perSecond[language]); seconds > 30 {
				t.Errorf("%s %s：约 %.0f 秒：%s", language, edition, seconds, said)
			} else {
				t.Logf("%s %s：约 %.0f 秒：%s", language, edition, seconds, said)
			}
		}
	}
}

// 冷热、带伞的门槛：到了才说；最高温两天都有就看最高温，没有才看最低温；换了地方的不比；来源没给概率的看雨量。
func TestWeatherWorthSaying(t *testing.T) {
	value := func(degrees float64) *float64 { return &degrees }
	at := func(place string, high, low, chance, amount *float64) dayWeather {
		return dayWeather{place: place, high: high, low: low, rainChance: chance, rainMM: amount}
	}
	for name, c := range map[string]struct {
		on, before dayWeather
		hasBefore  bool
		umbrella   bool
		change     float64
	}{
		"平常的一天":       {at("a", value(12), value(3), value(20), value(0)), at("a", value(14), value(5), nil, nil), true, false, 0},
		"降水概率刚到":      {at("a", value(12), value(3), value(50), nil), dayWeather{}, false, true, 0},
		"差一点":         {at("a", value(12), value(3), value(49), value(8)), dayWeather{}, false, false, 0},
		"没给概率看雨量":     {at("a", nil, nil, nil, value(1)), dayWeather{}, false, true, 0},
		"什么都没给":       {at("a", nil, nil, nil, nil), at("a", nil, nil, nil, nil), true, false, 0},
		"冷了五度":        {at("a", value(9), value(3), nil, nil), at("a", value(14), value(3), nil, nil), true, false, -5},
		"热了":          {at("a", value(20.4), value(3), nil, nil), at("a", value(13.6), value(3), nil, nil), true, false, 7},
		"只差四度多":       {at("a", value(9.6), value(0), nil, nil), at("a", value(14), value(9), nil, nil), true, false, 0},
		"没有最高温看最低温":   {at("a", nil, value(-2), nil, nil), at("a", value(14), value(5), nil, nil), true, false, -7},
		"搬了家不比":       {at("b", value(0), value(0), nil, nil), at("a", value(14), value(9), nil, nil), true, false, 0},
		"第一天没有前一天的不比": {at("a", value(0), value(0), nil, nil), dayWeather{}, false, false, 0},
	} {
		facts := judge(c.on, c.before, c.hasBefore)
		if facts.umbrella != c.umbrella || facts.change != c.change {
			t.Errorf("%s：%+v", name, facts)
		}
	}
}

// 每一节、每一份、每种语言都有名字；没有要说的有一句。
func TestEverySectionHasWords(t *testing.T) {
	phrases := loadPhrases(t)
	for language := range phrases.Languages {
		for _, edition := range outreach.Editions() {
			for _, key := range []string{brain.PhraseBriefingTitle, brain.PhraseBriefingEmpty} {
				if phrases.Say(language, key+string(edition), nil) == "" {
					t.Errorf("%s 缺 %s%s", language, key, edition)
				}
			}
			for _, kind := range SectionKinds {
				if key := fmt.Sprintf("%s%s_%s", brain.PhraseBriefingSection, kind, edition); phrases.Say(language, key, nil) == "" {
					t.Errorf("%s 缺 %s", language, key)
				}
			}
		}
	}
}
