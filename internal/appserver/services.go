package appserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/servicealerts"
)

// 集群里的服务来找主人：谁有令牌、它们说的事。集群的事是管理员的，别人都回 403。

// Services 给集群里的服务发令牌（accounts.Store 实现）。
type Services interface {
	CreateServiceToken(ctx context.Context, createdBy, name, language string) (accounts.ServiceToken, string, error)
	ServiceTokens(ctx context.Context) ([]accounts.ServiceToken, error)
	RevokeServiceToken(ctx context.Context, id string) error
}

// ServiceAlerts 是集群里的服务说的事（servicealerts.Service 实现）。
type ServiceAlerts interface {
	Alerts(ctx context.Context, person string, query servicealerts.Query) ([]servicealerts.Alert, error)
	Alert(ctx context.Context, person string, id int64) (servicealerts.Alert, error)
	ToldLines(ctx context.Context, person, messageID, language string) ([]string, error)
	Words() servicealerts.Words
}

// servicesAdmin 是管理员来看这几页：不是管理员、没开入口时 denied 不为 nil。
func (s *Server) servicesAdmin(ctx context.Context) (admin accounts.Account, denied *problemReply) {
	if denied := s.adminOnly(ctx); denied != nil {
		return accounts.Account{}, denied
	}
	if s.opts.Services == nil || s.opts.ServiceAlerts == nil {
		reply := s.notImplemented(ctx)
		return accounts.Account{}, &reply
	}
	return s.me(ctx)
}

// hearsServices 判断现在这个账号有没有服务说的事（开着入口的管理员）。
func (s *Server) hearsServices(ctx context.Context) bool {
	_, denied := s.servicesAdmin(ctx)
	return denied == nil
}

func (s *Server) serviceText(ctx context.Context, key string, values map[string]string) string {
	return s.texts.say(s.languageOf(ctx), "service."+key, values)
}

// atText 是写好的一个时间。
func (s *Server) atText(ctx context.Context, at time.Time) string {
	return s.opts.Phrases.TimeText(s.languageOf(ctx), at, at, false)
}

func (s *Server) notifyingService(ctx context.Context, token accounts.ServiceToken) appapi.NotifyingService {
	out := appapi.NotifyingService{ServiceId: token.ID, Name: token.Name, Active: token.RevokedAt.IsZero(), CreatedAt: token.CreatedAt,
		LastUsedAt: timeOrNil(token.LastUsedAt), RevokedAt: timeOrNil(token.RevokedAt), LastUsedLabel: s.serviceText(ctx, "never_used", nil)}
	if !token.LastUsedAt.IsZero() {
		out.LastUsedLabel = s.serviceText(ctx, "last_used", map[string]string{"time": s.atText(ctx, token.LastUsedAt)})
	}
	if !out.Active {
		out.RevokedLabel = optional(s.serviceText(ctx, "revoked", map[string]string{"time": s.atText(ctx, token.RevokedAt)}))
	}
	return out
}

// ListNotifyingServices 实现 appapi.StrictServerInterface。
func (s *Server) ListNotifyingServices(ctx context.Context, _ appapi.ListNotifyingServicesRequestObject) (appapi.ListNotifyingServicesResponseObject, error) {
	if _, denied := s.servicesAdmin(ctx); denied != nil {
		return *denied, nil
	}
	tokens, err := s.opts.Services.ServiceTokens(ctx)
	if err != nil {
		return s.internalError(ctx, "读服务的令牌", err), nil
	}
	out := appapi.NotifyingServices{Services: []appapi.NotifyingService{}, NameMaxLength: accounts.MaxServiceNameRunes, Note: s.serviceText(ctx, "note", nil)}
	active := 0
	for _, token := range tokens {
		out.Services = append(out.Services, s.notifyingService(ctx, token))
		if token.RevokedAt.IsZero() {
			active++
		}
	}
	if out.CanCreate = active < accounts.MaxServiceTokens; !out.CanCreate {
		out.BlockedNote = optional(s.serviceText(ctx, "too_many", map[string]string{"limit": strconv.Itoa(accounts.MaxServiceTokens)}))
	}
	return appapi.ListNotifyingServices200JSONResponse(out), nil
}

// CreateNotifyingService 实现 appapi.StrictServerInterface。
func (s *Server) CreateNotifyingService(ctx context.Context, request appapi.CreateNotifyingServiceRequestObject) (appapi.CreateNotifyingServiceResponseObject, error) {
	admin, denied := s.servicesAdmin(ctx)
	if denied != nil {
		return *denied, nil
	}
	name := strings.TrimSpace(request.Body.Name)
	issued, secret, err := s.opts.Services.CreateServiceToken(ctx, admin.ID, name, s.languageOf(ctx))
	switch {
	case errors.Is(err, accounts.ErrServiceName):
		return s.invalid(ctx, fieldIssue{pointer: []string{"name"}, rule: "service_name", values: map[string]string{"limit": strconv.Itoa(accounts.MaxServiceNameRunes)}}), nil
	case errors.Is(err, accounts.ErrServiceNameTaken):
		return s.conflict(ctx, s.serviceText(ctx, "name_taken", map[string]string{"name": name})), nil
	case errors.Is(err, accounts.ErrTooManyServices):
		return s.conflict(ctx, s.serviceText(ctx, "too_many", map[string]string{"limit": strconv.Itoa(accounts.MaxServiceTokens)})), nil
	case err != nil:
		return s.internalError(ctx, "给服务发令牌", err), nil
	}
	s.logger.Info("管理员给服务发了令牌", "service", issued.ID, "name", issued.Name)
	return appapi.CreateNotifyingService201JSONResponse{Service: s.notifyingService(ctx, issued), Token: secret, Note: s.serviceText(ctx, "token_once", nil)}, nil
}

// RevokeNotifyingService 实现 appapi.StrictServerInterface。
func (s *Server) RevokeNotifyingService(ctx context.Context, request appapi.RevokeNotifyingServiceRequestObject) (appapi.RevokeNotifyingServiceResponseObject, error) {
	if _, denied := s.servicesAdmin(ctx); denied != nil {
		return *denied, nil
	}
	switch err := s.opts.Services.RevokeServiceToken(ctx, request.ServiceId); {
	case errors.Is(err, accounts.ErrServiceNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "作废服务的令牌", err), nil
	}
	s.logger.Info("管理员作废了服务的令牌", "service", request.ServiceId)
	return appapi.RevokeNotifyingService204Response{}, nil
}

// serviceAlertOf 是给 App 的一件；silenced 是令牌作废了的来源。
func (s *Server) serviceAlertOf(ctx context.Context, alert servicealerts.Alert, silenced map[string]bool) appapi.ServiceAlert {
	out := appapi.ServiceAlert{AlertId: alert.ID, ServiceName: alert.Source, State: string(alert.State), StateLabel: s.opts.ServiceAlerts.Words().State(s.languageOf(ctx), alert),
		Severity: string(alert.Severity), SeverityLabel: s.serviceText(ctx, "severity."+string(alert.Severity), nil), Title: alert.Title, Body: optional(alert.Body), Url: optional(alert.URL),
		StartedAt: timeOrNil(alert.StartedAt), RecoveredAt: timeOrNil(alert.RecoveredAt), LastReceivedAt: alert.ReceivedAt,
		LastReceivedLabel: s.serviceText(ctx, "last_received", map[string]string{"time": s.atText(ctx, alert.ReceivedAt)})}
	if address, err := url.Parse(alert.URL); err == nil {
		out.UrlHost = optional(address.Host)
	}
	var notes []string
	if alert.Occurrence > 1 {
		notes = append(notes, s.serviceText(ctx, "occurrence", map[string]string{"count": strconv.Itoa(alert.Occurrence)}))
	}
	if silenced[alert.Source] {
		notes = append(notes, s.serviceText(ctx, "silenced", map[string]string{"name": alert.Source}))
	}
	out.Note = optional(strings.Join(notes, "\n"))
	return out
}

// silencedServices 是令牌都作废了的来源（这几件里出现过的）。
func (s *Server) silencedServices(ctx context.Context, alerts []servicealerts.Alert) (map[string]bool, error) {
	tokens, err := s.opts.Services.ServiceTokens(ctx)
	if err != nil {
		return nil, err
	}
	silenced := map[string]bool{}
	for _, alert := range alerts {
		silenced[alert.Source] = true
	}
	for name := range silenced {
		for _, token := range tokens {
			if token.RevokedAt.IsZero() && strings.EqualFold(token.Name, name) {
				silenced[name] = false
			}
		}
	}
	return silenced, nil
}

// alertCursor 是翻页的位置（ServiceAlertPage.next_before）：「毫秒-编号」。
func alertCursor(cursor servicealerts.Cursor) string {
	return fmt.Sprintf("%d_%d_%d", cursor.Urgency, cursor.ChangedAt.UnixMilli(), cursor.ID)
}

func parseAlertCursor(text string) (servicealerts.Cursor, bool) {
	parts := strings.Split(text, "_")
	if len(parts) != 3 {
		return servicealerts.Cursor{}, false
	}
	urgency, errUrgency := strconv.Atoi(parts[0])
	changed, errAt := strconv.ParseInt(parts[1], 10, 64)
	number, errID := strconv.ParseInt(parts[2], 10, 64)
	if errors.Join(errUrgency, errAt, errID) != nil || number < 1 || urgency > servicealerts.MaxUrgency {
		return servicealerts.Cursor{}, false
	}
	return servicealerts.Cursor{Urgency: urgency, ChangedAt: time.UnixMilli(changed), ID: number}, true
}

// ListServiceAlerts 实现 appapi.StrictServerInterface。
func (s *Server) ListServiceAlerts(ctx context.Context, request appapi.ListServiceAlertsRequestObject) (appapi.ListServiceAlertsResponseObject, error) {
	admin, denied := s.servicesAdmin(ctx)
	if denied != nil {
		return *denied, nil
	}
	query := servicealerts.Query{State: servicealerts.State(deref(request.Params.State)), UrgentFirst: true, Limit: pageSize + 1} // 多取一件：看还有没有更早的
	if before := request.Params.Before; before != nil {
		cursor, ok := parseAlertCursor(*before)
		if !ok {
			return s.invalid(ctx, fieldIssue{parameter: "before", rule: "format"}), nil
		}
		query.Before = cursor
	}
	alerts, err := s.opts.ServiceAlerts.Alerts(ctx, admin.OwnerPerson, query)
	if err != nil {
		return s.internalError(ctx, "读服务说的事", err), nil
	}
	page := appapi.ServiceAlertPage{Items: []appapi.ServiceAlert{}}
	if len(alerts) > pageSize {
		alerts = alerts[:pageSize]
		page.NextBefore = new(alertCursor(servicealerts.CursorOf(alerts[pageSize-1])))
	}
	silenced, err := s.silencedServices(ctx, alerts)
	if err != nil {
		return s.internalError(ctx, "读服务的令牌", err), nil
	}
	for _, alert := range alerts {
		page.Items = append(page.Items, s.serviceAlertOf(ctx, alert, silenced))
	}
	return appapi.ListServiceAlerts200JSONResponse(page), nil
}

// GetServiceAlert 实现 appapi.StrictServerInterface。
func (s *Server) GetServiceAlert(ctx context.Context, request appapi.GetServiceAlertRequestObject) (appapi.GetServiceAlertResponseObject, error) {
	admin, denied := s.servicesAdmin(ctx)
	if denied != nil {
		return *denied, nil
	}
	alert, err := s.opts.ServiceAlerts.Alert(ctx, admin.OwnerPerson, request.AlertId)
	if errors.Is(err, servicealerts.ErrNotFound) {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	if err != nil {
		return s.internalError(ctx, "读服务说的事", err), nil
	}
	silenced, err := s.silencedServices(ctx, []servicealerts.Alert{alert})
	if err != nil {
		return s.internalError(ctx, "读服务的令牌", err), nil
	}
	return appapi.GetServiceAlert200JSONResponse(s.serviceAlertOf(ctx, alert, silenced)), nil
}
