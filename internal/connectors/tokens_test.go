package connectors

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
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
	fake.set(func() { fake.access = "restarted" })
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := service.CallFor(verified(t.Context()), caller, searchCall); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if fake.refreshes != 1 || statusOf(t, service, connector.ID) != StatusConnected {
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
		key := make([]byte, KeySize)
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
