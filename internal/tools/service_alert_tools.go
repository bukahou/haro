package tools

import (
	"context"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/servicealerts"
)

// ServiceAlertDesk 是看集群里的服务说的事要用的（servicealerts.Service 实现）。
type ServiceAlertDesk interface {
	Alerts(ctx context.Context, person string, query servicealerts.Query) ([]servicealerts.Alert, error)
	Alert(ctx context.Context, person string, id int64) (servicealerts.Alert, error)
	Words() servicealerts.Words
}

// ListServiceAlertsTool 是看集群里的服务说的事的工具：只给管理员本人（装配时 Toolbox.OfferOnlyTo），没认出是本人的那句也看不到。
const ListServiceAlertsTool = "list_service_alerts"

// 一次给模型几件、正文给多少字：一件件都给全的话很长，他多半只问最近的那件。定值
const (
	listedServiceAlerts = 10
	listedAlertBody     = 300
)

// ServiceAlertTools 是看集群里的服务说了什么：出了什么事、恢复了没有。字是对方写的，看过以后改和删都先问主人。
func ServiceAlertTools(desk ServiceAlertDesk, location *time.Location, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "service_alerts")
	return func(server *mcp.Server) {
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListServiceAlertsTool, Annotations: ReadOnly,
			Description: "看集群里的服务（例如监控）说的事：出了什么事、详细的、现在恢复了没有。主人接着问它说的那件（「具体怎么回事」「现在好了吗」），或者问集群、服务器有没有出事时用；" +
				"知道编号（系统附注里的 #12）就填 id，只看那一件、正文给全。只有服务自己说过的才在里面：一件没恢复的都没有，⛔ 不能说「一切正常」，照实说最近一次收到消息是什么时候。"}),
			func(ctx context.Context, in listServiceAlertsInput) (listServiceAlertsOutput, error) {
				person := brain.SpeakerFrom(ctx)
				if !brain.VoiceVerifiedFrom(ctx) {
					return listServiceAlertsOutput{}, brain.NoRetry(brain.ErrOwnerOnly)
				}
				var alerts []servicealerts.Alert
				bodyRunes := listedAlertBody
				if in.ID != 0 {
					alert, err := desk.Alert(ctx, person, in.ID)
					if err != nil {
						return listServiceAlertsOutput{}, brain.InvalidArguments(err)
					}
					alerts, bodyRunes = append(alerts, alert), 0
				} else {
					query := servicealerts.Query{Limit: listedServiceAlerts}
					if in.OpenOnly {
						query.State, query.UrgentFirst = servicealerts.StateOpen, true // 件数有上限：严重的不能漏
					}
					var err error
					if alerts, err = desk.Alerts(ctx, person, query); err != nil {
						return listServiceAlertsOutput{}, err
					}
				}
				out := listServiceAlertsOutput{Alerts: []serviceAlertJSON{}}
				for _, alert := range alerts {
					noteFromOutside(ctx, true)
					out.Alerts = append(out.Alerts, serviceAlertView(ctx, desk.Words(), alert, location, bodyRunes))
				}
				latest, err := desk.Alerts(ctx, person, servicealerts.Query{Limit: 1})
				switch {
				case err != nil:
					return listServiceAlertsOutput{}, err
				case len(latest) == 0:
					out.Note = "还没有收到过任何服务的消息：不知道集群好不好。"
				case in.ID == 0:
					out.Note = "最近有变化的一件是 " + latest[0].ReceivedAt.In(location).Format("1月2日 15:04") + " 收到的。没有新消息不等于没事。"
				}
				logger.Info("看服务说的事", "id", in.ID, "open_only", in.OpenOnly, "found", len(out.Alerts))
				return out, nil
			})
	}
}

type listServiceAlertsInput struct {
	ID       int64 `json:"id,omitempty" jsonschema:"只看这一件：它的编号"`
	OpenOnly bool  `json:"open_only,omitempty" jsonschema:"true = 只看还没恢复的；不填 = 最近的都看"`
}

type listServiceAlertsOutput struct {
	Alerts []serviceAlertJSON `json:"alerts"`
	Note   string             `json:"note,omitempty"`
}

// serviceAlertJSON 是交给模型的一件；title、body 是对方写的。
type serviceAlertJSON struct {
	ID         int64  `json:"id"`
	Service    string `json:"service"`
	State      string `json:"state"`
	Severity   string `json:"severity"`
	Title      string `json:"title"`
	Body       string `json:"body,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	ReceivedAt string `json:"last_received_at"`
	Times      int    `json:"times_today,omitempty"` // 一天里第几次了
	URL        string `json:"url,omitempty"`
}

func serviceAlertView(ctx context.Context, words servicealerts.Words, alert servicealerts.Alert, location *time.Location, bodyRunes int) serviceAlertJSON {
	view := serviceAlertJSON{ID: alert.ID, Service: alert.Source, State: words.State(brain.LanguageFrom(ctx), alert), Severity: string(alert.Severity), Title: alert.Title,
		Body: alert.Body, ReceivedAt: alert.ReceivedAt.In(location).Format(time.RFC3339), URL: alert.URL}
	if bodyRunes > 0 {
		view.Body = brain.HeadRunes(alert.Body, bodyRunes)
		if view.Body != alert.Body {
			view.Body += "……（没有给全，要看就填 id）"
		}
	}
	if !alert.StartedAt.IsZero() {
		view.StartedAt = alert.StartedAt.In(location).Format(time.RFC3339)
	}
	if alert.Occurrence > 1 {
		view.Times = alert.Occurrence
	}
	return view
}
