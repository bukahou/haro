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
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 升级前接好的谷歌邮箱：升级后照旧能用、能刷新，开关不变，不用重新同意；升级时还没走完的授权接着走得完；退回旧版也打得开、写得进。
func TestUpgradeKeepsConnectors(t *testing.T) {
	fake := newFakeService(t)
	saved := Presets
	t.Cleanup(func() { Presets = saved })
	preset := gmailPreset
	preset.URL, preset.Issuer, preset.DefaultTools = fake.server.URL+"/mcp", fake.server.URL, []string{"search"}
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
	key := make([]byte, KeySize)
	_, _ = rand.Read(key)
	sealer, _ := newSealer(key)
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
		VALUES ('g1', ?, 'gmail', 'Gmail', 'gmail', ?, 'connected', ?, ?, 1, 1, 1)`, caller, preset.URL, string(auth), sealer.seal(token, tokenPurpose("g1")))
	run(insertTool, 0, "search", `{"properties":{"query":{"type":"string"}},"type":"object"}`, true)
	run(insertTool, 1, "get_thread", `{"type":"object"}`, false)
	verifier := oauth2.GenerateVerifier()
	run(`INSERT INTO oauth_flows (state, connector_id, verifier, client, expires_at) VALUES ('web.old', 'g1', ?, 'web', ?)`,
		sealer.seal([]byte(verifier), verifierPurpose("web.old")), time.Now().Add(time.Minute).Unix())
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
	if text, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: "gmail_search", Arguments: map[string]any{"query": "银行"}}); err != nil || text != "找到 2 封" || fake.refreshes != 1 {
		t.Errorf("照旧能用：%q %v，刷新了 %d 次", text, err, fake.refreshes)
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
	defer db.Close()
	run(insertTool, 9, "extra", `{"type":"object"}`, false)
	run(`INSERT INTO oauth_clients (issuer, redirect_uri, client_id, client_secret, auth_style, created_at) VALUES ('i', 'r', 'c', NULL, 1, 1)`)
}
