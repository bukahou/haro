package main

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/tools"
)

// 只有说不准做没做成的才算「不知道」，别的都是确定没发出去、写得出为什么。
func TestWhyMailWasNotSent(t *testing.T) {
	if notSent(nil) != nil {
		t.Error("发出去了")
	}
	if err := fmt.Errorf("断了：%w", brain.ErrOutcomeUnknown); notSent(err) != err {
		t.Error("不知道的原样交回")
	}
	for want, err := range map[outgoingmail.Reason]error{
		outgoingmail.ReasonReconnect:   &connectors.ReauthorizeError{Service: "谷歌邮箱"},
		outgoingmail.ReasonNeedsAccess: connectors.ErrNoSendAccess,
		outgoingmail.ReasonNotAttached: fmt.Errorf("x：%w", connectors.ErrNotAttached),
		outgoingmail.ReasonRefused:     &tools.ToolError{},
		outgoingmail.ReasonUnreachable: errors.New("连不上"),
	} {
		var failed *outgoingmail.NotSentError
		if got := notSent(err); !errors.As(got, &failed) || failed.Reason != want || !errors.Is(got, err) {
			t.Errorf("%v：%v，应是 %s", err, got, want)
		}
	}
}

// 关掉「替主人发」以后，以前留下的还管：彻底删账号时一起删；不给工具、不给接口。
func TestMailStoreOutlivesTheSwitch(t *testing.T) {
	settings := config.ServerSettings{}
	settings.ConnectorKey, settings.ConnectorsDB, settings.ConfirmationTimeout = "k", filepath.Join(t.TempDir(), "connectors.db"), 10*time.Minute
	settings.ConnectorGmailClientID = "id"
	for _, on := range []bool{true, false} {
		settings.ConnectorGmailSend = on
		kit := tooling{}
		if err := openMail(t.Context(), settings, &kit, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		if kit.mail == nil || kit.sendsMail != on || len(kit.personData) != 1 || kit.personData[0].Name != dataMail {
			t.Errorf("开关 %v：%+v", on, kit)
		}
		_ = kit.mail.Close()
	}
	settings.ConnectorKey = ""
	kit := tooling{}
	if err := openMail(t.Context(), settings, &kit, slog.New(slog.DiscardHandler)); err != nil || kit.mail != nil || kit.sendsMail {
		t.Errorf("连接器没开：%v %+v", err, kit.mail)
	}
}
