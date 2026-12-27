package connectors

import (
	"crypto/rand"
	"encoding/json"
	"net/url"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/oauth2"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sealing"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 升级前接好的谷歌邮箱：升级后照旧能用、能刷新，开关不变，不用重新同意；升级时还没走完的授权接着走得完；退回旧版也打得开、写得进。
func TestUpgradeKeepsConnectors(t *testing.T) {
	fake := newFakeService(t)
	saved := Presets
	t.Cleanup(func() { Presets = saved })
	preset := gmailPreset
	preset.URL, preset.FullURL, preset.Issuer, preset.DefaultTools = fake.server.URL+"/mcp", fake.server.URL+"/full", fake.server.URL, []string{"search"}
	Presets = []Preset{preset}
	first, err := migrationFiles.ReadFile("migrations/00001_connectors.sql")
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{"migrations/00001_connectors.sql": {Data: first}}
	path := filepath.Join(t.TempDir(), "connectors.db")
	options := sqliteschema.Options{Private: true, ForeignKeys: true}
	db, err := sqliteschema.Open(t.Context(), path, before, options)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, sealing.KeySize)
	_, _ = rand.Read(key)
	sealer, _ := sealing.NewSealer(key)
	auth, _ := json.Marshal(authorization{Issuer: fake.server.URL, AuthURL: fake.server.URL + "/authorize", TokenURL: fake.server.URL + "/token", Resource: preset.URL,
		Scopes: preset.Scopes, Registration: registrationPreset, ClientID: "client-1", AuthStyle: oauth2.AuthStyleInParams})
	token, _ := json.Marshal(oauth2.Token{AccessToken: "old", RefreshToken: "refresh-1", Expiry: time.Now().Add(-time.Minute)})
	run := func(statement string, arguments ...any) {
		t.Helper()
		if _, err := db.Exec(statement, arguments...); err != nil {
			t.Fatal(err)
		}
	}
	const insertTool = `INSERT INTO connector_tools (connector_id, position, name, title, description, read_only, requires_confirmation, parameters, enabled)
		VALUES ('g1', ?, ?, '', '说明', 1, 0, ?, ?)`
	run(`INSERT INTO connectors (id, person, preset, name, prefix, url, status, auth, token, connected_at, created_at, updated_at)
		VALUES ('g1', ?, 'gmail', 'Gmail', 'gmail', ?, 'connected', ?, ?, 1, 1, 1)`, caller, preset.URL, string(auth), sealer.Seal(token, tokenPurpose("g1")))
	run(insertTool, 0, "search", `{"properties":{"query":{"type":"string"}},"type":"object"}`, true)
	run(insertTool, 1, "get_thread", `{"type":"object"}`, false)
	// 动态登记过客户端的服务（自己填地址的）
	const person = "丁"
	secret := sealer.Seal([]byte("configured"), clientSecretPurpose(fake.server.URL))
	run(`INSERT INTO oauth_clients (issuer, redirect_uri, client_id, client_secret, auth_style, created_at) VALUES (?, ?, 'client-1', ?, ?, 1)`,
		fake.server.URL, testCallback, secret, oauth2.AuthStyleInParams)
	dynamic, _ := json.Marshal(authorization{Issuer: fake.server.URL, AuthURL: fake.server.URL + "/authorize", TokenURL: fake.server.URL + "/token",
		Resource: preset.URL, Registration: registrationDynamic, ClientID: "client-1", AuthStyle: oauth2.AuthStyleInParams})
	run(`INSERT INTO connectors (id, person, preset, name, prefix, url, status, auth, token, connected_at, created_at, updated_at)
		VALUES ('d1', ?, '', 'Mail', 'mcp', ?, 'connected', ?, ?, 1, 1, 1)`, person, preset.URL, string(dynamic), sealer.Seal(token, tokenPurpose("d1")))
	run(`INSERT INTO connector_tools (connector_id, position, name, title, description, read_only, requires_confirmation, parameters, enabled)
		VALUES ('d1', 0, 'search', '', '说明', 1, 0, '{"properties":{"query":{"type":"string"}},"type":"object"}', 1)`)
	verifier := oauth2.GenerateVerifier()
	run(`INSERT INTO oauth_flows (state, connector_id, verifier, client, expires_at) VALUES ('web.old', 'g1', ?, 'web', ?)`,
		sealer.Seal([]byte(verifier), verifierPurpose("web.old")), time.Now().Add(time.Minute).Unix())
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	service, err := Open(t.Context(), Options{DB: path, Key: key, CallbackURL: testCallback, Client: fake.server.Client(), Logger: quiet,
		Credentials: map[string]Credentials{"gmail": {ClientID: "client-1", ClientSecret: "configured"}}})
	if err != nil {
		t.Fatal(err)
	}
	if specs := service.SpecsFor(caller); len(specs) != 1 || specs[0].Name != "gmail_search" {
		t.Errorf("开关不变：%+v", specs)
	}
	if text, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: "gmail_search", Arguments: map[string]any{"query": "银行"}}); err != nil || text != "找到 2 封" || fake.refreshes != 1 || fake.fullCalls == 0 {
		t.Errorf("照旧能用，不用重新接入就用上内容全的地址：%q %v，刷新了 %d 次，那个地址收到 %d 个请求", text, err, fake.refreshes, fake.fullCalls)
	}
	if states, err := service.Presets(t.Context(), caller); err != nil || !states[0].Added {
		t.Errorf("认得出已经加过：%+v %v", states, err)
	}
	service.publicClient = fake.server.Client()
	if _, err := service.CallFor(verified(t.Context()), person, searchCall); err != nil || fake.refreshes != 2 {
		t.Errorf("以前登记的客户端照旧能刷新：%v，刷新了 %d 次", err, fake.refreshes)
	}
	if err := service.store.saveOAuthClient(t.Context(), fake.server.URL, testCallback, storedClient{ClientID: "client-2", AuthStyle: oauth2.AuthStyleInParams}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake.set(func() { fake.access = "gone" })
	if _, err := service.CallFor(verified(t.Context()), person, searchCall); err != nil || fake.refreshes != 3 {
		t.Errorf("登记被换下来以后照旧能刷新：%v，刷新了 %d 次", err, fake.refreshes)
	}
	fake.challenge = oauth2.S256ChallengeFromVerifier(verifier)
	if outcome := service.FinishAuthorization(t.Context(), url.Values{"code": {"code-1"}, "state": {"web.old"}}); outcome.Result != ResultConnected {
		t.Errorf("升级时没走完的：%+v", outcome)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}

	if db, err = sqliteschema.Open(t.Context(), path, before, options); err != nil { // 退回旧版
		t.Fatalf("旧版打不开：%v", err)
	}
	var address string
	if err := db.QueryRow(`SELECT url FROM connectors WHERE id = 'g1'`).Scan(&address); err != nil || address != preset.URL {
		t.Errorf("库里存的地址没有动，旧版照用：%q %v", address, err)
	}
	run(insertTool, 9, "extra", `{"type":"object"}`, false)
	// 旧版存登记的写法：新的一家、已经有的一家都写得进
	for _, issuer := range []string{"https://new.example", fake.server.URL} {
		run(`INSERT INTO oauth_clients (issuer, redirect_uri, client_id, client_secret, auth_style, created_at)
			VALUES (?, ?, 'client-3', NULL, 1, 1) ON CONFLICT (issuer, redirect_uri) DO UPDATE SET client_id = excluded.client_id,
			client_secret = excluded.client_secret, auth_style = excluded.auth_style, created_at = excluded.created_at`, issuer, testCallback)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if service, err = Open(t.Context(), Options{DB: path, Key: key, CallbackURL: testCallback, Logger: quiet}); err != nil { // 再升上来
		t.Fatalf("退回以后再升级：%v", err)
	}
	defer service.Close()
	if connectors, err := service.List(t.Context(), person); err != nil || len(connectors) != 1 || connectors[0].Tools[0].Issue != "" {
		t.Errorf("退回以后再升级：%+v %v", connectors, err)
	}
}
