package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 连接器、后台调查、记账的库打不开时只关掉那一块，别的照常；对话、记事（日程、提醒、要办的）、账号、花费的库打不开照旧不启动。

// featureLabels 是单独关掉的几块给人（和模型）看的名字。
var featureLabels = map[appapi.UnavailableFeature]string{
	appapi.UnavailableFeatureConnectors: "连接器（主人自己接的外部服务）",
	appapi.UnavailableFeatureResearch:   "后台调查",
	appapi.UnavailableFeatureExpenses:   "记账（记一笔、查账、小票）",
}

// closeIfUnreadable：err 是库文件打不开时关掉 feature 这一块、返回 nil（按没有这一块接着装配）；别的错（配置写错之类）原样返回，
// 照旧不启动。坏文件不动：还原要主人自己决定。
func (k *tooling) closeIfUnreadable(feature appapi.UnavailableFeature, err error, logger *slog.Logger) error {
	var unreadable *sqliteschema.OpenError
	if !errors.As(err, &unreadable) {
		return err
	}
	k.closed = append(k.closed, feature)
	label := featureLabels[feature]
	k.briefers = append(k.briefers, brain.BriefLines(func(string) []string {
		return []string{label + "现在用不了：存它的数据库打不开，要管理员在服务端还原。主人要用它时照实说，别的功能照常。"}
	}))
	logger.Error("库打不开：只关掉这一块，别的照常", append([]any{"feature", feature, "label", label, "err", err}, restoreHint(unreadable.Path)...)...)
	return nil
}

// restoreHint 是库打不开时写进日志的：哪个文件、有哪些备份、怎么还原。
func restoreHint(path string) []any {
	backups, err := sqliteschema.Backups(path)
	if err != nil {
		return []any{"db", path, "backups_err", err}
	}
	paths := make([]string, len(backups))
	for i, backup := range backups {
		paths[i] = backup.Path
	}
	return []any{"db", path, "backups", paths,
		"restore", fmt.Sprintf("停下服务端，再跑 haro-server -restore-db %s -from <一份备份>（步骤见 docs/architecture.md）", path)}
}

// closedData 是关掉的那一块里按人存的数据：现在删不了，但还在库文件里。彻底删账号时如实报错，账号留着，等库好了再删。
type closedData struct{ feature appapi.UnavailableFeature }

var _ accounts.PersonData = closedData{}

// ErasePerson 实现 accounts.PersonData。
func (d closedData) ErasePerson(context.Context, string) error {
	return fmt.Errorf("%s的库打不开，里面的数据还没删: %w", featureLabels[d.feature], accounts.ErrPlaceClosed)
}
