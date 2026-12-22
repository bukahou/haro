package appserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 登录服务连不上：照样起得来，这时登录跳回发起的一方、写明没成；它恢复以后自己连上。配置写错的照旧起不来。
func TestLoginServiceDownDoesNotBlockStartup(t *testing.T) {
	var up atomic.Bool
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": provider.URL, "authorization_endpoint": provider.URL + "/a",
			"token_endpoint": provider.URL + "/t", "jwks_uri": provider.URL + "/k", "id_token_signing_alg_values_supported": []string{"RS256"}})
	}))
	defer provider.Close()
	options := LoginOptions{Issuer: provider.URL, ClientID: "haro", ClientSecret: "secret", CookieSecret: strings.Repeat("x", 40),
		PublicURL: "https://api.example.com"}
	server := &Server{logger: quietLogger}

	wrong := options
	wrong.CookieSecret = ""
	if _, err := server.newLogin(t.Context(), wrong); err == nil {
		t.Error("密钥写错应起不来")
	}

	login, err := server.newLogin(t.Context(), options)
	if err != nil {
		t.Fatalf("登录服务不在也应起得来：%v", err)
	}
	start := func() string {
		recorder := httptest.NewRecorder()
		login.start(recorder, httptest.NewRequest(http.MethodGet, startPath, nil))
		return recorder.Header().Get("Location")
	}
	if to := start(); to != nativeCallback+"?oidc_error=login_failed" {
		t.Errorf("连不上时登录跳到 %q", to)
	}
	recorder := httptest.NewRecorder()
	login.callback(recorder, httptest.NewRequest(http.MethodGet, callbackPath+"?code=x&state=y", nil))
	if to := recorder.Header().Get("Location"); !strings.HasPrefix(to, nativeCallback) {
		t.Errorf("连不上时回调跳到 %q", to)
	}

	up.Store(true)
	deadline := time.Now().Add(loginRetryFrom + 3*time.Second)
	for !strings.HasPrefix(start(), provider.URL+"/a") {
		if time.Now().After(deadline) {
			t.Fatalf("恢复以后应自己连上：%q", start())
		}
		time.Sleep(100 * time.Millisecond)
	}
}
