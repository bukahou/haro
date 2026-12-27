package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"golang.org/x/oauth2"

	"github.com/bukahou/haro/internal/sealing"
	"github.com/bukahou/haro/internal/tools"
)

// errAuthorizationExpired 是刷新令牌也不行了（过期、被撤销、解不开）：要主人重新接入。
var errAuthorizationExpired = fmt.Errorf("%w：授权过期了，要重新接入", tools.ErrNotAuthorized)

// errNotPermitted 是令牌认得、就是不让用（403：这个账号、这份授权用不了这个地址）：换令牌没用。
var errNotPermitted = fmt.Errorf("%w：令牌认得，但是不让用", tools.ErrNotAuthorized)

// errClientGone 是动态登记的客户端用不了了（对方清掉了、过了期限、存着的密钥解不开）：重新接入时重新登记。
var errClientGone = errors.New("动态登记的客户端用不了了（要重新接入）")

func (s *Service) sealToken(connectorID string, token *oauth2.Token) ([]byte, error) {
	data, err := json.Marshal(token)
	if err != nil {
		return nil, err
	}
	return s.sealer.Seal(data, tokenPurpose(connectorID)), nil
}

// token 是库里存着的令牌；还没授权时为 nil。
func (s *Service) token(ctx context.Context, connectorID string) (*oauth2.Token, error) {
	token, _, err := s.storedToken(ctx, connectorID)
	return token, err
}

// storedToken 同 token，另外交回库里加密的那一份（写回去时核对有没有被换掉，见 store.replaceToken）。
func (s *Service) storedToken(ctx context.Context, connectorID string) (*oauth2.Token, []byte, error) {
	sealed, err := s.store.sealedToken(ctx, connectorID)
	if err != nil || sealed == nil {
		return nil, sealed, err
	}
	data, err := s.sealer.Open(sealed, tokenPurpose(connectorID))
	if err != nil {
		return nil, sealed, err
	}
	var token oauth2.Token
	if err := json.Unmarshal(data, &token); err != nil {
		return nil, sealed, err
	}
	return &token, sealed, nil
}

// tokenKeeper 管一个连接器的令牌，实现 MCP SDK 的 auth.OAuthHandler（每个请求带上令牌；服务回 401 时来换一次，SDK 把请求重发一次）。
//
//   - 快过期时、服务回 401 时用刷新令牌换新的，换来的先存进库再用。几处同时来换只换一次：排着队，轮到时已经换过的直接用新的。
//   - 对方一时出错（连不上、5xx）：令牌留着，下次再换。明说刷新令牌不行了（invalid_grant）、不收这个客户端、存着的解不开、换来的新令牌
//     服务也不认：标成「授权过期」，交回 errAuthorizationExpired。
//   - 存不下（库一时写不了）：先用着，之后每次用到、每分钟的检查、关闭时再存；连接闲置断开也不丢（按连接器留在 livePool 里）。
//   - 写库前核对库里还是换之前的那一份：主人这时重新接入了的，改用新的授权，不盖掉它、也不把它标成过期。
type tokenKeeper struct {
	service   *Service
	connector Connector // 授权信息是拿到这份令牌时的

	// renewed 是服务回 401 之后换来、还没见服务收下的访问令牌：它也被拒就是真的不行了
	renewed atomic.Pointer[string]

	mu      sync.Mutex
	current *oauth2.Token // nil = 还没从库里读
	stored  []byte        // 库里现在的那一份（加密的）
	unsaved bool          // current 还没存进库
	ended   bool          // 已经标成授权过期
}

// TokenSource 实现 auth.OAuthHandler。
func (k *tokenKeeper) TokenSource(context.Context) (oauth2.TokenSource, error) { return k, nil }

// Token 实现 oauth2.TokenSource：现在能用的令牌，快过期的先换新的。换令牌不跟着某一次调用的期限走：换到的大家共用。
func (k *tokenKeeper) Token() (*oauth2.Token, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), discoveryTimeout)
	defer cancel()
	if err := k.ready(ctx); err != nil {
		return nil, err
	}
	if !k.current.Valid() {
		if err := k.renew(ctx); err != nil {
			return nil, err
		}
	}
	return k.current, nil
}

// Authorize 实现 auth.OAuthHandler：服务不收带着的令牌（401）时换一个新的，返回 nil 以后 SDK 把请求重发一次。403 是没有这个权限，换令牌没用。
func (k *tokenKeeper) Authorize(_ context.Context, request *http.Request, response *http.Response) error {
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("%w（HTTP %d）", errNotPermitted, response.StatusCode)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), discoveryTimeout)
	defer cancel()
	if err := k.ready(ctx); err != nil {
		return err
	}
	if request.Header.Get("Authorization") != "Bearer "+k.current.AccessToken { // 等着的时候别处已经换过了
		return nil
	}
	if err := k.renew(ctx); err != nil {
		return err
	}
	k.renewed.Store(&k.current.AccessToken)
	return nil
}

// ready 保证手上有令牌（第一次用到时从库里读），顺带把上次没存下的存好。调用方拿着锁。
func (k *tokenKeeper) ready(ctx context.Context) error {
	if k.ended {
		return errAuthorizationExpired
	}
	if k.current != nil {
		if k.unsaved {
			k.save(ctx)
		}
		return nil
	}
	token, sealed, err := k.service.storedToken(ctx, k.connector.ID)
	k.stored = sealed
	switch {
	case errors.Is(err, sealing.ErrUnsealable):
		return k.end(ctx, "存着的授权解不开")
	case err != nil:
		return err
	case token == nil:
		return k.end(ctx, "还没有令牌")
	}
	k.current = token
	return nil
}

// renew 用刷新令牌换一个新的、存下。调用方拿着锁。
func (k *tokenKeeper) renew(ctx context.Context) error {
	if k.current.RefreshToken == "" {
		return k.end(ctx, "访问令牌不能用了，又没有刷新令牌")
	}
	config, err := k.service.oauthConfig(ctx, k.connector)
	switch {
	case errors.Is(err, errClientGone):
		return k.end(ctx, "动态登记的客户端用不了了")
	case err != nil:
		return err
	}
	exchange := context.WithValue(ctx, oauth2.HTTPClient, k.service.clientFor(k.connector))
	fresh, err := config.TokenSource(exchange, &oauth2.Token{RefreshToken: k.current.RefreshToken}).Token()
	switch {
	case err == nil:
	case oauthErrorCode(err) == "invalid_grant":
		return k.end(ctx, "刷新令牌不能用了")
	case refused(err) && k.connector.auth.Registration == registrationPreset: // 重新同意也没用：是服务端的配置
		k.service.logger.Error("对方不认服务端配的客户端：核对它的编号和密钥", "connector", k.connector.ID, "service", k.connector.Title(), "err", tokenError(err))
		return fmt.Errorf("%w：对方不认服务端配的客户端：%w", tools.ErrNotAuthorized, tokenError(err))
	case clientGone(err) && k.connector.auth.Registration == registrationDynamic:
		if err := k.service.store.forgetOAuthClient(ctx, k.connector.auth.Issuer, k.service.callbackURL, k.connector.auth.ClientID); err != nil {
			k.service.logger.Error("删掉对方不认的客户端出错", "connector", k.connector.ID, "err", err)
		}
		return k.end(ctx, "对方不认动态登记的客户端了")
	case refused(err):
		return k.end(ctx, "对方不收这份授权了")
	default:
		return fmt.Errorf("%w：换令牌没成（多半是一时的）：%w", tools.ErrNotAuthorized, tokenError(err))
	}
	k.current, k.unsaved = fresh, true
	k.save(ctx)
	return nil
}

// save 把手上的令牌存进库；库里已经不是换之前的那一份（主人重新接入了）时改用库里的。调用方拿着锁。
func (k *tokenKeeper) save(ctx context.Context) {
	s := k.service
	sealed, err := s.sealToken(k.connector.ID, k.current)
	var saved bool
	if err == nil {
		saved, err = s.store.replaceToken(ctx, k.connector.ID, k.stored, sealed, s.now())
	}
	switch {
	case err != nil:
		s.logger.Error("换到的令牌一时存不下（先用着，过会儿再存）", "connector", k.connector.ID, "err", err)
	case saved:
		k.stored, k.unsaved = sealed, false
	default:
		k.unsaved = false
		k.adopt(ctx)
	}
}

// adopt 看库里的授权是不是已经换成别的了（主人刚重新接入完），是就改用它。调用方拿着锁。
func (k *tokenKeeper) adopt(ctx context.Context) bool {
	connector, err := k.service.store.connector(ctx, "", k.connector.ID)
	if err != nil {
		return false
	}
	token, sealed, err := k.service.storedToken(ctx, k.connector.ID)
	if err != nil || token == nil || bytes.Equal(sealed, k.stored) {
		return false
	}
	k.connector, k.current, k.stored, k.unsaved = connector, token, sealed, false
	return true
}

// end：这份授权不能用了，标成「授权过期」；库里已经换成新的授权时改用新的（返回 nil）。调用方拿着锁。
func (k *tokenKeeper) end(ctx context.Context, why string) error {
	if k.adopt(ctx) {
		return nil
	}
	k.ended = true
	k.service.expired(ctx, k.connector, k.stored, why)
	return errAuthorizationExpired
}

// flush 把还没存下的令牌存好（没有就什么都不做；正在换的下次再说）。
func (k *tokenKeeper) flush(ctx context.Context) {
	if !k.mu.TryLock() {
		return
	}
	defer k.mu.Unlock()
	if k.unsaved && !k.ended {
		k.save(ctx)
	}
}

// expired 把连接器标成「授权过期」（主人要重新接入）；stored 是不能用了的那一份，库里已经不是它时不标。
func (s *Service) expired(ctx context.Context, connector Connector, stored []byte, why string) {
	if err := s.store.expireToken(ctx, connector.ID, stored, s.now()); err != nil {
		s.logger.Error("标授权过期出错", "connector", connector.ID, "err", err)
	}
	s.logger.Warn("连接器的授权过期了：要主人重新接入", "connector", connector.ID, "person", connector.Person,
		"service", connector.Title(), "why", why)
	s.changed(connector.Person, connector.ID)
}

// watchRenewed 看着服务的回答：刚换来的令牌它也不认（又回了 401），就是真的不行了，标成「授权过期」。
type watchRenewed struct {
	base   http.RoundTripper
	keeper *tokenKeeper
}

func (w watchRenewed) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := w.base.RoundTrip(request)
	renewed := w.keeper.renewed.Load()
	if err != nil || renewed == nil || request.Header.Get("Authorization") != "Bearer "+*renewed || !w.keeper.renewed.CompareAndSwap(renewed, nil) {
		return response, err
	}
	if response.StatusCode == http.StatusUnauthorized {
		w.keeper.mu.Lock()
		defer w.keeper.mu.Unlock()
		if w.keeper.current.AccessToken == *renewed {
			ctx, cancel := context.WithTimeout(context.Background(), discoveryTimeout)
			defer cancel()
			_ = w.keeper.end(ctx, "换来的新令牌服务也不认")
		}
	}
	return response, nil
}

// --- 授权服务器回的错误

// oauthErrorCode 是授权服务器回的错误码（RFC 6749 §5.2）；不是它回的、没写错误码的为空。
func oauthErrorCode(err error) string {
	var retrieve *oauth2.RetrieveError
	if errors.As(err, &retrieve) {
		return retrieve.ErrorCode
	}
	return ""
}

// clientGone 判断授权服务器是不是明说没有这个客户端了（invalid_client）。只有这一种才删登记、重新登记；别的说法不一定是客户端的问题。
func clientGone(err error) bool { return oauthErrorCode(err) == "invalid_client" }

// refused 判断授权服务器是不是不收这个客户端、这份授权：invalid_client、unauthorized_client（不许它这样用），或者只回了 401、没写错误码。
// 再试也一样，要重新接入。
func refused(err error) bool {
	var retrieve *oauth2.RetrieveError
	if !errors.As(err, &retrieve) {
		return false
	}
	return retrieve.ErrorCode == "invalid_client" || retrieve.ErrorCode == "unauthorized_client" ||
		retrieve.ErrorCode == "" && retrieve.Response != nil && retrieve.Response.StatusCode == http.StatusUnauthorized
}

// tokenError 只留状态码和错误码：oauth2 的错误里有对方回答的整段正文，可能带着令牌，不能进日志、进交给模型的说明。
func tokenError(err error) error {
	var retrieve *oauth2.RetrieveError
	if !errors.As(err, &retrieve) {
		return err
	}
	status := 0
	if retrieve.Response != nil {
		status = retrieve.Response.StatusCode
	}
	if retrieve.ErrorCode == "" {
		return fmt.Errorf("授权服务器回了 HTTP %d", status)
	}
	return fmt.Errorf("授权服务器回了 HTTP %d（%.64q）", status, retrieve.ErrorCode)
}
