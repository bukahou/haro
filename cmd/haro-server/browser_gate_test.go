package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brainserver"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/readiness"
	"github.com/bukahou/haro/internal/realtimeproto"
)

type silentSession struct{ brainserver.Session }

func (silentSession) Events() <-chan realtimeproto.ServerEvent { return nil }
func (silentSession) Close() error                             { return nil }

// 局域网的入口：浏览器发来的一律拒绝（跨站的 POST、改了域名指向后 Origin 和 Host 一样的 WebSocket），终端的照旧；
// App 的接口不受影响（网页版从浏览器调它）。
func TestTerminalEntrancesRefuseBrowsers(t *testing.T) {
	enrolled := 0
	asr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		enrolled++
		_ = json.NewEncoder(w).Encode(realtimeproto.VoiceprintEnrollmentResult{})
	}))
	t.Cleanup(asr.Close)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := accounts.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	app := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	handler, err := brainHandler(config.ServerSettings{ASRURL: asr.URL}, func(brainserver.Terminal) brainserver.Session { return silentSession{} },
		readiness.NewMonitor(nil, time.Minute, time.Second, quiet),
		entrypoints{online: brainserver.NewOnlineTerminals(), app: app, accounts: store}, quiet, false)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	send := func(method, path string, headers map[string]string) int {
		request, err := http.NewRequest(method, server.URL+path, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	voiceprint := realtimeproto.VoiceprintPath + "owner"
	for name, headers := range map[string]map[string]string{
		"跨站":         {"Origin": "https://page.example", "Content-Type": "text/plain"},
		"只带 Fetch 头": {"Sec-Fetch-Site": "cross-site"},
		"同源":         {"Origin": server.URL, "Sec-Fetch-Site": "same-origin"},
	} {
		for _, path := range []string{voiceprint, realtimeproto.RegistrationPath} {
			if status := send("POST", path, headers); status != http.StatusForbidden {
				t.Errorf("%s 的 POST %s：%d（应 403）", name, path, status)
			}
		}
	}
	if enrolled != 0 {
		t.Errorf("浏览器的请求转给了 haro-asr %d 次", enrolled)
	}
	if status := send("POST", voiceprint, nil); status != http.StatusOK || enrolled != 1 {
		t.Errorf("终端登记声纹：%d，转了 %d 次", status, enrolled)
	}
	if status := send("GET", "/api/v1/me", map[string]string{"Origin": "https://page.example"}); status != http.StatusTeapot {
		t.Errorf("App 的接口也被挡了：%d", status)
	}
	address := "ws" + strings.TrimPrefix(server.URL, "http") + realtimeproto.ConversationPath
	dial := func(header http.Header) error {
		conn, _, err := websocket.Dial(t.Context(), address, &websocket.DialOptions{HTTPHeader: header, Subprotocols: []string{realtimeproto.Protocol}})
		if err == nil {
			conn.CloseNow()
		}
		return err
	}
	if err := dial(http.Header{"Origin": {server.URL}}); err == nil {
		t.Error("网页连上了语音会话")
	}
	if err := dial(nil); err != nil {
		t.Errorf("终端连不上：%v", err)
	}
}
