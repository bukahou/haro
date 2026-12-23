package todos

import (
	"testing"
	"time"

	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/reminders"
)

// saidAt 是 when 这一次家里说的话（没有要催的为空）；手机上那一次要一字不差。
func saidAt(t *testing.T, s *Service, hand *clock, when time.Time) string {
	t.Helper()
	hand.set(when.Add(-time.Second))
	nags, err := s.UpcomingNags(t.Context(), owner, when, "zh")
	if err != nil {
		t.Fatal(err)
	}
	phone := ""
	for _, nag := range nags {
		if nag.At.Equal(when) {
			phone = nag.Text
		}
	}
	hand.set(when)
	home := ""
	if len(due(t, s)) > 0 {
		line, err := s.NagLine(t.Context(), reminders.Nag{Person: owner, At: when.UTC()})
		if err != nil {
			t.Fatal(err)
		}
		home = line.Text
	}
	if phone != home {
		t.Errorf("%v 家里说的是 %q，手机上是 %q", when, home, phone)
	}
	return home
}

// 有钟点、不晚于那天第一次催的：等到那时已经来不及，前一天最后一次先说；那天还没办的照样催。
func TestEarlyDeadlineIsSaidTheEveningBefore(t *testing.T) {
	type said map[time.Time]string
	on := func(d, hour int) time.Time { return at(tokyo, 2026, 12, d, hour, 0) }
	type item struct {
		title string
		due   Deadline
		rule  string
	}
	quietNight := func(o *Options) {
		o.Quiet = quiethours.Hours{Start: 23 * time.Hour, End: 10 * time.Hour, Location: tokyo}
	}
	morningOnly := func(o *Options) { o.NagTimes = []time.Duration{9 * time.Hour} }
	for _, c := range []struct {
		name   string
		items  []item
		adjust []func(*Options)
		want   said
	}{
		{"明早八点前", []item{{"交表", At(on(23, 8)), ""}}, nil, said{on(22, 9): "", on(22, 20): "别忘了：交表（明天 08:00 前）。",
			on(23, 9): "交表（08:00 前），今天到期，还没办。", on(23, 20): "交表（08:00 前），今天到期，还没办。", on(24, 9): ""}},
		{"0 点整：今晚 12 点", []item{{"还车", At(on(24, 0)), ""}}, nil, said{on(23, 9): "", on(23, 20): "别忘了：还车（今晚 12 点前）。"}},
		{"0 点过一分", []item{{"还车", At(at(tokyo, 2026, 12, 24, 0, 1)), ""}}, nil, said{on(23, 20): "别忘了：还车（明天 00:01 前）。"}},
		{"正好是第一次催的时候：那时才说也晚了", []item{{"交表", At(on(23, 9)), ""}}, nil, said{on(22, 20): "别忘了：交表（明天 09:00 前）。", on(23, 9): "今天要办一件事：交表（09:00 前）。"}},
		{"第一次催以后一分钟的不提前", []item{{"交表", At(at(tokyo, 2026, 12, 23, 9, 1)), ""}}, nil, said{on(22, 20): "", on(23, 9): "今天要办一件事：交表（09:01 前）。"}},
		{"只有日期的不提前", []item{{"交电费", OnDate(day(2026, 12, 23)), ""}}, nil, said{on(22, 20): "", on(23, 9): "今天要办一件事：交电费。"}},
		{"和今天没办的一起说", []item{{"买菜", OnDate(day(2026, 12, 22)), ""}, {"交表", At(on(23, 8)), ""}, {"还车", At(on(23, 0)), ""}}, nil,
			said{on(22, 9): "今天要办一件事：买菜。", on(22, 20): "买菜，今天到期，还没办。别忘了：还车（今晚 12 点前）、交表（明天 08:00 前）。",
				on(23, 9): "今天到期的还有 2 件没办：还车（00:00 前）、交表（08:00 前）。"}},
		{"第一次催的时候有过了点的、也有没过的", []item{{"买菜", OnDate(day(2026, 12, 23)), ""}, {"交表", At(on(23, 8)), ""}}, nil,
			said{on(23, 9): "今天要办的有 2 件：交表（08:00 前）、买菜。"}},
		{"多得念不完", []item{{"甲", At(on(23, 5)), ""}, {"乙", At(on(23, 6)), ""}, {"丙", At(on(23, 7)), ""}, {"丁", At(on(23, 8)), ""}}, nil,
			said{on(22, 20): "别忘了：甲（明天 05:00 前）、乙（明天 06:00 前）、丙（明天 07:00 前），还有 1 件。"}},
		{"第一次催被安静时段推到十点：九点半的也算早于", []item{{"交表", At(at(tokyo, 2026, 12, 23, 9, 30)), ""}}, []func(*Options){quietNight},
			said{on(22, 20): "别忘了：交表（明天 09:30 前）。", on(23, 10): "交表（09:30 前），今天到期，还没办。"}},
		{"一天只催一次的：前一天那次说", []item{{"交表", At(on(23, 8)), ""}}, []func(*Options){morningOnly}, said{on(22, 9): "别忘了：交表（明天 08:00 前）。"}},
		{"重复的，头一次", []item{{"倒垃圾", At(on(21, 8)), "FREQ=WEEKLY;BYDAY=MO"}}, nil, said{on(20, 20): "别忘了：倒垃圾（明天 08:00 前）。"}},
		{"重复的，忘了打勾：又轮到的前一天晚上照样先说", []item{{"倒垃圾", At(on(21, 8)), "FREQ=WEEKLY;BYDAY=MO"}}, nil,
			said{on(26, 20): "", on(27, 9): "", on(27, 20): "别忘了：倒垃圾（明天 08:00 前）。", on(28, 9): "倒垃圾（08:00 前），今天到期，还没办。", on(29, 9): ""}},
		{"每天的，今天还没办：先说今天的，不连明天的一起说", []item{{"吃药", At(on(21, 8)), "FREQ=DAILY"}}, nil, said{on(23, 20): "吃药（08:00 前），今天到期，还没办。"}},
		{"一天两次的，明天头一次早于第一次催", []item{{"吃药", At(on(23, 6)), "FREQ=DAILY;BYHOUR=6,21;BYMINUTE=0;BYSECOND=0"}}, nil,
			said{on(22, 20): "别忘了：吃药（明天 06:00 前）。", on(23, 9): "吃药（06:00 前），今天到期，还没办。"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, hand := newTodos(t, at(tokyo, 2026, 12, 19, 12, 0), c.adjust...)
			for _, item := range c.items {
				add(t, s, item.title, item.due, item.rule)
			}
			for when, want := range c.want {
				if got := saidAt(t, s, hand, when); got != want {
					t.Errorf("%s 说的是 %q，应是 %q", when.Format("2日 15:04"), got, want)
				}
			}
		})
	}
}

// 每天早上八点的：早上办完打了勾，当天晚上先说明天那次；晚上那次以后才记下的，赶不上。
func TestEarlyDeadlineAfterTicking(t *testing.T) {
	s, hand := newTodos(t, at(tokyo, 2026, 12, 20, 12, 0))
	id := add(t, s, "吃药", At(at(tokyo, 2026, 12, 21, 8, 0)), "FREQ=DAILY").ID
	hand.set(at(tokyo, 2026, 12, 21, 8, 10))
	if _, err := s.Complete(t.Context(), owner, id); err != nil {
		t.Fatal(err)
	}
	if got := saidAt(t, s, hand, at(tokyo, 2026, 12, 21, 9, 0)); got != "" {
		t.Errorf("办完了，早上还说 %q", got)
	}
	if got := saidAt(t, s, hand, at(tokyo, 2026, 12, 21, 20, 0)); got != "别忘了：吃药（明天 08:00 前）。" {
		t.Errorf("晚上说 %q", got)
	}
	hand.set(at(tokyo, 2026, 12, 21, 20, 10))
	if _, err := s.Delete(t.Context(), owner, id+1); err != nil {
		t.Fatal(err)
	}
	add(t, s, "交表", At(at(tokyo, 2026, 12, 22, 7, 0)), "")
	if people := due(t, s); len(people) != 0 {
		t.Errorf("晚上那次以后才记下的不马上说：%v", people)
	}
}

// 三种语言都有「明天几点前」「今晚 12 点前」。
func TestEarlyDeadlineLanguages(t *testing.T) {
	for language, want := range map[string]string{
		"zh": "买菜，今天到期，还没办。别忘了：还车（今晚 12 点前）、交表（明天 08:00 前）。",
		"ja": "今日までの买菜が、まだ終わっていません。お忘れなく。还车（今夜0時まで）、交表（明日08:00まで）。",
		"en": "买菜 is due today and still not done. Don't forget: 还车 (by midnight tonight), 交表 (by 08:00 tomorrow).",
	} {
		s, _ := newTodos(t, at(tokyo, 2026, 12, 22, 12, 0))
		add(t, s, "买菜", OnDate(day(2026, 12, 22)), "")
		add(t, s, "还车", At(at(tokyo, 2026, 12, 23, 0, 0)), "")
		add(t, s, "交表", At(at(tokyo, 2026, 12, 23, 8, 0)), "")
		nags, err := s.UpcomingNags(t.Context(), owner, at(tokyo, 2026, 12, 22, 23, 0), language)
		if err != nil || len(nags) != 1 || nags[0].Text != want {
			t.Errorf("%s：%+v（%v），应是 %q", language, nags, err, want)
		}
	}
}
