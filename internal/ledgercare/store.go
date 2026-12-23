package ledgercare

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// versionTable 是这里的表结构的版本记在哪张表（和账目在同一个库文件里，各记各的）。
const versionTable = "goose_db_version_ledgercare"

// 说过的留多久（定值）：一张小票三十天、一个月的事说到下个月，留一年多足够；放进主对话了的话留几天好查问题。
const (
	keepTold     = 400 * 24 * time.Hour
	keepMessages = 14 * 24 * time.Hour
)

// Store 存说过什么、要告诉他的话。
type Store struct{ db *sql.DB }

// OpenStore 打开账目的那个库文件，把这里的表升到最新。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{VersionTable: versionTable, Private: true})
	if err != nil {
		return nil, fmt.Errorf("打开记账提醒的库 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// message 是要告诉他的一条。
type message struct {
	person, id, text string
	fromOutside      bool
	screen, target   string // 见 brain.OutreachTarget
}

// toldAt 是 mark 什么时候说过；没说过是零值。
func (s *Store) toldAt(ctx context.Context, person, mark string) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT told_at FROM ledger_told WHERE person = ? AND mark = ?`, person, mark).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.Unix(at, 0), err
}

// put 存下要说的一条和它说的是哪几件，一起成。
func (s *Store) put(ctx context.Context, m message, marks []string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if m.id != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_messages (person, id, text, from_outside, screen, target, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			m.person, m.id, m.text, m.fromOutside, m.screen, m.target, at.Unix()); err != nil {
			return fmt.Errorf("存记账提醒: %w", err)
		}
	}
	for _, mark := range marks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_told (person, mark, told_at) VALUES (?, ?, ?) ON CONFLICT (person, mark) DO NOTHING`, m.person, mark, at.Unix()); err != nil {
			return fmt.Errorf("记下说过了: %w", err)
		}
	}
	return tx.Commit()
}

// waiting 是还没放进主对话的，早的在前。
func (s *Store) waiting(ctx context.Context) ([]message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT person, id, text, from_outside, screen, target FROM ledger_messages WHERE delivered_at IS NULL ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("读记账提醒: %w", err)
	}
	defer rows.Close()
	var list []message
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.person, &m.id, &m.text, &m.fromOutside, &m.screen, &m.target); err != nil {
			return nil, fmt.Errorf("读记账提醒: %w", err)
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

func (s *Store) delivered(ctx context.Context, m message, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE ledger_messages SET delivered_at = ? WHERE person = ? AND id = ?`, at.Unix(), m.person, m.id)
	return err
}

func (s *Store) cleanup(ctx context.Context, now time.Time) error {
	_, errTold := s.db.ExecContext(ctx, `DELETE FROM ledger_told WHERE told_at < ?`, now.Add(-keepTold).Unix())
	_, errMessages := s.db.ExecContext(ctx, `DELETE FROM ledger_messages WHERE delivered_at < ?`, now.Add(-keepMessages).Unix())
	return errors.Join(errTold, errMessages)
}

// ErasePerson 删掉这个人的（彻底删账号时用）。
func (s *Store) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, `DELETE FROM ledger_told WHERE person = ?`, `DELETE FROM ledger_messages WHERE person = ?`)
}
