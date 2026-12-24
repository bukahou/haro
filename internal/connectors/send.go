package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/tools"
)

// 替主人发出去（发邮件）：模型够不着，只有主人在 App 里点了头以后才走这里（由调用的一方核对点的是哪一件，见 outgoingmail.Approval）。

// 发不了的原因（errors.Is 判断）；没接的是 ErrNotAttached，授权过期的是 *ReauthorizeError。
var (
	// ErrSendingOff：服务端没开「替主人发」，或者这个服务不能替他发
	ErrSendingOff = errors.New("没开替主人发")
	// ErrNoSendAccess：主人没同意过发的权限，要重新接入
	ErrNoSendAccess = errors.New("主人没有同意发的权限")
)

// scopes 是向这个服务申请的权限；sending 是连「替主人发」的一起。
func (p Preset) scopes(sending bool) []string {
	if !sending || p.Sending == nil {
		return p.Scopes
	}
	return append(slices.Clone(p.Scopes), p.Sending.Scope)
}

// SendingScopes 是开着「替主人发」时向各个常用服务申请的权限（隐私政策照它写）：键是 Preset.Key。
func SendingScopes(sending bool) map[string][]string {
	scopes := map[string][]string{}
	for _, preset := range Presets {
		scopes[preset.Key] = preset.scopes(sending)
	}
	return scopes
}

// CanSend 判断现在能不能用这个人接的 presetKey 替他发；不能的返回原因。只看这边存着的，不去连对方。
func (s *Service) CanSend(ctx context.Context, person, presetKey string) error {
	_, _, err := s.senderOf(ctx, person, presetKey)
	return err
}

func (s *Service) senderOf(ctx context.Context, person, presetKey string) (Connector, Sending, error) {
	preset, known := PresetOf(presetKey)
	if !known || preset.Sending == nil || !s.sendingOn {
		return Connector{}, Sending{}, ErrSendingOff
	}
	connectors, err := s.store.list(ctx, person)
	if err != nil {
		return Connector{}, Sending{}, err
	}
	index := slices.IndexFunc(connectors, func(connector Connector) bool { return connector.Preset == presetKey })
	switch {
	case index < 0 || !offeredStatus(connectors[index].Status):
		return Connector{}, Sending{}, ErrNotAttached
	case connectors[index].Status == StatusExpired:
		return Connector{}, Sending{}, &ReauthorizeError{Service: connectors[index].Title()}
	case !slices.Contains(connectors[index].auth.Granted, preset.Sending.Scope):
		return Connector{}, Sending{}, ErrNoSendAccess
	}
	return connectors[index], *preset.Sending, nil
}

// NeedsSendAccess 判断这个连接器是不是能替主人发、他却还没同意过（页面上写明要重新接入）。
func (s *Service) NeedsSendAccess(connector Connector) bool {
	preset, _ := PresetOf(connector.Preset)
	return s.sendingOn && preset.Sending != nil && offeredStatus(connector.Status) && !slices.Contains(connector.auth.Granted, preset.Sending.Scope)
}

// SendApproved 照主人点了头的那一件调服务的发送工具，只调一次，参数一项都不丢：发出去以后没等到结果的、替主人答过「只这一次」以后对方才说出错的
// 是 brain.ErrOutcomeUnknown（⛔ 不再发），别的错误都是确定没做。对方发之前反过来要的那次确认由这里替主人答「只这一次」：这条连接只为这一次
// 调用开，答的就是主人刚点的这一件。
func (s *Service) SendApproved(ctx context.Context, person, presetKey string, arguments map[string]any) (string, error) {
	connector, sending, err := s.senderOf(ctx, person, presetKey)
	if err != nil {
		return "", err
	}
	s.live.mu.Lock()
	spec := s.specLocked(connector)
	s.live.mu.Unlock()
	var asked atomic.Int32
	var agreed atomic.Bool // 答过「只这一次」：从这时起对方可能已经在做了
	spec.URL, spec.Consent = sending.URL, func(_ context.Context, request tools.ConsentRequest) (map[string]any, bool) {
		if asked.Add(1) > 1 || !offersChoice(request.Schema, sending.ConsentField, sending.ConsentOnce) {
			s.logger.Warn("服务要的确认不是认得的那种：不同意，没有发", "connector", connector.ID, "service", connector.Title())
			agreed.Store(false) // 又问一遍 = 还没做；这次不同意，就不会做了
			return nil, false
		}
		agreed.Store(true)
		return map[string]any{sending.ConsentField: sending.ConsentOnce}, true
	}
	connection := tools.NewRemoteConnection(spec, nil, s.logger)
	defer func() { _ = connection.Close() }()
	if err := s.store.used(ctx, connector.ID, sending.Tool, s.now()); err != nil {
		s.logger.Warn("没记下上次用连接器的时间", "connector", connector.ID, "err", err)
	}
	text, err := connection.CallOnce(ctx, sending.Tool, arguments)
	var protocol *jsonrpc.Error
	broken := errors.As(err, &protocol) && protocol.Code == jsonrpc.CodeInternalError // 对方里面出错了
	switch {
	case err == nil:
		return text, nil
	case errors.Is(err, brain.ErrOutcomeUnknown): // 不换成「授权过期了」那几种：那是确定没做
		return "", err
	case (agreed.Load() || broken) && !errors.Is(err, tools.ErrNotAuthorized): // 做没做说不准：点过头以后对方可能做完了才出错
		return "", fmt.Errorf("%w（%w）", brain.ErrOutcomeUnknown, err)
	}
	return "", s.callFailure(ctx, connector, err)
}

// offersChoice 判断要填的几项里有没有 field 这一项、能选 choice，而且没有别的必填的。
func offersChoice(schema json.RawMessage, field, choice string) bool {
	var form struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if json.Unmarshal(schema, &form) != nil {
		return false
	}
	return slices.Contains(form.Properties[field].Enum, choice) && !slices.ContainsFunc(form.Required, func(name string) bool { return name != field })
}
