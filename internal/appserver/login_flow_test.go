package appserver

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// fakeIssuer 是假的登录服务：发现文档、公钥、换令牌；签出来的身份是 sub-owner。
func fakeIssuer(t *testing.T) (issuer *httptest.Server, useNonce func(string)) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encode, nonce := base64.RawURLEncoding.EncodeToString, ""
	part := func(content map[string]any) string {
		data, _ := json.Marshal(content)
		return encode(data)
	}
	reply := func(w http.ResponseWriter, content map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(content)
	}
	mux := http.NewServeMux()
	issuer = httptest.NewServer(mux)
	t.Cleanup(issuer.Close)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/a", "token_endpoint": issuer.URL + "/t",
			"jwks_uri": issuer.URL + "/k", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /k", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"keys": []map[string]string{{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("POST /t", func(w http.ResponseWriter, _ *http.Request) {
		input := part(map[string]any{"alg": "RS256", "kid": "k1", "typ": "JWT"}) + "." + part(map[string]any{"iss": issuer.URL, "aud": "haro",
			"sub": "sub-owner", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "nonce": nonce})
		digest := sha256.Sum256([]byte(input))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Error(err)
		}
		reply(w, map[string]any{"access_token": "x", "token_type": "Bearer", "expires_in": 60, "id_token": input + "." + encode(signature)})
	})
	return issuer, func(value string) { nonce = value }
}

// 从开始登录到回来走一遍：成功的跳回发起的一方、带着令牌；拖得太久（状态 cookie 过期没了）、换了浏览器的，网页版发起的回网页版、写明等太久了，
// App 发起的照旧回 App；取消了的也不会送错地方。
func TestLoginReturnsToWhoeverStartedIt(t *testing.T) {
	f := newFixture(t)
	issuer, useNonce := fakeIssuer(t)
	server := &Server{accounts: f.store, logger: quietLogger, opts: Options{WebURL: "https://web.example.com"}}
	login, err := server.newLogin(t.Context(), LoginOptions{Issuer: issuer.URL, ClientID: "haro", ClientSecret: "secret", CookieSecret: strings.Repeat("x", 40),
		PublicURL: "https://api.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	const web = "https://web.example.com/auth/callback"
	for name, c := range map[string]struct {
		start  string
		cookie bool
		answer url.Values // 对方带回来的（state 另加）
		want   string     // 跳回哪里（开头）
	}{
		"网页版":        {"?client=web", true, url.Values{"code": {"c"}}, web + "#access_token="},
		"App":        {"", true, url.Values{"code": {"c"}}, nativeCallback + "#access_token="},
		"网页版拖得太久":    {"?client=web", false, url.Values{"code": {"c"}}, web + "?oidc_error=login_expired"},
		"App 拖得太久":   {"", false, url.Values{"code": {"c"}}, nativeCallback + "?oidc_error=login_failed"},
		"网页版取消":      {"?client=web", true, url.Values{"error": {"access_denied"}}, web + "?oidc_error=login_cancelled"},
		"网页版拖了很久才取消": {"?client=web", false, url.Values{"error": {"access_denied"}}, web + "?oidc_error=login_cancelled"},
		"对方出错":       {"?client=web", true, url.Values{"error": {"server_error"}}, web + "?oidc_error=login_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			started := httptest.NewRecorder()
			login.start(started, httptest.NewRequest(http.MethodGet, startPath+c.start, nil))
			address, err := url.Parse(started.Header().Get("Location"))
			if err != nil || !strings.HasPrefix(address.String(), issuer.URL+"/a") || address.Query().Get("code_challenge") == "" {
				t.Fatalf("去登录的地址：%v %v", address, err)
			}
			useNonce(address.Query().Get("nonce"))
			c.answer.Set("state", address.Query().Get("state"))
			back := httptest.NewRequest(http.MethodGet, callbackPath+"?"+c.answer.Encode(), nil)
			if c.cookie {
				for _, cookie := range started.Result().Cookies() {
					back.AddCookie(cookie)
				}
			}
			returned := httptest.NewRecorder()
			login.callback(returned, back)
			if to := returned.Header().Get("Location"); returned.Code != http.StatusFound || !strings.HasPrefix(to, c.want) {
				t.Errorf("跳回 %d %q，应是 %q", returned.Code, to, c.want)
			}
		})
	}
}
