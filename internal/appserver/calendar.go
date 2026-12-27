package appserver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/outreach"
)

// 日历的业务参数（client-config 给 App；定值）。
const (
	calendarSyncDaysBack  = 30
	calendarSyncDaysAhead = 90
	// calendarListDays 是日历的列表（时间轴）每次取多少天：App、网页原来写死的 30 天；不超过 maxOccurrenceSpan
	calendarListDays = 30
	// maxOccurrenceSpan 是一次最多查多长一段（和契约 listOccurrences 的说明一致）。
	maxOccurrenceSpan = 92 * 24 * time.Hour
	// maxAlertsAhead 是手机的提醒清单最多往后多久。
	maxAlertsAhead = 30 * 24 * time.Hour
	// syncPattern 是同步系统日历的路由（请求体比别的接口大：一个日历几个月的日程）。
	syncPattern = "PUT " + PathPrefix + "calendar/syncs/{calendarId}"
	// syncMaxBytes 是同步一次的请求体上限。
	syncMaxBytes = 2 << 20
)

// Calendar 是日历（calendar.Service 实现）。
type Calendar interface {
	Create(ctx context.Context, person string, input calendar.Input) (calendar.Event, error)
	Get(ctx context.Context, person, id string) (calendar.Event, error)
	Update(ctx context.Context, person, id string, input calendar.Input, scope calendar.Scope) (calendar.Event, error)
	Delete(ctx context.Context, person, id string, scope calendar.Scope) error
	Occurrences(ctx context.Context, person string, from, to time.Time) ([]calendar.Occurrence, error)
	Listing(ctx context.Context, person string, from, to time.Time) ([]calendar.Listed, error)
	All(ctx context.Context, person string) ([]calendar.Event, error)
	Location() *time.Location
	DefaultAlertLeads() (timed, allDay time.Duration)
	PhoneAlerts(ctx context.Context, person string, until time.Time) ([]calendar.PhoneAlert, error)
	Sync(ctx context.Context, person, calendarID, name string, events []calendar.SyncedEvent) (calendar.SyncResult, error)
	Unsync(ctx context.Context, person, calendarID string) error
	Syncs(ctx context.Context, person string) ([]calendar.Sync, error)
}

func eventOf(event calendar.Event) appapi.CalendarEvent {
	alerts := make([]int, 0, len(event.Alerts))
	for _, lead := range event.Alerts {
		alerts = append(alerts, int(lead.Seconds()))
	}
	return appapi.CalendarEvent{EventId: event.ID, Title: event.Title, Location: event.Location, Notes: event.Notes, Start: event.Start,
		End: event.End, AllDay: event.AllDay, Rrule: optional(event.Rule), Alerts: alerts, AlertTerminal: event.AlertTerminal,
		AlertPhone: event.AlertPhone, Important: event.Important, Source: appapi.CalendarSource(event.Source), Origin: originOf(event), CalendarName: optional(event.CalendarName),
		Editable: event.Editable()}
}

// originOf 是这条日程怎么来的：主人让 haro 到点提醒时建的，或者就是一条日程。
func originOf(event calendar.Event) appapi.EventOrigin {
	if event.Origin == calendar.OriginReminder {
		return appapi.Reminder
	}
	return appapi.Owner
}

func inputOf(ctx context.Context, body appapi.EventInput) calendar.Input {
	input := calendar.Input{Title: body.Title, Location: deref(body.Location), Notes: deref(body.Notes), Start: body.Start, End: body.End,
		AllDay: body.AllDay, Rule: deref(body.Rrule), AlertTerminal: body.AlertTerminal, AlertPhone: body.AlertPhone, Important: body.Important, Language: languageFrom(ctx)}
	for _, lead := range body.Alerts {
		input.Alerts = append(input.Alerts, time.Duration(lead)*time.Second)
	}
	return input
}

// calendarProblem 是日历的错误对应的回答（按错误的类型分）；认不出的是 500。
func (s *Server) calendarProblem(ctx context.Context, what string, err error) problemReply {
	switch {
	case errors.Is(err, calendar.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
	case errors.Is(err, calendar.ErrReadOnly):
		return s.fail(ctx, http.StatusConflict, appapi.ErrorCodeConflict, nil)
	case errors.Is(err, calendar.ErrInvalid):
		if issue, ok := businessIssue(err); ok {
			return s.invalid(ctx, issue)
		}
		return s.fail(ctx, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": err.Error()})
	}
	return s.internalError(ctx, what, err)
}

// ListOccurrences 实现 appapi.StrictServerInterface。
func (s *Server) ListOccurrences(ctx context.Context, request appapi.ListOccurrencesRequestObject) (appapi.ListOccurrencesResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	from, to := request.Params.From, request.Params.To
	switch {
	case !to.After(from):
		return s.invalid(ctx, fieldIssue{parameter: "to", rule: "after", values: map[string]string{"other": "from"}}), nil
	case to.Sub(from) > maxOccurrenceSpan:
		return s.invalid(ctx, fieldIssue{parameter: "to", rule: "max_span",
			values: map[string]string{"other": "from", "limit": strconv.Itoa(int(maxOccurrenceSpan.Hours() / 24))}}), nil
	}
	occurrences, err := s.opts.Calendar.Listing(ctx, account.OwnerPerson, from, to)
	if err != nil {
		return s.calendarProblem(ctx, "读日程", err), nil
	}
	out := appapi.ListOccurrences200JSONResponse{}
	for _, occurrence := range occurrences {
		out = append(out, appapi.Occurrence{Event: eventOf(occurrence.Event), Start: occurrence.Start, End: occurrence.End,
			Recurring: occurrence.Event.Rule != "", TruncationNote: s.truncationNote(ctx, occurrence.Occurrence), ConflictsNote: s.clashNote(ctx, occurrence.Clash)})
	}
	return out, nil
}

// clashNote 是「和「某某」撞了」；没撞时为 nil。
func (s *Server) clashNote(ctx context.Context, clash calendar.Clash) *string {
	key := "calendar.clash"
	switch {
	case clash.Count == 0:
		return nil
	case clash.Count > 1:
		key = "calendar.clash_more"
	}
	note := s.texts.say(s.languageOf(ctx), key, map[string]string{"title": clash.Title, "count": strconv.Itoa(clash.Count)})
	return &note
}

// truncationNote 是「某某次数太多，只列到哪天」：只有后面的没给的那条日程、列出来的最后一次上有。
func (s *Server) truncationNote(ctx context.Context, occurrence calendar.Occurrence) *string {
	if !occurrence.RestOmitted {
		return nil
	}
	start := occurrence.Start.In(s.opts.Calendar.Location())
	if occurrence.Event.AllDay { // 全天的只有日期（存成那天的 0 点 UTC）
		start = occurrence.Start.UTC()
	}
	language := s.languageOf(ctx)
	note := s.texts.say(language, "calendar.listed_until", map[string]string{"title": occurrence.Event.Title,
		"date": start.Format(s.texts.say(language, "calendar.date_layout", nil))})
	return &note
}

// ListHolidays 实现 appapi.StrictServerInterface。按账号设的节假日国家（和告诉 haro 的是同一个）；不要日历开着。
func (s *Server) ListHolidays(ctx context.Context, request appapi.ListHolidaysRequestObject) (appapi.ListHolidaysResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Household == nil {
		return s.notImplemented(ctx), nil
	}
	from, to := request.Params.From.Time, request.Params.To.Time
	switch {
	case !to.After(from):
		return s.invalid(ctx, fieldIssue{parameter: "to", rule: "after", values: map[string]string{"other": "from"}}), nil
	case to.Sub(from) > maxOccurrenceSpan:
		return s.invalid(ctx, fieldIssue{parameter: "to", rule: "max_span",
			values: map[string]string{"other": "from", "limit": strconv.Itoa(int(maxOccurrenceSpan.Hours() / 24))}}), nil
	}
	country, days := s.opts.Household.Holidays(account.OwnerPerson, from, to)
	out := appapi.ListHolidays200JSONResponse{Days: []appapi.Holiday{}}
	if country != "" {
		out.Country = &country
	}
	for _, day := range days {
		name := day.Name // 没有译名的：节假日库里的名字
		if day.NameKey != "" {
			name = s.texts.say(s.languageOf(ctx), "holiday."+day.NameKey, nil)
		}
		out.Days = append(out.Days, appapi.Holiday{Date: openapi_types.Date{Time: day.Date}, Name: name, Substitute: day.Substitute})
	}
	return out, nil
}

// CreateEvent 实现 appapi.StrictServerInterface。
func (s *Server) CreateEvent(ctx context.Context, request appapi.CreateEventRequestObject) (appapi.CreateEventResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	event, err := s.opts.Calendar.Create(ctx, account.OwnerPerson, inputOf(ctx, *request.Body))
	if err != nil {
		return s.calendarProblem(ctx, "建日程", err), nil
	}
	return appapi.CreateEvent201JSONResponse(eventOf(event)), nil
}

// GetEvent 实现 appapi.StrictServerInterface。
func (s *Server) GetEvent(ctx context.Context, request appapi.GetEventRequestObject) (appapi.GetEventResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	event, err := s.opts.Calendar.Get(ctx, account.OwnerPerson, request.EventId)
	if err != nil {
		return s.calendarProblem(ctx, "读日程", err), nil
	}
	return appapi.GetEvent200JSONResponse(eventOf(event)), nil
}

// scopeOf 是改、删管到哪。
func scopeOf(kind *string, occurrence *time.Time) calendar.Scope {
	scope := calendar.Scope{Kind: deref(kind)}
	if occurrence != nil {
		scope.At = *occurrence
	}
	return scope
}

// UpdateEvent 实现 appapi.StrictServerInterface。
func (s *Server) UpdateEvent(ctx context.Context, request appapi.UpdateEventRequestObject) (appapi.UpdateEventResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	var kind *string
	if request.Params.Scope != nil {
		value := string(*request.Params.Scope)
		kind = &value
	}
	event, err := s.opts.Calendar.Update(ctx, account.OwnerPerson, request.EventId, inputOf(ctx, *request.Body),
		scopeOf(kind, request.Params.Occurrence))
	if err != nil {
		return s.calendarProblem(ctx, "改日程", err), nil
	}
	return appapi.UpdateEvent200JSONResponse(eventOf(event)), nil
}

// DeleteEvent 实现 appapi.StrictServerInterface。
func (s *Server) DeleteEvent(ctx context.Context, request appapi.DeleteEventRequestObject) (appapi.DeleteEventResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	var kind *string
	if request.Params.Scope != nil {
		value := string(*request.Params.Scope)
		kind = &value
	}
	if err := s.opts.Calendar.Delete(ctx, account.OwnerPerson, request.EventId, scopeOf(kind, request.Params.Occurrence)); err != nil {
		return s.calendarProblem(ctx, "删日程", err), nil
	}
	return appapi.DeleteEvent204Response{}, nil
}

// ListPhoneAlerts 实现 appapi.StrictServerInterface。
func (s *Server) ListPhoneAlerts(ctx context.Context, request appapi.ListPhoneAlertsRequestObject) (appapi.ListPhoneAlertsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	if time.Until(request.Params.Until) > maxAlertsAhead {
		return s.invalid(ctx, fieldIssue{parameter: "until", rule: "max_ahead",
			values: map[string]string{"limit": strconv.Itoa(int(maxAlertsAhead.Hours() / 24))}}), nil
	}
	alerts, err := s.opts.Calendar.PhoneAlerts(ctx, account.OwnerPerson, request.Params.Until)
	if err != nil {
		return s.calendarProblem(ctx, "读提醒", err), nil
	}
	out := appapi.ListPhoneAlerts200JSONResponse{}
	for _, alert := range alerts {
		event := alert.Occurrence.Event
		shown := appapi.PhoneAlert{Kind: phoneAlertEvent, EventId: event.ID, Title: event.Title, OccurrenceStart: alert.Occurrence.Start,
			At: alert.At, LeadSeconds: int(alert.Lead.Seconds()), Important: event.Important, TodoIds: []int64{}, TodoActions: []appapi.TodoAlertAction{}}
		if event.AlertTerminal { // 家里也会说这一次：同一个编号，在手机上点了「知道了」家里就不说了
			shown.OutreachId = &outreach.ReminderMessage(event.ID, alert.Lead, alert.At).ID
		}
		out = append(out, shown)
	}
	if s.opts.Todos != nil && slices.Contains(deref(request.Params.Include), phoneAlertTodo) {
		nags, err := s.todoAlerts(ctx, account.OwnerPerson, request.Params.Until)
		if err != nil {
			return s.internalError(ctx, "读要办的几次催", err), nil
		}
		out = append(out, nags...)
		slices.SortStableFunc(out, func(a, b appapi.PhoneAlert) int { return a.At.Compare(b.At) })
	}
	return out, nil
}

// ListCalendarSyncs 实现 appapi.StrictServerInterface。
func (s *Server) ListCalendarSyncs(ctx context.Context, _ appapi.ListCalendarSyncsRequestObject) (appapi.ListCalendarSyncsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	syncs, err := s.opts.Calendar.Syncs(ctx, account.OwnerPerson)
	if err != nil {
		return s.calendarProblem(ctx, "读同步", err), nil
	}
	out := appapi.ListCalendarSyncs200JSONResponse{}
	for _, sync := range syncs {
		out = append(out, appapi.CalendarSync{CalendarId: sync.Calendar, Name: sync.Name, SyncedAt: sync.SyncedAt})
	}
	return out, nil
}

// SyncCalendar 实现 appapi.StrictServerInterface。
func (s *Server) SyncCalendar(ctx context.Context, request appapi.SyncCalendarRequestObject) (appapi.SyncCalendarResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	events := make([]calendar.SyncedEvent, 0, len(request.Body.Events))
	for _, event := range request.Body.Events {
		events = append(events, calendar.SyncedEvent{ExternalID: event.ExternalId, Title: event.Title, Location: deref(event.Location),
			Notes: deref(event.Notes), Start: event.Start, End: event.End, AllDay: event.AllDay})
	}
	result, err := s.opts.Calendar.Sync(ctx, account.OwnerPerson, request.CalendarId, request.Body.Name, events)
	if err != nil {
		return s.calendarProblem(ctx, "同步系统日历", err), nil
	}
	return appapi.SyncCalendar200JSONResponse{Added: result.Added, Updated: result.Updated, Removed: result.Removed}, nil
}

// UnsyncCalendar 实现 appapi.StrictServerInterface。
func (s *Server) UnsyncCalendar(ctx context.Context, request appapi.UnsyncCalendarRequestObject) (appapi.UnsyncCalendarResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Calendar == nil {
		return s.notImplemented(ctx), nil
	}
	if err := s.opts.Calendar.Unsync(ctx, account.OwnerPerson, request.CalendarId); err != nil {
		return s.calendarProblem(ctx, "不再同步系统日历", err), nil
	}
	return appapi.UnsyncCalendar204Response{}, nil
}
