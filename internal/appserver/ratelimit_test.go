package appserver

import (
	"fmt"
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

// 记着的来源有上限：满了丢最久没来的，刚来过的还在（额度不会因此重新算）。
func TestRateLimiterKeepsABoundedTable(t *testing.T) {
	limiter := newRateLimiter(t.Context())
	used := 0
	handler := limiter.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { used++ }), &Server{texts: mustTexts(t)})
	refresh := func(ip string) int {
		request := httptest.NewRequest("POST", PathPrefix+"auth/refresh", nil)
		request.Header.Set("CF-Connecting-IP", ip)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}
	for refresh("203.0.113.7") == http.StatusOK { // 用完这个来源的额度
	}
	for i := range limiterMaxKeys + 200 {
		refresh(fmt.Sprintf("2001:db8:%x:%x::1", i>>16, i&0xffff))
		if i%1000 == 0 {
			refresh("203.0.113.7") // 一直在来
		}
	}
	if len(limiter.entries) > limiterMaxKeys {
		t.Errorf("记着 %d 个来源，上限是 %d", len(limiter.entries), limiterMaxKeys)
	}
	if status := refresh("203.0.113.7"); status != http.StatusTooManyRequests {
		t.Errorf("一直在来的来源被挤掉、额度重新算了：%d", status)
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
