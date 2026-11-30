package connectors

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"golang.org/x/oauth2"

	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// store 是连接器的库（SQLite）。秘密都是加密后才交给它（见 sealer），它不知道密钥。
type store struct{ db *sql.DB }

func openStore(ctx context.Context, path string) (*store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{Private: true, ForeignKeys: true})
	if err != nil {
		return nil, fmt.Errorf("打开连接器的库 %s: %w", path, err)
	}
	return &store{db: db}, nil
}

func (s *store) close() error { return s.db.Close() }

// authorization 是连一个服务要的授权信息（没有秘密，明文存）。Issuer 为空 = 这个服务不要授权。
type authorization struct {
	Issuer        string            `json:"issuer,omitempty"`
	AuthURL       string            `json:"auth_url,omitempty"`
	TokenURL      string            `json:"token_url,omitempty"`
	RevocationURL string            `json:"revocation_url,omitempty"`
	Resource      string            `json:"resource,omitempty"` // RFC 8707 的 resource（受保护资源的标识）
	Scopes        []string          `json:"scopes,omitempty"`
	Params        map[string]string `json:"params,omitempty"` // 常用服务另要的授权参数
	Registration  registration      `json:"registration,omitempty"`
	ClientID      string            `json:"client_id,omitempty"`
	AuthStyle     oauth2.AuthStyle  `json:"auth_style,omitempty"`
	// IssParameter：授权服务器声明了回调会带 iss（RFC 9207）：没带或对不上就不认
	IssParameter bool `json:"iss_parameter,omitempty"`
}

// registration 是客户端怎么来的。
type registration string

const (
	registrationPreset   registration = "preset"   // 事先登记的（常用服务，编号和密钥在配置里）
	registrationMetadata registration = "metadata" // haro 公开的身份（Client ID Metadata Document）
	registrationDynamic  registration = "dynamic"  // 动态登记的（oauth_clients）
)

func (a authorization) required() bool { return a.Issuer != "" }

const connectorColumns = `id, person, preset, name, prefix, url, status, auth, connected_at, created_at, updated_at`

func scanConnector(row interface{ Scan(...any) error }) (Connector, error) {
	var connector Connector
	var auth string
	var connected sql.NullInt64
	var created, updated int64
	if err := row.Scan(&connector.ID, &connector.Person, &connector.Preset, &connector.Name, &connector.prefix, &connector.URL,
		&connector.Status, &auth, &connected, &created, &updated); err != nil {
		return Connector{}, err
	}
	if err := json.Unmarshal([]byte(auth), &connector.auth); err != nil {
		return Connector{}, fmt.Errorf("连接器 %s 的授权信息读不了: %w", connector.ID, err)
	}
	if connected.Valid {
		connector.ConnectedAt = time.Unix(connected.Int64, 0).UTC()
	}
	connector.CreatedAt, connector.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
	return connector, nil
}

func (s *store) insert(ctx context.Context, connector Connector) error {
	auth, err := json.Marshal(connector.auth)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO connectors (id, person, preset, name, prefix, url, status, auth, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, connector.ID, connector.Person, connector.Preset, connector.Name, connector.prefix,
		connector.URL, connector.Status, string(auth), connector.CreatedAt.Unix(), connector.UpdatedAt.Unix())
	if err != nil {
		return fmt.Errorf("存连接器: %w", err)
	}
	return nil
}

// connector 是一个连接器（带工具）；person 不为空时只认这个人的。
func (s *store) connector(ctx context.Context, person, id string) (Connector, error) {
	query, args := `SELECT `+connectorColumns+` FROM connectors WHERE id = ?`, []any{id}
	if person != "" {
		query, args = query+` AND person = ?`, append(args, person)
	}
	connector, err := scanConnector(s.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Connector{}, ErrNotFound
	}
	if err != nil {
		return Connector{}, err
	}
	tools, err := s.tools(ctx, connector.ID)
	connector.Tools = offeredTools(connector.Preset, tools)
	return connector, err
}

// list 是这个人的连接器（先加的在前，带工具）。
func (s *store) list(ctx context.Context, person string) ([]Connector, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+connectorColumns+` FROM connectors WHERE person = ? ORDER BY created_at, id`, person)
	if err != nil {
		return nil, err
	}
	var connectors []Connector
	for rows.Next() {
		connector, err := scanConnector(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		connectors = append(connectors, connector)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for i := range connectors {
		tools, err := s.tools(ctx, connectors[i].ID)
		if err != nil {
			return nil, err
		}
		connectors[i].Tools = offeredTools(connectors[i].Preset, tools)
	}
	return connectors, nil
}

// prefixes 是这个人已经用了的工具名前缀。
func (s *store) prefixes(ctx context.Context, person string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT prefix FROM connectors WHERE person = ?`, person)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	used := map[string]bool{}
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			return nil, err
		}
		used[prefix] = true
	}
	return used, rows.Err()
}

// exists 判断这个人是不是已经加过这个地址。
func (s *store) exists(ctx context.Context, person, url string) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM connectors WHERE person = ? AND url = ?`, person, url).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *store) tools(ctx context.Context, connectorID string) ([]Tool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, title, description, read_only, requires_confirmation, parameters, enabled
		FROM connector_tools WHERE connector_id = ? ORDER BY position`, connectorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tools []Tool
	for rows.Next() {
		var tool Tool
		var parameters string
		if err := rows.Scan(&tool.Name, &tool.Title, &tool.Description, &tool.ReadOnly, &tool.RequiresConfirmation, &parameters,
			&tool.Enabled); err != nil {
			return nil, err
		}
		tool.Parameters = json.RawMessage(parameters)
		tools = append(tools, tool)
	}
	return tools, rows.Err()
}

// setStatus 改连接器的状态。
func (s *store) setStatus(ctx context.Context, id string, status Status, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE connectors SET status = ?, updated_at = ? WHERE id = ?`, status, at.Unix(), id)
	return err
}

// setAuthorization 换掉连接器的授权信息（重新接入时授权服务器的端点、客户端可能变了）。
func (s *store) setAuthorization(ctx context.Context, id string, auth authorization, at time.Time) error {
	data, err := json.Marshal(auth)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE connectors SET auth = ?, updated_at = ? WHERE id = ?`, string(data), at.Unix(), id)
	return err
}

// sealedToken 是连接器加密的令牌；还没授权时为 nil。
func (s *store) sealedToken(ctx context.Context, id string) ([]byte, error) {
	var token []byte
	err := s.db.QueryRowContext(ctx, `SELECT token FROM connectors WHERE id = ?`, id).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return token, err
}

// saveToken 存下新的令牌（刷新换来的）。
func (s *store) saveToken(ctx context.Context, id string, sealed []byte, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE connectors SET token = ?, updated_at = ? WHERE id = ?`, sealed, at.Unix(), id)
	return err
}

// connected 记下授权完、连上了：令牌、服务报的名字、工具（工具整组换成这次读的；开关沿用之前同名的，新的按 enabled 定）。
func (s *store) connected(ctx context.Context, id, name string, sealed []byte, tools []Tool, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	previous := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT name, enabled FROM connector_tools WHERE connector_id = ?`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var tool string
		var enabled bool
		if err := rows.Scan(&tool, &enabled); err != nil {
			rows.Close()
			return err
		}
		previous[tool] = enabled
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM connector_tools WHERE connector_id = ?`, id); err != nil {
		return err
	}
	for position, tool := range tools {
		enabled := tool.Enabled
		if was, ok := previous[tool.Name]; ok {
			enabled = was
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO connector_tools (connector_id, position, name, title, description, read_only,
			requires_confirmation, parameters, enabled) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, position, tool.Name, tool.Title,
			tool.Description, tool.ReadOnly, tool.RequiresConfirmation, string(tool.Parameters), enabled); err != nil {
			return fmt.Errorf("存工具 %s: %w", tool.Name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE connectors SET name = ?, token = COALESCE(?, token), status = ?, connected_at = ?, updated_at = ?
		WHERE id = ?`, name, sealed, StatusConnected, at.Unix(), at.Unix(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// authorized 记下换到的令牌（还没连上服务、没读工具）。
func (s *store) authorized(ctx context.Context, id string, sealed []byte, status Status, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE connectors SET token = ?, status = ?, connected_at = ?, updated_at = ? WHERE id = ?`,
		sealed, status, at.Unix(), at.Unix(), id)
	return err
}

// setTools 开关几个工具（不认识的名字报 ErrInvalid 前已经查过）。
func (s *store) setTools(ctx context.Context, id string, changes map[string]bool, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for name, enabled := range changes {
		if _, err := tx.ExecContext(ctx, `UPDATE connector_tools SET enabled = ? WHERE connector_id = ? AND name = ?`, enabled, id, name); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE connectors SET updated_at = ? WHERE id = ?`, at.Unix(), id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) remove(ctx context.Context, person, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM connectors WHERE id = ? AND person = ?`, id, person)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return errors.Join(err, ErrNotFound)
	}
	return nil
}

// erasePerson 删掉这个人的全部连接器（工具、进行中的授权跟着删）。
func (s *store) erasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, `DELETE FROM connectors WHERE person = ?`)
}

// --- 动态登记的客户端

type storedClient struct {
	ClientID  string
	Secret    []byte // 加密的；公开客户端为 nil
	AuthStyle oauth2.AuthStyle
}

func (s *store) oauthClient(ctx context.Context, issuer, redirect string) (storedClient, bool, error) {
	var client storedClient
	err := s.db.QueryRowContext(ctx, `SELECT client_id, client_secret, auth_style FROM oauth_clients WHERE issuer = ? AND redirect_uri = ?`,
		issuer, redirect).Scan(&client.ClientID, &client.Secret, &client.AuthStyle)
	if errors.Is(err, sql.ErrNoRows) {
		return storedClient{}, false, nil
	}
	return client, err == nil, err
}

func (s *store) saveOAuthClient(ctx context.Context, issuer, redirect string, client storedClient, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO oauth_clients (issuer, redirect_uri, client_id, client_secret, auth_style, created_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (issuer, redirect_uri) DO UPDATE SET client_id = excluded.client_id,
		client_secret = excluded.client_secret, auth_style = excluded.auth_style, created_at = excluded.created_at`,
		issuer, redirect, client.ClientID, client.Secret, client.AuthStyle, at.Unix())
	return err
}

// --- 进行中的授权

type flow struct {
	connectorID string
	verifier    []byte // 加密的
	client      Client
}

func (s *store) insertFlow(ctx context.Context, state string, f flow, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO oauth_flows (state, connector_id, verifier, client, expires_at) VALUES (?, ?, ?, ?, ?)`,
		state, f.connectorID, f.verifier, f.client, expires.Unix())
	return err
}

// takeFlow 取出并删掉 state 对应的授权（只能用一次）；没有或过期了 ok 为 false。顺带清掉过期的。
func (s *store) takeFlow(ctx context.Context, state string, now time.Time) (flow, bool, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM oauth_flows WHERE expires_at <= ?`, now.Unix()); err != nil {
		return flow{}, false, err
	}
	var f flow
	err := s.db.QueryRowContext(ctx, `DELETE FROM oauth_flows WHERE state = ? RETURNING connector_id, verifier, client`, state).
		Scan(&f.connectorID, &f.verifier, &f.client)
	if errors.Is(err, sql.ErrNoRows) {
		return flow{}, false, nil
	}
	return f, err == nil, err
}
