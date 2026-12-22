package main

import (
	"log/slog"
	"net/http"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// refuseBrowsers 挡住从浏览器发来的请求，套在终端用的入口（语音连接、登记终端、登记声纹）外面：这些入口在局域网里
// 不要求凭证，而家里的浏览器也在局域网里，外面的网页能让它替自己发请求（跨站的简单请求不预检；域名改指向局域网地址后
// Origin 和 Host 也一样）。浏览器一定带 Origin 或 Sec-Fetch-Site，脚本改不掉；终端是 Go 程序，两个都不带。
// App 和网页版走的接口不在这里。
func refuseBrowsers(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			logger.Warn("拒绝从浏览器发到终端入口的请求", "remote", r.RemoteAddr, "path", r.URL.Path, "origin", r.Header.Get("Origin"))
			writeEnrollmentError(w, http.StatusForbidden, realtimeproto.CodeUnsupportedFeature, "这个入口只给 haro 终端用，不收浏览器的请求")
			return
		}
		next.ServeHTTP(w, r)
	})
}
