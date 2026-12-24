package appserver

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/ratelimit"
)

// 限流：按来源 IP（internal/ratelimit）。登录、刷新这类公网上能反复试探的接口用严的一档，其余用宽的一档。
const (
	strictPerMinute = 10  // 登录、刷新、登出、配对：每个来源每分钟
	normalPerMinute = 240 // 其余接口：每个来源每分钟
	ipv6SourceBits  = 64  // IPv6 按 /64 算一个来源：一条宽带分到的就是一整段，按单个地址算等于不限
)

// strictPaths 是用严的一档的路径（前缀）。
var strictPaths = []string{PathPrefix + "auth/", PathPrefix + "terminals/pair"}

// rateLimiter 给接口套上限流。
type rateLimiter struct{ *ratelimit.Limiter }

func newRateLimiter(ctx context.Context) rateLimiter { return rateLimiter{ratelimit.NewLimiter(ctx)} }

// wrap 给接口套上限流：超过时回 429 + Retry-After。
func (l rateLimiter) wrap(next http.Handler, server *Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perMinute, tier := normalPerMinute, "normal"
		for _, prefix := range strictPaths {
			if strings.HasPrefix(r.URL.Path, prefix) {
				perMinute, tier = strictPerMinute, "strict"
			}
		}
		if !l.Allow(tier+"|"+clientIP(r), perMinute) {
			w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfter(perMinute)))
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
