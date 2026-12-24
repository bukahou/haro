package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// 集群里的服务来找主人用的令牌（internal/servicealerts）：管理员发，一个令牌一个来源（名字在发的时候定，就是允许名单），作废马上生效。
// 机器的凭证以后归 akasha：到时候换掉 AuthenticateService 那一处（notifyserver.Authenticator），这张表就不用了。

const (
	// ServiceTokenPrefix 接在令牌前面：在日志、代码仓里看得出这是什么，扫得出来
	ServiceTokenPrefix = "haro_svc_"
	// MaxServiceNameRunes：来源的名字要念出来，太长听不清。MaxServiceTokens：同时能用的最多几个。定值
	MaxServiceNameRunes = 30
	MaxServiceTokens    = 10
	// revokedServiceKept：作废了的在清单里留多久。定值
	revokedServiceKept = 30 * 24 * time.Hour
	// ServiceNameKept：作废了多久以后才忘掉这个名字的写法（整行删掉）。要比它说过的事留得久（servicealerts.KeepSilent）：再发给它时沿用以前的写法，才还是同一个来源。定值
	ServiceNameKept = 120 * 24 * time.Hour
)

// 发令牌、作废时的错误。
var (
	ErrServiceName       = fmt.Errorf("名字要写在一行里，1 到 %d 个字", MaxServiceNameRunes)
	ErrServiceNameTaken  = errors.New("已经有一个叫这个名字的，还能用")
	ErrTooManyServices   = fmt.Errorf("同时最多 %d 个", MaxServiceTokens)
	ErrServiceNotFound   = errors.New("没有这个令牌（或者已经作废了）")
	ErrServiceNotAllowed = errors.New("令牌不对，或者已经作废了")
)

// ServiceToken 是发给一个服务的令牌（令牌本身只在发的时候给一次）。
type ServiceToken struct {
	ID, Name, Language    string
	CreatedAt             time.Time
	LastUsedAt, RevokedAt time.Time // 零值 = 还没有
}

const serviceTokenColumns = `id, name, language, created_at, COALESCE(last_used_at, 0), COALESCE(revoked_at, 0)`

func scanServiceToken(row rowScanner) (ServiceToken, error) {
	var token ServiceToken
	var created, used, revoked int64
	if err := row.Scan(&token.ID, &token.Name, &token.Language, &created, &used, &revoked); err != nil {
		return ServiceToken{}, err
	}
	token.CreatedAt = time.Unix(created, 0).UTC()
	if used > 0 {
		token.LastUsedAt = time.Unix(used, 0).UTC()
	}
	if revoked > 0 {
		token.RevokedAt = time.Unix(revoked, 0).UTC()
	}
	return token, nil
}

// serviceName 整理来源的名字：去掉首尾空白；换行、看不见的字、太长的不收。
func serviceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if count := utf8.RuneCountInString(name); count == 0 || count > MaxServiceNameRunes || !utf8.ValidString(name) {
		return "", ErrServiceName
	}
	if strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", ErrServiceName
	}
	return name, nil
}

// CreateServiceToken 给叫 name 的来源发一个令牌（管理员 createdBy 发），返回它和令牌本身。以前发过、只差大小写的，沿用以前的写法：来源按名字认，
// 换了写法就成了两个，原来没恢复的那几件再也等不到恢复。
func (s *Store) CreateServiceToken(ctx context.Context, createdBy, name, language string) (ServiceToken, string, error) {
	name, err := serviceName(name)
	if err != nil {
		return ServiceToken{}, "", err
	}
	id, err := newID()
	if err != nil {
		return ServiceToken{}, "", err
	}
	secret, err := newToken()
	if err != nil {
		return ServiceToken{}, "", err
	}
	secret = ServiceTokenPrefix + secret
	token := ServiceToken{ID: id, Name: name, Language: language, CreatedAt: s.now().UTC().Truncate(time.Second)}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ServiceToken{}, "", err
	}
	defer func() { _ = tx.Rollback() }()
	var active, same int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(lower(name) = lower(?)), 0) FROM service_tokens WHERE revoked_at IS NULL`, name).Scan(&active, &same); err != nil {
		return ServiceToken{}, "", fmt.Errorf("读服务的令牌: %w", err)
	}
	switch {
	case same > 0:
		return ServiceToken{}, "", ErrServiceNameTaken
	case active >= MaxServiceTokens:
		return ServiceToken{}, "", ErrTooManyServices
	}
	var spelled string // 以前发过、只差大小写的
	switch err := tx.QueryRowContext(ctx, `SELECT name FROM service_tokens WHERE lower(name) = lower(?) ORDER BY created_at DESC, id LIMIT 1`, name).Scan(&spelled); {
	case err == nil:
		name, token.Name = spelled, spelled
	case !errors.Is(err, sql.ErrNoRows):
		return ServiceToken{}, "", fmt.Errorf("读服务的令牌: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO service_tokens (id, token_hash, name, language, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, hashToken(secret), name, language, createdBy, token.CreatedAt.Unix()); err != nil {
		return ServiceToken{}, "", fmt.Errorf("存服务的令牌: %w", err)
	}
	return token, secret, tx.Commit()
}

// ServiceTokens 是能用的、作废了还没多久的令牌：能用的在前，新的在前。
func (s *Store) ServiceTokens(ctx context.Context) ([]ServiceToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+serviceTokenColumns+` FROM service_tokens WHERE revoked_at IS NULL OR revoked_at >= ?
		ORDER BY revoked_at IS NOT NULL, revoked_at DESC, created_at DESC, id`, s.now().Add(-revokedServiceKept).Unix())
	if err != nil {
		return nil, fmt.Errorf("读服务的令牌: %w", err)
	}
	defer rows.Close()
	var list []ServiceToken
	for rows.Next() {
		token, err := scanServiceToken(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, token)
	}
	return list, rows.Err()
}

// RevokeServiceToken 作废一个令牌：下一次请求就用不了。
func (s *Store) RevokeServiceToken(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE service_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, s.now().Unix(), id)
	if err != nil {
		return fmt.Errorf("作废服务的令牌: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrServiceNotFound
	}
	return nil
}

// AuthenticateService 用令牌找来源，记下这一刻用过它；不对的、作废了的是 ErrServiceNotAllowed。库里按 SHA-256 找：比对花多久和令牌对上了几位没有关系。
func (s *Store) AuthenticateService(ctx context.Context, secret string) (ServiceToken, error) {
	token, err := scanServiceToken(s.db.QueryRowContext(ctx, `UPDATE service_tokens SET last_used_at = ? WHERE token_hash = ? AND revoked_at IS NULL RETURNING `+serviceTokenColumns,
		s.now().Unix(), hashToken(secret)))
	if errors.Is(err, sql.ErrNoRows) {
		return ServiceToken{}, ErrServiceNotAllowed
	}
	return token, err
}

// ServiceAllowed 判断叫 name 的来源现在有没有能用的令牌。
func (s *Store) ServiceAllowed(ctx context.Context, name string) (bool, error) {
	var active int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM service_tokens WHERE lower(name) = lower(?) AND revoked_at IS NULL`, name).Scan(&active)
	return active > 0, err
}

// pruneServiceTokens 删掉作废很久的。
func (s *Store) pruneServiceTokens(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM service_tokens WHERE revoked_at < ?`, s.now().Add(-ServiceNameKept).Unix())
	return err
}
