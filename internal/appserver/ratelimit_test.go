package appserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// 同一段 IPv6（/64）里换地址算同一个来源；不同的段、IPv4 各算各的；映射成 IPv6 的 IPv4 和原来的是同一个。
func TestRateLimitSources(t *testing.T) {
	from := func(ip string) string {
		request := httptest.NewRequest("GET", "/", nil)
		request.Header.Set("CF-Connecting-IP", ip)
		return clientIP(request)
	}
	if a, b := from("2001:db8:0:1::1"), from("2001:db8:0:1:ffff::2"); a != b {
		t.Errorf("同一个 /64：%s 和 %s 应是同一个来源", a, b)
	}
	if a, b := from("2001:db8:0:1::1"), from("2001:db8:0:2::1"); a == b {
		t.Errorf("不同的 /64 都成了 %s", a)
	}
	if a, b := from("203.0.113.7"), from("::ffff:203.0.113.7"); a != "203.0.113.7" || b != a {
		t.Errorf("IPv4：%s、%s", a, b)
	}
	request := httptest.NewRequest("GET", "/", nil) // 不经 Cloudflare：连接的地址
	request.RemoteAddr = "[2001:db8:0:1::9]:5000"
	if got := clientIP(request); got != from("2001:db8:0:1::1") {
		t.Errorf("连接的地址：%s", got)
	}
}

// 登录、刷新用严的一档，用完是 429、写明过几秒再来；别的来源、别的接口不受影响。
func TestRateLimitTiers(t *testing.T) {
	limiter := newRateLimiter(t.Context())
	handler := limiter.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), &Server{texts: mustTexts(t)})
	send := func(path, ip string) *httptest.ResponseRecorder {
		request := httptest.NewRequest("POST", PathPrefix+path, nil)
		request.Header.Set("CF-Connecting-IP", ip)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	passed := 0
	for send("auth/refresh", "203.0.113.7").Code == http.StatusOK {
		passed++
	}
	if passed != strictPerMinute/2 {
		t.Errorf("一下子放过了 %d 次", passed)
	}
	if refused := send("auth/refresh", "203.0.113.7"); refused.Code != http.StatusTooManyRequests || refused.Header().Get("Retry-After") != "6" {
		t.Errorf("%d %q", refused.Code, refused.Header().Get("Retry-After"))
	}
	if send("auth/refresh", "203.0.113.8").Code != http.StatusOK || send("me", "203.0.113.7").Code != http.StatusOK {
		t.Error("别的来源、别的接口不受影响")
	}
}

func mustTexts(t *testing.T) *texts {
	t.Helper()
	loaded, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}
