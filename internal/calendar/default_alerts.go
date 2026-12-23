package calendar

import (
	"slices"
	"time"
)

// DefaultAlerts 是主人没说要不要提醒时按默认补的（部署的配置）：有钟点的提前多久，不到这么久就开始的改成开始时；
// 全天的在前几天的几点（写钟点、不写提前量：提前量从 alertBase 往前算，那边改了基准这里跟着变）。
type DefaultAlerts struct {
	Lead       time.Duration
	AllDayDays int           // 前几天
	AllDayTime time.Duration // 那天的几点（从 0 点起多久）
}

// defaultAlerts 是这个内容按默认该有的提醒（提前量），时间已经过了的不加。重复的看以后的每一次，不因为第一次快到了、过了就换。
func (s *Service) defaultAlerts(input Input) []time.Duration {
	now, repeats := s.now(), input.Rule != ""
	if input.AllDay {
		lead := s.allDayLead(input.Start)
		if !repeats && !s.alertBase(Event{AllDay: true}, input.Start).Add(-lead).After(now) {
			return nil
		}
		return []time.Duration{lead}
	}
	switch {
	case repeats, input.Start.Sub(now) > s.defaults.Lead:
		return []time.Duration{s.defaults.Lead}
	case input.Start.After(now):
		return []time.Duration{0}
	}
	return nil
}

// allDayLead 是全天日程的默认提醒换成提前量：那一天的基准离「前几天、几点」多久。
func (s *Service) allDayLead(day time.Time) time.Duration {
	year, month, date := day.UTC().Date()
	hour, minute := int(s.defaults.AllDayTime/time.Hour), int(s.defaults.AllDayTime%time.Hour/time.Minute)
	at := time.Date(year, month, date-s.defaults.AllDayDays, hour, minute, 0, 0, s.location)
	return s.alertBase(Event{AllDay: true}, day).Sub(at)
}

// withDefaults 把按默认补的提醒加进去（input.Alerts 是另外要加的），终端、手机都响。
func (s *Service) withDefaults(input Input) Input {
	input.Alerts = append(slices.Clone(input.Alerts), s.defaultAlerts(input)...)
	input.AlertTerminal, input.AlertPhone = true, true
	return input
}

// refreshDefaults 是 original 改成 input 的时间以后，按默认补的那几个提醒重新算（另外加的、在哪里响照旧）。
func (s *Service) refreshDefaults(original Event, input Input) Input {
	old := []time.Duration{0, s.defaults.Lead}
	if original.AllDay {
		old = []time.Duration{s.allDayLead(original.Start)}
	}
	input.Alerts = slices.DeleteFunc(slices.Clone(input.Alerts), func(lead time.Duration) bool { return slices.Contains(old, lead) })
	input.Alerts = append(input.Alerts, s.defaultAlerts(input)...)
	return input
}

// DefaultAlertLeads 是 App 新建日程时给主人填上的默认提醒（提前量），和对话里记的同一套：有钟点的（不到这个提前量就开始的，用开始时）、全天的。
func (s *Service) DefaultAlertLeads() (timed, allDay time.Duration) {
	return s.defaults.Lead, s.allDayLead(dateOnly(s.now().In(s.location)))
}
