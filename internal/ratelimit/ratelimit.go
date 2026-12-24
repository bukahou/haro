// Package ratelimit 按来源限流：令牌桶（golang.org/x/time/rate），记着的来源有上限。App 的接口（internal/appserver）和集群内的通知入口（internal/notifyserver）共用。
package ratelimit

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	idleAfter  = 10 * time.Minute
	maxSources = 4096 // 记着的来源最多这么多（满了先清掉闲着的，还是满的就丢最久没来的那个）
)

type entry struct {
	limiter *rate.Limiter
	seen    time.Time
}

// Limiter 记着每个来源还能请求几次。
type Limiter struct {
	mu      sync.Mutex
	sources map[string]*entry
}

// NewLimiter 建好，在后台清掉闲着的来源，随 ctx 结束。
func NewLimiter(ctx context.Context) *Limiter {
	limiter := &Limiter{sources: map[string]*entry{}}
	go limiter.sweep(ctx)
	return limiter
}

// Allow 判断这个来源（key，可以加上是哪一档）现在能不能再请求一次。
func (l *Limiter) Allow(key string, perMinute int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	source, ok := l.sources[key]
	if !ok {
		if len(l.sources) >= maxSources { // 只在要加新来源时才腾地方：认得的来源不用等扫一遍表
			l.makeRoom(now)
		}
		// 一分钟的额度平均放出；允许一下子连着来半分钟的量（登录完紧接着刷新这类）
		source = &entry{limiter: rate.NewLimiter(rate.Limit(float64(perMinute)/60), max(perMinute/2, 1))}
		l.sources[key] = source
	}
	source.seen = now
	return source.limiter.Allow()
}

// RetryAfter 是超过以后过几秒再来有用。
func RetryAfter(perMinute int) int { return max(60/perMinute, 1) }

func (l *Limiter) dropIdle(now time.Time) {
	for key, source := range l.sources {
		if now.Sub(source.seen) > idleAfter {
			delete(l.sources, key)
		}
	}
}

// makeRoom 给一个新来源腾出位置：清掉闲着的；还是满的，丢掉最久没来的那个。
func (l *Limiter) makeRoom(now time.Time) {
	l.dropIdle(now)
	if len(l.sources) < maxSources {
		return
	}
	oldest, seen := "", now
	for key, source := range l.sources {
		if oldest == "" || source.seen.Before(seen) {
			oldest, seen = key, source.seen
		}
	}
	delete(l.sources, oldest)
}

func (l *Limiter) sweep(ctx context.Context) {
	ticker := time.NewTicker(idleAfter)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			l.mu.Lock()
			l.dropIdle(now)
			l.mu.Unlock()
		}
	}
}
