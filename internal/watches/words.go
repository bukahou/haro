package watches

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/mailbox"
)

// Words 把盯的是什么、看到了什么写成字：告诉他的话、App 里看的、交给模型的都从这里写。字在 internal/brain 的 phrases.json，按语言。
type Words struct{ Phrases brain.Phrases }

func (w Words) say(language, key string, values map[string]string) string {
	return w.Phrases.Say(language, key, values)
}

// Value 是看到的值写成的字：网页的照原样；天气是那几天的预报。raw 为空时是空的。
func (w Words) Value(language string, watch Watch, raw string) string {
	switch {
	case raw == "":
		return ""
	case watch.Kind == KindMail:
		return w.letter(language, raw)
	case watch.Kind != KindWeather:
		return raw
	}
	var seen weatherReading
	if json.Unmarshal([]byte(raw), &seen) != nil {
		return ""
	}
	if len(seen.Days) == 0 {
		return w.say(language, brain.PhraseWatchNoneMet, nil)
	}
	var days []string
	for _, day := range seen.Days {
		var facts []string
		shown := map[Metric]bool{}
		for _, condition := range watch.Target.Weather.Conditions {
			if value := day.of(condition.Metric); value != nil && !shown[condition.Metric] {
				shown[condition.Metric] = true
				facts = append(facts, w.say(language, brain.PhraseWatchFact, map[string]string{"metric": w.metric(language, condition.Metric), "value": w.number(language, condition.Metric, *value)}))
			}
		}
		days = append(days, w.say(language, brain.PhraseWatchDay, map[string]string{"day": w.day(language, day.Date), "facts": w.listed(language, facts)}))
	}
	return strings.Join(days, w.say(language, brain.PhraseItemSeparator, nil))
}

// letter 是一封信：发件人和标题；邮箱没给看内容的说有几封。
func (w Words) letter(language, raw string) string {
	var seen mailReading
	if json.Unmarshal([]byte(raw), &seen) != nil {
		return ""
	}
	if seen.Withheld > 0 {
		return w.say(language, brain.PhraseWatchWithheld, map[string]string{"count": strconv.Itoa(seen.Withheld)})
	}
	if seen.Subject == "" {
		seen.Subject = w.say(language, brain.PhraseWatchNoSubject, nil)
	}
	return w.say(language, brain.PhraseWatchLetter, map[string]string{"sender": seen.Sender, "subject": seen.Subject})
}

func (w Words) metric(language string, metric Metric) string {
	return w.say(language, brain.PhraseWatchMetric+string(metric), nil)
}

func (w Words) number(language string, metric Metric, number float64) string {
	return w.say(language, brain.PhraseWatchNumber+string(metric), map[string]string{"number": strconv.FormatFloat(number, 'f', -1, 64)})
}

func (w Words) listed(language string, items []string) string {
	return strings.Join(items, w.say(language, brain.PhraseListComma, nil))
}

// day 是一天（YYYY-MM-DD）写成的字。
func (w Words) day(language, date string) string { return w.span(language, date, date) }

func (w Words) span(language, from, to string) string {
	start, errStart := time.Parse(time.DateOnly, from)
	end, errEnd := time.Parse(time.DateOnly, to)
	if errStart != nil || errEnd != nil {
		return from
	}
	return w.Phrases.TimeText(language, start, end.AddDate(0, 0, 1), true)
}

// ChangeLabel 是看的那一次有什么变化；没变的为空。
func (w Words) ChangeLabel(language string, watch Watch, check Check) string {
	switch check.Change {
	case ChangeValue:
		return w.say(language, brain.PhraseWatchLabel+string(ChangeValue), map[string]string{"from": check.Previous, "to": check.Value})
	case ChangeEntries, ChangeMet, ChangeUnmet:
		return w.say(language, brain.PhraseWatchLabel+string(check.Change), map[string]string{"to": w.Value(language, watch, check.Value)})
	}
	return ""
}

// Change 是告诉他的那句：从上次告诉他的说到最新的。没有要说的（又变回去了）为空。只能跟本人说的（邮箱）只说来了几封。
func (w Words) Change(language string, watch Watch, unsaid Unsaid) string {
	told := w.change(language, watch, unsaid)
	if told != "" && watch.Progress.Stopped == StoppedDone {
		return w.say(language, brain.PhraseWatchToldDone, map[string]string{"told": told})
	}
	return told
}

func (w Words) change(language string, watch Watch, unsaid Unsaid) string {
	news := watch.news()
	switch {
	case news == ChangeNone:
		return ""
	case watch.Kind.OwnerOnly():
		return w.say(language, brain.PhraseWatchToldMail, map[string]string{"what": watch.What, "count": strconv.Itoa(max(unsaid.Count, 1))})
	case watch.Kind == KindTopic && unsaid.Count > 1:
		return w.say(language, brain.PhraseWatchToldNews, map[string]string{"what": watch.What, "to": watch.Progress.Value, "count": strconv.Itoa(unsaid.Count)})
	case news == ChangeValue && !watch.Progress.Changed.Wanted: // 他要的那次过去了，现在又不是了
		return w.say(language, brain.PhraseWatchToldPassed, map[string]string{"what": watch.What, "wanted": unsaid.Latest, "to": watch.Progress.Value})
	}
	return w.say(language, brain.PhraseWatchTold+string(news), map[string]string{"what": watch.What, "from": watch.Progress.Baseline,
		"to": w.Value(language, watch, watch.Progress.Value)})
}

// StoppedNotice 是告诉他停下来了的那句。
func (w Words) StoppedNotice(language string, watch Watch) string {
	return w.say(language, brain.PhraseWatchStopped+string(watch.Progress.Stopped), map[string]string{"what": watch.What, "count": strconv.Itoa(MaxFailures),
		"why": w.Reason(language, watch.Progress.Problem)})
}

// Reason 是为什么没看成；没有原因的为空。
func (w Words) Reason(language string, problem Problem) string {
	if problem == "" {
		return ""
	}
	return w.say(language, brain.PhraseWatchProblem+string(problem), nil)
}

// Target 是盯的是哪里、要怎样：网页是网址（网站名由调用的一方给），天气是哪里、哪几天、什么条件，话题是搜什么，邮箱是看哪些信。
func (w Words) Target(language string, watch Watch) string {
	switch {
	case watch.Target.Topic != nil:
		return w.say(language, brain.PhraseWatchTopic, map[string]string{"search": watch.Target.Topic.Search})
	case watch.Target.Mail != nil:
		return w.letters(language, *watch.Target.Mail)
	case watch.Target.Weather == nil:
		return watch.Target.URL
	}
	target := watch.Target.Weather
	place := w.say(language, brain.PhraseWatchHome, nil)
	if target.Place != nil {
		place = target.Place.Name
	}
	var conditions []string
	for _, condition := range target.Conditions {
		conditions = append(conditions, w.say(language, brain.PhraseWatchCompare+string(condition.Compare),
			map[string]string{"metric": w.metric(language, condition.Metric), "value": w.number(language, condition.Metric, condition.Number)}))
	}
	match := brain.PhraseWatchAny
	if target.All {
		match = brain.PhraseWatchAll
	}
	return w.say(language, brain.PhraseWatchWeather, map[string]string{"place": place, "days": w.span(language, target.From, target.To),
		"match": w.say(language, match, nil), "conditions": w.listed(language, conditions)})
}

// letters 是看哪些信（「谷歌邮箱里发件人是「…」或「…」、标题里有「…」的信」）。
func (w Words) letters(language string, conditions mailbox.Conditions) string {
	var parts []string
	for _, field := range []struct {
		phrase string
		values []string
	}{{brain.PhraseWatchMailFrom, conditions.From}, {brain.PhraseWatchMailSubject, conditions.Subject}, {brain.PhraseWatchMailWords, conditions.Words}} {
		if len(field.values) == 0 {
			continue
		}
		quoted := make([]string, len(field.values))
		for i, value := range field.values {
			quoted[i] = w.say(language, brain.PhraseWatchQuoted, map[string]string{"text": value})
		}
		parts = append(parts, w.say(language, field.phrase, map[string]string{"values": strings.Join(quoted, w.say(language, brain.PhraseWatchOr, nil))}))
	}
	return w.say(language, brain.PhraseWatchMail, map[string]string{"conditions": w.listed(language, parts)})
}
