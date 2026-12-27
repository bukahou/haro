package connectors

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sealing"
)

const testCallback = "https://haro.example/api/v1/connectors/oauth/callback"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeService 是一个要授权的 MCP 服务和它的授权服务器（同一个 https 测试服务器上）：动态登记、授权码 + PKCE、刷新、撤销。
type fakeService struct {
	server *httptest.Server

	mu            sync.Mutex
	challenge     string // 授权地址里的 code_challenge（浏览器那一步由测试代替）
	access        string // 现在认的访问令牌
	issued        int    // 发过几个访问令牌
	firstExpires  int    // 第一次换到的访问令牌几秒过期
	refuseRefresh bool
	bare401       bool // 授权码、刷新令牌不对时只回 401，不写错误码（不照规范的服务）
	revoked       []string
	revokeStatus  int    // 不是 0 时 /revoke 回它
	onRevoke      func() // 请作废的到了、还没回之前
	revokeAnswer  string
	revokesAll    bool              // 照谷歌的文档：作废一份，给过这个应用的全都收回（新的也不能用了）；每同意一次发一份新的刷新令牌
	onExchange    func()            // 用授权码换令牌的请求到了、还没回之前
	resources     []string          // 换令牌时带的 resource
	clientSecret  string            // 动态登记发出去的密钥
	clients       map[string]string // 现在认的客户端：编号 → 密钥
	registered    int               // 动态登记过几次
	secretExpires int64             // 登记时说密钥什么时候过期（client_secret_expires_at）；0 = 不过期
	clientID      string            // 上一次授权地址里的 client_id
	omitExpires   bool              // 换令牌时不说有效期
	rotate        bool              // 每次刷新换一个新的刷新令牌，旧的作废
	refresh       string            // 现在认的刷新令牌
	tokenStatus   int               // 不是 0 时换令牌一律回这个状态码（带着一段不该进日志的正文）
	refreshes     int               // 刷新成功过几次
	tokenForms    []url.Values      // 换令牌的请求
	refuseAll     bool              // 服务什么令牌都不认
	onRefused     func()            // 服务要回 401 之前（带着令牌来的）
	onRefresh     func()            // 换刷新令牌的请求到了、还没回之前
	garbled       string            // /garbled 回的正文
	grantedScope  string            // 换令牌时写明给了哪些权限；空 = 不写
	mux           *http.ServeMux
	tools         *mcp.Server // 服务的工具（测试里可以再加）
	full          *mcp.Server // 内容给得全的那个地址（/full，见 Preset.FullURL）上的工具；nil = 和 tools 一样
	fullCalls     int         // 那个地址收到几个请求
	fullBreaks    bool        // 那个地址收到请求就断线
	fullRefuses   int         // 不是 0 时那个地址一律回它（令牌是对的）
	secretsSeen   []string    // 换令牌时带的客户端密钥
}

func newFakeService(t *testing.T) *fakeService {
	f := &fakeService{firstExpires: 3600, refresh: "refresh-1", clients: map[string]string{"client-1": "configured"}}
	server := mcp.NewServer(&mcp.Implementation{Name: "mail", Title: "Test Mail", Version: "1.0.0"}, nil)
	f.tools = server
	reply := func(text string) mcp.ToolHandler {
		return func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		}
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}
	server.AddTool(&mcp.Tool{Name: "search", InputSchema: schema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, reply("找到 2 封"))
	server.AddTool(&mcp.Tool{Name: "delete_mail", InputSchema: map[string]any{"type": "object"}}, reply("删了"))
	protocol := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	mux := http.NewServeMux()
	f.mux = mux
	f.server = httptest.NewTLSServer(mux)
	t.Cleanup(f.server.Close)
	base := f.server.URL
	fullProtocol := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return cmp.Or(f.full, server) }, &mcp.StreamableHTTPOptions{Stateless: true})
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ok := !f.refuseAll && f.access != "" && r.Header.Get("Authorization") == "Bearer "+f.access
		onRefused := f.onRefused
		f.mu.Unlock()
		if !ok {
			if onRefused != nil && r.Header.Get("Authorization") != "" {
				onRefused()
			}
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp", scope="mail.read"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/full" {
			breaks, refuses := false, 0
			f.set(func() { f.fullCalls++; breaks, refuses = f.fullBreaks, f.fullRefuses })
			if breaks {
				panic(http.ErrAbortHandler)
			}
			if refuses != 0 {
				w.WriteHeader(refuses)
				return
			}
			fullProtocol.ServeHTTP(w, r)
			return
		}
		protocol.ServeHTTP(w, r)
	})
	mux.Handle("/mcp", guarded)
	mux.Handle("/full", guarded)
	mux.Handle("/.well-known/oauth-protected-resource/mcp", auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: base + "/mcp", AuthorizationServers: []string{base}}))
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize",
			"token_endpoint": base + "/token", "registration_endpoint": base + "/register", "revocation_endpoint": base + "/revoke",
			"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_post"}})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.clientSecret = "secret-" + rand.Text()
		f.registered++
		secret, id, expires := f.clientSecret, "client-"+strconv.Itoa(f.registered), f.secretExpires
		f.clients[id] = secret
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": id, "client_secret": secret, "client_secret_expires_at": expires,
			"token_endpoint_auth_method": "client_secret_post", "redirect_uris": []string{testCallback}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if f.onRefresh != nil && r.Form.Get("grant_type") == "refresh_token" {
			f.onRefresh()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.resources = append(f.resources, r.Form.Get("resource"))
		f.tokenForms = append(f.tokenForms, r.Form)
		f.secretsSeen = append(f.secretsSeen, r.Form.Get("client_secret"))
		fail := func(code string) {
			if f.bare401 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
		}
		if f.tokenStatus != 0 {
			http.Error(w, "upstream-body "+r.Form.Get("refresh_token"), f.tokenStatus)
			return
		}
		if secret, ok := f.clients[r.Form.Get("client_id")]; !ok || secret != r.Form.Get("client_secret") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		expires := 3600
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Form.Get("code") != "code-1" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
				fail("invalid_grant")
				return
			}
			expires = f.firstExpires
			if f.revokesAll {
				f.refuseRefresh, f.refresh = false, "refresh-of-"+strconv.Itoa(f.issued+1)
			}
			if f.onExchange != nil {
				f.onExchange()
			}
		case "refresh_token":
			if f.refuseRefresh || r.Form.Get("refresh_token") != f.refresh {
				fail("invalid_grant")
				return
			}
			f.refreshes++
			if f.rotate {
				f.refresh = "refresh-" + strconv.Itoa(f.refreshes+1)
			}
		default:
			fail("unsupported_grant_type")
			return
		}
		f.issued++
		f.access = "access-" + strconv.Itoa(f.issued)
		w.Header().Set("Content-Type", "application/json")
		answer := map[string]any{"access_token": f.access, "token_type": "Bearer", "refresh_token": f.refresh}
		if f.grantedScope != "" {
			answer["scope"] = f.grantedScope
		}
		if !f.omitExpires {
			answer["expires_in"] = expires
		}
		_ = json.NewEncoder(w).Encode(answer)
	})
	mux.HandleFunc("/garbled", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, f.garbled) })
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		if f.onRevoke != nil {
			f.onRevoke()
		}
		if f.revokeStatus != 0 {
			w.WriteHeader(f.revokeStatus)
			_, _ = io.WriteString(w, f.revokeAnswer)
		} else if f.revokesAll {
			f.access, f.refuseRefresh = "revoked", true
		}
		f.revoked = append(f.revoked, r.Form.Get("token"))
		f.mu.Unlock()
	})
	return f
}

// browse 代替浏览器：从授权地址里取出 code_challenge 交给假的授权服务器，返回 state。
func (f *fakeService) browse(t *testing.T, authorizeURL string) string {
	t.Helper()
	parsed, err := url.Parse(authorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("code_challenge_method") != "S256" || query.Get("resource") != f.server.URL+"/mcp" ||
		query.Get("redirect_uri") != testCallback || !strings.HasPrefix(query.Get("scope"), "mail.read") {
		t.Fatalf("授权地址：%s", authorizeURL)
	}
	f.mu.Lock()
	f.challenge, f.clientID = query.Get("code_challenge"), query.Get("client_id")
	f.mu.Unlock()
	return query.Get("state")
}

func openTestService(t *testing.T, fake *fakeService, credentials map[string]Credentials) *Service {
	t.Helper()
	key := make([]byte, sealing.KeySize)
	_, _ = rand.Read(key)
	service, err := Open(t.Context(), Options{Key: key, CallbackURL: testCallback, Credentials: credentials, Client: fake.server.Client(),
		Reserved: []string{"get_weather"}, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	service.publicClient = fake.server.Client() // 测试服务器在本机：替换掉只连公网的客户端
	t.Cleanup(func() { _ = service.Close() })
	return service
}

func verified(ctx context.Context) context.Context { return brain.WithVoiceVerified(ctx, true) }

// 填地址加：自动登记客户端、授权码 + PKCE（带 resource）、刷新令牌存下来；工具默认只开只读的；只有本人用得到；
// 会破坏的要确认；授权被撤销后告诉主人重新接入；不同意、state 重放、删掉时请对方作废。
func TestConnectorLifecycle(t *testing.T) {
	fake := newFakeService(t)
	fake.firstExpires = 1 // 第一次换到的马上过期：连服务时就要刷新
	service := openTestService(t, fake, nil)
	ctx := t.Context()
	const person = "account:a1"
	connector, authorizeURL, err := service.Add(ctx, person, AddInput{AnyAddress: true, URL: fake.server.URL + "/mcp", Client: ClientWeb})
	if err != nil {
		t.Fatal(err)
	}
	if connector.Status != StatusPending || authorizeURL == "" {
		t.Fatalf("加上后等同意：%+v %q", connector, authorizeURL)
	}
	state := fake.browse(t, authorizeURL)
	if !strings.HasPrefix(state, "web.") {
		t.Errorf("state 开头记着发起方：%q", state)
	}
	outcome := service.FinishAuthorization(ctx, url.Values{"code": {"code-1"}, "state": {state}})
	if outcome != (Outcome{Client: ClientWeb, Connector: connector.ID, Result: ResultConnected}) {
		t.Fatalf("授权完：%+v", outcome)
	}
	if again := service.FinishAuthorization(ctx, url.Values{"code": {"code-1"}, "state": {state}}); again.Result != ResultExpired || again.Client != ClientWeb {
		t.Errorf("state 只能用一次：%+v", again)
	}
	got, err := service.store.connector(ctx, person, connector.ID)
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]Tool{}
	for _, tool := range got.Tools {
		tools[tool.Name] = tool
	}
	if got.Status != StatusConnected || got.Name != "Test Mail" || len(tools) != 2 || !tools["search"].Enabled || tools["delete_mail"].Enabled ||
		!tools["delete_mail"].RequiresConfirmation || tools["search"].RequiresConfirmation {
		t.Fatalf("接好的连接器：%+v", got)
	}
	if token, _ := service.token(ctx, connector.ID); token == nil || token.AccessToken != "access-2" {
		t.Errorf("刷新到的令牌要存下：%+v", token)
	}
	fake.mu.Lock()
	if len(fake.resources) != 2 || fake.resources[0] != fake.server.URL+"/mcp" || fake.secretsSeen[0] != fake.clientSecret {
		t.Errorf("换令牌带 resource、动态登记的密钥：%v %v", fake.resources, fake.secretsSeen)
	}
	fake.mu.Unlock()

	specs := service.SpecsFor(person)
	if len(specs) != 1 || specs[0].Name != "mcp_search" || specs[0].Timeout != callTimeout || !strings.Contains(specs[0].Description, "Test Mail") {
		t.Fatalf("交给模型的：%+v", specs)
	}
	if other := service.SpecsFor("account:b2"); len(other) != 0 {
		t.Errorf("别人看不到：%+v", other)
	}
	call := brain.ToolCall{Name: "mcp_search", Arguments: map[string]any{"query": "银行"}}
	if _, err := service.CallFor(ctx, person, call); err == nil {
		t.Error("没认出是本人时不该执行")
	}
	if text, err := service.CallFor(verified(ctx), person, call); err != nil || text != "找到 2 封" {
		t.Errorf("调用：%q %v", text, err)
	}
	if _, err := service.CallFor(verified(ctx), "account:b2", call); err == nil {
		t.Error("别人调不了")
	}
	if _, err := service.CallFor(verified(ctx), person, brain.ToolCall{Name: "mcp_search", Arguments: map[string]any{"query": 3}}); !errors.Is(err, brain.ErrInvalidArguments) {
		t.Errorf("参数不对：%v", err)
	}

	if _, err := service.SetTools(ctx, person, connector.ID, map[string]bool{"nope": true}); !errors.Is(err, ErrInvalid) {
		t.Errorf("没有的工具：%v", err)
	}
	if _, err := service.SetTools(ctx, person, connector.ID, map[string]bool{"delete_mail": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CallFor(verified(ctx), person, brain.ToolCall{Name: "mcp_delete_mail"}); !errors.Is(err, brain.ErrNotConfirmed) {
		t.Errorf("会破坏的要主人确认：%v", err)
	}

	fake.mu.Lock() // 对方撤销了授权：访问令牌不认、刷新也不行
	fake.access, fake.refuseRefresh = "revoked", true
	fake.mu.Unlock()
	_, err = service.CallFor(verified(ctx), person, call)
	var reauthorize *ReauthorizeError
	if !errors.As(err, &reauthorize) || reauthorize.Service != "Test Mail" {
		t.Fatalf("授权被撤销：%v", err)
	}
	if got, _ := service.store.connector(ctx, person, connector.ID); got.Status != StatusExpired {
		t.Errorf("标成授权过期：%s", got.Status)
	}
	if specs := service.SpecsFor(person); len(specs) != 2 {
		t.Errorf("授权过期了照样给（调用时告诉主人重新接入）：%+v", specs)
	}

	authorizeURL, err = service.Authorize(ctx, person, connector.ID, ClientApp)
	if err != nil {
		t.Fatal(err)
	}
	state = fake.browse(t, authorizeURL)
	if outcome := service.FinishAuthorization(ctx, url.Values{"error": {"access_denied"}, "state": {state}}); outcome.Result != ResultDenied ||
		outcome.Client != ClientApp {
		t.Errorf("没同意：%+v", outcome)
	}
	if got, _ := service.store.connector(ctx, person, connector.ID); got.Status != StatusDenied {
		t.Errorf("标成没同意：%s", got.Status)
	}

	if err := service.Remove(ctx, "account:b2", connector.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人删不了：%v", err)
	}
	if err := service.Remove(ctx, person, connector.ID); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	if len(fake.revoked) != 1 || fake.revoked[0] != "refresh-1" {
		t.Errorf("删掉时请对方作废刷新令牌：%v", fake.revoked)
	}
	fake.mu.Unlock()
	if list, _ := service.List(ctx, person); len(list) != 0 || len(service.SpecsFor(person)) != 0 {
		t.Errorf("删掉了：%+v", list)
	}
}

// 常用服务：授权服务器写在代码里、客户端来自配置（没配不能加）；授权地址带上厂商另要的参数，换令牌带配置的密钥。
func TestPresetConnector(t *testing.T) {
	fake := newFakeService(t)
	saved := Presets
	t.Cleanup(func() { Presets = saved })
	Presets = []Preset{{Key: "mail", Title: "测试邮箱", URL: fake.server.URL + "/mcp", Issuer: fake.server.URL, Scopes: []string{"mail.read"},
		ReadOnly: true, AuthParams: map[string]string{"access_type": "offline"}, DefaultTools: []string{"search"}, ToolPrefix: "mail"}}
	ctx := t.Context()
	bare := openTestService(t, fake, nil)
	if _, _, err := bare.Add(ctx, "p", AddInput{Preset: "mail", Client: ClientApp}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("没配客户端：%v", err)
	}
	if states, _ := bare.Presets(ctx, "p"); len(states) != 1 || states[0].Available {
		t.Errorf("没配客户端时不能加：%+v", states)
	}
	service := openTestService(t, fake, map[string]Credentials{"mail": {ClientID: "client-1", ClientSecret: "configured"}})
	connector, authorizeURL, err := service.Add(ctx, "p", AddInput{Preset: "mail", Client: ClientApp})
	if err != nil {
		t.Fatal(err)
	}
	if parsed, _ := url.Parse(authorizeURL); parsed.Query().Get("access_type") != "offline" {
		t.Errorf("厂商另要的参数：%s", authorizeURL)
	}
	state := fake.browse(t, authorizeURL)
	if outcome := service.FinishAuthorization(ctx, url.Values{"code": {"code-1"}, "state": {state}}); outcome.Result != ResultConnected {
		t.Fatalf("授权完：%+v", outcome)
	}
	fake.mu.Lock()
	if fake.secretsSeen[0] != "configured" {
		t.Errorf("换令牌用配置的密钥：%v", fake.secretsSeen)
	}
	fake.mu.Unlock()
	if specs := service.SpecsFor("p"); len(specs) != 1 || specs[0].Name != "mail_search" {
		t.Errorf("默认开写好的那几个：%+v", specs)
	}
	// 只申请了读的权限：写的工具（delete_mail）不列、不能开（自己填地址接的照样列，见 TestConnectorLifecycle）
	if listed, _ := service.List(ctx, "p"); len(listed) != 1 || len(listed[0].Tools) != 1 || listed[0].Tools[0].Name != "search" {
		t.Errorf("只读的常用服务只列只读的工具：%+v", listed)
	}
	if _, err := service.SetTools(ctx, "p", connector.ID, map[string]bool{"delete_mail": true}); !errors.Is(err, ErrInvalid) {
		t.Errorf("没提供的工具不能开：%v", err)
	}
	if _, _, err := service.Add(ctx, "p", AddInput{Preset: "mail", Client: ClientApp}); !errors.Is(err, ErrExists) {
		t.Errorf("同一个服务加两次：%v", err)
	}
	if states, _ := service.Presets(ctx, "p"); !states[0].Available || !states[0].Added {
		t.Errorf("常用服务的情况：%+v", states)
	}
	if err := service.ErasePerson(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.store.connector(ctx, "p", connector.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("删账号时一起删：%v", err)
	}
}

// 添加时的检查：preset、url 正好一个；地址要是 https；state 不认识时跳回 App、说流程过期了。
func TestAddValidation(t *testing.T) {
	service := openTestService(t, newFakeService(t), nil)
	ctx := t.Context()
	for _, input := range []AddInput{{}, {Preset: "gmail", URL: "https://a.example/mcp"}, {URL: "http://a.example/mcp"},
		{URL: "https://user:pw@a.example/mcp"}, {Preset: "nope"}} {
		input.AnyAddress = true
		if _, _, err := service.Add(ctx, "p", input); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v：%v", input, err)
		}
	}
	if outcome := service.FinishAuthorization(ctx, url.Values{"state": {"unknown"}}); outcome != (Outcome{Client: ClientApp, Result: ResultExpired}) {
		t.Errorf("不认识的 state：%+v", outcome)
	}
}

// 库里早就存着的令牌照样读得出来：这一段密文是加密还写在这个包里的时候存的（密钥是 0–31 这 32 个字节），升级以后不用重新接入。
func TestTokenStoredEarlierStillReads(t *testing.T) {
	const stored = "97c215dc703a804870c105f8493290a627602c53e6ac5ac587f48e40d2b8bdcf8dab2c39086ae6dc7ca386ee7ad30b0d21dee304710e91b9866c1d8403d979a13f034cd62272224ec365cfc2362389f9552f2e8cb85dcaa2d0f58b57f410fd3fad3a18287382f1576d480bd67272278ea08af32d38e8677f4ba4c15acc2b72bd7257aaa28ea8827e073f0c4a40"
	material := make([]byte, sealing.KeySize)
	for i := range material {
		material[i] = byte(i)
	}
	service, err := Open(t.Context(), Options{Key: material, CallbackURL: testCallback, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	sealed, _ := hex.DecodeString(stored)
	if _, err := service.store.db.Exec(`INSERT INTO connectors (id, person, preset, name, prefix, url, status, auth, token, connected_at, created_at, updated_at)
		VALUES ('g1', 'account:a1', '', 'Mail', 'mail', 'https://mail.example.com/mcp', 'connected', '{}', ?, 1, 1, 1)`, sealed); err != nil {
		t.Fatal(err)
	}
	if token, err := service.token(t.Context(), "g1"); err != nil || token.AccessToken != "old-access" || token.RefreshToken != "old-refresh" {
		t.Errorf("%+v %v", token, err)
	}
}

func TestPrefixOf(t *testing.T) {
	for raw, want := range map[string]string{"https://mcp.notion.com/mcp": "notion", "https://127.0.0.1:8443/mcp": "mcp",
		"https://localhost/mcp": "localhost", "https://a-b.example.co/x": "example"} {
		if got := prefixOf(Preset{}, raw); got != want {
			t.Errorf("%s：%s", raw, got)
		}
	}
	if got := freePrefix("mail", map[string]bool{"mail": true, "mail2": true}); got != "mail3" {
		t.Errorf("撞了加数字：%s", got)
	}
}

// 不能自己填地址的账号只接得了常用服务；管理员填地址照常。没接上的什么都没留下。
func TestOwnAddressNeedsPermission(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	address := fake.server.URL + "/mcp"
	if _, _, err := service.Add(t.Context(), "account:a1", AddInput{URL: address, Client: ClientApp}); !errors.Is(err, ErrAddressNotAllowed) {
		t.Errorf("填地址：%v", err)
	}
	if list, err := service.List(t.Context(), "account:a1"); err != nil || len(list) != 0 {
		t.Errorf("留下了：%v %v", list, err)
	}
	if _, _, err := service.Add(t.Context(), "account:a1", AddInput{AnyAddress: true, URL: address, Client: ClientApp}); err != nil {
		t.Errorf("对照，管理员：%v", err)
	}
}

// 自己填地址的服务，会改东西的工具默认关着（没标只读的都算），以后服务新加的也一样；主人自己开过的，重新读清单还是开着。
// 用了哪个工具、什么时候用的记下来（没调成的也算），写给人看的名字；没用过的是空的。
func TestWritingToolsStartOffAndLastUseIsKept(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "mail"}, nil)
	add := func(name, title string, annotations *mcp.ToolAnnotations, fails bool) {
		server.AddTool(&mcp.Tool{Name: name, Title: title, InputSchema: map[string]any{"type": "object"}, Annotations: annotations},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if fails {
					return nil, errors.New("坏了")
				}
				return textResult("好"), nil
			})
	}
	add("list_mail", "看邮件", &mcp.ToolAnnotations{ReadOnlyHint: true}, false)
	add("search_mail", "", &mcp.ToolAnnotations{ReadOnlyHint: true}, true)
	add("send_mail", "发信", nil, false)
	service, connector, _ := connectTo(t, server, nil)
	now := time.Unix(1_800_000_000, 0).UTC()
	service.now = func() time.Time { return now }
	on := func() string {
		t.Helper()
		list, err := service.List(t.Context(), caller)
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		connector = list[0]
		var names []string
		for _, tool := range connector.Tools {
			if tool.Enabled {
				names = append(names, tool.Name)
			}
		}
		return strings.Join(names, " ")
	}
	if got := on(); got != "list_mail search_mail" || !connector.LastUsedAt.IsZero() || connector.LastUsedTool() != "" {
		t.Errorf("刚接上：开着 %q，%+v", got, connector)
	}
	if _, err := service.SetTools(t.Context(), caller, connector.ID, map[string]bool{"send_mail": true, "list_mail": true}); err != nil {
		t.Fatal(err)
	}
	add("delete_mail", "删信", &mcp.ToolAnnotations{DestructiveHint: new(true)}, false)
	add("archive_mail", "归档", &mcp.ToolAnnotations{DestructiveHint: new(false)}, false)
	if err := service.refreshTools(t.Context(), connector); err != nil {
		t.Fatal(err)
	}
	if got := on(); got != "list_mail search_mail send_mail" {
		t.Errorf("服务加了工具以后：开着 %q", got)
	}
	call := func(name string) error {
		_, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: "mcp_" + name, Arguments: map[string]any{}})
		return err
	}
	if err := call("list_mail"); err != nil {
		t.Fatal(err)
	}
	if on(); !connector.LastUsedAt.Equal(now) || connector.LastUsedTool() != "看邮件" {
		t.Errorf("用过以后：%v %q", connector.LastUsedAt, connector.LastUsedTool())
	}
	now = now.Add(time.Hour)
	if err := call("send_mail"); !errors.Is(err, brain.ErrNotConfirmed) {
		t.Errorf("没确认的不执行：%v", err)
	}
	if on(); connector.LastUsed != "list_mail" {
		t.Errorf("没执行的不算用过：%q", connector.LastUsed)
	}
	if err := call("search_mail"); err == nil {
		t.Error("服务出错的应报错")
	}
	if on(); !connector.LastUsedAt.Equal(now) || connector.LastUsedTool() != "search_mail" {
		t.Errorf("没调成的也算，没起名字的写工具名：%v %q", connector.LastUsedAt, connector.LastUsedTool())
	}
}

// 一个账号最多接 MaxPerPerson 个：满了不再连对方；同时加也不会超；删掉一个就能再加；别的账号不受影响。
func TestConnectorLimit(t *testing.T) {
	service, connector, _ := connectTo(t, mcp.NewServer(&mcp.Implementation{Name: "files"}, nil), nil)
	insert := func(person string, i int) error {
		return service.store.insert(t.Context(), Connector{ID: fmt.Sprint(person, i), Person: person, Name: "x", prefix: fmt.Sprint("p", i), URL: fmt.Sprint("https://example.com/", i),
			Status: StatusConnected, CreatedAt: time.Now(), UpdatedAt: time.Now()})
	}
	for i := range MaxPerPerson - 1 {
		if err := insert(caller, i); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := insert(caller, 99); !errors.Is(err, ErrFull) {
		t.Errorf("存的时候也数一遍：%v", err)
	}
	if err := insert("account:a2", 1); err != nil {
		t.Errorf("别的账号：%v", err)
	}
	if _, _, err := service.Add(t.Context(), caller, AddInput{AnyAddress: true, URL: "https://192.0.2.1/mcp", Client: ClientWeb}); !errors.Is(err, ErrFull) {
		t.Errorf("满了：%v", err)
	}
	if err := service.Remove(t.Context(), caller, connector.ID); err != nil {
		t.Fatal(err)
	}
	if err := insert(caller, 99); err != nil {
		t.Errorf("删掉一个以后：%v", err)
	}
}
