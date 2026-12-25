package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// 收回授权：注销账号时，这个人接的每个服务马上不能再用（haro 这边的令牌拿掉，连接器标成授权过期，撤销注销以后要重新接入），
// 并请对方作废；主人断开（删掉）一个连接器时也走这里（Remove）。对方没作废成的留着令牌，隔一阵再请一次（RetryWithdrawn），直到成了、满了
// WithdrawnKeep（DropWithdrawn）、或者账号彻底删了。
//
// 有的服务作废一份会把给过这个应用的全都收回（谷歌：Revocation removes all OAuth 2.0 scopes previously granted to a project, invalidating
// any issued access or refresh tokens for all clients registered under that project）。haro 不知道主人在对方那里用的是哪个账号，所以：
//   - 同一个授权服务器又有新接上的、正在接的，旧的就先不请（store.superseded），等新的不用了再请；
//   - 主人去对方那里同意之前（beginFlow）先请一次：这时作废只收回旧的，之后就没有要等的了。

// WithdrawnKeep：收回了的请满这么久，对方还不收（关了门、一直出错）就不再请，删掉存着的令牌。定值，隐私政策写着
const WithdrawnKeep = 30 * 24 * time.Hour

// withdrawnGrant 是收回了、还没能请对方作废的一份。
type withdrawnGrant struct {
	id        int64
	connector Connector // 只有 ID、Person、Preset、Name 和授权信息
	token     []byte    // 加密的
	at        time.Time
}

// Withdraw 收回 person 接的全部服务；unrevoked 是对方还没作废的几个叫什么。
func (s *Service) Withdraw(ctx context.Context, person string) (unrevoked []string, err error) {
	if err := s.takeBack(ctx, person); err != nil {
		return nil, err
	}
	s.changed(person, "")
	return s.revokeWithdrawn(ctx, person, "")
}

// takeBack 把 person 的令牌都挪到收回的那一处。
func (s *Service) takeBack(ctx context.Context, person string) error {
	s.withdrawing.Lock() // 正在换令牌的等它存好，一起收回
	defer s.withdrawing.Unlock()
	connectors, err := s.store.list(ctx, person)
	if err != nil {
		return err
	}
	for _, connector := range connectors {
		if err := s.withdrawOne(ctx, connector, false); err != nil {
			return err
		}
	}
	return nil
}

// takeBackRemoved 收回 person 的一个连接器的令牌，连接器删掉；没有这个的 ErrNotFound。
func (s *Service) takeBackRemoved(ctx context.Context, person, id string) (Connector, error) {
	s.withdrawing.Lock() // 同 takeBack
	defer s.withdrawing.Unlock()
	connector, err := s.store.connector(ctx, person, id)
	if err != nil {
		return Connector{}, err
	}
	return connector, s.withdrawOne(ctx, connector, true)
}

// withdrawOne 收回一个（remove = 连接器删掉）。调用方拿着 withdrawing 的写锁。
func (s *Service) withdrawOne(ctx context.Context, connector Connector, remove bool) error {
	s.live.flush(ctx, connector.ID) // 刚换来、还没存下的也要作废
	s.live.forget(connector.ID)
	return s.store.withdraw(ctx, connector, s.now(), remove)
}

// Unrevoked 是 person 收回了、对方还没作废的几个（只有编号、是哪种服务、叫什么）；同一个连接器收回过几次的只算一个。
func (s *Service) Unrevoked(ctx context.Context, person string) (list []Connector, err error) {
	grants, err := s.store.withdrawn(ctx, person)
	for _, grant := range grants {
		if !slices.ContainsFunc(list, func(connector Connector) bool { return connector.ID == grant.connector.ID }) {
			list = append(list, grant.connector)
		}
	}
	return list, err
}

// RetryWithdrawn 再请一次对方作废（全部人的）。
func (s *Service) RetryWithdrawn(ctx context.Context) error {
	_, err := s.revokeWithdrawn(ctx, "", "")
	return err
}

// DropWithdrawn 清掉请满 WithdrawnKeep 的（全部人的）：最后再请一次，成不成都删掉存着的令牌。
func (s *Service) DropWithdrawn(ctx context.Context) error {
	grants, err := s.store.withdrawn(ctx, "")
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if s.now().Sub(grant.at) < WithdrawnKeep {
			continue
		}
		waits, err := s.revokeOne(ctx, grant)
		if ctx.Err() != nil { // 正在关：下次再说
			return ctx.Err()
		}
		if err == nil && !waits {
			continue
		}
		if err := s.store.forgetWithdrawn(ctx, grant.id); err != nil {
			return err
		}
		s.logger.Warn("收回的授权请满了期限，对方一直没作废成：不再请，删掉存着的令牌", "connector", grant.connector.ID, "withdrawn", grant.at, "waits", waits, "err", err)
	}
	return nil
}

// revokeWithdrawn 请对方作废 person（空 = 全部人）在 issuer（空 = 全部）收回了的；作废成了就删掉记录。left 是还留着的几个叫什么。
func (s *Service) revokeWithdrawn(ctx context.Context, person, issuer string) (left []string, err error) {
	grants, err := s.store.withdrawn(ctx, person)
	if err != nil {
		return nil, err
	}
	for _, grant := range grants {
		if issuer != "" && grant.connector.auth.Issuer != issuer {
			continue
		}
		switch waits, err := s.revokeOne(ctx, grant); {
		case err != nil:
			s.logger.Warn("收回的授权还没能请对方作废：过一会儿再试", "connector", grant.connector.ID, "err", err)
			left = append(left, grant.connector.Title())
		case waits:
			left = append(left, grant.connector.Title())
		}
	}
	return left, nil
}

// revokeOne 请对方作废一份；waits = 同一个授权服务器又有新接上的、正在接的，这次先不请。
func (s *Service) revokeOne(ctx context.Context, grant withdrawnGrant) (waits bool, err error) {
	s.withdrawing.Lock() // 从看有没有新接的到请完，中间不能有谁接上
	defer s.withdrawing.Unlock()
	if waits, err := s.store.superseded(ctx, grant, s.now()); err != nil || waits {
		return waits, err
	}
	if err := s.revokeSealed(ctx, grant); err != nil {
		return false, err
	}
	return false, s.store.forgetWithdrawn(ctx, grant.id)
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

// withdraw 把一个连接器的令牌挪到收回的那一处，连接器标成授权过期、在授权的半路停下；remove = 连接器删掉（工具、在授权的半路跟着没）。没有令牌的没有要挪的。
func (s *store) withdraw(ctx context.Context, connector Connector, at time.Time, remove bool) error {
	auth, err := json.Marshal(connector.auth)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	type step struct {
		statement string
		arguments []any
	}
	steps := []step{{`INSERT INTO withdrawn_grants (connector_id, person, preset, name, auth, token, withdrawn_at)
		SELECT id, person, preset, ?, ?, token, ? FROM connectors WHERE id = ? AND token IS NOT NULL`,
		[]any{connector.Name, string(auth), at.UnixMilli(), connector.ID}}}
	if remove {
		steps = append(steps, step{`DELETE FROM connectors WHERE id = ?`, []any{connector.ID}})
	} else {
		steps = append(steps, step{`UPDATE connectors SET token = NULL, status = ?, updated_at = ? WHERE id = ?`, []any{StatusExpired, at.Unix(), connector.ID}},
			step{`DELETE FROM oauth_flows WHERE connector_id = ?`, []any{connector.ID}})
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step.statement, step.arguments...); err != nil {
			return fmt.Errorf("收回授权: %w", err)
		}
	}
	return tx.Commit()
}

// withdrawn 是 person（空 = 全部人）收回了、还没作废的。
func (s *store) withdrawn(ctx context.Context, person string) (grants []withdrawnGrant, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, connector_id, person, preset, name, auth, token, withdrawn_at FROM withdrawn_grants WHERE ? = '' OR person = ? ORDER BY id`, person, person)
	if err != nil {
		return nil, fmt.Errorf("读收回的授权: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var grant withdrawnGrant
		var auth string
		var at int64
		if err := rows.Scan(&grant.id, &grant.connector.ID, &grant.connector.Person, &grant.connector.Preset, &grant.connector.Name, &auth, &grant.token, &at); err != nil {
			return nil, err
		}
		grant.at = time.UnixMilli(at)
		if err := json.Unmarshal([]byte(auth), &grant.connector.auth); err != nil {
			return nil, errors.Join(errors.New("收回的授权信息解不开"), err)
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

// superseded 判断 grant 收回以后，同一个授权服务器是不是又有接上的（这个人的，或者别人后来才同意的），或者有人正在对方那里同意。
func (s *store) superseded(ctx context.Context, grant withdrawnGrant, now time.Time) (found bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM connectors WHERE token IS NOT NULL AND json_extract(auth, '$.issuer') = ?1 AND (person = ?2 OR authorized_at >= ?3))
		OR EXISTS (SELECT 1 FROM oauth_flows f JOIN connectors c ON c.id = f.connector_id
			WHERE f.expires_at > ?4 AND json_extract(COALESCE(f.auth, c.auth), '$.issuer') = ?1)`,
		grant.connector.auth.Issuer, grant.connector.Person, grant.at.UnixMilli(), now.Unix()).Scan(&found)
	return found, err
}

func (s *store) forgetWithdrawn(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM withdrawn_grants WHERE id = ?`, id)
	return err
}
