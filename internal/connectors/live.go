package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/tools"
)

// 到各个服务的 MCP 会话：按连接器用到时才连，闲置一段时间断开（下次用到时重连），授权换了就丢掉重连。
const (
	idleAfter = 10 * time.Minute
	idleCheck = time.Minute
	// connectTimeout 是授权完连服务、读工具最多等多久
	connectTimeout = 20 * time.Second
)

type liveConnection struct {
	connection *tools.RemoteConnection
	lastUsed   time.Time
	refused    bool // 这个地址不让用（errNotPermitted）：先用原来的，到闲置断开的时候再试
}

// liveKey 是哪个连接器、连到它的哪个地址（见 Preset.FullURL）。
type liveKey struct{ connector, address string }

type livePool struct {
	mu     sync.Mutex
	byKey  map[liveKey]*liveConnection
	tokens map[string]*tokenKeeper // 要授权的连接器的令牌：连接闲置断开了也留着（可能有还没存下的）
}

func newLivePool() *livePool {
	return &livePool{byKey: map[liveKey]*liveConnection{}, tokens: map[string]*tokenKeeper{}}
}

// connect 连上这个连接器：先连内容给得全的那个地址（Connector.address），它不让用时连原来的。
// 别的失败（授权过期、换令牌没成、一时连不上）两个地址都一样，不换。返回连着的是哪个地址。
func (s *Service) connect(ctx context.Context, connector Connector) (server *tools.MCPServer, address string, err error) {
	if address = connector.address(); address != connector.URL && !s.refusedBefore(connector, address) {
		if server, err = s.connectionTo(connector, address).Connected(ctx); !errors.Is(err, errNotPermitted) {
			return server, address, err
		}
		s.noteRefused(connector, address, err)
	}
	server, err = s.connectionTo(connector, connector.URL).Connected(ctx)
	return server, connector.URL, err
}

func (s *Service) refusedBefore(connector Connector, address string) bool {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	live := s.live.byKey[liveKey{connector: connector.ID, address: address}]
	return live != nil && live.refused
}

func (s *Service) noteRefused(connector Connector, address string, err error) {
	s.logger.Warn("内容给得全的那个地址不让用：先用原来的", "connector", connector.ID, "service", connector.Title(), "err", err)
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	if live := s.live.byKey[liveKey{connector: connector.ID, address: address}]; live != nil {
		live.refused = true
	}
}

// connectionTo 是到这个连接器的这个地址的连接（还没有就建，不马上连）。
func (s *Service) connectionTo(connector Connector, address string) *tools.RemoteConnection {
	key := liveKey{connector: connector.ID, address: address}
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	if live, ok := s.live.byKey[key]; ok {
		live.lastUsed = s.now()
		return live.connection
	}
	spec := s.specLocked(connector)
	spec.URL = address
	connection := tools.NewRemoteConnection(spec, nil, s.logger)
	s.live.byKey[key] = &liveConnection{connection: connection, lastUsed: s.now()}
	return connection
}

// specLocked 是连这个连接器的服务的设置，带上它的授权（同一个连接器的几条连接共用一份令牌）。调用方拿着 s.live.mu。
func (s *Service) specLocked(connector Connector) tools.ServerSpec {
	spec := tools.ServerSpec{Name: connector.Title(), URL: connector.URL, Client: s.clientFor(connector)}
	if connector.auth.required() {
		keeper, ok := s.live.tokens[connector.ID]
		if !ok {
			keeper = &tokenKeeper{service: s, connector: connector}
			s.live.tokens[connector.ID] = keeper
		}
		spec.Authorization, spec.Client = keeper, watched(spec.Client, keeper)
	}
	return spec
}

// watched 是看着刚换来的令牌收没收下的客户端（不改原来的）。
func watched(client *http.Client, keeper *tokenKeeper) *http.Client {
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone := *client
	clone.Transport = watchRenewed{base: base, keeper: keeper}
	return &clone
}

// forget 断开会话、丢掉手上的令牌（授权换了、删掉了；下次用到时从库里读）。
func (p *livePool) forget(id string) {
	p.mu.Lock()
	delete(p.tokens, id)
	p.mu.Unlock()
	p.drop(id)
}

// flush 把还没存下的令牌存进库；ids 为空 = 全部。
func (p *livePool) flush(ctx context.Context, ids ...string) {
	p.mu.Lock()
	var keepers []*tokenKeeper
	for id, keeper := range p.tokens {
		if len(ids) == 0 || slices.Contains(ids, id) {
			keepers = append(keepers, keeper)
		}
	}
	p.mu.Unlock()
	for _, keeper := range keepers {
		keeper.flush(ctx)
	}
}

// drop 断开这个连接器的会话（到哪个地址的都断）。
func (p *livePool) drop(id string) {
	p.closeWhere(func(key liveKey, _ *liveConnection) bool { return key.connector == id })
}

// closeIdle 断开闲置到 before 之前的会话。
func (p *livePool) closeIdle(before time.Time) {
	p.closeWhere(func(_ liveKey, live *liveConnection) bool { return live.lastUsed.Before(before) })
}

func (p *livePool) closeWhere(which func(key liveKey, live *liveConnection) bool) {
	p.mu.Lock()
	var closing []*liveConnection
	for key, live := range p.byKey {
		if which(key, live) {
			closing = append(closing, live)
			delete(p.byKey, key)
		}
	}
	p.mu.Unlock()
	for _, live := range closing {
		_ = live.connection.Close()
	}
}

func (p *livePool) closeAll() {
	p.closeIdle(time.Now().Add(time.Hour * 24 * 365))
}

// watchIdle 每隔一会儿断开闲置的会话，直到 ctx 结束。
func (s *Service) watchIdle(ctx context.Context) {
	ticker := time.NewTicker(idleCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.live.closeIdle(s.now().Add(-idleAfter))
			s.live.flush(ctx)
		}
	}
}

// refreshTools 连上服务（重新连），读出它报的名字和工具，存下来、标成已接好。连不上时连接器是「连不上」（授权被拒的是「授权过期」）。
func (s *Service) refreshTools(ctx context.Context, connector Connector) error {
	s.live.drop(connector.ID)
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	server, _, err := s.connect(connectCtx, connector)
	if err != nil {
		if current, readErr := s.store.connector(ctx, "", connector.ID); readErr == nil && current.Status != StatusExpired {
			_ = s.store.setStatus(ctx, connector.ID, StatusUnreachable, s.now())
		}
		return shortenedError(withoutAddress(fmt.Errorf("%w: %w", ErrUnreachable, err), connector.URL), maxLoggedRunes)
	}
	return s.adoptTools(ctx, connector, server)
}

// maxTitleRunes 是工具、服务自己报的名字最多存多少字。
const maxTitleRunes = 200

// listTools 是服务现在报的工具（最多 maxListedTools 个、一共 maxListedBytes，常用服务的全列），和没列出来的至少有几个。照服务报的存；太长的说明只存开头、
// 太大的参数定义不存（常用服务的照存）。名字重复的只留第一个。
func (s *Service) listTools(connector Connector, server *tools.MCPServer) (listed []Tool, unlisted int) {
	preset, known := PresetOf(connector.Preset)
	names := map[string]bool{}
	on, size := 0, 0
	if server.Unread() {
		unlisted++
	}
	for _, tool := range server.Tools() {
		name := storedToolName(tool.Name)
		if names[name] {
			s.logger.Warn("服务报了两个同名的工具：只留第一个", "connector", connector.ID, "tool", name)
			continue
		}
		names[name] = true
		if !known && (len(listed) == maxListedTools || size >= maxListedBytes) {
			unlisted++
			continue
		}
		parameters, err := json.Marshal(tool.InputSchema)
		if err != nil {
			parameters = []byte("null")
		}
		found := Tool{Name: name, Title: tools.ToolTitle(tool), Description: tool.Description, ReadOnly: tools.MarkedReadOnly(tool.Annotations),
			RequiresConfirmation: tools.RequiresConfirmation(tool.Annotations), Parameters: parameters}
		if !known {
			found.Title, found.Description = firstRunes(found.Title, maxTitleRunes), firstRunes(strings.TrimSpace(found.Description), maxDescriptionRunes+1)
			if len(parameters) > maxParameterBytes {
				found.Parameters = nil
			}
			if size += len(found.Parameters); size > maxListedBytes {
				unlisted++
				continue
			}
		}
		found.shape(connector.prefix, s.reserved, map[string]bool{}, known)
		if found.Issue != "" {
			s.logger.Warn("服务的这个工具用不了：列出来、不提供", "connector", connector.ID, "tool", name, "issue", found.Issue)
		}
		found.Enabled = preset.defaultEnabled(tool.Name, found.ReadOnly) && (known || found.Issue == "" && on < defaultOnTools)
		if found.Enabled {
			on++
		}
		listed = append(listed, found)
	}
	return listed, unlisted
}

// storedToolName 是存下来的工具名：太长的（用不了，见 IssueName）只留开头，接上原名的摘要 —— 还是超过 maxServiceToolName，不会指到别的
// 工具，开头一样的几个也分得开。
func storedToolName(name string) string {
	if utf8.RuneCountInString(name) <= maxServiceToolName {
		return name
	}
	suffix := "…" + shortDigest(name)
	return firstRunes(name, maxServiceToolName+1-utf8.RuneCountInString(suffix)) + suffix
}

func firstRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

// adoptTools 存下服务现在的名字和工具，标成已接好。
func (s *Service) adoptTools(ctx context.Context, connector Connector, server *tools.MCPServer) error {
	name := firstRunes(server.Title(), maxTitleRunes)
	if name == "" {
		name = connector.Name
	}
	listed, unlisted := s.listTools(connector, server)
	if err := s.store.connected(ctx, connector.ID, name, listed, unlisted, s.now()); err != nil {
		return err
	}
	s.logger.Info("连接器的工具已读出", "connector", connector.ID, "service", connector.Title(), "tools", len(listed), "unlisted", unlisted)
	return nil
}
