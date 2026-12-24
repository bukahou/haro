package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 每个账号最近导出的那一份（internal/dataexport 用）：做到哪了、文件什么时候删。文件本身在数据盘上，按编号对应。

// ExportState 是导出的状态。
type ExportState string

const (
	ExportRunning ExportState = "running"
	ExportReady   ExportState = "ready"
	ExportFailed  ExportState = "failed"
	ExportExpired ExportState = "expired" // 到时候文件删掉了
)

// DataExport 是导出的一份。
type DataExport struct {
	AccountID, ID, Language          string
	State                            ExportState
	Problem                          string // 没做成的原因（dataexport 的几种）；做成了是空的
	Bytes                            int64
	CreatedAt, FinishedAt, ExpiresAt time.Time // 后两个零值 = 还没有
}

const exportColumns = `account_id, id, state, problem, language, bytes, created_at, finished_at, expires_at`

// SaveExport 存下一份（替换这个账号原来的）。
func (s *Store) SaveExport(ctx context.Context, export DataExport) error {
	unix := func(at time.Time) int64 {
		if at.IsZero() {
			return 0
		}
		return at.Unix()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO data_exports (`+exportColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (account_id) DO UPDATE SET id = excluded.id, state = excluded.state, problem = excluded.problem, language = excluded.language,
			bytes = excluded.bytes, created_at = excluded.created_at, finished_at = excluded.finished_at, expires_at = excluded.expires_at`,
		export.AccountID, export.ID, export.State, export.Problem, export.Language, export.Bytes, unix(export.CreatedAt), unix(export.FinishedAt), unix(export.ExpiresAt))
	if err != nil {
		return fmt.Errorf("存导出: %w", err)
	}
	return nil
}

// ExportOf 是这个账号最近的那一份；没有时 ok 为 false。
func (s *Store) ExportOf(ctx context.Context, accountID string) (export DataExport, ok bool, err error) {
	export, err = scanExport(s.db.QueryRowContext(ctx, `SELECT `+exportColumns+` FROM data_exports WHERE account_id = ?`, accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return DataExport{}, false, nil
	}
	return export, err == nil, err
}

// Exports 是全部账号的。
func (s *Store) Exports(ctx context.Context) ([]DataExport, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+exportColumns+` FROM data_exports`)
	if err != nil {
		return nil, fmt.Errorf("读导出: %w", err)
	}
	defer rows.Close()
	var list []DataExport
	for rows.Next() {
		export, err := scanExport(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, export)
	}
	return list, rows.Err()
}

// RemoveExport 忘掉这个账号的那一份。
func (s *Store) RemoveExport(ctx context.Context, accountID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM data_exports WHERE account_id = ?`, accountID)
	return err
}

func scanExport(row rowScanner) (DataExport, error) {
	var export DataExport
	var created, finished, expires int64
	if err := row.Scan(&export.AccountID, &export.ID, &export.State, &export.Problem, &export.Language, &export.Bytes, &created, &finished, &expires); err != nil {
		return DataExport{}, err
	}
	for into, unix := range map[*time.Time]int64{&export.CreatedAt: created, &export.FinishedAt: finished, &export.ExpiresAt: expires} {
		if unix > 0 {
			*into = time.Unix(unix, 0).UTC()
		}
	}
	return export, nil
}
