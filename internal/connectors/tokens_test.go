package connectors

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sealing"
)

var searchCall = brain.ToolCall{Name: "mcp_search", Arguments: map[string]any{"query": "银行"}}

// agree 代替主人在对方那里点同意，返回授权的结果。
func agree(t *testing.T, service *Service, fake *fakeService, authorizeURL string) Outcome {
	t.Helper()
	return service.FinishAuthorization(t.Context(), url.Values{"code": {"code-1"}, "state": {fake.browse(t, authorizeURL)}})
}

// connectFake 把假服务接好（自己填地址、要授权）。
func connectFake(t *testing.T, service *Service, fake *fakeService) Connector {
	t.Helper()
	connector, authorizeURL, err := service.Add(t.Context(), caller, AddInput{AnyAddress: true, URL: fake.server.URL + "/mcp", Client: ClientWeb})
	if err != nil {
		t.Fatal(err)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("授权完：%+v", outcome)
	}
	return connector
}

func statusOf(t *testing.T, service *Service, id string) Status {
	t.Helper()
	connector, err := service.store.connector(t.Context(), "", id)
	if err != nil {
		t.Fatal(err)
	}
	return connector.Status
}

func (f *fakeService) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// 访问令牌提前不认了（对方重启、换了签名密钥），或者对方没说有效期、到期了：用刷新令牌换一次、把这次请求重发一次，主人感觉不到。
func TestRefusedTokenIsRefreshedFirst(t *testing.T) {
	for _, omitExpires := range []bool{false, true} {
		fake := newFakeService(t)
		fake.omitExpires = omitExpires
		service := openTestService(t, fake, nil)
		connector := connectFake(t, service, fake)
		for round := 1; round <= 2; round++ { // 换来的令牌过一阵又不认了，照样再换
			fake.set(func() { fake.access = "restarted" })
			if text, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil || text != "找到 2 封" {
				t.Fatalf("没说有效期=%v，第 %d 次：%q %v", omitExpires, round, text, err)
			}
			if fake.refreshes != round || statusOf(t, service, connector.ID) != StatusConnected {
				t.Errorf("刷新了 %d 次，状态 %s", fake.refreshes, statusOf(t, service, connector.ID))
			}
		}
		if token, err := service.token(t.Context(), connector.ID); err != nil || token.AccessToken != "access-3" {
			t.Errorf("换来的要存下：%+v %v", token, err)
		}
	}
}

// 几处同时撞上不认的令牌：只换一次（刷新令牌每次都换新的，换两次的话后一次会被当成偷来的），大家都用换来的。
func TestConcurrentCallsRefreshOnce(t *testing.T) {
	fake := newFakeService(t)
	fake.rotate = true
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	const together = 6
	var arrived atomic.Int32
	all := make(chan struct{})
	fake.set(func() {
		fake.access = "restarted"
		fake.onRefused = func() { // 等几处都撞上了再回 401
			if arrived.Add(1) == together {
				close(all)
			}
			select {
			case <-all:
			case <-time.After(2 * time.Second):
			}
		}
	})
	var wg sync.WaitGroup
	for range together {
		wg.Go(func() {
			if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if arrived.Load() < together || fake.refreshes != 1 || statusOf(t, service, connector.ID) != StatusConnected {
		t.Errorf("刷新了 %d 次，状态 %s", fake.refreshes, statusOf(t, service, connector.ID))
	}
}

// 换令牌时对方一时出错：不标过期、令牌留着，好了以后照常；对方回的正文不进错误、不进日志。
func TestTemporaryRefreshFailureKeepsTheToken(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	var logged bytes.Buffer
	service.logger = slog.New(slog.NewTextHandler(&logged, nil))
	connector := connectFake(t, service, fake)
	fake.set(func() { fake.access, fake.tokenStatus = "restarted", 503 })
	_, err := service.CallFor(verified(t.Context()), caller, searchCall)
	var reauthorize *ReauthorizeError
	if err == nil || errors.As(err, &reauthorize) || statusOf(t, service, connector.ID) != StatusConnected {
		t.Errorf("一时出错：%v，状态 %s", err, statusOf(t, service, connector.ID))
	}
	if both := err.Error() + logged.String(); strings.Contains(both, "upstream-body") || strings.Contains(both, "refresh-1") {
		t.Errorf("对方回的正文写出来了：%s", both)
	}
	fake.set(func() { fake.tokenStatus = 0 })
	if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil {
		t.Errorf("好了以后：%v", err)
	}
}

// 换来的令牌一时存不下（库写不了）：先用着，连接闲置断开过也不丢；能写了就补上（刷新令牌已经换了新的，丢了就要主人重新同意）。
func TestUnsavedTokenIsKeptAndSavedLater(t *testing.T) {
	fake := newFakeService(t)
	fake.rotate = true
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	run := func(statement string) {
		t.Helper()
		if _, err := service.store.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	run(`CREATE TRIGGER full BEFORE UPDATE OF token ON connectors BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
	fake.set(func() { fake.access = "restarted" })
	if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil {
		t.Fatalf("存不下也照用：%v", err)
	}
	service.live.closeIdle(time.Now().Add(time.Hour)) // 闲置断开
	fake.set(func() { fake.access = "restarted again" })
	if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil || fake.refreshes != 2 {
		t.Fatalf("断开以后接着用手上的：%v，刷新了 %d 次", err, fake.refreshes)
	}
	run(`DROP TRIGGER full`)
	if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil {
		t.Fatal(err)
	}
	if token, err := service.token(t.Context(), connector.ID); err != nil || token.RefreshToken != fake.refresh {
		t.Errorf("能写了要补上：%+v %v", token, err)
	}
}

// 登记的客户端被对方清掉了：标成授权过期；重新接入时重新登记一个，同意一次就好，不用删了重加。
func TestForgottenClientIsRegisteredAgain(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	fake.set(func() { fake.clients, fake.access = map[string]string{}, "restarted" })
	_, err := service.CallFor(verified(t.Context()), caller, searchCall)
	var reauthorize *ReauthorizeError
	if !errors.As(err, &reauthorize) || statusOf(t, service, connector.ID) != StatusExpired {
		t.Errorf("要说重新接入：%v，状态 %s", err, statusOf(t, service, connector.ID))
	}
	authorizeURL, err := service.Authorize(t.Context(), caller, connector.ID, ClientWeb)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected || fake.registered != 2 || fake.clientID != "client-2" {
		t.Errorf("重新接入：%+v，登记了 %d 次，用的 %s", outcome, fake.registered, fake.clientID)
	}
	// 还没用过、只是主人点重新接入的，也要先认出登记没了
	fake.set(func() { fake.clients = map[string]string{} })
	if authorizeURL, err = service.Authorize(t.Context(), caller, connector.ID, ClientWeb); err != nil {
		t.Fatal(err)
	}
	if agree(t, service, fake, authorizeURL); fake.registered != 3 || fake.clientID != "client-3" {
		t.Errorf("登记了 %d 次，用的 %s", fake.registered, fake.clientID)
	}
	// 对照：登记还在的不重新登记
	if _, err = service.Authorize(t.Context(), caller, connector.ID, ClientWeb); err != nil || fake.registered != 3 {
		t.Errorf("登记还在：%v，登记了 %d 次", err, fake.registered)
	}
}

// connectAs 让 person 接好假服务上的 path，返回连接器。
func connectAs(t *testing.T, service *Service, fake *fakeService, person string) Connector {
	t.Helper()
	connector, authorizeURL, err := service.Add(t.Context(), person, AddInput{AnyAddress: true, URL: fake.server.URL + "/mcp", Client: ClientWeb})
	if err != nil {
		t.Fatal(err)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected {
		t.Fatalf("%s 接入：%+v", person, outcome)
	}
	return connector
}

// 不照规范、只回 401 的授权服务器：别人接入时探一下，不把好好的登记当成没了；一个人的刷新令牌不行了，只有他自己要重新接入。
func TestBare401DoesNotDropTheRegistration(t *testing.T) {
	fake := newFakeService(t)
	fake.bare401 = true
	service := openTestService(t, fake, nil)
	first, second := connectAs(t, service, fake, "甲"), connectAs(t, service, fake, "乙")
	if fake.registered != 1 {
		t.Errorf("登记了 %d 次", fake.registered)
	}
	fake.set(func() { fake.access, fake.refuseRefresh = "gone", true })
	_, err := service.CallFor(verified(t.Context()), "甲", searchCall)
	if reauthorize := (*ReauthorizeError)(nil); !errors.As(err, &reauthorize) || statusOf(t, service, first.ID) != StatusExpired {
		t.Errorf("甲的刷新令牌不行了：%v，%s", err, statusOf(t, service, first.ID))
	}
	fake.set(func() { fake.refuseRefresh = false })
	if _, err := service.CallFor(verified(t.Context()), "乙", searchCall); err != nil || statusOf(t, service, second.ID) != StatusConnected {
		t.Errorf("乙的没坏：%v，%s", err, statusOf(t, service, second.ID))
	}
}

// 同一家授权服务器可以有几个登记：新登记了一个以后，用着旧的那个的连接器照旧能刷新、能撤销；对方不认其中一个时，别的不受影响；
// 没有连接器用了的，过一阵删掉。
func TestReplacedRegistrationKeepsWorking(t *testing.T) {
	fake := newFakeService(t)
	fake.secretExpires = time.Now().Add(9 * time.Hour).Unix()
	service := openTestService(t, fake, nil)
	first := connectAs(t, service, fake, "甲")
	register := func(at time.Duration) { // 直接再登记一个，不等旧的到期
		t.Helper()
		if err := service.store.saveOAuthClient(t.Context(), fake.server.URL, testCallback, storedClient{ClientID: "client-x", AuthStyle: oauth2.AuthStyleInParams}, time.Now().Add(at)); err != nil {
			t.Fatal(err)
		}
		metadata, err := serverMetadata(t.Context(), fake.server.Client(), fake.server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.dynamicClient(t.Context(), fake.server.Client(), metadata); err != nil { // 对方没有 client-x：重新登记
			t.Fatal(err)
		}
	}
	register(0)
	second := connectAs(t, service, fake, "乙")
	if fake.registered != 2 || fake.clientID != "client-2" {
		t.Fatalf("登记了 %d 次，乙用的 %s", fake.registered, fake.clientID)
	}
	fake.set(func() { fake.access = "gone" })
	if _, err := service.CallFor(verified(t.Context()), "甲", searchCall); err != nil {
		t.Errorf("甲用旧的登记刷新：%v", err)
	}
	fake.set(func() { fake.access = "gone"; delete(fake.clients, "client-1") })
	if _, err := service.CallFor(verified(t.Context()), "甲", searchCall); err == nil || statusOf(t, service, first.ID) != StatusExpired {
		t.Errorf("甲的登记对方不认了：%v，%s", err, statusOf(t, service, first.ID))
	}
	if _, err := service.CallFor(verified(t.Context()), "乙", searchCall); err != nil || statusOf(t, service, second.ID) != StatusConnected {
		t.Errorf("乙的登记还在：%v，%s", err, statusOf(t, service, second.ID))
	}
	replaced := func() (ids []string) {
		rows, err := service.store.db.Query(`SELECT client_id FROM replaced_oauth_clients ORDER BY client_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			ids = append(ids, id)
		}
		return ids
	}
	register(2 * replacedClientKept)
	if left := replaced(); !slices.Equal(left, []string{"client-2", "client-x"}) {
		t.Errorf("乙还用着的、刚换下来的留着：%v", left)
	}
	if err := service.Remove(t.Context(), "乙", second.ID); err != nil || !slices.Contains(fake.revoked, "refresh-1") {
		t.Errorf("用旧的登记撤销：%v %v", err, fake.revoked)
	}
	register(5 * replacedClientKept)
	if left := replaced(); slices.Contains(left, "client-2") {
		t.Errorf("没人用了的：%v", left)
	}
}

// 不是动态登记的客户端被对方拒绝：用公开身份的标成授权过期（页面上才有「重新接入」）；常用服务的是服务端没配对，重新同意没用，记成错误。
func TestRefusedClientsThatWereNotRegistered(t *testing.T) {
	for _, registration := range []registration{registrationMetadata, registrationPreset} {
		t.Run(string(registration), func(t *testing.T) {
			fake := newFakeService(t)
			service := openTestService(t, fake, nil)
			var logged bytes.Buffer
			service.logger = slog.New(slog.NewTextHandler(&logged, nil))
			connector := connectFake(t, service, fake)
			stored, err := service.store.connector(t.Context(), "", connector.ID)
			if err != nil {
				t.Fatal(err)
			}
			stored.auth.Registration = registration
			if err := service.store.setAuthorization(t.Context(), connector.ID, stored.auth, service.now()); err != nil {
				t.Fatal(err)
			}
			if registration == registrationPreset {
				service.credentials[""] = Credentials{ClientID: "client-9", ClientSecret: "wrong"}
			}
			service.live.forget(connector.ID)
			fake.set(func() { fake.access = "gone"; delete(fake.clients, "client-1") })
			_, err = service.CallFor(verified(t.Context()), caller, searchCall)
			want := StatusExpired
			if registration == registrationPreset {
				want = StatusConnected
			}
			if err == nil || statusOf(t, service, connector.ID) != want || strings.Contains(logged.String(), "level=ERROR") != (registration == registrationPreset) {
				t.Errorf("%v，%s\n%s", err, statusOf(t, service, connector.ID), logged.String())
			}
		})
	}
}

// 登记时说了密钥的期限：到期的不再用，重新登记。
func TestExpiredClientSecretIsRegisteredAgain(t *testing.T) {
	fake := newFakeService(t)
	fake.secretExpires = time.Now().Add(time.Hour).Unix()
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	fake.set(func() { fake.secretExpires = time.Now().Add(9 * time.Hour).Unix() })
	service.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if _, err := service.Authorize(t.Context(), caller, connector.ID, ClientWeb); err != nil || fake.registered != 2 {
		t.Errorf("%v，登记了 %d 次", err, fake.registered)
	}
}

// 换了加密用的密钥（或者密钥丢了重新生成）：存着的令牌、客户端密钥都解不开。用的时候说要重新接入，重新接入一次就好；删了再加也行。
func TestNewSealingKeyOnlyNeedsReauthorization(t *testing.T) {
	fake := newFakeService(t)
	path := filepath.Join(t.TempDir(), "connectors.db")
	open := func(ctx context.Context) *Service {
		key := make([]byte, sealing.KeySize)
		_, _ = rand.Read(key)
		service, err := Open(ctx, Options{DB: path, Key: key, CallbackURL: testCallback, Client: fake.server.Client(), Logger: quiet})
		if err != nil {
			t.Fatal(err)
		}
		service.publicClient = fake.server.Client()
		return service
	}
	before := open(t.Context())
	connector := connectFake(t, before, fake)
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	service := open(t.Context())
	t.Cleanup(func() { _ = service.Close() })
	_, err := service.CallFor(verified(t.Context()), caller, searchCall)
	var reauthorize *ReauthorizeError
	if !errors.As(err, &reauthorize) || statusOf(t, service, connector.ID) != StatusExpired {
		t.Errorf("要说重新接入：%v，状态 %s", err, statusOf(t, service, connector.ID))
	}
	authorizeURL, err := service.Authorize(t.Context(), caller, connector.ID, ClientWeb)
	if err != nil {
		t.Fatal(err)
	}
	if outcome := agree(t, service, fake, authorizeURL); outcome.Result != ResultConnected || fake.registered != 2 {
		t.Errorf("重新接入：%+v，登记了 %d 次", outcome, fake.registered)
	}
	if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil {
		t.Error(err)
	}
}

// 重新接入的半路：原来的授权照旧能用、能刷新，直到主人真的同意了新的；点了不同意也不动它。
func TestOldAuthorizationWorksUntilTheNewOneIsGranted(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	fake.set(func() { fake.secretExpires = 0 })
	if _, err := service.store.db.Exec(`DELETE FROM oauth_clients`); err != nil { // 让重新接入换一个新登记的客户端
		t.Fatal(err)
	}
	authorizeURL, err := service.Authorize(t.Context(), caller, connector.ID, ClientWeb)
	if err != nil {
		t.Fatal(err)
	}
	state := fake.browse(t, authorizeURL)
	service.FinishAuthorization(t.Context(), url.Values{"error": {"access_denied"}, "state": {state}})
	stored, err := service.store.connector(t.Context(), "", connector.ID)
	if err != nil || stored.auth.ClientID != "client-1" || stored.Status != StatusConnected {
		t.Errorf("没同意：原来的授权信息不能动：%+v %v", stored, err)
	}
}

// 刷新到一半，主人刚好重新接入完：晚到的结果不能盖掉新的授权，也不能把它标成过期。
func TestLateRefreshDoesNotReplaceANewAuthorization(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil {
		t.Fatal(err)
	}
	// 库里换成了新的授权，手上这份还是旧的：旧的刷新令牌已经作废
	fresh, err := service.token(t.Context(), connector.ID)
	if err != nil {
		t.Fatal(err)
	}
	fresh.AccessToken, fresh.RefreshToken = "access-new", "refresh-new"
	fake.set(func() { fake.access, fake.refresh = "access-new", "refresh-new" })
	sealed, err := service.sealToken(connector.ID, fresh)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.store.db.Exec(`UPDATE connectors SET token = ? WHERE id = ?`, sealed, connector.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil || statusOf(t, service, connector.ID) != StatusConnected {
		t.Errorf("要改用新的：%v，状态 %s", err, statusOf(t, service, connector.ID))
	}
	if token, err := service.token(t.Context(), connector.ID); err != nil || token.RefreshToken != "refresh-new" {
		t.Errorf("新的授权不能被盖掉：%+v %v", token, err)
	}
}

// 地址里带密钥的服务：接不上、读不出工具时，错误和日志里没有它；动态登记时对方回了读不懂的一段，里面的密钥也不写出来。
func TestSecretsStayOutOfErrorsAndLogs(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	var logged bytes.Buffer
	service.logger = slog.New(slog.NewTextHandler(&logged, nil))
	if _, _, err := service.Add(t.Context(), caller, AddInput{AnyAddress: true, URL: "https://127.0.0.1:1/PATH-KEY/mcp?key=QUERY-KEY", Client: ClientWeb}); !errors.Is(err, ErrUnreachable) ||
		strings.Contains(err.Error()+logged.String(), "-KEY") {
		t.Errorf("接不上：%v %s", err, logged.String())
	}
	// 要授权、找不到授权信息的：去找元数据的地址只带着路径，跳转以后的地址里只剩一节
	refusing := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/") {
			http.Redirect(w, r, "https://127.0.0.1:1/v2/PATH-KEY-123", http.StatusFound)
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer refusing.Close()
	service.publicClient = refusing.Client()
	if _, _, err := service.Add(t.Context(), caller, AddInput{AnyAddress: true, URL: refusing.URL + "/mcp/PATH-KEY-123?team=5&key=QUERY%2DKEY", Client: ClientWeb}); err == nil ||
		strings.Contains(err.Error()+logged.String(), "-KEY") || strings.Contains(err.Error(), "team=5") || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("找不到授权信息：%v %s", err, logged.String())
	}
	metadata := &oauthex.AuthServerMeta{Issuer: "https://as.example", RegistrationEndpoint: fake.server.URL + "/garbled"}
	fake.garbled = `{"client_secret":"BODY-KEY",`
	if err := service.registerClient(t.Context(), fake.server.Client(), metadata, &authorization{}); !errors.Is(err, ErrUnreachable) ||
		strings.Contains(err.Error()+logged.String(), "-KEY") {
		t.Errorf("登记的回答读不懂：%v %s", err, logged.String())
	}
}

// 换来的新令牌服务也不认：换过一次就标成授权过期，不来回换。
func TestRefusedAgainAfterRefreshNeedsReauthorization(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	fake.set(func() { fake.refuseAll = true })
	for range 2 {
		_, err := service.CallFor(verified(t.Context()), caller, searchCall)
		var reauthorize *ReauthorizeError
		if !errors.As(err, &reauthorize) || statusOf(t, service, connector.ID) != StatusExpired || fake.refreshes != 1 {
			t.Errorf("%v，状态 %s，刷新了 %d 次", err, statusOf(t, service, connector.ID), fake.refreshes)
		}
	}
}

// 正在换刷新令牌时主人重新接入完了：换来的（旧的那份授权的）不写进库，用新的授权。
func TestRefreshInFlightDoesNotOverwriteANewAuthorization(t *testing.T) {
	fake := newFakeService(t)
	service := openTestService(t, fake, nil)
	connector := connectFake(t, service, fake)
	fake.onRefresh = func() {
		sealed, err := service.sealToken(connector.ID, &oauth2.Token{AccessToken: "access-new", RefreshToken: "refresh-new"})
		if err == nil {
			err = service.store.authorized(context.Background(), connector.ID, connector.auth, sealed, StatusConnected, service.now())
		}
		if err != nil {
			t.Error(err)
		}
	}
	fake.set(func() { fake.access = "restarted" })
	_, _ = service.CallFor(verified(t.Context()), caller, searchCall)
	if token, err := service.token(t.Context(), connector.ID); err != nil || token.RefreshToken != "refresh-new" {
		t.Errorf("新的授权被盖掉了：%+v %v", token, err)
	}
}
