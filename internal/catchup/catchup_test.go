package catchup

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 没做成的写进日志、隔一阵再来，做成了就停；停机时不再来、不报错。
func TestDoRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log strings.Builder
		logger := slog.New(slog.NewTextHandler(&log, nil))
		tries := 0
		Do(t.Context(), logger, "收好", func(context.Context) error {
			if tries++; tries < 3 {
				return errors.New("盘满了")
			}
			return nil
		})
		if tries != 1 || !strings.Contains(log.String(), "盘满了") {
			t.Fatalf("先做一次，不等：%d %s", tries, log.String())
		}
		time.Sleep(5*retryEvery + time.Second)
		if tries != 3 {
			t.Errorf("做成了就停：%d 次", tries)
		}

		ctx, stop := context.WithCancel(t.Context())
		tries = 0
		Do(ctx, logger, "收好", func(context.Context) error { tries++; return errors.New("还是不行") })
		stop()
		synctest.Wait()
		time.Sleep(2 * retryEvery)
		if tries != 1 {
			t.Errorf("停机以后不再来：%d 次", tries)
		}
	})
}
