package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"golang.org/x/oauth2"
)

// errAuthorizationExpired 是刷新令牌也不行了（过期、被撤销）：要主人重新接入。
var errAuthorizationExpired = errors.New("授权过期了，要重新接入")

func (s *Service) sealToken(connectorID string, token *oauth2.Token) ([]byte, error) {
	data, err := json.Marshal(token)
	if err != nil {
		return nil, err
	}
	return s.sealer.seal(data, tokenPurpose(connectorID)), nil
}

// token 是连接器存的令牌；还没授权时为 nil。
func (s *Service) token(ctx context.Context, connectorID string) (*oauth2.Token, error) {
	sealed, err := s.store.sealedToken(ctx, connectorID)
	if err != nil || sealed == nil {
		return nil, err
	}
	data, err := s.sealer.open(sealed, tokenPurpose(connectorID))
	if err != nil {
		return nil, err
	}
	var token oauth2.Token
	if err := json.Unmarshal(data, &token); err != nil {
		return nil, err
	}
	return &token, nil
}

// savingSource 给连 MCP 的请求带上这个连接器的访问令牌：快过期时用刷新令牌换新的、加密存下；
// 刷新令牌也不行了（invalid_grant，或者本来就没有）就把连接器标成「授权过期」，交回 errAuthorizationExpired。
type savingSource struct {
	service   *Service
	connector Connector

	mu      sync.Mutex
	current *oauth2.Token // nil = 还没从库里读
}

func (t *savingSource) Token() (*oauth2.Token, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.service
	ctx, cancel := context.WithTimeout(context.Background(), discoveryTimeout) // 刷新不跟着某一次调用的期限走：换到的令牌大家共用
	defer cancel()
	if t.current == nil {
		token, err := s.token(ctx, t.connector.ID)
		if err != nil {
			return nil, err
		}
		if token == nil {
			s.expired(t.connector, "还没有令牌")
			return nil, errAuthorizationExpired
		}
		t.current = token
	}
	if t.current.Valid() {
		return t.current, nil
	}
	if t.current.RefreshToken == "" {
		s.expired(t.connector, "访问令牌过期了，又没有刷新令牌")
		return nil, errAuthorizationExpired
	}
	config, err := s.oauthConfig(ctx, t.connector)
	if err != nil {
		return nil, err
	}
	fresh, err := config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, s.clientFor(t.connector)), t.current).Token()
	if err != nil {
		var retrieve *oauth2.RetrieveError
		if errors.As(err, &retrieve) && retrieve.ErrorCode == "invalid_grant" {
			s.expired(t.connector, "刷新令牌不能用了")
			return nil, errAuthorizationExpired
		}
		return nil, err
	}
	sealed, err := s.sealToken(t.connector.ID, fresh)
	if err == nil {
		err = s.store.saveToken(ctx, t.connector.ID, sealed, s.now())
	}
	if err != nil {
		s.logger.Error("刷新到的令牌存不下（这次照用，下次还要刷新）", "connector", t.connector.ID, "err", err)
	}
	t.current = fresh
	return fresh, nil
}

// expired 把连接器标成「授权过期」（主人要重新接入）。
func (s *Service) expired(connector Connector, why string) {
	ctx, cancel := context.WithTimeout(context.Background(), discoveryTimeout)
	defer cancel()
	if err := s.store.setStatus(ctx, connector.ID, StatusExpired, s.now()); err != nil {
		s.logger.Error("标授权过期出错", "connector", connector.ID, "err", err)
	}
	s.logger.Warn("连接器的授权过期了：要主人重新接入", "connector", connector.ID, "person", connector.Person,
		"service", connector.Title(), "why", why)
	s.changed(connector.Person, connector.ID)
}

// watchUnauthorized 看着 MCP 服务的回答：带着令牌还回 401，就是授权被撤销了，标成「授权过期」。
type watchUnauthorized struct {
	base      http.RoundTripper
	connector Connector
	service   *Service
}

func (w watchUnauthorized) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := w.base.RoundTrip(request)
	if err == nil && response.StatusCode == http.StatusUnauthorized {
		w.service.expired(w.connector, "服务回了 401")
	}
	return response, err
}
