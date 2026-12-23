package calendar

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/recurrence"
)

// 改日程有两种交法：Update 整条替换（App 的表单），Edit 只改给了的几项（对话）。读原来的、拼起来、核对、写都在同一把锁里
// （changing）：两边同时改同一条时不会拿旧的内容盖掉对方。重复的日程「管到哪」、整个系列挪多少只在这里算。

// ErrScopeNeeded：要改的是重复的日程，没说只改这一次还是以后都改。
var ErrScopeNeeded = errors.New("这是重复的日程，没说改哪几次")

// Patch 是只改其中几项：nil = 不动，空串 = 清空。
type Patch struct {
	Title, Location, Notes *string
	When                   *When
	Rule                   *string          // 空串 = 不再重复
	Alerts                 *[]time.Duration // 主人说的提醒；空 = 一次都不要
	Important              *bool            // 要不要紧
	FromOutside            bool             // 这次给的字可能来自别人写的内容（见 Event.FromOutside）
}

// When 是改成什么时候（重复的是要改的那一次）。Start 为零值 = 开始不动；End 为零值 = 时长不变（全天和有钟点互换时：一天、没有时长）。
type When struct {
	Start, End time.Time
	AllDay     bool
}

// Update 改一条 haro 自己的日程，整条换成 input。「只改这一次」「这一次和以后」要动原来的系列、另建一条：两条在一个事务里存，返回另建的那条。
func (s *Service) Update(ctx context.Context, person, id string, input Input, scope Scope) (Event, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	original, err := s.editable(ctx, person, id)
	if err != nil {
		return Event{}, err
	}
	plan, err := s.plan(ctx, original, input, scope)
	if err != nil {
		return Event{}, err
	}
	saved, err := s.commit(ctx, person, original, plan)
	return saved.Event, err
}

// Edit 改一条 haro 自己的日程的其中几项，另外交回和哪些撞了、接下来什么时候响。重复的要说清管到哪（没说时 ErrScopeNeeded）；
// 改时间、改整个系列时 scope.At 是 patch.When 说的那一次。提醒是按默认补的，时间改了就按新的时间重新算。
func (s *Service) Edit(ctx context.Context, person, id string, patch Patch, scope Scope) (Saved, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	original, err := s.editable(ctx, person, id)
	if err != nil {
		return Saved{}, err
	}
	return s.edit(ctx, person, original, patch, scope)
}

// editable 取这个人的、能在 haro 里改的一条日程。
func (s *Service) editable(ctx context.Context, person, id string) (Event, error) {
	event, err := s.Get(ctx, person, id)
	if err == nil && !event.Editable() {
		return Event{}, ErrReadOnly
	}
	return event, err
}

// Preview 是照 Edit 改会变成什么样（什么都不动，核对也一样）：要主人先点头的，拿它写清改哪一条、每一项改成什么。
// before 是要改的那条（只动某一次、某一次和以后的是那一次），applied 是核对过的范围。
func (s *Service) Preview(ctx context.Context, person, id string, patch Patch, scope Scope) (before, after Event, applied Scope, err error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	original, err := s.editable(ctx, person, id)
	if err != nil {
		return Event{}, Event{}, scope, err
	}
	return s.preview(ctx, original, patch, scope)
}

func (s *Service) preview(ctx context.Context, original Event, patch Patch, scope Scope) (before, after Event, applied Scope, err error) {
	plan, err := s.planEdit(ctx, original, patch, scope)
	if err != nil {
		return Event{}, Event{}, scope, err
	}
	return occurrenceOf(original, plan.scope), plan.events[0], plan.scope, nil
}

// occurrenceOf 是 scope 说的那一次：开始、结束换成那一次的；整个系列的照原样。
func occurrenceOf(event Event, scope Scope) Event {
	if scope.Kind != ScopeAll && !scope.At.IsZero() {
		event.Start, event.End = scope.At, scope.At.Add(event.End.Sub(event.Start))
	}
	return event
}

// edit 同 Edit，调用方拿着 changing。
func (s *Service) edit(ctx context.Context, person string, original Event, patch Patch, scope Scope) (Saved, error) {
	plan, err := s.planEdit(ctx, original, patch, scope)
	if err != nil {
		return Saved{}, err
	}
	return s.commit(ctx, person, original, plan)
}

// planEdit 算好 original 照 patch 改（管到 scope）要存什么，什么都不动。调用方拿着 changing。
func (s *Service) planEdit(ctx context.Context, original Event, patch Patch, scope Scope) (editPlan, error) {
	from := original.Start // 要改的那一次
	if original.Rule != "" {
		switch {
		case scope.Kind == "":
			return editPlan{}, ErrScopeNeeded
		case !scope.At.IsZero():
			from = scope.At
		case patch.When != nil:
			return editPlan{}, fieldissue.InQuery(ErrInvalid, "occurrence", "required", nil, "重复的日程改时间，要说清新的时间说的是哪一次（那一次原来的开始时间）")
		}
	}
	input, err := patch.appliedTo(original, from)
	if err != nil {
		return editPlan{}, err
	}
	plan, err := s.plan(ctx, original, input, scope)
	if recurrence.IsOffRule(err) && patch.Rule == nil {
		err = fieldissue.InBody(ErrInvalid, "rrule_start", nil,
			fmt.Sprintf("新的时间不在原来的重复规则（%s）里：把新的重复规则一起给", original.Rule), "start")
	}
	return plan, err
}

// appliedTo 是 original 在 from 那一次按 patch 改完的样子。
func (p Patch) appliedTo(original Event, from time.Time) (Input, error) {
	length := original.End.Sub(original.Start)
	input := Input{Title: original.Title, Location: original.Location, Notes: original.Notes, Start: from, End: from.Add(length), AllDay: original.AllDay,
		Rule: original.Rule, Alerts: original.Alerts, AlertTerminal: original.AlertTerminal, AlertPhone: original.AlertPhone,
		DefaultAlerts: original.AlertsDefaulted, Important: p.Important, Language: original.Language, FromOutside: original.FromOutside || p.FromOutside}
	for _, field := range []struct{ target, value *string }{
		{&input.Title, p.Title}, {&input.Location, p.Location}, {&input.Notes, p.Notes}, {&input.Rule, p.Rule},
	} {
		if field.value != nil {
			*field.target = *field.value
		}
	}
	if when := p.When; when != nil {
		if when.Start.IsZero() && when.AllDay != original.AllDay {
			return Input{}, fieldissue.InBody(ErrInvalid, "required", nil, "全天的和有钟点的互换时，要给新的开始", "start")
		}
		if !when.Start.IsZero() {
			input.Start = when.Start
		}
		input.End = when.End
		if when.End.IsZero() {
			switch {
			case when.AllDay == original.AllDay:
				input.End = input.Start.Add(length)
			case when.AllDay:
				input.End = input.Start.AddDate(0, 0, 1)
			default:
				input.End = input.Start
			}
		}
		input.AllDay = when.AllDay
	}
	if p.Alerts != nil {
		input.Alerts, input.DefaultAlerts = *p.Alerts, false
		if len(input.Alerts) > 0 && !input.AlertTerminal && !input.AlertPhone {
			input.AlertTerminal, input.AlertPhone = true, true
		}
	}
	return input, nil
}

// editPlan 是一次改动算好了、还没存的样子：要存的几条（第一条是改好的那条）、核对过的范围、和哪些撞了。
type editPlan struct {
	events    []Event
	scope     Scope
	conflicts []Conflict
}

// plan 算好把 original 改成 input（管到 scope 的那几次）要存什么，什么都不动。调用方拿着 changing。input.DefaultAlerts：提醒里有按
// 默认补的，时间变了要重新算。
func (s *Service) plan(ctx context.Context, original Event, input Input, scope Scope) (editPlan, error) {
	kind, err := s.scopeKind(original, scope)
	if err != nil {
		return editPlan{}, err
	}
	if kind == ScopeThis { // 单独的一次没有重复规则：先去掉再核对，才能挪到规则以外的日子（每周二的挪到周三）
		input.Rule = ""
	}
	if kind == ScopeAll {
		if input, err = s.forSeries(original, scope.At, input); err != nil {
			return editPlan{}, err
		}
	}
	if err := s.validate(&input); err != nil {
		return editPlan{}, err
	}
	if input.Important == nil { // 没说的照原来的：旧版 App 不认得这一项，整条交回来不能把它去掉
		input.Important = &original.Important
	}
	if input.Title == original.Title && input.Location == original.Location && input.Notes == original.Notes {
		input.FromOutside = original.FromOutside // 字没动，是谁写的照旧。主人在 App 的表单里改过字的，就是他自己的了
	}
	from := original.Start
	if kind != ScopeAll {
		from = scope.At
	}
	retimed := !input.Start.Equal(from) || input.End.Sub(input.Start) != original.End.Sub(original.Start) || input.AllDay != original.AllDay ||
		(input.Rule != original.Rule && kind != ScopeThis)
	if input.DefaultAlerts && retimed {
		input = s.refreshDefaults(original, input)
		if err := s.validate(&input); err != nil {
			return editPlan{}, err
		}
	}
	plan := editPlan{scope: Scope{Kind: kind, At: scope.At}}
	if kind == ScopeAll {
		updated, err := s.updatedSeries(original, input)
		if err != nil {
			return editPlan{}, err
		}
		plan.events = []Event{updated}
	} else if plan.events, err = s.split(original, input, plan.scope); err != nil {
		return editPlan{}, err
	}
	if retimed { // 只改了标题、备注这些的不再提
		if plan.conflicts, err = s.conflicts(ctx, plan.events[0]); err != nil {
			return editPlan{}, err
		}
	}
	return plan, nil
}

// commit 存下算好的一次改动，重新挂终端的提醒。调用方拿着 changing。
func (s *Service) commit(ctx context.Context, person string, original Event, plan editPlan) (Saved, error) {
	if _, err := s.save(ctx, person, changes.ActionUpdated, original, plan.scope, plan.conflicts, plan.events...); err != nil {
		return Saved{}, err
	}
	for _, event := range slices.Backward(plan.events) {
		s.arm(ctx, event)
	}
	return s.saved(plan.events[0], plan.conflicts), nil
}

// split 把 scope 说的那几次从原来的系列里拆出来、改成 input：交回另建的那条和去掉了这几次的原来那条。
func (s *Service) split(original Event, input Input, scope Scope) ([]Event, error) {
	series := original
	series.UpdatedAt = s.now().UTC().Truncate(time.Second)
	var exdates []time.Time      // 新拆出来的那条要排除的
	if scope.Kind == ScopeThis { // 原来的系列里排除这一次，另建一条单次的
		series.Exdates = append(slices.Clone(original.Exdates), scope.At.UTC())
	} else { // 原来的截到这一次之前，从这一次起另建一条
		var err error
		if exdates, err = s.carryExdates(original, scope.At, Event{Start: input.Start, End: input.End, AllDay: input.AllDay, Rule: input.Rule}); err != nil {
			return nil, err
		}
		if input.Rule == original.Rule { // 「共 10 次」的规则：从这里起的那条只剩没过去的几次
			if input.Rule, err = remainingFrom(original, scope.At, s.ruleLocation(original)); err != nil {
				return nil, err
			}
		}
		if series.Rule, err = untilBefore(original.Rule, scope.At, s.ruleLocation(original)); err != nil {
			return nil, err
		}
	}
	split, err := s.newEvent(original.Person, input)
	if err != nil {
		return nil, err
	}
	split.Exdates, split.SplitFrom, split.Origin, split.Language = exdates, original.ID, original.Origin, original.Language
	split.AlertsDefaulted = keepsDefaults(original, input)
	return []Event{split, series}, nil
}

// updatedSeries 是整条日程（重复的就是整个系列）改成 input 的样子。
func (s *Service) updatedSeries(original Event, input Input) (Event, error) {
	updated := original
	updated.Title, updated.Location, updated.Notes = input.Title, input.Location, input.Notes
	updated.Start, updated.End, updated.AllDay, updated.Rule = input.Start, input.End, input.AllDay, input.Rule
	updated.Alerts, updated.AlertTerminal, updated.AlertPhone = input.Alerts, input.AlertTerminal, input.AlertPhone
	updated.AlertsDefaulted, updated.FromOutside = keepsDefaults(original, input), input.FromOutside
	updated.Important = *input.Important
	updated.UpdatedAt = s.now().UTC().Truncate(time.Second)
	if original.Rule != "" && updated.Rule == original.Rule { // 挪了时间、规则没换：写明到哪天为止的，最后一次还是原来那一次
		var err error
		if updated.Rule, err = s.carryUntil(original, updated); err != nil {
			return Event{}, err
		}
	}
	var err error
	updated.Exdates, err = s.carryExdates(original, original.Start, updated)
	return updated, err
}

// keepsDefaults 判断改完以后提醒还算不算按默认补的：主人改过提醒，就是他自己定的了；全天和有钟点的互换、原来的提前量照样交回来的
// （App 的表单）也是他定的：默认的两种不一样，这个提前量不再是默认的。
func keepsDefaults(original Event, input Input) bool {
	return input.DefaultAlerts || (original.AlertsDefaulted && input.AllDay == original.AllDay && slices.Equal(input.Alerts, original.Alerts))
}

// forSeries 把「at 那一次改成 input」换算成整个系列的：那一次的日期挪几天、钟点换成几点，系列的开始就跟着挪同样多，时长照新的。
// 没说是哪一次、说的就是第一次的，input 里的时间就是系列的开始；改成不再重复的只剩这一次，也照 input 的时间。
func (s *Service) forSeries(original Event, at time.Time, input Input) (Input, error) {
	if original.Rule == "" || input.Rule == "" || at.IsZero() || at.Equal(original.Start) {
		return input, nil
	}
	length := input.End.Sub(input.Start)
	if input.AllDay == original.AllDay && input.Start.Equal(at) {
		input.Start = original.Start // 时间没动。不能照那一次的钟点算：一天几次的规则（早晚吃药）每次钟点不一样
	} else {
		start, err := s.seriesStart(original, at, input)
		if err != nil {
			return input, err
		}
		input.Start = start
	}
	input.End = input.Start.Add(length)
	return input, nil
}

// seriesStart 是「at 那一次改成 input 的开始」时系列的开始改到哪。一天几次的每次钟点不一样，不能换成那一次的：早晚都挪了的，挪同样多；
// 只挪了晚上那次的（照同样多挪，新的规则里没有那个时刻），早上的钟点不动。
func (s *Service) seriesStart(original Event, at time.Time, input Input) (time.Time, error) {
	updated := Event{Start: input.Start, AllDay: input.AllDay}
	moved := s.mover(original, at, updated)(original.Start)
	ex, err := newExpander(original, s.location)
	if err != nil {
		return time.Time{}, err
	}
	if input.AllDay || len(ex.startsOn(at)) <= 1 {
		return moved, nil
	}
	from, to := s.ruleLocation(original), s.ruleLocation(updated)
	onClock := func(wall time.Time) time.Time { // wall 是写成 UTC 的当地日期和钟点
		year, month, day := wall.Date()
		return time.Date(year, month, day, wall.Hour(), wall.Minute(), wall.Second(), 0, to).UTC()
	}
	start := floating(original.Start, from)
	shifted := onClock(start.Add(floating(input.Start, to).Sub(floating(at, from))))
	sameClock := onClock(start.AddDate(0, 0, daysBetween(at.In(from), input.Start.In(to))))
	if startsRule(input.Rule, sameClock, to) && !startsRule(input.Rule, shifted, to) {
		return sameClock, nil
	}
	return shifted, nil
}

// mover 是「from 那一次挪到 updated 的开始」时，原来系列里别的几次各挪到哪：日期差几天就差几天，钟点换成新的（按当地的日历算，跨夏令时也对）。
// 一天几次的只看它挪到哪天，是那天的哪一次见 counterparts。
func (s *Service) mover(original Event, from time.Time, updated Event) func(time.Time) time.Time {
	to := updated.Start.In(s.ruleLocation(updated))
	days := daysBetween(from.In(s.ruleLocation(original)), to)
	return func(at time.Time) time.Time {
		year, month, day := at.In(s.ruleLocation(original)).Date()
		return time.Date(year, month, day+days, to.Hour(), to.Minute(), to.Second(), 0, to.Location()).UTC()
	}
}

// counterparts 是「from 那一次挪到 updated 的开始」以后，原来的一次在改过的系列里是哪一次（没有就是 false）：开始没动的，还是那个时刻；
// 挪了的，是挪到的那天里同样的第几次（晚上那次还是晚上那次，不会变成早上的）。一天的次数变了、对不上第几次的，新的规则里还有原来的时刻就是它。
func (s *Service) counterparts(original Event, from time.Time, updated Event) (func(at time.Time) (time.Time, bool), error) {
	original.Exdates, updated.Exdates = nil, nil // 要找的正是排除了的几次
	before, err := newExpander(original, s.location)
	if err != nil {
		return nil, err
	}
	after, err := newExpander(updated, s.location)
	if err != nil {
		return nil, err
	}
	move, retimed := s.mover(original, from, updated), !updated.Start.Equal(from) || updated.AllDay != original.AllDay
	return func(at time.Time) (time.Time, bool) {
		if !retimed && after.has(at) {
			return at, true
		}
		was, now := before.startsOn(at), after.startsOn(move(at))
		if turn := slices.IndexFunc(was, at.Equal); turn >= 0 && len(was) == len(now) {
			return now[turn].UTC(), true
		}
		if len(was) <= 1 {
			at = move(at)
		}
		return at.UTC(), after.has(at)
	}, nil
}

// carryExdates 是把 from 那一次起的日程改成 updated 以后还要排除的那几次（以前单独改过、删过的）：时间没动的照原样，整体挪了就跟着
// 挪（见 counterparts），新的规则里没有那一次的去掉。改成一次的日程没有排除。
func (s *Service) carryExdates(original Event, from time.Time, updated Event) ([]time.Time, error) {
	if updated.Rule == "" || len(original.Exdates) == 0 {
		return nil, nil
	}
	counterpart, err := s.counterparts(original, from, updated)
	if err != nil {
		return nil, err
	}
	var kept []time.Time
	for _, at := range original.Exdates {
		if at.Before(from) {
			continue
		}
		if moved, ok := counterpart(at); ok {
			kept = append(kept, moved)
		}
	}
	return kept, nil
}

// carryUntil 是整个系列挪到 updated 的开始以后的规则：写明到什么时候为止（UNTIL）的，截止跟着挪，免得最后多出一次、少掉一次。
func (s *Service) carryUntil(original, updated Event) (string, error) {
	option, err := recurrence.ParseOption(original.Rule, s.ruleLocation(original))
	if err != nil || option.Until.IsZero() {
		return original.Rule, err
	}
	before, err := parseRule(original.Rule, original.Start, s.ruleLocation(original))
	if err != nil {
		return "", err
	}
	after, err := parseRule(original.Rule, updated.Start, s.ruleLocation(updated))
	if err != nil {
		return "", err
	}
	last := before.Before(option.Until, true)
	if last.IsZero() {
		return original.Rule, nil
	}
	endless := *option // 挪了以后最后一次可能在原来的截止之后
	endless.Until = time.Time{}
	counterpart, err := s.counterparts(original, original.Start, Event{Start: updated.Start, End: updated.End, AllDay: updated.AllDay, Rule: endless.RRuleString()})
	if err != nil {
		return "", err
	}
	moved, ok := counterpart(last)
	if !ok {
		moved = s.mover(original, original.Start, updated)(last)
	}
	if after.Before(option.Until.AddDate(1, 0, 0), true).Equal(moved) { // 截止不用动
		return original.Rule, nil
	}
	option.Until = moved.In(s.ruleLocation(updated))
	return option.RRuleString(), nil
}
