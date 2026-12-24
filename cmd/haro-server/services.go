package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/notifyserver"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/servicealerts"
	"github.com/bukahou/haro/internal/tools"
)

// 集群里的服务来找主人（HARO_NOTIFY_LISTEN 设了才开）：收进来的入口、说的事、告诉管理员。

// openServiceAlerts 建好集群里的服务说的事，放进 kit；接上主对话以后才告诉他（startServiceAlerts）。没开入口时什么都不做。
func openServiceAlerts(ctx context.Context, settings config.ServerSettings, deps services, kit *tooling, logger *slog.Logger, shutdown *shutdownSteps) error {
	if settings.NotifyListen == "" || deps.accounts.store == nil {
		logger.Info("集群内的通知入口：没设 HARO_NOTIFY_LISTEN，不开")
		return nil
	}
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return err
	}
	store, err := servicealerts.OpenStore(ctx, settings.AccountsDB)
	if err != nil {
		return err
	}
	admin := deps.accounts.admin
	kit.services = servicealerts.NewService(servicealerts.Options{Store: store, Reach: kit.reach, Sources: deps.accounts.store, Owner: admin.OwnerPerson, Phrases: phrases,
		Tool: tools.ListServiceAlertsTool, Logger: logger})
	shutdown.add("集群里的服务说的事", kit.services.Close)
	kit.preferences.OfferTo(outreach.KindService, func(accountID string) bool { return admin.ID != "" && accountID == admin.ID })
	kit.personData = append(kit.personData, accounts.NamedData{Name: dataServiceAlerts, Data: kit.services})
	return nil
}

// startServiceAlerts 接上主对话以后开始告诉他，每天清一次放够了的。关停时在「找主人」之前停下。没开时什么都不做。
func startServiceAlerts(ctx context.Context, hold time.Duration, kit tooling, shutdown *shutdownSteps) {
	if kit.services == nil {
		return
	}
	shutdown.background("告诉他服务说的事", func() { kit.services.Run(ctx) })
	shutdown.background("清服务说过的事", func() { heldFor(ctx, hold, func() { kit.services.Clean(ctx) }) })
}

// buildNotifyEntrance 建集群内的通知入口；没开时返回 nil。
func buildNotifyEntrance(ctx context.Context, settings config.ServerSettings, deps services, kit tooling, logger *slog.Logger) (http.Handler, error) {
	if kit.services == nil {
		return nil, nil
	}
	return notifyserver.NewHandler(ctx, notifyserver.Options{Callers: issuedTokens{deps.accounts.store}, Desk: kit.services, Logger: logger})
}

// issuedTokens 照 haro 自己发的令牌认出是哪个来源（过渡做法：akasha 能发机器凭证以后换掉这一处）。
type issuedTokens struct{ store *accounts.Store }

func (t issuedTokens) AuthenticateCaller(ctx context.Context, token string) (notifyserver.Caller, error) {
	issued, err := t.store.AuthenticateService(ctx, token)
	if errors.Is(err, accounts.ErrServiceNotAllowed) {
		return notifyserver.Caller{}, notifyserver.ErrNotAllowed
	}
	return notifyserver.Caller{Name: issued.Name, Language: issued.Language}, err
}
