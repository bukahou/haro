package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// 收回授权：注销账号时，这个人接的每个服务马上不能再用（haro 这边的令牌拿掉，连接器标成授权过期，撤销注销以后要重新接入），
// 并请对方作废。对方没作废成的留着令牌，隔一阵再请一次（RetryWithdrawn），直到成了、或者账号彻底删了。

// withdrawnGrant 是收回了、还没能请对方作废的一份。
type withdrawnGrant struct {
	connector Connector // 只有 ID、Person、Preset、Name 和授权信息
	token     []byte    // 加密的
}

// Withdraw 收回 person 接的全部服务；unrevoked 是对方还没作废的几个叫什么。
func (s *Service) Withdraw(ctx context.Context, person string) (unrevoked []string, err error) {
	connectors, err := s.store.list(ctx, person)
	if err != nil {
		return nil, err
	}
	for _, connector := range connectors {
		s.live.flush(ctx, connector.ID) // 刚换来、还没存下的也要作废
		s.live.forget(connector.ID)
		if err := s.store.withdraw(ctx, connector, s.now()); err != nil {
			return nil, err
		}
	}
	s.changed(person, "")
	return s.revokeWithdrawn(ctx, person)
}

// Unrevoked 是 person 收回了、对方还没作废的几个（只有编号、是哪种服务、叫什么）。
func (s *Service) Unrevoked(ctx context.Context, person string) (list []Connector, err error) {
	grants, err := s.store.withdrawn(ctx, person)
	for _, grant := range grants {
		list = append(list, grant.connector)
	}
	return list, err
}

// RetryWithdrawn 再请一次对方作废（全部人的）。
func (s *Service) RetryWithdrawn(ctx context.Context) error {
	_, err := s.revokeWithdrawn(ctx, "")
	return err
}

// revokeWithdrawn 请对方作废 person（空 = 全部人）收回了的；作废成了就删掉记录。
func (s *Service) revokeWithdrawn(ctx context.Context, person string) (left []string, err error) {
	grants, err := s.store.withdrawn(ctx, person)
	if err != nil {
		return nil, err
	}
	for _, grant := range grants {
		revoked := s.revokeSealed(ctx, grant)
		if revoked == nil {
			revoked = s.store.forgetWithdrawn(ctx, grant.connector.ID)
		}
		if revoked != nil {
			s.logger.Warn("收回的授权还没能请对方作废：过一会儿再试", "connector", grant.connector.ID, "err", revoked)
			left = append(left, grant.connector.Title())
		}
	}
	return left, nil
}

func (s *Service) revokeSealed(ctx context.Context, grant withdrawnGrant) error {
	data, err := s.sealer.open(grant.token, tokenPurpose(grant.connector.ID))
	if err != nil {
		return err
	}
	var token oauth2.Token
	if err := json.Unmarshal(data, &token); err != nil {
		return err
	}
	return s.revokeToken(ctx, grant.connector, &token)
}

// revokeToken 请对方作废一份授权（RFC 7009）。对方没有作废的地方、令牌早就不认了的，都算作废了。
func (s *Service) revokeToken(ctx context.Context, connector Connector, token *oauth2.Token) error {
	if connector.auth.RevocationURL == "" || token == nil {
		return nil
	}
	value := token.RefreshToken
	if value == "" {
		value = token.AccessToken
	}
	config, err := s.oauthConfig(ctx, connector)
	if err != nil {
		return err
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
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if connector.auth.AuthStyle == oauth2.AuthStyleInHeader {
		request.SetBasicAuth(url.QueryEscape(config.ClientID), url.QueryEscape(config.ClientSecret))
	}
	response, err := s.clientFor(connector).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		return nil
	}
	var problem struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&problem)
	if response.StatusCode == http.StatusBadRequest && problem.Error == "invalid_token" { // 谷歌这样回：早就作废了、过期了
		return nil
	}
	return fmt.Errorf("对方回了 %d", response.StatusCode)
}

// --- 存储

// withdraw 把一个连接器的令牌挪到收回的那一处，连接器标成授权过期；在授权的半路停下。没有令牌的只标。
func (s *store) withdraw(ctx context.Context, connector Connector, at time.Time) error {
	auth, err := json.Marshal(connector.auth)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, step := range []struct {
		statement string
		arguments []any
	}{
		{`INSERT INTO withdrawn_grants (connector_id, person, preset, name, auth, token, withdrawn_at)
			SELECT id, person, preset, ?, ?, token, ? FROM connectors WHERE id = ? AND token IS NOT NULL
			ON CONFLICT (connector_id) DO UPDATE SET auth = excluded.auth, token = excluded.token, withdrawn_at = excluded.withdrawn_at`,
			[]any{connector.Name, string(auth), at.Unix(), connector.ID}},
		{`UPDATE connectors SET token = NULL, status = ?, updated_at = ? WHERE id = ?`, []any{StatusExpired, at.Unix(), connector.ID}},
		{`DELETE FROM oauth_flows WHERE connector_id = ?`, []any{connector.ID}},
	} {
		if _, err := tx.ExecContext(ctx, step.statement, step.arguments...); err != nil {
			return fmt.Errorf("收回授权: %w", err)
		}
	}
	return tx.Commit()
}

// withdrawn 是 person（空 = 全部人）收回了、还没作废的。
func (s *store) withdrawn(ctx context.Context, person string) (grants []withdrawnGrant, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT connector_id, person, preset, name, auth, token FROM withdrawn_grants WHERE ? = '' OR person = ? ORDER BY withdrawn_at, connector_id`, person, person)
	if err != nil {
		return nil, fmt.Errorf("读收回的授权: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var grant withdrawnGrant
		var auth string
		if err := rows.Scan(&grant.connector.ID, &grant.connector.Person, &grant.connector.Preset, &grant.connector.Name, &auth, &grant.token); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(auth), &grant.connector.auth); err != nil {
			return nil, errors.Join(errors.New("收回的授权信息解不开"), err)
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

func (s *store) forgetWithdrawn(ctx context.Context, connectorID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM withdrawn_grants WHERE connector_id = ?`, connectorID)
	return err
}
