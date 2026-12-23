package connectors

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// flowLifetime 是发出去的授权（state）多久有效：主人要在这段时间里在对方那里登录、同意完。
const flowLifetime = 10 * time.Minute

// stateClientSeparator 把发起方（app / web）写在 state 的开头：state 过期了、库里没有时也知道该跳回哪一方。
// state 由 haro 自己生成，只当不透明的令牌用，库里那份才是依据。
const stateClientSeparator = "."

func verifierPurpose(state string) string    { return "verifier:" + state }
func tokenPurpose(connectorID string) string { return "token:" + connectorID }

// oauthConfig 是这个连接器的 OAuth 客户端设置（带上客户端密钥：常用服务的来自配置，动态登记的解开库里那份）。
func (s *Service) oauthConfig(ctx context.Context, connector Connector) (*oauth2.Config, error) {
	auth := connector.auth
	config := &oauth2.Config{ClientID: auth.ClientID, RedirectURL: s.callbackURL, Scopes: auth.Scopes,
		Endpoint: oauth2.Endpoint{AuthURL: auth.AuthURL, TokenURL: auth.TokenURL, AuthStyle: auth.AuthStyle}}
	switch auth.Registration {
	case registrationPreset:
		credentials, ok := s.credentials[connector.Preset]
		if !ok {
			return nil, fmt.Errorf("%w: 服务端没配 %s 的客户端", ErrUnsupported, connector.Preset)
		}
		config.ClientID, config.ClientSecret = credentials.ClientID, credentials.ClientSecret
	case registrationDynamic:
		stored, ok, err := s.store.oauthClientByID(ctx, auth.Issuer, s.callbackURL, auth.ClientID)
		switch {
		case err != nil:
			return nil, err
		case !ok || stored.expired(s.now()):
			return nil, errClientGone
		}
		if stored.Secret != nil {
			secret, err := s.sealer.open(stored.Secret, clientSecretPurpose(auth.Issuer))
			if err != nil {
				return nil, errClientGone
			}
			config.ClientSecret = string(secret)
		}
	}
	return config, nil
}

// beginFlow 发起一次授权：记下 state 和 PKCE 的 verifier，返回去对方那里同意的地址。
func (s *Service) beginFlow(ctx context.Context, connector Connector, client Client) (string, error) {
	config, err := s.oauthConfig(ctx, connector)
	if err != nil {
		return "", err
	}
	state := string(client) + stateClientSeparator + rand.Text()
	verifier := oauth2.GenerateVerifier()
	if err := s.store.insertFlow(ctx, state, flow{connectorID: connector.ID, verifier: s.sealer.seal([]byte(verifier), verifierPurpose(state)),
		client: client, auth: connector.auth}, s.now().Add(flowLifetime)); err != nil {
		return "", err
	}
	options := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("resource", connector.auth.Resource)}
	for key, value := range connector.auth.Params {
		options = append(options, oauth2.SetAuthURLParam(key, value))
	}
	return config.AuthCodeURL(state, options...), nil
}

// clientOfState 是 state 开头写的发起方（认不出时当 App：App 的系统登录框等的就是那个地址）。
func clientOfState(state string) Client {
	if prefix, _, ok := strings.Cut(state, stateClientSeparator); ok && Client(prefix) == ClientWeb {
		return ClientWeb
	}
	return ClientApp
}

// finishTimeout 是授权回来以后换令牌、连上、读工具清单一共最多多久。
const finishTimeout = time.Minute

// FinishAuthorization 处理对方授权完回来的请求（回调的查询参数）：只认 haro 发出去的 state（有时效、只用一次）；
// 换到令牌后加密存下、连上服务读出工具。不返回 error：结果都写进 Outcome（跳回发起方时带着），出错的细节写日志。
func (s *Service) FinishAuthorization(ctx context.Context, query url.Values) Outcome {
	// 授权码只能用一次：开始换令牌之后，关掉浏览器也要把令牌存下
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	state := query.Get("state")
	outcome := Outcome{Client: clientOfState(state), Result: ResultExpired}
	if state == "" {
		return outcome
	}
	taken, ok, err := s.store.takeFlow(ctx, state, s.now())
	if err != nil || !ok {
		if err != nil {
			s.logger.Error("读进行中的授权出错", "err", err)
			outcome.Result = ResultFailed
		}
		return outcome
	}
	outcome.Client, outcome.Connector = taken.client, taken.connectorID
	connector, err := s.store.connector(ctx, "", taken.connectorID)
	if err != nil {
		s.logger.Error("授权回来了，连接器读不出来", "connector", taken.connectorID, "err", err)
		outcome.Result = ResultFailed
		return outcome
	}
	if taken.auth.required() {
		connector.auth = taken.auth
	}
	outcome.Result = s.finish(ctx, connector, state, taken, query)
	s.changed(connector.Person, connector.ID)
	return outcome
}

func (s *Service) finish(ctx context.Context, connector Connector, state string, taken flow, query url.Values) Result {
	log := s.logger.With("connector", connector.ID, "person", connector.Person, "service", connector.Title())
	if code := query.Get("error"); code != "" { // OAuth 的错误码（RFC 6749 §4.1.2.1）
		log.Warn("对方说没授权", "error", firstRunes(code, 64))
		if code != "access_denied" {
			return ResultFailed
		}
		if connector.Status != StatusConnected { // 原来接好的，这次没同意：之前的授权照用
			_ = s.store.setStatus(ctx, connector.ID, StatusDenied, s.now())
		}
		return ResultDenied
	}
	if err := checkIssuer(query.Get("iss"), connector.auth); err != nil {
		log.Warn("授权回调的 iss 不对：不认", "err", err)
		return ResultFailed
	}
	verifier, err := s.sealer.open(taken.verifier, verifierPurpose(state))
	if err != nil {
		log.Error("PKCE 的 verifier 解不开", "err", err)
		return ResultFailed
	}
	config, err := s.oauthConfig(ctx, connector)
	if err != nil {
		log.Error("客户端设置不对", "err", err)
		return ResultFailed
	}
	exchangeCtx, cancel := context.WithTimeout(context.WithValue(ctx, oauth2.HTTPClient, s.clientFor(connector)), discoveryTimeout)
	defer cancel()
	token, err := config.Exchange(exchangeCtx, query.Get("code"), oauth2.VerifierOption(string(verifier)),
		oauth2.SetAuthURLParam("resource", connector.auth.Resource))
	if err != nil {
		log.Warn("用授权码换令牌没成", "err", tokenError(err))
		if connector.auth.Registration == registrationDynamic && clientGone(err) { // 下次点接入时重新登记
			if err := s.store.forgetOAuthClient(ctx, connector.auth.Issuer, s.callbackURL, connector.auth.ClientID); err != nil {
				log.Error("删掉对方不认的客户端出错", "err", err)
			}
		}
		return ResultFailed
	}
	connector.auth.Granted = grantedScopes(token, connector.auth.Scopes)
	if token.RefreshToken == "" {
		log.Warn("对方没给刷新令牌：访问令牌过期后要重新接入")
	}
	sealed, err := s.sealToken(connector.ID, token)
	if err != nil {
		log.Error("存令牌出错", "err", err)
		return ResultFailed
	}
	if err := s.store.authorized(ctx, connector.ID, connector.auth, sealed, StatusUnreachable, s.now()); err != nil {
		log.Error("存令牌出错", "err", err)
		return ResultFailed
	}
	s.live.forget(connector.ID) // 存好以后再丢掉手上旧的：这之后都用新的
	if err := s.refreshTools(ctx, connector); err != nil {
		log.Warn("授权好了，但连不上服务、读不出工具", "err", err)
		return ResultUnreachable
	}
	log.Info("连接器接好了")
	return ResultConnected
}

// grantedScopes 是主人真的同意了的权限：同意页上能一项一项去掉，对方在 scope 里写明给了哪些；没写的就是申请的全给了（RFC 6749 §5.1）。
func grantedScopes(token *oauth2.Token, requested []string) []string {
	if scope, _ := token.Extra("scope").(string); strings.TrimSpace(scope) != "" {
		return strings.Fields(scope)
	}
	return requested
}

// checkIssuer 按 RFC 9207 核对回调里的 iss：授权服务器声明会带时必须带、而且对得上；没声明却带了，也要对得上。
func checkIssuer(iss string, auth authorization) error {
	switch {
	case auth.IssParameter && iss == "":
		return errors.New("授权服务器声明会带 iss，回调里却没有")
	case iss != "" && iss != auth.Issuer:
		return fmt.Errorf("回调里的 iss %.200q 和授权服务器 %q 对不上", iss, auth.Issuer)
	}
	return nil
}

// revoke 请对方作废这个连接器的授权（RFC 7009；对方支持时）。尽力而为：不成功只写日志，不挡删除。
func (s *Service) revoke(ctx context.Context, connector Connector) {
	if connector.auth.RevocationURL == "" {
		return
	}
	s.live.flush(ctx, connector.ID) // 刚换来、还没存下的也要作废
	token, err := s.token(ctx, connector.ID)
	if err != nil || token == nil {
		return
	}
	value := token.RefreshToken
	if value == "" {
		value = token.AccessToken
	}
	config, err := s.oauthConfig(ctx, connector)
	if err != nil {
		return
	}
	form := url.Values{"token": {value}}
	if connector.auth.AuthStyle != oauth2.AuthStyleInHeader {
		form.Set("client_id", config.ClientID)
		if config.ClientSecret != "" {
			form.Set("client_secret", config.ClientSecret)
		}
	}
	revokeCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(revokeCtx, http.MethodPost, connector.auth.RevocationURL, strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if connector.auth.AuthStyle == oauth2.AuthStyleInHeader {
		request.SetBasicAuth(url.QueryEscape(config.ClientID), url.QueryEscape(config.ClientSecret))
	}
	response, err := s.clientFor(connector).Do(request)
	if err != nil {
		s.logger.Warn("请对方作废授权没成（haro 这边照样删掉）", "connector", connector.ID, "err", err)
		return
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		s.logger.Warn("请对方作废授权没成（haro 这边照样删掉）", "connector", connector.ID, "status", response.StatusCode)
	}
}
