package connectors

import (
	"context"
	"crypto/sha256"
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

// store 是连接器的库（SQLite）。秘密都是加密后才交给它（internal/sealing），它不知道密钥。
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
	// Granted 是主人真的同意了的权限；空 = 记这一项以前接的，当时只申请了读
	Granted []string `json:"granted,omitempty"`
}

// registration 是客户端怎么来的。
type registration string

const (
	registrationPreset   registration = "preset"   // 事先登记的（常用服务，编号和密钥在配置里）
	registrationMetadata registration = "metadata" // haro 公开的身份（Client ID Metadata Document）
	registrationDynamic  registration = "dynamic"  // 动态登记的（oauth_clients）
)

func (a authorization) required() bool { return a.Issuer != "" }

const connectorColumns = `id, person, preset, name, prefix, url, status, auth, connected_at, created_at, updated_at, unlisted_tools, last_used_at, last_used_tool`

func scanConnector(row interface{ Scan(...any) error }) (Connector, error) {
	var connector Connector
	var auth string
	var connected, used sql.NullInt64
	var created, updated int64
	if err := row.Scan(&connector.ID, &connector.Person, &connector.Preset, &connector.Name, &connector.prefix, &connector.URL,
		&connector.Status, &auth, &connected, &created, &updated, &connector.Unlisted, &used, &connector.LastUsed); err != nil {
		return Connector{}, err
	}
	if err := json.Unmarshal([]byte(auth), &connector.auth); err != nil {
		return Connector{}, fmt.Errorf("连接器 %s 的授权信息读不了: %w", connector.ID, err)
	}
	if connected.Valid {
		connector.ConnectedAt = time.Unix(connected.Int64, 0).UTC()
	}
	if used.Valid {
		connector.LastUsedAt = time.Unix(used.Int64, 0).UTC()
	}
	connector.CreatedAt, connector.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
	return connector, nil
}

// insert 存一个新的；这个人已经有 MaxPerPerson 个了返回 ErrFull（数和存是一条语句：同时加几个也不会超）。
func (s *store) insert(ctx context.Context, connector Connector) error {
	auth, err := json.Marshal(connector.auth)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO connectors (id, person, preset, name, prefix, url, status, auth, created_at, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM connectors WHERE person = ?) < ?`, connector.ID, connector.Person, connector.Preset, connector.Name, connector.prefix,
		connector.URL, connector.Status, string(auth), connector.CreatedAt.Unix(), connector.UpdatedAt.Unix(), connector.Person, MaxPerPerson)
	if err != nil {
		return fmt.Errorf("存连接器: %w", err)
	}
	if added, err := result.RowsAffected(); err != nil || added == 1 {
		return err
	}
	return ErrFull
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

// count 是这个人接了几个。
func (s *store) count(ctx context.Context, person string) (count int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM connectors WHERE person = ?`, person).Scan(&count)
	return count, err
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

// used 记下刚用了它的哪个工具。
func (s *store) used(ctx context.Context, id, tool string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE connectors SET last_used_at = ?, last_used_tool = ? WHERE id = ?`, at.Unix(), tool, id)
	return err
}

// setStatus 改连接器的状态。
func (s *store) setStatus(ctx context.Context, id string, status Status, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE connectors SET status = ?, updated_at = ? WHERE id = ?`, status, at.Unix(), id)
	return err
}

// expireToken 标成授权过期；库里的令牌已经不是 stored（主人刚重新接入）时不动。
func (s *store) expireToken(ctx context.Context, id string, stored []byte, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE connectors SET status = ?, updated_at = ? WHERE id = ? AND token IS ?`, StatusExpired, at.Unix(), id, stored)
	return err
}

// setAuthorization 换掉连接器的授权信息（服务现在不要授权了）。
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

// replaceToken 存下刷新换来的令牌；库里的已经不是 stored（主人刚重新接入、删掉了）时不动，返回 false。
func (s *store) replaceToken(ctx context.Context, id string, stored, sealed []byte, at time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE connectors SET token = ?, updated_at = ? WHERE id = ? AND token IS ?`, sealed, at.Unix(), id, stored)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// connected 记下连上了：服务报的名字、工具（整组换成这次读的；开关沿用之前同名的，新的按 enabled 定）、还有几个没列出来。
func (s *store) connected(ctx context.Context, id, name string, tools []Tool, unlisted int, at time.Time) error {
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
	if _, err := tx.ExecContext(ctx, `UPDATE connectors SET name = ?, unlisted_tools = ?, status = ?, connected_at = ?, updated_at = ?
		WHERE id = ?`, name, unlisted, StatusConnected, at.Unix(), at.Unix(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// authorized 记下换到的令牌和拿到它用的授权信息（还没连上服务、没读工具）。
func (s *store) authorized(ctx context.Context, id string, auth authorization, sealed []byte, status Status, at time.Time) error {
	data, err := json.Marshal(auth)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE connectors SET auth = ?, token = ?, status = ?, connected_at = ?, authorized_at = ?, updated_at = ? WHERE id = ?`,
		string(data), sealed, status, at.Unix(), at.UnixMilli(), at.Unix(), id)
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
	return sqliteschema.ErasePerson(ctx, s.db, person, `DELETE FROM connectors WHERE person = ?`, `DELETE FROM withdrawn_grants WHERE person = ?`)
}

// --- 模型写进参数、发给过这个服务的网站

// maxWrittenHosts 是一个连接器最多记多少个（超过的丢最早的）。
const maxWrittenHosts = 5000

func (s *store) noteWrittenHosts(ctx context.Context, connectorID string, hosts []string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, host := range hosts {
		digest := sha256.Sum256([]byte(host))
		if _, err := tx.ExecContext(ctx, `INSERT INTO written_hosts (connector_id, host, at) VALUES (?, ?, ?)
			ON CONFLICT (connector_id, host) DO UPDATE SET at = excluded.at`, connectorID, digest[:], at.Unix()); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM written_hosts WHERE connector_id = ? AND host NOT IN
		(SELECT host FROM written_hosts WHERE connector_id = ? ORDER BY at DESC LIMIT ?)`, connectorID, connectorID, maxWrittenHosts); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) wroteHost(ctx context.Context, connectorID, host string) (bool, error) {
	digest := sha256.Sum256([]byte(host))
	var found int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM written_hosts WHERE connector_id = ? AND host = ?`, connectorID, digest[:]).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// --- 动态登记的客户端

type storedClient struct {
	ClientID  string
	Secret    []byte // 加密的；公开客户端为 nil
	AuthStyle oauth2.AuthStyle
	ExpiresAt time.Time // 密钥的期限；零值 = 不过期（或者对方没说）
}

// expired 判断密钥是不是过了期限。
func (c storedClient) expired(now time.Time) bool {
	return !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt)
}

const clientColumns = `client_id, client_secret, auth_style, expires_at`

// oauthClient 是在这个授权服务器登记过、新接入用的那个客户端。
func (s *store) oauthClient(ctx context.Context, issuer, redirect string) (storedClient, bool, error) {
	return scanClient(s.db.QueryRowContext(ctx, `SELECT `+clientColumns+` FROM oauth_clients WHERE issuer = ? AND redirect_uri = ?`, issuer, redirect))
}

// oauthClientByID 是编号为 clientID 的那个客户端（新接入用的，或者被换下来、还有连接器在用的）。
func (s *store) oauthClientByID(ctx context.Context, issuer, redirect, clientID string) (storedClient, bool, error) {
	return scanClient(s.db.QueryRowContext(ctx, `SELECT `+clientColumns+` FROM oauth_clients WHERE issuer = ?1 AND redirect_uri = ?2 AND client_id = ?3
		UNION ALL SELECT `+clientColumns+` FROM replaced_oauth_clients WHERE issuer = ?1 AND redirect_uri = ?2 AND client_id = ?3`, issuer, redirect, clientID))
}

func scanClient(row *sql.Row) (storedClient, bool, error) {
	var client storedClient
	var expires sql.NullInt64
	err := row.Scan(&client.ClientID, &client.Secret, &client.AuthStyle, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return storedClient{}, false, nil
	}
	if expires.Valid {
		client.ExpiresAt = time.Unix(expires.Int64, 0)
	}
	return client, err == nil, err
}

// replacedClientKept 是换下来的客户端没有连接器用了以后再留多久：正在接入的（授权信息还没存进库）可能刚拿到它。
const replacedClientKept = time.Hour

// saveOAuthClient 存下刚登记的客户端，之后新接入的都用它；原来那个换下来留着（已经接好的连接器接着用，请对方作废收回的授权也要用），顺带删掉早就没人用的。
func (s *store) saveOAuthClient(ctx context.Context, issuer, redirect string, client storedClient, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	expires := sql.NullInt64{Int64: client.ExpiresAt.Unix(), Valid: !client.ExpiresAt.IsZero()}
	for _, statement := range []struct {
		query     string
		arguments []any
	}{
		{`INSERT OR REPLACE INTO replaced_oauth_clients (issuer, redirect_uri, client_id, client_secret, auth_style, created_at, expires_at, replaced_at)
			SELECT issuer, redirect_uri, client_id, client_secret, auth_style, created_at, expires_at, ? FROM oauth_clients
			WHERE issuer = ? AND redirect_uri = ? AND client_id <> ?`, []any{at.Unix(), issuer, redirect, client.ClientID}},
		{`INSERT OR REPLACE INTO oauth_clients (issuer, redirect_uri, client_id, client_secret, auth_style, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, []any{issuer, redirect, client.ClientID, client.Secret, client.AuthStyle, at.Unix(), expires}},
		{`DELETE FROM replaced_oauth_clients WHERE issuer = ? AND redirect_uri = ? AND client_id = ?`, []any{issuer, redirect, client.ClientID}},
		{`DELETE FROM replaced_oauth_clients WHERE replaced_at < ? AND client_id NOT IN
			(SELECT coalesce(json_extract(auth, '$.client_id'), '') FROM connectors UNION SELECT coalesce(json_extract(auth, '$.client_id'), '') FROM oauth_flows
			UNION SELECT coalesce(json_extract(auth, '$.client_id'), '') FROM withdrawn_grants)`,
			[]any{at.Add(-replacedClientKept).Unix()}},
	} {
		if _, err := tx.ExecContext(ctx, statement.query, statement.arguments...); err != nil {
			return fmt.Errorf("存登记的客户端: %w", err)
		}
	}
	return tx.Commit()
}

// forgetOAuthClient 删掉对方不认了的客户端；同一家的别的登记不动。
func (s *store) forgetOAuthClient(ctx context.Context, issuer, redirect, clientID string) error {
	for _, table := range []string{"oauth_clients", "replaced_oauth_clients"} {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE issuer = ? AND redirect_uri = ? AND client_id = ?`, issuer, redirect, clientID); err != nil {
			return err
		}
	}
	return nil
}

// --- 进行中的授权

type flow struct {
	connectorID string
	verifier    []byte // 加密的
	client      Client
	auth        authorization // 这次授权用的：主人同意了才换到连接器上
}

func (s *store) insertFlow(ctx context.Context, state string, f flow, expires time.Time) error {
	auth, err := json.Marshal(f.auth)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO oauth_flows (state, connector_id, verifier, client, expires_at, auth) VALUES (?, ?, ?, ?, ?, ?)`,
		state, f.connectorID, f.verifier, f.client, expires.Unix(), string(auth))
	return err
}

// takeFlow 取出并删掉 state 对应的授权（只能用一次）；没有或过期了 ok 为 false。顺带清掉过期的。
func (s *store) takeFlow(ctx context.Context, state string, now time.Time) (flow, bool, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM oauth_flows WHERE expires_at <= ?`, now.Unix()); err != nil {
		return flow{}, false, err
	}
	var f flow
	var auth sql.NullString
	err := s.db.QueryRowContext(ctx, `DELETE FROM oauth_flows WHERE state = ? RETURNING connector_id, verifier, client, auth`, state).
		Scan(&f.connectorID, &f.verifier, &f.client, &auth)
	if errors.Is(err, sql.ErrNoRows) {
		return flow{}, false, nil
	}
	if err == nil && auth.Valid { // 空 = 升级前发出去的（授权信息在连接器上）
		err = json.Unmarshal([]byte(auth.String), &f.auth)
	}
	return f, err == nil, err
}
