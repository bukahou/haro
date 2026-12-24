// Package catchup 做启动时的补做：上次停下时没了结的收好、旧版本留下的补齐。这些做不成（盘满了、文件动不了）时服务照样要起来。
package catchup

import (
	"context"
	"log/slog"
	"time"
)

// retryEvery：没做成的隔多久再来。定值
const retryEvery = 10 * time.Minute

// Do 做一次 what。没做成只记错误，后台隔一阵再来，直到做成或者 ctx 结束。
// ⛔ do 只能动启动以前留下的：再来的时候，新的已经在做了。
func Do(ctx context.Context, logger *slog.Logger, what string, do func(ctx context.Context) error) {
	attempt := func() bool {
		err := do(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Error("启动时的补做没做成：不耽误启动，过一会儿再试", "what", what, "err", err)
		}
		return err == nil || ctx.Err() != nil
	}
	if attempt() {
		return
	}
	go func() {
		ticker := time.NewTicker(retryEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if attempt() {
					return
				}
			}
		}
	}()
}
