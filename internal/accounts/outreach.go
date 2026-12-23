package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// OutreachSettings 是一个账号怎么找他（internal/outreach 用）。
type OutreachSettings struct {
	Quiet     *QuietHours       // nil = 没定过，跟着服务端的默认
	Routes    map[string]string // 哪一类 → 走哪条路；没有的跟着默认
	UpdatedAt time.Time
}

// QuietHours 是他自己定的安静时段：从几点到几点（从 0 点起多久，到分钟）；Off = 关掉了（几点到几点还留着，再打开时用）。
type QuietHours struct {
	Off        bool
	Start, End time.Duration
}

// OutreachSettings 是所有定过的账号（账号编号 → 设置）。
func (s *Store) OutreachSettings(ctx context.Context) (map[string]OutreachSettings, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT account_id, quiet_off, quiet_start, quiet_end, routes, updated_at FROM outreach_settings`)
	if err != nil {
		return nil, fmt.Errorf("读怎么找他的设置: %w", err)
	}
	defer rows.Close()
	all := map[string]OutreachSettings{}
	for rows.Next() {
		var id, routes string
		var off, start, end sql.NullInt64
		var updated int64
		if err := rows.Scan(&id, &off, &start, &end, &routes, &updated); err != nil {
			return nil, fmt.Errorf("读怎么找他的设置: %w", err)
		}
		settings := OutreachSettings{UpdatedAt: time.Unix(updated, 0).UTC()}
		if off.Valid {
			settings.Quiet = &QuietHours{Off: off.Int64 != 0, Start: time.Duration(start.Int64) * time.Minute, End: time.Duration(end.Int64) * time.Minute}
		}
		if err := json.Unmarshal([]byte(routes), &settings.Routes); err != nil {
			return nil, fmt.Errorf("账号 %s 怎么找他的设置解不开: %w", id, err)
		}
		all[id] = settings
	}
	return all, rows.Err()
}

// ReplaceOutreachSettings 整份替换一个账号怎么找他的设置。
func (s *Store) ReplaceOutreachSettings(ctx context.Context, accountID string, settings OutreachSettings) (OutreachSettings, error) {
	settings.UpdatedAt = s.now().UTC().Truncate(time.Second)
	if settings.Routes == nil {
		settings.Routes = map[string]string{}
	}
	routes, err := json.Marshal(settings.Routes)
	if err != nil {
		return OutreachSettings{}, err
	}
	var off, start, end any
	if quiet := settings.Quiet; quiet != nil {
		off, start, end = quiet.Off, int64(quiet.Start/time.Minute), int64(quiet.End/time.Minute)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO outreach_settings (account_id, quiet_off, quiet_start, quiet_end, routes, updated_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (account_id) DO UPDATE SET quiet_off = excluded.quiet_off, quiet_start = excluded.quiet_start,
		quiet_end = excluded.quiet_end, routes = excluded.routes, updated_at = excluded.updated_at`,
		accountID, off, start, end, string(routes), settings.UpdatedAt.Unix()); err != nil {
		return OutreachSettings{}, fmt.Errorf("存怎么找他的设置: %w", err)
	}
	return settings, nil
}
