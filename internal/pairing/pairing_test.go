package pairing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// fakeServer：登记后第一次问是等着、第二次是 outcome。
func fakeServer(t *testing.T, outcome realtimeproto.RegistrationOutcome) *httptest.Server {
	t.Helper()
	polls := 0
	mux := http.NewServeMux()
	mux.HandleFunc(realtimeproto.RegistrationRoute, func(w http.ResponseWriter, r *http.Request) {
		var request realtimeproto.RegistrationRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Name != "客厅" {
			t.Errorf("报的名字：%q", request.Name)
		}
		_ = json.NewEncoder(w).Encode(realtimeproto.RegistrationStarted{Code: "ABCD-EFGH", ShortID: "A1B2C3", PollToken: "p", ExpiresIn: 600, Interval: 1})
	})
	mux.HandleFunc(realtimeproto.RegistrationPollRoute, func(w http.ResponseWriter, _ *http.Request) {
		polls++
		if polls == 1 {
			_ = json.NewEncoder(w).Encode(realtimeproto.RegistrationOutcome{Status: realtimeproto.RegistrationPending})
			return
		}
		_ = json.NewEncoder(w).Encode(outcome)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// 批准了：设备凭证存进文件（只有自己能读），读得回来；配对码、短编号显示给人看。
func TestPairApproved(t *testing.T) {
	server := fakeServer(t, realtimeproto.RegistrationOutcome{Status: realtimeproto.RegistrationApproved, TerminalID: "t1", Credential: "secret"})
	path := filepath.Join(t.TempDir(), "haro", "device-credential")
	var out bytes.Buffer
	if err := Run(context.Background(), Options{ServerURL: server.URL, Name: "客厅", CredentialFile: path, Out: &out, Client: server.Client()}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ABCD-EFGH") || !strings.Contains(out.String(), "A1B2C3") {
		t.Errorf("显示的：%s", out.String())
	}
	if credential, err := LoadCredential(path); err != nil || credential != "secret" {
		t.Errorf("存下的凭证：%q %v", credential, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("凭证文件的权限：%v %v", info.Mode(), err)
	}
}

// 被拒绝：报 ErrRejected，不存文件；没有文件时 LoadCredential 是空、不出错。
func TestPairRejected(t *testing.T) {
	server := fakeServer(t, realtimeproto.RegistrationOutcome{Status: realtimeproto.RegistrationRejected})
	path := filepath.Join(t.TempDir(), "device-credential")
	err := Run(context.Background(), Options{ServerURL: server.URL, Name: "客厅", CredentialFile: path, Out: &bytes.Buffer{}, Client: server.Client()})
	if !errors.Is(err, ErrRejected) {
		t.Errorf("被拒绝：%v", err)
	}
	if credential, err := LoadCredential(path); err != nil || credential != "" {
		t.Errorf("没配对：%q %v", credential, err)
	}
}

// 带邀请码：码交给服务端、不显示配对码；码不对时报 ErrInviteInvalid（按错误码认）。
func TestPairWithInvite(t *testing.T) {
	var sent string
	mux := http.NewServeMux()
	mux.HandleFunc(realtimeproto.RegistrationRoute, func(w http.ResponseWriter, r *http.Request) {
		var request realtimeproto.RegistrationRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		sent = request.Invite
		if request.Invite != "GOOD" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(realtimeproto.NewHTTPError(http.StatusBadRequest, realtimeproto.CodeInviteInvalid, "x"))
			return
		}
		_ = json.NewEncoder(w).Encode(realtimeproto.RegistrationStarted{Code: "ABCD-EFGH", ShortID: "A1B2C3", PollToken: "p", ExpiresIn: 600, Interval: 1})
	})
	mux.HandleFunc(realtimeproto.RegistrationPollRoute, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(realtimeproto.RegistrationOutcome{Status: realtimeproto.RegistrationApproved, TerminalID: "t1", Credential: "secret"})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	path := filepath.Join(t.TempDir(), "device-credential")
	var out bytes.Buffer
	if err := Run(context.Background(), Options{ServerURL: server.URL, Name: "客厅", Invite: "GOOD", CredentialFile: path, Out: &out,
		Client: server.Client()}); err != nil {
		t.Fatal(err)
	}
	if sent != "GOOD" || strings.Contains(out.String(), "ABCD-EFGH") {
		t.Errorf("交的码 %q，显示的：%s", sent, out.String())
	}
	if credential, _ := LoadCredential(path); credential != "secret" {
		t.Errorf("凭证：%q", credential)
	}
	err := Run(context.Background(), Options{ServerURL: server.URL, Name: "客厅", Invite: "BAD", CredentialFile: path, Out: &bytes.Buffer{},
		Client: server.Client()})
	if !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("码不对：%v", err)
	}
}

// 问结果时服务端一时出错（网关 502）、连接断掉：接着问，最后照样拿到凭证；服务端明确说不行的马上停。
func TestPairSurvivesHiccups(t *testing.T) {
	for name, tc := range map[string]struct {
		hiccup func(w http.ResponseWriter)
		fails  bool
	}{
		"网关 502": {hiccup: func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }},
		"连接断了": {hiccup: func(w http.ResponseWriter) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		}},
		"登记不认得": {fails: true, hiccup: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(realtimeproto.NewHTTPError(http.StatusNotFound, realtimeproto.CodeRegistrationNotFound, "没有这个登记"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			polls := 0
			mux := http.NewServeMux()
			mux.HandleFunc(realtimeproto.RegistrationRoute, func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(realtimeproto.RegistrationStarted{PollToken: "p", ExpiresIn: 600, Interval: 1})
			})
			mux.HandleFunc(realtimeproto.RegistrationPollRoute, func(w http.ResponseWriter, _ *http.Request) {
				if polls++; polls == 1 {
					tc.hiccup(w)
					return
				}
				_ = json.NewEncoder(w).Encode(realtimeproto.RegistrationOutcome{Status: realtimeproto.RegistrationApproved, Credential: "secret"})
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			path := filepath.Join(t.TempDir(), "device-credential")
			err := Run(t.Context(), Options{ServerURL: server.URL, Name: "客厅", Invite: "x", CredentialFile: path, Out: io.Discard, Client: server.Client()})
			credential, _ := LoadCredential(path)
			if tc.fails && (err == nil || polls != 1) {
				t.Errorf("应马上停：问了 %d 次，%v", polls, err)
			}
			if !tc.fails && (err != nil || credential != "secret") {
				t.Errorf("应接着问到结果：问了 %d 次，凭证 %q，%v", polls, credential, err)
			}
		})
	}
}
