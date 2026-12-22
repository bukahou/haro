package main

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

// 系统时间比上次写库晚很多天（多半是时间不对）：启动后先不做按时间删东西的清理；最近写过的、全新安装的照常。
func TestCleanupIsHeldWhenClockLooksWrong(t *testing.T) {
	settings := databaseSettings(t.TempDir())
	now := time.Now()
	if hold := cleanupHold(settings, now, slog.New(slog.DiscardHandler)); hold != 0 {
		t.Errorf("全新安装：%v", hold)
	}
	createDatabases(t, settings)
	if hold := cleanupHold(settings, now, slog.New(slog.DiscardHandler)); hold != 0 {
		t.Errorf("刚写过：%v", hold)
	}
	long := now.Add(-sqliteschema.LongIdle - time.Hour)
	for _, file := range databaseFiles(settings) {
		if err := os.Chtimes(file.path, long, long); err != nil {
			t.Fatal(err)
		}
	}
	if hold := cleanupHold(settings, now, slog.New(slog.DiscardHandler)); hold <= 0 {
		t.Error("都很多天没写过：应先不清理")
	}
	if err := os.Chtimes(settings.UsageDB, now, now); err != nil { // 只要有一个库最近写过，时间就是对的
		t.Fatal(err)
	}
	if hold := cleanupHold(settings, now, slog.New(slog.DiscardHandler)); hold != 0 {
		t.Errorf("有一个最近写过：%v", hold)
	}
}

// 等的时候关停：不再开始清理。
func TestHeldLoopStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	heldFor(ctx, time.Hour, func() { t.Error("还没等到，不该开始") })
	started := false
	heldFor(t.Context(), 0, func() { started = true })
	if !started {
		t.Error("不用等的应马上开始")
	}
}
