package calendar

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
)

// ReminderScheduler 是语音的提醒工具用到的调度（reminders.Scheduler 实现）。
type ReminderScheduler interface {
	Scheduler
	Prepare(request reminders.Request) (reminders.Reminder, error)
	List(ctx context.Context, person string, withCancelled bool) (reminders.Listing, error)
	Cancel(ctx context.Context, person string, id int64) (reminders.Reminder, error)
	Restore(ctx context.Context, person string, id int64) (reminders.Reminder, error)
	Get(ctx context.Context, person string, id int64) (reminders.Reminder, error)
	Location() *time.Location
	Now() time.Time
}

// ReminderDesk 是语音的提醒工具（tools.ReminderDesk）接在日历上：定提醒时同时建一条日程（App 里看得到），
// 取消、恢复语音定的提醒时那条日程跟着删、恢复。校验、到点、补说照旧由提醒的调度做。
type ReminderDesk struct {
	Calendar  *Service
	Scheduler ReminderScheduler
}

// Set 定一条提醒：先核对，再建日程、把提醒挂上去。挂不上去时撤掉日程、报错：不能说没定成、手机到点却响。
func (d ReminderDesk) Set(ctx context.Context, person string, request reminders.Request) (reminders.Reminder, error) {
	planned, err := d.Scheduler.Prepare(request)
	if err != nil {
		return reminders.Reminder{}, err
	}
	d.Calendar.changing.Lock()
	defer d.Calendar.changing.Unlock()
	inUse, err := d.inUse(ctx, person)
	if err != nil {
		return reminders.Reminder{}, err
	}
	if err := reminders.RoomFor(inUse); err != nil {
		return reminders.Reminder{}, err
	}
	event, err := d.Calendar.eventForReminder(person, planned.Text, planned.StartsAt, planned.Rule)
	if err != nil {
		return reminders.Reminder{}, err
	}
	event.FromOutside, event.Important = request.FromOutside, request.Important
	event.Language = brain.LanguageFrom(ctx) // 之后在 App 里给它加了提前的提醒时用
	change, err := d.Calendar.save(ctx, person, changes.ActionCreated, event, Scope{}, nil, event)
	if err != nil {
		return reminders.Reminder{}, err
	}
	first := []reminders.EventAlert{{Next: planned.NextAt, Text: event.Title}} // 照刚算好的第一次挂：再过一两秒就到点的也不会漏
	if err := d.Scheduler.ArmEvent(ctx, person, event.ID, first); err != nil {
		if _, undoErr := d.Calendar.log.Undo(context.WithoutCancel(ctx), viewer(person), change.ID); undoErr != nil { // 这句话取消了也要撤干净
			err = errors.Join(err, undoErr)
		}
		return reminders.Reminder{}, err
	}
	return d.armedAt(ctx, event, 0)
}

// inUse 是这个人语音定的、在用的提醒有几条（一条日程算一条）。日程带的提醒不算：它们不占语音提醒的名额。
func (d ReminderDesk) inUse(ctx context.Context, person string) (int, error) {
	listing, err := d.Scheduler.List(ctx, person, false)
	if err != nil {
		return 0, err
	}
	voiced, err := d.Calendar.store.reminderEvents(ctx, person)
	if err != nil {
		return 0, err
	}
	count, counted := 0, map[string]bool{}
	for _, reminder := range listing.Active {
		switch {
		case reminder.EventID == "": // 还没收编的旧提醒
			count++
		case slices.Contains(voiced, reminder.EventID) && !counted[reminder.EventID]:
			counted[reminder.EventID] = true
			count++
		}
	}
	return count, nil
}

// armedAt 是这条日程提前 lead 的那个提醒（刚挂上的），重复规则、字是不是别人写的在日程上，补进来。
func (d ReminderDesk) armedAt(ctx context.Context, event Event, lead time.Duration) (reminders.Reminder, error) {
	armed, err := d.Scheduler.EventReminders(ctx, event.ID)
	if err != nil {
		return reminders.Reminder{}, err
	}
	for _, reminder := range armed {
		if reminder.Lead == lead && reminder.Active() {
			reminder.Rule, reminder.FromOutside, reminder.Important = event.Rule, event.FromOutside, event.Important
			return reminder, nil
		}
	}
	return reminders.Reminder{}, errors.New("存了日程，但没能挂上提醒：请主人在日历里看一下")
}

// List 实现 tools.ReminderDesk：重复规则、字是不是别人写的在日程上，补进来。
func (d ReminderDesk) List(ctx context.Context, person string, withCancelled bool) (reminders.Listing, error) {
	listing, err := d.Scheduler.List(ctx, person, withCancelled)
	if err != nil {
		return listing, err
	}
	for _, list := range [][]reminders.Reminder{listing.Active, listing.Cancelled} {
		for i := range list {
			if list[i].EventID == "" {
				continue
			}
			event, err := d.Calendar.store.get(ctx, list[i].EventID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return reminders.Listing{}, err
			}
			list[i].Rule, list[i].OfEvent, list[i].FromOutside = event.Rule, err == nil && event.Origin != OriginReminder, event.FromOutside
			list[i].Important = event.Important
		}
	}
	return listing, nil
}

// 改提醒时改不了的几种。
var (
	ErrOfEvent       = errors.New("这是一条日程带的提醒：改那条日程的提醒")
	ErrReminderEnded = errors.New("这个提醒已经响过了，不会再到点：要的话重新定一个")
)

// Update 改语音定的一条提醒：说的话、下一次什么时候响、重复规则。重复的要说清管到哪（kind：this 只改下一次、all 以后都改），没说时
// ErrScopeNeeded；只改下一次的另建一条，交回的是那一条。
func (d ReminderDesk) Update(ctx context.Context, person string, id int64, edit reminders.Edit, kind string) (reminders.Reminder, error) {
	d.Calendar.changing.Lock()
	defer d.Calendar.changing.Unlock()
	target, err := d.editing(ctx, person, id, edit, kind)
	if err != nil {
		return reminders.Reminder{}, err
	}
	saved, err := d.Calendar.edit(ctx, person, target.event, target.patch, target.scope)
	if err != nil {
		return reminders.Reminder{}, err
	}
	return d.armedAt(ctx, saved.Event, target.lead)
}

// Preview 是照 Update 改会变成什么样（什么都不动），见 Service.Preview。
func (d ReminderDesk) Preview(ctx context.Context, person string, id int64, edit reminders.Edit, kind string) (before, after Event, applied Scope, err error) {
	d.Calendar.changing.Lock()
	defer d.Calendar.changing.Unlock()
	target, err := d.editing(ctx, person, id, edit, kind)
	if err != nil {
		return Event{}, Event{}, Scope{}, err
	}
	return d.Calendar.preview(ctx, target.event, target.patch, target.scope)
}

// reminderEdit 是改一条提醒换成改它的日程：哪一条、改哪几项、管到哪、提前多久响。
type reminderEdit struct {
	event Event
	patch Patch
	scope Scope
	lead  time.Duration
}

// editing 核对要改的提醒，换成改它的日程。调用方拿着 changing。
func (d ReminderDesk) editing(ctx context.Context, person string, id int64, edit reminders.Edit, kind string) (reminderEdit, error) {
	reminder, err := d.Scheduler.Get(ctx, person, id)
	if err != nil {
		return reminderEdit{}, err
	}
	event, err := d.Calendar.Get(ctx, person, reminder.EventID)
	switch {
	case errors.Is(err, ErrNotFound) || (err == nil && !reminder.CancelledAt.IsZero()):
		return reminderEdit{}, reminders.ErrNotFound
	case err != nil:
		return reminderEdit{}, err
	case event.Origin != OriginReminder:
		return reminderEdit{}, ErrOfEvent
	case !reminder.Active():
		return reminderEdit{}, ErrReminderEnded
	}
	patch := Patch{Title: edit.Text, Rule: edit.Rule, Important: edit.Important, FromOutside: edit.FromOutside}
	if !edit.At.IsZero() {
		planned, err := d.Scheduler.Prepare(reminders.Request{Text: event.Title, At: edit.At}) // 在将来、不太远
		if err != nil {
			return reminderEdit{}, err
		}
		patch.When = &When{Start: planned.StartsAt}
	}
	return reminderEdit{event: event, patch: patch, scope: Scope{Kind: kind, At: reminder.NextAt.Add(reminder.Lead)}, lead: reminder.Lead}, nil
}

// Cancel 取消一条提醒。语音定提醒时建的日程就跟着删（它在 App 里另加的提醒也不再响）；挂在别的日程上的，只从那条日程里
// 去掉这一个提醒，剩下的就是主人自己定的了：之后挪时间不再按默认补回来。
func (d ReminderDesk) Cancel(ctx context.Context, person string, id int64) (reminders.Reminder, error) {
	d.Calendar.changing.Lock()
	defer d.Calendar.changing.Unlock()
	reminder, err := d.Scheduler.Cancel(ctx, person, id)
	if err != nil || reminder.EventID == "" {
		return reminder, err
	}
	event, err := d.Calendar.Get(ctx, person, reminder.EventID)
	if errors.Is(err, ErrNotFound) { // 日程已经删了
		return reminder, nil
	}
	if err != nil {
		return reminder, err
	}
	reminder.FromOutside, reminder.Important = event.FromOutside, event.Important
	now, action := d.Calendar.now().UTC().Truncate(time.Second), changes.ActionUpdated // 挂在别的日程上的：算改那条日程
	event.UpdatedAt = now
	if event.Origin == OriginReminder {
		event.DeletedAt, action = &now, changes.ActionDeleted
	} else {
		event.Alerts = slices.DeleteFunc(event.Alerts, func(lead time.Duration) bool { return lead == reminder.Lead })
		event.AlertsDefaulted = false
	}
	if _, err := d.Calendar.save(ctx, person, action, event, Scope{Kind: ScopeAll}, nil, event); err != nil {
		return reminder, err
	}
	return reminder, d.Calendar.rearm(ctx, event)
}

// Restore 恢复一条取消了的提醒：按它的日程现在的内容重新挂（时间以日程为准）。日程在 App 里删掉了的、
// 时间已经过了的不能恢复。
func (d ReminderDesk) Restore(ctx context.Context, person string, id int64) (reminders.Reminder, error) {
	d.Calendar.changing.Lock()
	defer d.Calendar.changing.Unlock()
	reminder, err := d.Scheduler.Get(ctx, person, id)
	if err != nil {
		return reminders.Reminder{}, err
	}
	if reminder.EventID == "" { // 还没挂到日程上的旧提醒
		return d.Scheduler.Restore(ctx, person, id)
	}
	if reminder.CancelledAt.IsZero() {
		return reminders.Reminder{}, reminders.ErrNotFound
	}
	event, err := d.Calendar.store.get(ctx, reminder.EventID)
	if errors.Is(err, ErrNotFound) || (err == nil && (event.Person != person || d.Calendar.expired(event) || (event.DeletedAt != nil && event.Origin != OriginReminder))) {
		return reminders.Reminder{}, errors.New("这个提醒的日程已经删了，不能恢复：要的话重新定一个")
	}
	if err != nil {
		return reminders.Reminder{}, err
	}
	action := changes.ActionUpdated
	if event.DeletedAt != nil {
		action = changes.ActionRestored
	}
	event.DeletedAt, event.UpdatedAt = nil, d.Calendar.now().UTC().Truncate(time.Second)
	if !slices.Contains(event.Alerts, reminder.Lead) {
		event.Alerts = append(event.Alerts, reminder.Lead)
		slices.Sort(event.Alerts)
	}
	event.AlertTerminal = true
	if _, ok, err := d.Calendar.nextAlert(event, reminder.Lead, d.Calendar.now()); err != nil || !ok {
		return reminders.Reminder{}, cmp.Or(err, errors.New("这个提醒的时间已经过了，不能恢复：要的话重新定一个"))
	}
	if _, err := d.Calendar.save(ctx, person, action, event, Scope{Kind: ScopeAll}, nil, event); err != nil {
		return reminders.Reminder{}, err
	}
	if err := d.Calendar.rearm(ctx, event); err != nil { // 挂上去的同时，原来那条的取消标记去掉
		return reminders.Reminder{}, err
	}
	return d.armedAt(ctx, event, reminder.Lead)
}

// Location 实现 tools.ReminderDesk。
func (d ReminderDesk) Location() *time.Location { return d.Scheduler.Location() }

// Now 实现 tools.ReminderDesk。
func (d ReminderDesk) Now() time.Time { return d.Scheduler.Now() }
