package connectors

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/bukahou/haro/internal/buildinfo"
)

// discoveryTimeout 是找一个服务的授权信息（探测、读元数据、动态登记）一共最多等多久。
const discoveryTimeout = 20 * time.Second

// probeProtocolVersion 是探测时 initialize 报的 MCP 协议版本（只为看服务要不要授权；真正连接由 MCP 的 SDK 协商）。
const probeProtocolVersion = "2025-11-25"

// probe 是不带授权连一次服务的结果。
type probe struct {
	needsAuth  bool
	challenges []oauthex.Challenge // 401 的 WWW-Authenticate
}

// probeServer 不带授权发一次 MCP 的 initialize：2xx = 不要授权；401 = 要授权（带着 WWW-Authenticate 的提示）；别的都算连不上。
func probeServer(ctx context.Context, client *http.Client, serverURL string) (probe, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": probeProtocolVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "haro", "version": buildinfo.Version}}})
	if err != nil {
		return probe{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL, bytes.NewReader(body))
	if err != nil {
		return probe{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := client.Do(request)
	if err != nil {
		return probe{}, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		challenges, err := oauthex.ParseWWWAuthenticate(response.Header.Values("WWW-Authenticate"))
		if err != nil {
			return probe{}, fmt.Errorf("%w: WWW-Authenticate 读不了: %v", ErrUnreachable, err)
		}
		return probe{needsAuth: true, challenges: challenges}, nil
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return probe{}, nil
	}
	return probe{}, fmt.Errorf("%w: 服务回了 HTTP %d", ErrUnreachable, response.StatusCode)
}

// resourceMetadata 找这个服务的受保护资源元数据（RFC 9728）：先看 401 里给的地址，再按 MCP 规范试两个固定位置。
func resourceMetadata(ctx context.Context, client *http.Client, serverURL string, challenges []oauthex.Challenge) (*oauthex.ProtectedResourceMetadata, error) {
	type candidate struct{ metadata, resource string }
	var candidates []candidate
	for _, challenge := range challenges {
		if hint := challenge.Params["resource_metadata"]; hint != "" {
			candidates = append(candidates, candidate{hint, serverURL})
			break
		}
	}
	parsed, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	atPath, atRoot := *parsed, *parsed
	atPath.Path = "/.well-known/oauth-protected-resource/" + strings.TrimLeft(parsed.Path, "/")
	atPath.RawQuery, atRoot.RawQuery = "", ""
	atRoot.Path = "/.well-known/oauth-protected-resource"
	root := *parsed
	root.Path, root.RawQuery = "", ""
	candidates = append(candidates, candidate{atPath.String(), serverURL}, candidate{atRoot.String(), root.String()})
	var failures []string
	for _, c := range candidates {
		metadata, err := oauthex.GetProtectedResourceMetadata(ctx, c.metadata, c.resource, client)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		if len(metadata.AuthorizationServers) == 0 {
			return nil, fmt.Errorf("%w: 受保护资源的元数据里没有授权服务器", ErrUnsupported)
		}
		return metadata, nil
	}
	return nil, fmt.Errorf("%w: 找不到受保护资源的元数据（%s）", ErrUnsupported, strings.Join(failures, "；"))
}

// serverMetadata 读授权服务器的元数据（RFC 8414，或 OpenID Connect 的 discovery）。
func serverMetadata(ctx context.Context, client *http.Client, issuer string) (*oauthex.AuthServerMeta, error) {
	metadata, err := auth.GetAuthServerMetadata(ctx, issuer, client)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: 授权服务器 %s 的元数据: %v", ErrUnreachable, issuer, err)
	case metadata == nil:
		return nil, fmt.Errorf("%w: 授权服务器 %s 没有元数据", ErrUnsupported, issuer)
	}
	return metadata, nil
}

// fromMetadata 是按授权服务器的元数据填好的授权信息（客户端另外定）。
func fromMetadata(metadata *oauthex.AuthServerMeta, resource string, scopes []string) authorization {
	return authorization{Issuer: metadata.Issuer, AuthURL: metadata.AuthorizationEndpoint, TokenURL: metadata.TokenEndpoint,
		RevocationURL: metadata.RevocationEndpoint, Resource: resource, Scopes: scopes,
		IssParameter: metadata.AuthorizationResponseIssParameterSupported}
}

// requestedScopes 是要申请的权限：401 里点名的优先，其次是资源元数据里列的。
func requestedScopes(challenges []oauthex.Challenge, metadata *oauthex.ProtectedResourceMetadata) []string {
	for _, challenge := range challenges {
		if challenge.Scheme == "bearer" && challenge.Params["scope"] != "" {
			return strings.Fields(challenge.Params["scope"])
		}
	}
	return slices.Clone(metadata.ScopesSupported)
}

// clientAuthStyle 是换令牌时怎么带客户端凭证：按授权服务器支持的，优先放在表单里（OAuth 2.1 推荐）。
func clientAuthStyle(supported []string) oauth2.AuthStyle {
	switch {
	case slices.Contains(supported, "client_secret_post"):
		return oauth2.AuthStyleInParams
	case slices.Contains(supported, "client_secret_basic"):
		return oauth2.AuthStyleInHeader
	}
	return oauth2.AuthStyleAutoDetect
}

// registerClient 给填地址加的服务定客户端：支持 Client ID Metadata Document 就用 haro 公开的身份；
// 不然用动态登记的（每个授权服务器登记一次，存下来大家共用）；都不支持就接不了。
func (s *Service) registerClient(ctx context.Context, client *http.Client, metadata *oauthex.AuthServerMeta, auth *authorization) error {
	if metadata.ClientIDMetadataDocumentSupported && s.metadataURL != "" {
		auth.Registration, auth.ClientID, auth.AuthStyle = registrationMetadata, s.metadataURL, oauth2.AuthStyleInParams
		return nil
	}
	result := s.registering.DoChan(metadata.Issuer, func() (any, error) { // 同时加同一家的只登记一次
		shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), discoveryTimeout)
		defer cancel()
		return s.dynamicClient(shared, client, metadata)
	})
	select {
	case <-ctx.Done():
		return fmt.Errorf("%w: %v", ErrUnreachable, ctx.Err())
	case done := <-result:
		if done.Err != nil {
			return done.Err
		}
		stored := done.Val.(storedClient)
		auth.Registration, auth.ClientID, auth.AuthStyle = registrationDynamic, stored.ClientID, stored.AuthStyle
		return nil
	}
}

// dynamicClient 是在这个授权服务器动态登记的客户端：存着的还能用就用它；没有、过了期限、密钥解不开、对方不认了的重新登记一个。
func (s *Service) dynamicClient(ctx context.Context, client *http.Client, metadata *oauthex.AuthServerMeta) (storedClient, error) {
	stored, ok, err := s.store.oauthClient(ctx, metadata.Issuer, s.callbackURL)
	if err != nil {
		return storedClient{}, err
	}
	if ok && s.stillRegistered(ctx, client, metadata, stored) {
		return stored, nil
	}
	if metadata.RegistrationEndpoint == "" {
		return storedClient{}, fmt.Errorf("%w: 授权服务器 %s 只认事先登记的客户端", ErrUnsupported, metadata.Issuer)
	}
	method := "none"
	if style := clientAuthStyle(metadata.TokenEndpointAuthMethodsSupported); style == oauth2.AuthStyleInParams {
		method = "client_secret_post"
	} else if style == oauth2.AuthStyleInHeader {
		method = "client_secret_basic"
	}
	registered, err := oauthex.RegisterClient(ctx, metadata.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
		RedirectURIs: []string{s.callbackURL}, TokenEndpointAuthMethod: method, GrantTypes: []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"}, ClientName: clientName, ClientURI: s.clientURI, ApplicationType: "web"}, client)
	var refused *oauthex.ClientRegistrationError
	switch {
	case errors.As(err, &refused): // RFC 7591 §3.2.2：对方不收这样的登记
		return storedClient{}, fmt.Errorf("%w: 在 %s 动态登记客户端被拒：%.64q", ErrUnsupported, metadata.Issuer, refused.ErrorCode)
	case err != nil: // SDK 的错误里可能有对方回答的整段正文（带着刚发的密钥），不写出来
		return storedClient{}, fmt.Errorf("%w: 在 %s 动态登记客户端没成", ErrUnreachable, metadata.Issuer)
	}
	if len(registered.ClientID)+len(registered.ClientSecret) > maxCredentialBytes { // 先核对再存
		return storedClient{}, fmt.Errorf("%w: %s 给的客户端编号、密钥太长", ErrUnsupported, metadata.Issuer)
	}
	stored = storedClient{ClientID: registered.ClientID, AuthStyle: styleOf(registered.TokenEndpointAuthMethod)}
	if registered.ClientSecret != "" {
		stored.Secret = s.sealer.seal([]byte(registered.ClientSecret), clientSecretPurpose(metadata.Issuer))
		stored.ExpiresAt = registered.ClientSecretExpiresAt
	}
	if err := s.store.saveOAuthClient(ctx, metadata.Issuer, s.callbackURL, stored, s.now()); err != nil {
		return storedClient{}, err
	}
	s.logger.Info("在授权服务器动态登记了客户端", "issuer", metadata.Issuer, "auth_method", registered.TokenEndpointAuthMethod, "again", ok)
	return stored, nil
}

// stillRegistered 判断存着的客户端还能不能用。对方清掉了登记时，去同意的那一页只对主人显示出错、不跳回来（RFC 6749 §4.1.2.1），haro 收不到
// 消息，所以先问换令牌的地址：拿一个随便写的授权码去换，它要先认客户端（§5.2），不认就回 invalid_client；认得的回 invalid_grant。
// 别的回答（一时出错、连不上、只回 401 不写原因）看不出来，照旧用存着的。
func (s *Service) stillRegistered(ctx context.Context, client *http.Client, metadata *oauthex.AuthServerMeta, stored storedClient) bool {
	auth := authorization{Issuer: metadata.Issuer, AuthURL: metadata.AuthorizationEndpoint, TokenURL: metadata.TokenEndpoint,
		Registration: registrationDynamic, ClientID: stored.ClientID, AuthStyle: stored.AuthStyle}
	config, err := s.oauthConfig(ctx, Connector{auth: auth})
	if errors.Is(err, errClientGone) {
		return false
	}
	if err != nil {
		return true
	}
	_, err = config.Exchange(context.WithValue(ctx, oauth2.HTTPClient, client), "haro-check-"+rand.Text(), oauth2.VerifierOption(oauth2.GenerateVerifier()))
	return !clientGone(err)
}

// styleOf 是登记结果里的 token_endpoint_auth_method 对应的带法（RFC 7591 的默认是 client_secret_basic）。
func styleOf(method string) oauth2.AuthStyle {
	switch method {
	case "client_secret_post", "none":
		return oauth2.AuthStyleInParams
	}
	return oauth2.AuthStyleInHeader
}

// clientName 是 haro 作为 OAuth 客户端报的名字。
const clientName = "haro"

func clientSecretPurpose(issuer string) string { return "client_secret:" + issuer }
