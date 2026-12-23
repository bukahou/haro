package calendar

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 日程、提醒的改动记录（internal/changes）：主人自己的日程每次新增、改、删、恢复都记，和日程在同一个事务里。
// 不记的：系统日历同步进来的（只读，手机说了算）、启动时把旧提醒收编成日程、终端那边挂着的提醒（从日程算出来的）。

// eventItem 是改动记录里日程的名字（存进库里，不能改）。
const eventItem = "event"

var changeKinds = []changes.Kind{changes.KindEvent, changes.KindReminder}

// kindOf 是一条日程在改动记录里算哪一类：语音定的提醒单独算一类。
func kindOf(event Event) changes.Kind {
	if event.Origin == OriginReminder {
		return changes.KindReminder
	}
	return changes.KindEvent
}

// eventState 是一条日程的样子（改动记录里存的）：时间是 Unix 秒，提醒是提前多少秒。建的时间、从哪条拆出来的不会变，
// 也写着：给主人看删掉的那条时要用。
type eventState struct {
	Title           string  `json:"title"`
	Location        string  `json:"location,omitempty"`
	Notes           string  `json:"notes,omitempty"`
	Start           int64   `json:"start"`
	End             int64   `json:"end"`
	AllDay          bool    `json:"all_day,omitempty"`
	Rule            string  `json:"rrule,omitempty"`
	Exdates         []int64 `json:"exdates,omitempty"`
	Alerts          []int64 `json:"alerts,omitempty"`
	AlertTerminal   bool    `json:"alert_terminal,omitempty"`
	AlertPhone      bool    `json:"alert_phone,omitempty"`
	AlertsDefaulted bool    `json:"alerts_defaulted,omitempty"`
	FromOutside     bool    `json:"from_outside,omitempty"`
	Important       bool    `json:"important,omitempty"`
	Origin          string  `json:"origin,omitempty"`
	Language        string  `json:"language,omitempty"`
	SplitFrom       string  `json:"split_from,omitempty"`
	CreatedAt       int64   `json:"created_at"`
}

func stateOf(event Event) *eventState {
	state := &eventState{Title: event.Title, Location: event.Location, Notes: event.Notes, Start: event.Start.Unix(), End: event.End.Unix(),
		AllDay: event.AllDay, Rule: event.Rule, AlertTerminal: event.AlertTerminal, AlertPhone: event.AlertPhone,
		AlertsDefaulted: event.AlertsDefaulted, FromOutside: event.FromOutside, Important: event.Important, Origin: event.Origin, Language: event.Language, SplitFrom: event.SplitFrom,
		CreatedAt: event.CreatedAt.Unix()}
	for _, at := range event.Exdates {
		state.Exdates = append(state.Exdates, at.Unix())
	}
	for _, lead := range event.Alerts {
		state.Alerts = append(state.Alerts, int64(lead.Seconds()))
	}
	return state
}

// applyTo 把 event 改成这个样子（不会变的几项照原来的）；删掉的恢复。
func (s eventState) applyTo(event Event) Event {
	event.Title, event.Location, event.Notes = s.Title, s.Location, s.Notes
	event.Start, event.End, event.AllDay, event.Rule = time.Unix(s.Start, 0).UTC(), time.Unix(s.End, 0).UTC(), s.AllDay, s.Rule
	event.AlertTerminal, event.AlertPhone, event.AlertsDefaulted, event.FromOutside = s.AlertTerminal, s.AlertPhone, s.AlertsDefaulted, s.FromOutside
	event.Important = s.Important
	event.Exdates, event.Alerts, event.DeletedAt = nil, nil, nil
	for _, at := range s.Exdates {
		event.Exdates = append(event.Exdates, time.Unix(at, 0).UTC())
	}
	for _, lead := range s.Alerts {
		event.Alerts = append(event.Alerts, time.Duration(lead)*time.Second)
	}
	return event
}

// EventInChange 把改动记录里的一个样子（changes.Item 的 Before、After、Current）还原成日程；state 为 nil（那时没有这一条）时 ErrNotFound。
func EventInChange(change changes.Change, item changes.Item, state json.RawMessage) (Event, error) {
	if item.Type != eventItem || state == nil {
		return Event{}, ErrNotFound
	}
	var stored eventState
	if err := json.Unmarshal(state, &stored); err != nil {
		return Event{}, fmt.Errorf("改动记录里的日程解不开: %w", err)
	}
	return stored.applyTo(Event{ID: item.ID, Person: change.Person, Source: SourceHaro, Origin: stored.Origin, Language: stored.Language,
		SplitFrom: stored.SplitFrom, CreatedAt: time.Unix(stored.CreatedAt, 0).UTC(), UpdatedAt: change.At}), nil
}

// Sides 是一次改动前后那条日程的样子；nil = 那时没有。只动某一次、某一次和以后的：改前是原来的系列里的那一次，删掉的没有改后。
type Sides struct{ Before, After *Event }

// SidesOfChange 还原一次改动前后的样子；内容已经清掉的两边都是 nil。
func SidesOfChange(change changes.Change) (Sides, error) {
	main, sides := change.Items[0], Sides{}
	series := main
	if main.Before == nil && len(change.Items) > 1 { // 另建了一条：改前的在原来的系列上
		series = change.Items[1]
	}
	scope := Scope{Kind: change.Scope, At: change.Occurrence}
	if series.Before != nil {
		event, err := EventInChange(change, series, series.Before)
		if err != nil {
			return Sides{}, err
		}
		event = occurrenceOf(event, scope)
		sides.Before = &event
	}
	partlyDeleted := change.Action == changes.ActionDeleted && !change.Occurrence.IsZero() // 系列还在，说的那几次没了
	if main.After != nil && !partlyDeleted {
		event, err := EventInChange(change, main, main.After)
		if err != nil {
			return Sides{}, err
		}
		sides.After = &event
	}
	return sides, nil
}

// OccurrenceOfChange 是一次改动动到的那条日程给主人看的样子：现在的；删掉的是删之前的，后来没有了的是这次改完的。重复的是 now 以后的
// 下一次（只删了某一次的就是那一次；以后没有了的是第一次）。内容已经清掉时 ErrNotFound。
func OccurrenceOfChange(change changes.Change, location *time.Location, now time.Time) (Occurrence, error) {
	sides, err := SidesOfChange(change)
	if err != nil {
		return Occurrence{}, err
	}
	event := sides.After
	if change.Action == changes.ActionDeleted {
		event = sides.Before
	} else if current := change.Items[0].Current; current != nil {
		latest, err := EventInChange(change, change.Items[0], current)
		if err != nil {
			return Occurrence{}, err
		}
		event = &latest
	}
	if event == nil {
		return Occurrence{}, ErrNotFound
	}
	occurrence := Occurrence{Event: *event, Start: event.Start, End: event.End}
	if event.Rule == "" || (change.Action == changes.ActionDeleted && !change.Occurrence.IsZero()) {
		return occurrence, nil
	}
	ex, err := newExpander(*event, location)
	if err != nil {
		return Occurrence{}, err
	}
	if next, ok := ex.after(now); ok {
		occurrence.Start, occurrence.End = next, next.Add(event.End.Sub(event.Start))
	}
	return occurrence, nil
}

// eventSubject 是日程这一种东西：现在什么样、写得回去吗、写回去（changes.Subject）。
type eventSubject struct{ service *Service }

func (s eventSubject) Current(ctx context.Context, tx *sql.Tx, id string) (*eventState, error) {
	event, err := getEvent(ctx, tx, id)
	switch {
	case errors.Is(err, ErrNotFound), err == nil && event.DeletedAt != nil:
		return nil, nil
	case err != nil:
		return nil, err
	}
	return stateOf(event), nil
}

// Check：删掉到期了的写不回去，没到期的最晚留到什么时候；语音定的提醒写回去以后不会再响的（时间过了），不能写：主人会以为到点还响。
// 别的日程过去了也照样能恢复、改回去。
func (s eventSubject) Check(ctx context.Context, tx *sql.Tx, id string, target *eventState) (until time.Time, err error) {
	event, err := getEvent(ctx, tx, id)
	switch {
	case errors.Is(err, ErrNotFound), err == nil && target != nil && s.service.expired(event):
		return time.Time{}, changes.ErrExpired
	case err != nil || target == nil:
		return time.Time{}, err
	}
	if event.DeletedAt != nil && s.service.keep > 0 {
		until = event.DeletedAt.Add(s.service.keep)
	}
	if event.Origin != OriginReminder {
		return until, nil
	}
	rings, err := s.service.ringsAgain(target.applyTo(event))
	if err == nil && !rings {
		err = changes.ErrPast
	}
	return until, err
}

func (s eventSubject) Write(ctx context.Context, tx *sql.Tx, id string, target *eventState) error {
	event, err := getEvent(ctx, tx, id)
	if errors.Is(err, ErrNotFound) {
		return changes.ErrExpired
	}
	if err != nil {
		return err
	}
	now := s.service.now().UTC().Truncate(time.Second)
	if target == nil {
		event.DeletedAt = &now
	} else {
		event = target.applyTo(event)
	}
	event.UpdatedAt = now
	return putEvent(ctx, tx, event)
}

// ringsAgain 判断这条日程的提醒以后还会不会响。
func (s *Service) ringsAgain(event Event) (bool, error) {
	now := s.now()
	for _, lead := range event.Alerts {
		if _, ok, err := s.nextAlert(event, lead, now); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// save 在一个事务里存下一次改动动到的几条日程（events，第一条是主要的），连同改动记录：要么都存下，要么都不动。actor 是做的人；
// original 是动之前的那条，scope 是管到哪（重复的日程才记），conflicts 是当时和哪些撞了（一起记下）。终端的提醒由调用方在之后重新挂。
func (s *Service) save(ctx context.Context, actor string, action changes.Action, original Event, scope Scope, conflicts []Conflict,
	events ...Event) (changes.Change, error) {
	about := changes.About{Person: original.Person, Actor: actor, Kind: kindOf(original), Action: action}
	if len(conflicts) > 0 {
		about.Extra = changeExtra{Conflicts: conflicts}
	}
	if original.Rule != "" {
		about.Scope = scope.Kind
	}
	if scope.Kind == ScopeThis || scope.Kind == ScopeFuture {
		about.Occurrence = scope.At
	}
	return s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		for _, event := range events {
			if err := recorder.Watch(ctx, eventItem, event.ID); err != nil {
				return about, err
			}
			if err := putEvent(ctx, tx, event); err != nil {
				return about, err
			}
		}
		return about, nil
	})
}

var _ changes.Source = (*Service)(nil)

func viewer(person string) changes.Viewer {
	return changes.Viewer{Actor: person, Owners: []string{person}}
}

// ChangeKinds 实现 changes.Source。
func (s *Service) ChangeKinds() []changes.Kind { return s.log.Kinds() }

// Changes 实现 changes.Source。
func (s *Service) Changes(ctx context.Context, person string, query changes.Query) ([]changes.Change, error) {
	return s.log.List(ctx, viewer(person), query)
}

// Change 实现 changes.Source。
func (s *Service) Change(ctx context.Context, person, id string) (changes.Change, error) {
	return s.log.Get(ctx, viewer(person), id)
}

// UndoChange 实现 changes.Source：写回去以后，终端的提醒按写回去的日程重新挂（取消了的提醒恢复时不再算取消的）。
func (s *Service) UndoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.rewrite(ctx, person, id, s.log.Undo)
}

// RedoChange 实现 changes.Source。
func (s *Service) RedoChange(ctx context.Context, person, id string) (changes.Change, error) {
	return s.rewrite(ctx, person, id, s.log.Redo)
}

func (s *Service) rewrite(ctx context.Context, person, id string,
	write func(ctx context.Context, viewer changes.Viewer, id string) (changes.Change, error)) (changes.Change, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	change, err := write(ctx, viewer(person), id)
	if err != nil {
		return changes.Change{}, err
	}
	for _, item := range change.Items {
		event, err := s.store.get(ctx, item.ID)
		if err != nil {
			s.logger.Error("撤销以后读不出日程：它在终端的提醒过一会儿再挂", "event", item.ID, "err", err)
			s.rearmLater(item.ID)
			continue
		}
		s.arm(ctx, event)
	}
	return change, nil
}
