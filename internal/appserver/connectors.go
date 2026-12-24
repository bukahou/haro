package appserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/connectors"
)

// 连接器：每个账号自己接的外部服务。添加、重新接入返回去对方那里同意的地址；对方授权完回到 ConnectorCallbackPath
// （浏览器跳转，手写挂载），haro 换好授权后跳回发起的一方 —— 只有两个固定地址（App 的 connectorAppReturn、网页版的连接器页），
// ⛔ 不接受请求里带来的地址。

// ConnectorCallbackPath、ConnectorMetadataPath 是授权完回来的地址、haro 公开的客户端身份（组装连接器时拼成公网地址）。
const (
	ConnectorCallbackPath = PathPrefix + "connectors/oauth/callback"
	ConnectorMetadataPath = PathPrefix + "connectors/oauth/client-metadata"
	connectorAppReturn    = "haro://connectors/callback"
	connectorWebPath      = "/me/connectors" // 网页版的连接器页（web/ 里同名的路由）
)

// Connectors 是连接器（internal/connectors.Service 实现）。
type Connectors interface {
	List(ctx context.Context, person string) ([]connectors.Connector, error)
	Presets(ctx context.Context, person string) ([]connectors.PresetState, error)
	Unrevoked(ctx context.Context, person string) ([]connectors.Connector, error)
	NeedsSendAccess(connector connectors.Connector) bool
	Add(ctx context.Context, person string, input connectors.AddInput) (connectors.Connector, string, error)
	Authorize(ctx context.Context, person, id string, client connectors.Client) (string, error)
	SetTools(ctx context.Context, person, id string, changes map[string]bool) (connectors.Connector, error)
	Remove(ctx context.Context, person, id string) error
	FinishAuthorization(ctx context.Context, query url.Values) connectors.Outcome
	ClientMetadata() (connectors.ClientMetadata, bool)
}

// connectorsFor 是这次请求的账号本人（连接器按他存）；没开连接器时回 501。
func (s *Server) connectorsFor(ctx context.Context) (string, *problemReply) {
	account, denied := s.connectorAccount(ctx)
	return account.OwnerPerson, denied
}

// connectorAccount 同 connectorsFor，交出整个账号（要看角色时用）。
func (s *Server) connectorAccount(ctx context.Context) (accounts.Account, *problemReply) {
	account, denied := s.me(ctx)
	if denied != nil {
		return accounts.Account{}, denied
	}
	if s.opts.Connectors == nil {
		reply := s.absent(ctx, appapi.UnavailableFeatureConnectors)
		return accounts.Account{}, &reply
	}
	return account, nil
}

func (s *Server) connectorsProblem(ctx context.Context, what string, err error) problemReply {
	switch {
	case errors.Is(err, connectors.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
	case errors.Is(err, connectors.ErrAddressNotAllowed):
		return s.fail(ctx, http.StatusForbidden, appapi.ErrorCodeForbidden, nil)
	case errors.Is(err, connectors.ErrExists):
		return s.fail(ctx, http.StatusConflict, appapi.ErrorCodeConflict, nil)
	case errors.Is(err, connectors.ErrFull):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "connector.full", map[string]string{"limit": strconv.Itoa(connectors.MaxPerPerson)}))
	case errors.Is(err, connectors.ErrInvalid):
		if issue, ok := businessIssue(err); ok {
			return s.invalid(ctx, issue)
		}
		return s.fail(ctx, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": err.Error()})
	case errors.Is(err, connectors.ErrUnsupported):
		s.logger.Warn("连接器接不了", "what", what, "err", err)
		return s.fail(ctx, http.StatusUnprocessableEntity, appapi.ErrorCodeConnectorUnsupported, nil)
	case errors.Is(err, connectors.ErrUnreachable):
		s.logger.Warn("连不上连接器的服务", "what", what, "err", err)
		return s.fail(ctx, http.StatusBadGateway, appapi.ErrorCodeConnectorUnreachable, nil)
	}
	return s.internalError(ctx, what, err)
}

// connectorOf 是给 App 的连接器：常用服务的名字按这次请求的语言。
func (s *Server) connectorOf(ctx context.Context, connector connectors.Connector) appapi.Connector {
	out := appapi.Connector{Id: connector.ID, Name: connector.Name, Url: connector.URL, Status: appapi.ConnectorStatus(connector.Status),
		Tools: make([]appapi.ConnectorTool, 0, len(connector.Tools)), CreatedAt: connector.CreatedAt}
	language := s.languageOf(ctx)
	if connector.Preset != "" {
		out.Preset = &connector.Preset
		out.Name = s.texts.say(language, "connector."+connector.Preset+".name", nil)
	}
	if connector.Status != connectors.StatusConnected {
		out.StatusNote = new(s.texts.say(language, "connector.status."+string(connector.Status), nil))
	}
	if s.needsSendAccess(connector) {
		out.SendNote = new(s.texts.say(language, "connector.send_note", nil))
	}
	if connector.Unlisted > 0 {
		out.ToolsNote = new(s.texts.say(language, "connector.tools_unlisted", map[string]string{"count": strconv.Itoa(len(connector.Tools))}))
	}
	if !connector.ConnectedAt.IsZero() {
		out.ConnectedAt = &connector.ConnectedAt
	}
	if !connector.LastUsedAt.IsZero() {
		out.LastUsedAt, out.LastUsedTool = &connector.LastUsedAt, new(connector.LastUsedTool())
	}
	for _, tool := range connector.Tools {
		item := appapi.ConnectorTool{Name: tool.Name, Description: tool.Description, ReadOnly: tool.ReadOnly,
			RequiresConfirmation: tool.NeedsConfirmation(), Enabled: tool.Enabled}
		if tool.Title != "" {
			item.Title = &tool.Title
		}
		if tool.Issue != "" {
			item.UnavailableNote = new(s.texts.say(language, "connector.tool_issue."+string(tool.Issue), nil))
		} else if len(tool.Changes) > 0 {
			notes := make([]string, 0, len(tool.Changes))
			for _, change := range tool.Changes {
				notes = append(notes, s.texts.say(language, "connector.tool_change."+string(change), nil))
			}
			item.AdjustedNote = new(strings.Join(notes, " "))
		}
		out.Tools = append(out.Tools, item)
	}
	return out
}

// presetDescription 是一个常用服务能做什么；开了替主人发邮件的，写明能发、点了才发。
func (s *Server) presetDescription(language string, preset connectors.Preset) string {
	key := "connector." + preset.Key + ".description"
	if preset.Sending != nil && s.opts.Mail != nil {
		key += "_sending"
	}
	return s.texts.say(language, key, nil)
}

// ListConnectors 实现 appapi.StrictServerInterface。
func (s *Server) ListConnectors(ctx context.Context, _ appapi.ListConnectorsRequestObject) (appapi.ListConnectorsResponseObject, error) {
	person, denied := s.connectorsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	list, err := s.opts.Connectors.List(ctx, person)
	if err != nil {
		return s.connectorsProblem(ctx, "列连接器", err), nil
	}
	presets, err := s.opts.Connectors.Presets(ctx, person)
	if err != nil {
		return s.connectorsProblem(ctx, "列常用服务", err), nil
	}
	out := appapi.ListConnectors200JSONResponse{Connectors: make([]appapi.Connector, 0, len(list)),
		Presets: make([]appapi.ConnectorPreset, 0, len(presets))}
	for _, connector := range list {
		out.Connectors = append(out.Connectors, s.connectorOf(ctx, connector))
	}
	language := s.languageOf(ctx)
	for _, preset := range presets {
		out.Presets = append(out.Presets, appapi.ConnectorPreset{Key: preset.Key, Available: preset.Available, Added: preset.Added,
			Name: s.texts.say(language, "connector."+preset.Key+".name", nil), Description: s.presetDescription(language, preset.Preset)})
	}
	return out, nil
}

// AddConnector 实现 appapi.StrictServerInterface。自己填地址只有管理员的账号行，别的只能接列出来的常用服务（403）。
func (s *Server) AddConnector(ctx context.Context, request appapi.AddConnectorRequestObject) (appapi.AddConnectorResponseObject, error) {
	account, denied := s.connectorAccount(ctx)
	if denied != nil {
		return *denied, nil
	}
	input := connectors.AddInput{Preset: deref(request.Body.Preset), URL: deref(request.Body.Url), Client: connectors.Client(request.Body.Client),
		AnyAddress: account.Role == accounts.RoleAdmin}
	connector, authorizeURL, err := s.opts.Connectors.Add(ctx, account.OwnerPerson, input)
	if err != nil {
		return s.connectorsProblem(ctx, "加连接器", err), nil
	}
	out := appapi.AddConnector201JSONResponse{Connector: s.connectorOf(ctx, connector)}
	if authorizeURL != "" {
		out.AuthorizeUrl = &authorizeURL
	}
	return out, nil
}

// RemoveConnector 实现 appapi.StrictServerInterface。
func (s *Server) RemoveConnector(ctx context.Context, request appapi.RemoveConnectorRequestObject) (appapi.RemoveConnectorResponseObject, error) {
	person, denied := s.connectorsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	if err := s.opts.Connectors.Remove(ctx, person, request.ConnectorId); err != nil {
		return s.connectorsProblem(ctx, "删连接器", err), nil
	}
	return appapi.RemoveConnector204Response{}, nil
}

// AuthorizeConnector 实现 appapi.StrictServerInterface。
func (s *Server) AuthorizeConnector(ctx context.Context, request appapi.AuthorizeConnectorRequestObject) (appapi.AuthorizeConnectorResponseObject, error) {
	person, denied := s.connectorsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	authorizeURL, err := s.opts.Connectors.Authorize(ctx, person, request.ConnectorId, connectors.Client(request.Body.Client))
	if err != nil {
		return s.connectorsProblem(ctx, "重新接入连接器", err), nil
	}
	return appapi.AuthorizeConnector200JSONResponse{AuthorizeUrl: authorizeURL}, nil
}

// SetConnectorTools 实现 appapi.StrictServerInterface。
func (s *Server) SetConnectorTools(ctx context.Context, request appapi.SetConnectorToolsRequestObject) (appapi.SetConnectorToolsResponseObject, error) {
	person, denied := s.connectorsFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	changes := make(map[string]bool, len(request.Body.Tools))
	for _, change := range request.Body.Tools {
		changes[change.Name] = change.Enabled
	}
	connector, err := s.opts.Connectors.SetTools(ctx, person, request.ConnectorId, changes)
	if err != nil {
		return s.connectorsProblem(ctx, "开关连接器的工具", err), nil
	}
	return appapi.SetConnectorTools200JSONResponse(s.connectorOf(ctx, connector)), nil
}

// GetConnectorClientMetadata 实现 appapi.StrictServerInterface：haro 公开的客户端身份（给授权服务器读）。
func (s *Server) GetConnectorClientMetadata(ctx context.Context, _ appapi.GetConnectorClientMetadataRequestObject) (appapi.GetConnectorClientMetadataResponseObject, error) {
	if s.closed(appapi.UnavailableFeatureConnectors) {
		return s.absent(ctx, appapi.UnavailableFeatureConnectors), nil
	}
	if s.opts.Connectors == nil {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	metadata, ok := s.opts.Connectors.ClientMetadata()
	if !ok {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	out := appapi.GetConnectorClientMetadata200JSONResponse{ClientId: metadata.ClientID, ClientName: metadata.ClientName,
		RedirectUris: metadata.RedirectURIs, GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
		TokenEndpointAuthMethod: "none"}
	if metadata.ClientURI != "" {
		out.ClientUri = &metadata.ClientURI
	}
	return out, nil
}

// finishConnectorAuthorization 是对方授权完回来的地址：交给连接器处理，跳回发起的一方（带上结果和哪个连接器）。
func (s *Server) finishConnectorAuthorization(w http.ResponseWriter, r *http.Request) {
	if s.closed(appapi.UnavailableFeatureConnectors) {
		s.writeAbsent(w, r, appapi.UnavailableFeatureConnectors)
		return
	}
	if s.opts.Connectors == nil {
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	}
	outcome := s.opts.Connectors.FinishAuthorization(r.Context(), r.URL.Query())
	target := connectorAppReturn
	if outcome.Client == connectors.ClientWeb && s.opts.WebURL != "" {
		target = strings.TrimRight(s.opts.WebURL, "/") + connectorWebPath
	}
	query := url.Values{"result": {string(outcome.Result)}}
	if outcome.Connector != "" {
		query.Set("connector", outcome.Connector)
	}
	http.Redirect(w, r, target+"?"+query.Encode(), http.StatusFound)
}
