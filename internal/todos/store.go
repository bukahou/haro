package todos

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// versionTable 是这里的表结构的版本记在哪张表（和同一个库文件里别的模块分开）。
const versionTable = "goose_db_version_todos"

// Store 把要办的存在 SQLite（和日程、提醒、记事同一个库文件）。
type Store struct{ db *sql.DB }

// OpenStore 打开（没有就建）库文件，把要办的表升到最新。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles,
		sqliteschema.Options{VersionTable: versionTable, Shared: []sqliteschema.Schema{changes.Schema, retention.Schema}})
	if err != nil {
		return nil, fmt.Errorf("打开要办的数据库 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

const todoColumns = `id, person, title, notes, due_at, due_date_only, rrule, rule_start, rule_slot, rule_date_only, previous_id, done_at,
	source, language, from_outside, created_at, updated_at`

// live 是还在的（没删的）。
const live = ` FROM todos WHERE deleted_at IS NULL AND `

// insertTodo 存一件新的，返回编号。
func insertTodo(ctx context.Context, db sqliteschema.Querier, t Todo) (int64, error) {
	result, err := db.ExecContext(ctx, `INSERT INTO todos (person, title, notes, due_at, due_date_only, rrule, rule_start, rule_slot, rule_date_only,
		previous_id, done_at, source, language, from_outside, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Person, t.Title, t.Notes, nullTime(t.Due.At), t.Due.DateOnly, t.Repeat.Rule, nullTime(t.Repeat.First), nullTime(t.Repeat.Slot), t.Repeat.DateOnly,
		sql.NullInt64{Int64: t.Previous, Valid: t.Previous != 0}, nullTime(t.DoneAt), t.Source, t.Language, t.FromOutside, t.CreatedAt.Unix(), t.UpdatedAt.Unix())
	if err != nil {
		return 0, fmt.Errorf("存要办的: %w", err)
	}
	return result.LastInsertId()
}

// updateTodo 把一件会变的几项写成 t 的样子，删掉的恢复；没有这一行时 ErrNotFound。
func updateTodo(ctx context.Context, db sqliteschema.Querier, t Todo) error {
	return changedOne(db.ExecContext(ctx, `UPDATE todos SET title = ?, notes = ?, due_at = ?, due_date_only = ?, rrule = ?, rule_start = ?, rule_slot = ?,
		rule_date_only = ?, done_at = ?, from_outside = ?, updated_at = ?, deleted_at = NULL WHERE id = ?`,
		t.Title, t.Notes, nullTime(t.Due.At), t.Due.DateOnly, t.Repeat.Rule, nullTime(t.Repeat.First), nullTime(t.Repeat.Slot), t.Repeat.DateOnly,
		nullTime(t.DoneAt), t.FromOutside, t.UpdatedAt.Unix(), t.ID))
}

// deleteTodo 删掉一件（软删除）；没有这一行时 ErrNotFound。
func deleteTodo(ctx context.Context, db sqliteschema.Querier, id int64, at time.Time) error {
	return changedOne(db.ExecContext(ctx, `UPDATE todos SET deleted_at = ?, updated_at = ? WHERE id = ?`, at.Unix(), at.Unix(), id))
}

// changedOne 核对正好改到了那一行。
func changedOne(result sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("改要办的: %w", err)
	}
	affected, err := result.RowsAffected()
	if err == nil && affected == 0 {
		return ErrNotFound
	}
	return err
}

// getTodo 是 person 的一件（删了的、别人的都当成没有）。
func getTodo(ctx context.Context, db sqliteschema.Querier, person string, id int64) (Todo, error) {
	return oneTodo(queryTodos(ctx, db, `SELECT `+todoColumns+live+`id = ? AND person = ?`, id, person))
}

// nextOf 是 id 这一条打了勾以后出来的下一次（还在的）；没有时 ErrNotFound。
func nextOf(ctx context.Context, db sqliteschema.Querier, id int64) (Todo, error) {
	return oneTodo(queryTodos(ctx, db, `SELECT `+todoColumns+live+`previous_id = ? ORDER BY id DESC LIMIT 1`, id))
}

// openNextOf 是 id 这一条以后还没办的那一次：出来的下一次已经办完了的，顺着往后找。没有时 ErrNotFound；出过下一次、现在都办完了的也是。
func openNextOf(ctx context.Context, db sqliteschema.Querier, id int64) (Todo, error) {
	next, err := nextOf(ctx, db, id)
	for err == nil && next.Done() {
		next, err = nextOf(ctx, db, next.ID)
	}
	return next, err
}

func oneTodo(list []Todo, err error) (Todo, error) {
	if err != nil {
		return Todo{}, err
	}
	if len(list) == 0 {
		return Todo{}, ErrNotFound
	}
	return list[0], nil
}

// countOpen 是这个人没办的有几件。
func countOpen(ctx context.Context, db sqliteschema.Querier, person string) (count int, err error) {
	err = db.QueryRowContext(ctx, `SELECT COUNT(*)`+live+`person = ? AND done_at IS NULL`, person).Scan(&count)
	return count, err
}

// open 是这个人没办的（先后由调用方排）。
func (s *Store) open(ctx context.Context, person string) ([]Todo, error) {
	return queryTodos(ctx, s.db, `SELECT `+todoColumns+live+`person = ? AND done_at IS NULL`, person)
}

// openDueBefore 是所有人没办的、期限在 before 之前的。
func (s *Store) openDueBefore(ctx context.Context, before time.Time) ([]Todo, error) {
	return queryTodos(ctx, s.db, `SELECT `+todoColumns+live+`done_at IS NULL AND due_at < ?`, before.Unix())
}

// done 是这个人办完的，最近办完的在前；after 是上一页最后一件的位置（零值 = 从最近的开始）。
func (s *Store) done(ctx context.Context, person string, after DonePosition, limit int) ([]Todo, error) {
	statement, args := `SELECT `+todoColumns+live+`person = ? AND done_at IS NOT NULL`, []any{person}
	if after != (DonePosition{}) {
		statement += ` AND (done_at, id) < (?, ?)`
		args = append(args, after.At.Unix(), after.ID)
	}
	return queryTodos(ctx, s.db, statement+` ORDER BY done_at DESC, id DESC LIMIT ?`, append(args, max(limit, 0))...)
}

// doneCount 是这个人办完的一共几件。
func (s *Store) doneCount(ctx context.Context, person string) (count int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+live+`person = ? AND done_at IS NOT NULL`, person).Scan(&count)
	return count, err
}

// nagged 是 since 到 until（都含）之间催过的人，按定好的那个时刻算。
func (s *Store) nagged(ctx context.Context, since, until time.Time) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT person FROM todo_nags WHERE nag_at BETWEEN ? AND ?`, since.Unix(), until.Unix())
	if err != nil {
		return nil, fmt.Errorf("读催过了谁: %w", err)
	}
	defer rows.Close()
	people := map[string]bool{}
	for rows.Next() {
		var person string
		if err := rows.Scan(&person); err != nil {
			return nil, fmt.Errorf("读催过了谁: %w", err)
		}
		people[person] = true
	}
	return people, rows.Err()
}

// keepNags：催过的记录留这么久（只用来防重复说，那一次过了半小时就用不着了）。定值
const keepNags = 7 * 24 * time.Hour

// recordNag 记下 at 这一次催过 person 了，顺便去掉老的。
func (s *Store) recordNag(ctx context.Context, person string, at, spoken time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO todo_nags (person, nag_at, spoken_at) VALUES (?, ?, ?)
		ON CONFLICT (person, nag_at) DO UPDATE SET spoken_at = excluded.spoken_at`, person, at.Unix(), spoken.Unix()); err != nil {
		return fmt.Errorf("记下催过了: %w", err)
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM todo_nags WHERE nag_at < ?`, at.Add(-keepNags).Unix())
	return err
}

// purge 彻底删掉 before 或更早删的，连同改动记录里存着的内容。
func (s *Store) purge(ctx context.Context, before time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `DELETE FROM todos WHERE deleted_at <= ?`, before.Unix()) // 在用的是 NULL，比不出来，不会删
	if err != nil {
		return 0, fmt.Errorf("彻底删要办的: %w", err)
	}
	purged, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := changes.ClearGone(ctx, tx, todoItem, "todos"); err != nil {
		return 0, err
	}
	return purged, tx.Commit()
}

// ErasePerson 删掉这个人的全部要办的（含删了的）、催过的记录和改动记录，彻底删账号时用。
func (s *Store) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, append([]string{
		`DELETE FROM todos WHERE person = ?`, `DELETE FROM todo_nags WHERE person = ?`}, changes.EraseStatements...)...)
}

func queryTodos(ctx context.Context, db sqliteschema.Querier, statement string, args ...any) ([]Todo, error) {
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("读要办的: %w", err)
	}
	defer rows.Close()
	var list []Todo
	for rows.Next() {
		var t Todo
		var due, first, slot, previous, done sql.NullInt64
		var created, updated int64
		if err := rows.Scan(&t.ID, &t.Person, &t.Title, &t.Notes, &due, &t.Due.DateOnly, &t.Repeat.Rule, &first, &slot, &t.Repeat.DateOnly,
			&previous, &done, &t.Source, &t.Language, &t.FromOutside, &created, &updated); err != nil {
			return nil, fmt.Errorf("读要办的: %w", err)
		}
		t.Due.At, t.Repeat.First, t.Repeat.Slot, t.DoneAt = fromNull(due), fromNull(first), fromNull(slot), fromNull(done)
		t.Previous = previous.Int64
		t.CreatedAt, t.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		list = append(list, t)
	}
	return list, rows.Err()
}

func nullTime(t time.Time) sql.NullInt64 { return sql.NullInt64{Int64: t.Unix(), Valid: !t.IsZero()} }

func fromNull(value sql.NullInt64) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return time.Unix(value.Int64, 0).UTC()
}
