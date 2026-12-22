package appserver

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bukahou/haro/internal/appapi"
)

// 限流：按来源 IP，令牌桶（golang.org/x/time/rate）。登录、刷新这类公网上能反复试探的接口用严的一档，其余用宽的一档。
const (
	strictPerMinute = 10  // 登录、刷新、登出、配对：每个来源每分钟
	normalPerMinute = 240 // 其余接口：每个来源每分钟
	limiterIdle     = 10 * time.Minute
	limiterMaxKeys  = 4096 // 记着的来源最多这么多（满了先清掉闲着的，还是满的就丢最久没来的那个）
	ipv6SourceBits  = 64   // IPv6 按 /64 算一个来源：一条宽带分到的就是一整段，按单个地址算等于不限
)

// strictPaths 是用严的一档的路径（前缀）。
var strictPaths = []string{PathPrefix + "auth/", PathPrefix + "terminals/pair"}

type limitEntry struct {
	limiter *rate.Limiter
	seen    time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	entries map[string]*limitEntry
}

func newRateLimiter(ctx context.Context) *rateLimiter {
	limiter := &rateLimiter{entries: map[string]*limitEntry{}}
	go limiter.sweep(ctx)
	return limiter
}

// allow 判断这个来源（加上是哪一档）现在能不能再请求一次。
func (l *rateLimiter) allow(key string, perMinute int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	entry, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= limiterMaxKeys { // 只在要加新来源时才腾地方：认得的来源不用等扫一遍表
			l.makeRoom(now)
		}
		// 一分钟的额度平均放出；允许一下子连着来半分钟的量（登录完紧接着刷新这类）
		entry = &limitEntry{limiter: rate.NewLimiter(rate.Limit(float64(perMinute)/60), max(perMinute/2, 1))}
		l.entries[key] = entry
	}
	entry.seen = now
	return entry.limiter.Allow()
}

func (l *rateLimiter) dropIdle(now time.Time) {
	for key, entry := range l.entries {
		if now.Sub(entry.seen) > limiterIdle {
			delete(l.entries, key)
		}
	}
}

// makeRoom 给一个新来源腾出位置：清掉闲着的；还是满的，丢掉最久没来的那个。
func (l *rateLimiter) makeRoom(now time.Time) {
	l.dropIdle(now)
	if len(l.entries) < limiterMaxKeys {
		return
	}
	oldest, seen := "", now
	for key, entry := range l.entries {
		if oldest == "" || entry.seen.Before(seen) {
			oldest, seen = key, entry.seen
		}
	}
	delete(l.entries, oldest)
}

func (l *rateLimiter) sweep(ctx context.Context) {
	ticker := time.NewTicker(limiterIdle)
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

// wrap 给接口套上限流：超过时回 429 + Retry-After。
func (l *rateLimiter) wrap(next http.Handler, server *Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perMinute, tier := normalPerMinute, "normal"
		for _, prefix := range strictPaths {
			if strings.HasPrefix(r.URL.Path, prefix) {
				perMinute, tier = strictPerMinute, "strict"
			}
		}
		if !l.allow(tier+"|"+clientIP(r), perMinute) {
			w.Header().Set("Retry-After", strconv.Itoa(max(60/perMinute, 1)))
			server.writeProblem(w, r, http.StatusTooManyRequests, appapi.ErrorCodeRateLimited, nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientIP 是请求的来源：经 Cloudflare 进来的取它给的 CF-Connecting-IP（隧道之后看到的都是隧道的地址），
// 否则取连接的地址。IPv6 只留前 ipv6SourceBits 位。
func clientIP(r *http.Request) string {
	address, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("CF-Connecting-IP")))
	if err != nil {
		connection, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return r.RemoteAddr
		}
		address = connection.Addr()
	}
	address = address.Unmap().WithZone("")
	if address.Is6() {
		if source, err := address.Prefix(ipv6SourceBits); err == nil {
			return source.String()
		}
	}
	return address.String()
}
