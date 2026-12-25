package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/retention"
)

// 一句都没说过、建了满一天（chat.EmptyKept）的对话彻底删掉，连同没发出去的图片、文件：里面什么都没有，不先收起来。
// 和别的彻底删一样：升到会清的程序以后头三天只数不删（自己等自己的，见 retention），系统时间看着不对时先等一阵（cleanupHold）。

// emptyClearedEvery：多久清一次：满一天的一小时以内就没了，和没发出去的图片一样。定值
const emptyClearedEvery = time.Hour

// emptyThreads 是清空的对话要的几样。
type emptyThreads struct {
	kept   *retention.Window
	store  *conversationstore.SQLiteStore
	chat   *chat.Service
	logger *slog.Logger
}

// startEmptyThreadCleanup 在后台清，随 ctx 结束。
func startEmptyThreadCleanup(ctx context.Context, deps services, conversations *chat.Service, logger *slog.Logger, shutdown *shutdownSteps) {
	empties := emptyThreads{kept: retention.NewWindow(chat.EmptyKept, retention.FirstWait, time.Now), store: deps.conversations, chat: conversations,
		logger: logger.With("component", "empty-threads")}
	shutdown.background("清一句都没说过的对话", func() {
		heldFor(ctx, deps.cleanupHold, func() {
			for {
				next, err := empties.round(ctx)
				if err != nil && ctx.Err() == nil {
					empties.logger.Error("清一句都没说过的对话出错（下次再清）", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(next):
				}
			}
		})
	})
}

// round 做一轮，返回多久以后再来：头三天每天数一遍写进日志，之后每小时清一次。
func (e emptyThreads) round(ctx context.Context) (next time.Duration, err error) {
	left, err := e.kept.Count(ctx, retention.PlaceFunc(e.store.WaitedToClearEmpty))
	if err != nil {
		return emptyClearedEvery, err
	}
	if left > 0 {
		full, err := e.store.FullEmptyThreads(ctx, e.kept.FullBefore())
		if err != nil {
			return emptyClearedEvery, err
		}
		attributes := []any{"left", left.Round(time.Minute), "threads", full.Count}
		if !full.Oldest.IsZero() {
			attributes = append(attributes, "oldest", full.Oldest.Format(time.DateOnly))
		}
		e.logger.Info("第一次清一句都没说过的对话之前先等几天：到时候清掉这些", attributes...)
		return min(purgeInterval, left), nil
	}
	cleared, err := e.chat.ClearEmpty(ctx, e.kept.ExpiredBefore())
	if cleared > 0 {
		e.logger.Info("清掉一句都没说过、满一天的对话", "threads", cleared)
	}
	return emptyClearedEvery, err
}
