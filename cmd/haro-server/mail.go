package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/mailbox"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/tools"
)

// openMail 打开替主人发邮件，放进 kit：用每个人自己接的谷歌邮箱（连接器之后才打开，用到时再取）。和连接器同一个库文件：它打不开时一起单独关掉。
// HARO_CONNECTOR_GMAIL_SEND 关着时库照样打开：以前开过的时候留下的，彻底删账号要一起删，没发出去的到期照样清。
func openMail(ctx context.Context, settings config.ServerSettings, kit *tooling, logger *slog.Logger) error {
	if !settings.ConnectorsEnabled() {
		return nil
	}
	store, err := outgoingmail.OpenStore(ctx, settings.ConnectorsDB)
	if err := kit.closeIfUnreadable(appapi.UnavailableFeatureConnectors, err, logger); err != nil || store == nil {
		return err
	}
	kit.mail, err = outgoingmail.NewService(ctx, store, outgoingmail.Options{Mailer: gmailSender(kit), AskedTTL: settings.ConfirmationTimeout, Location: time.Local, Logger: logger})
	if err != nil {
		return errors.Join(err, store.Close())
	}
	kit.personData = append(kit.personData, accounts.NamedData{Name: dataMail, Data: kit.mail})
	if kit.sendsMail = settings.SendsMail(); !kit.sendsMail {
		return nil
	}
	logger.Info("替主人发邮件：haro 只起草，主人在 App 里点了才发", "daily_limit", outgoingmail.DailyLimit)
	return nil
}

// gmailSender 用这个人接的谷歌邮箱读原信、发信。
func gmailSender(kit *tooling) mailbox.GmailSender {
	return mailbox.GmailSender{
		Read: func(ctx context.Context, person, tool string, arguments map[string]any) (string, error) {
			return readGmail(ctx, kit.connectors, person, tool, arguments)
		},
		CanSend: func(ctx context.Context, person string) error {
			if kit.connectors == nil {
				return &outgoingmail.NotSentError{Reason: outgoingmail.ReasonNotAttached, Err: errConnectorsClosed}
			}
			return notSent(kit.connectors.CanSend(ctx, person, connectors.PresetGmail))
		},
		SendMessage: func(ctx context.Context, person string, arguments map[string]any) (string, error) {
			if kit.connectors == nil {
				return "", &outgoingmail.NotSentError{Reason: outgoingmail.ReasonNotAttached, Err: errConnectorsClosed}
			}
			text, err := kit.connectors.SendApproved(ctx, person, connectors.PresetGmail, arguments)
			return text, notSent(err)
		},
	}
}

// notSent 把连接器的错误换成发邮件的几种。只有不知道做没做成的原样交回，别的都是确定没发出去（见 connectors.Service.SendApproved）。
func notSent(err error) error {
	if err == nil || errors.Is(err, brain.ErrOutcomeUnknown) {
		return err
	}
	var expired *connectors.ReauthorizeError
	var refused *tools.ToolError
	reason := outgoingmail.ReasonUnreachable
	switch {
	case errors.As(err, &expired):
		reason = outgoingmail.ReasonReconnect
	case errors.Is(err, connectors.ErrNoSendAccess):
		reason = outgoingmail.ReasonNeedsAccess
	case errors.Is(err, connectors.ErrNotAttached), errors.Is(err, connectors.ErrSendingOff):
		reason = outgoingmail.ReasonNotAttached
	case errors.As(err, &refused):
		reason = outgoingmail.ReasonRefused
	}
	return &outgoingmail.NotSentError{Reason: reason, Err: err}
}

// offerMail 让发邮件的工具只给接了谷歌邮箱的人（没同意发信、授权过期的也给：用的时候告诉主人要重新接入）。
func offerMail(box *tools.Toolbox, kit *tooling) error {
	attached := func(person string) bool {
		if kit.connectors == nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := kit.connectors.CanSend(ctx, person, connectors.PresetGmail)
		var expired *connectors.ReauthorizeError
		return err == nil || errors.Is(err, connectors.ErrNoSendAccess) || errors.As(err, &expired)
	}
	for _, tool := range tools.MailToolNames {
		if err := box.OfferOnlyTo(tool, attached); err != nil {
			return err
		}
	}
	return nil
}
