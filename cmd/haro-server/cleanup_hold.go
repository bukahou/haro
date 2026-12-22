package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// heldCleanup：系统时间看着不对时，启动后这么久以内不做按时间删东西的清理（到期的账号、久不连接的匿名终端、过期的小票和令牌）。
// 定值：够主人看到日志、把时间校正过来；真是停了这么多天的话，也只是晚几天清
const heldCleanup = 3 * 24 * time.Hour

// cleanupHold 是启动后要等多久才开始按时间清理：平常不用等。所有库都已经 sqliteschema.LongIdle 没写过时，多半是系统时间跳到了以后
// （也可能真的停了这么久）：先等 heldCleanup，不然没到期的会提前删掉。在打开库之前算（打开会写库）。
func cleanupHold(settings config.ServerSettings, now time.Time, logger *slog.Logger) time.Duration {
	var latest time.Time
	for _, file := range databaseFiles(settings) {
		if written := sqliteschema.LastWritten(file.path); written.After(latest) {
			latest = written
		}
	}
	if latest.IsZero() || now.Sub(latest) <= sqliteschema.LongIdle {
		return 0
	}
	logger.Warn("系统时间比上次写库晚很多天：先不做按时间删东西的清理。时间不对就校正后重启；真是停了这么久就不用管",
		"now", now, "last_written", latest, "idle_days", int(now.Sub(latest).Hours()/24), "held_for", heldCleanup)
	return heldCleanup
}

// heldFor 等 hold 再跑 loop；等的时候 ctx 结束了就不跑。
func heldFor(ctx context.Context, hold time.Duration, loop func()) {
	if hold > 0 {
		timer := time.NewTimer(hold)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
	loop()
}
