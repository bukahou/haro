package connectors

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"golang.org/x/oauth2"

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
}

type livePool struct {
	mu   sync.Mutex
	byID map[string]*liveConnection
}

// get 是这个连接器的连接（还没有就建，不马上连）。
func (s *Service) connectionFor(connector Connector) *tools.RemoteConnection {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	if live, ok := s.live.byID[connector.ID]; ok {
		live.lastUsed = s.now()
		return live.connection
	}
	connection := tools.NewRemoteConnection(tools.ServerSpec{Name: connector.Title(), URL: connector.URL, Client: s.authorizedClient(connector)},
		nil, s.logger)
	s.live.byID[connector.ID] = &liveConnection{connection: connection, lastUsed: s.now()}
	return connection
}

// authorizedClient 是连这个服务用的 HTTP 客户端：要授权的带上令牌（快过期时自动刷新），并看着 401。
func (s *Service) authorizedClient(connector Connector) *http.Client {
	base := s.clientFor(connector)
	if !connector.auth.required() {
		return base
	}
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{Transport: &oauth2.Transport{Source: &savingSource{service: s, connector: connector},
		Base: watchUnauthorized{base: transport, connector: connector, service: s}}}
}

// drop 断开这个连接器的会话（授权换了、删掉了）。
func (p *livePool) drop(id string) {
	p.mu.Lock()
	live, ok := p.byID[id]
	delete(p.byID, id)
	p.mu.Unlock()
	if ok {
		_ = live.connection.Close()
	}
}

// closeIdle 断开闲置到 before 之前的会话。
func (p *livePool) closeIdle(before time.Time) {
	p.mu.Lock()
	var idle []*liveConnection
	for id, live := range p.byID {
		if live.lastUsed.Before(before) {
			idle = append(idle, live)
			delete(p.byID, id)
		}
	}
	p.mu.Unlock()
	for _, live := range idle {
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
		}
	}
}

// refreshTools 连上服务（重新连），读出它报的名字和工具，存下来、标成已接好。连不上时连接器是「连不上」（授权被拒的是「授权过期」）。
func (s *Service) refreshTools(ctx context.Context, connector Connector) error {
	s.live.drop(connector.ID)
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	server, err := s.connectionFor(connector).Connected(connectCtx)
	if err != nil {
		if current, readErr := s.store.connector(ctx, "", connector.ID); readErr == nil && current.Status != StatusExpired {
			_ = s.store.setStatus(ctx, connector.ID, StatusUnreachable, s.now())
		}
		return fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	listed := s.listTools(connector, server)
	if err := s.adoptTools(ctx, connector, server, listed); err != nil {
		return err
	}
	s.logger.Info("连接器的工具已读出", "connector", connector.ID, "service", connector.Title(), "tools", len(listed))
	return nil
}

// listTools 是服务现在报的工具。
func (s *Service) listTools(connector Connector, server *tools.MCPServer) []Tool {
	preset, _ := PresetOf(connector.Preset)
	var listed []Tool
	for _, tool := range server.Tools() {
		parameters, _, err := tools.ToolParameters(tool)
		if err != nil {
			s.logger.Warn("服务的工具参数定义读不了：不提供这个工具", "connector", connector.ID, "tool", tool.Name, "err", err)
			continue
		}
		readOnly := tools.MarkedReadOnly(tool.Annotations)
		listed = append(listed, Tool{Name: tool.Name, Title: tools.ToolTitle(tool), Description: tool.Description, ReadOnly: readOnly,
			RequiresConfirmation: tools.RequiresConfirmation(tool.Annotations), Enabled: preset.defaultEnabled(tool.Name, readOnly),
			Parameters: parameters})
	}
	return listed
}

// adoptTools 存下服务现在的名字和工具，标成已接好。
func (s *Service) adoptTools(ctx context.Context, connector Connector, server *tools.MCPServer, listed []Tool) error {
	name := server.Title()
	if name == "" {
		name = connector.Name
	}
	return s.store.connected(ctx, connector.ID, name, nil, listed, s.now())
}
