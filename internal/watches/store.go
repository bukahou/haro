package watches

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// versionTable 是这里的表结构的版本记在哪张表（和同一个库文件里别的模块分开）。
const versionTable = "goose_db_version_watches"

// Store 把盯着的存在 SQLite（和日程、提醒、要办的同一个库文件）。
type Store struct{ db *sql.DB }

// OpenStore 打开（没有就建）库文件，把表升到最新。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{VersionTable: versionTable, Shared: []sqliteschema.Schema{changes.Schema}})
	if err != nil {
		return nil, fmt.Errorf("打开盯着的数据库 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

const watchColumns = `w.id, w.person, w.kind, w.what, w.target, w.every_seconds, w.until_at, w.tell_now, w.paused, w.source, w.language, w.from_outside, w.created_at,
	w.updated_at, w.stopped, w.stopped_at, w.stop_unsaid, w.held_until, w.next_check_at, w.failures, w.problem, w.memo, w.value, w.value_at, w.baseline, w.told_at,
	w.unsaid_check, w.changed_check, w.unfinished, w.once, w.let_go, `

const checkColumns = `c.id, c.at, c.value, c.previous, c.change, c.wanted, c.note, c.evidence, c.url, c.problem`

// fromWatches 接上最近一次有变化的那一次；live 是还在的（没删的）。
const (
	fromWatches = ` FROM watches w LEFT JOIN watch_checks c ON c.id = w.changed_check WHERE `
	live        = `w.deleted_at IS NULL AND `
)

func queryWatches(ctx context.Context, db sqliteschema.Querier, where string, args ...any) ([]Watch, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+watchColumns+`COALESCE(c.id, 0), COALESCE(c.at, 0), COALESCE(c.value, ''), COALESCE(c.previous, ''),
		COALESCE(c.change, ''), COALESCE(c.wanted, 0), COALESCE(c.note, ''), COALESCE(c.evidence, ''), COALESCE(c.url, ''), COALESCE(c.problem, '')`+fromWatches+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读盯着的: %w", err)
	}
	defer rows.Close()
	var list []Watch
	for rows.Next() {
		var w Watch
		var changed Check
		var target string
		var every, until, created, updated, changedAt, changedID int64
		var stoppedAt, held, next, valueAt, told sql.NullInt64
		p := &w.Progress
		if err := rows.Scan(&w.ID, &w.Person, &w.Kind, &w.What, &target, &every, &until, &w.TellNow, &w.Paused, &w.Source, &w.Language, &w.FromOutside, &created,
			&updated, &p.Stopped, &stoppedAt, &p.StopUnsaid, &held, &next, &p.Failures, &p.Problem, &p.Memo, &p.Value, &valueAt, &p.Baseline, &told, &p.Unsaid,
			&changedID, &p.Unfinished, &w.Once, &p.LetGo, &changed.ID, &changedAt, &changed.Value, &changed.Previous, &changed.Change, &changed.Wanted, &changed.Note, &changed.Evidence, &changed.URL,
			&changed.Problem); err != nil {
			return nil, fmt.Errorf("读盯着的: %w", err)
		}
		if err := json.Unmarshal([]byte(target), &w.Target); err != nil {
			return nil, fmt.Errorf("盯着的 %d 盯的是哪里解不开: %w", w.ID, err)
		}
		w.Every, w.Until = time.Duration(every)*time.Second, time.Unix(until, 0).UTC()
		w.CreatedAt, w.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		p.StoppedAt, p.HeldUntil, p.NextCheck, p.ValueAt, p.ToldAt = fromNull(stoppedAt), fromNull(held), fromNull(next), fromNull(valueAt), fromNull(told)
		if changed.ID != 0 {
			changed.At = time.Unix(changedAt, 0).UTC()
			p.Changed = &changed
		}
		list = append(list, w)
	}
	return list, rows.Err()
}

func oneWatch(list []Watch, err error) (Watch, error) {
	if err != nil {
		return Watch{}, err
	}
	if len(list) == 0 {
		return Watch{}, ErrNotFound
	}
	return list[0], nil
}

// getWatch 是 person 的一件（删了的、别人的都当成没有）。
func getWatch(ctx context.Context, db sqliteschema.Querier, person string, id int64) (Watch, error) {
	return oneWatch(queryWatches(ctx, db, live+`w.id = ? AND w.person = ?`, id, person))
}

// watchByID 是一件，不管是谁的（调度用）。
func watchByID(ctx context.Context, db sqliteschema.Querier, id int64) (Watch, error) {
	return oneWatch(queryWatches(ctx, db, live+`w.id = ?`, id))
}

// activeWatches 数 person 正盯着的有几件。
func activeWatches(ctx context.Context, db sqliteschema.Querier, person string) (count int, err error) {
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watches WHERE deleted_at IS NULL AND person = ? AND paused = 0 AND stopped = ''`, person).Scan(&count)
	return count, err
}

// insertWatch 存一件新的，返回编号。
func insertWatch(ctx context.Context, tx *sql.Tx, w Watch) (int64, error) {
	target, err := json.Marshal(w.Target)
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO watches (person, kind, what, target, every_seconds, until_at, tell_now, once, source, language, from_outside, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, w.Person, w.Kind, w.What, string(target), int64(w.Every/time.Second), w.Until.Unix(), w.TellNow, w.Once, w.Source, w.Language, w.FromOutside,
		w.CreatedAt.Unix(), w.UpdatedAt.Unix())
	if err != nil {
		return 0, fmt.Errorf("存盯着的: %w", err)
	}
	return result.LastInsertId()
}

// saveSettings 写主人改得了的几项，删掉的恢复；没有这一行时 ErrNotFound。
func saveSettings(ctx context.Context, tx *sql.Tx, w Watch) error {
	target, err := json.Marshal(w.Target)
	if err != nil {
		return err
	}
	return changedOne(tx.ExecContext(ctx, `UPDATE watches SET what = ?, target = ?, every_seconds = ?, until_at = ?, tell_now = ?, once = ?, paused = ?, from_outside = ?,
		updated_at = ?, deleted_at = NULL WHERE id = ?`, w.What, string(target), int64(w.Every/time.Second), w.Until.Unix(), w.TellNow, w.Once, w.Paused, w.FromOutside, w.UpdatedAt.Unix(), w.ID))
}

// saveProgress 写看到哪了。
func saveProgress(ctx context.Context, tx *sql.Tx, id int64, p Progress) error {
	var changed int64
	if p.Changed != nil {
		changed = p.Changed.ID
	}
	return changedOne(tx.ExecContext(ctx, `UPDATE watches SET stopped = ?, stopped_at = ?, stop_unsaid = ?, held_until = ?, next_check_at = ?, failures = ?, problem = ?,
		memo = ?, value = ?, value_at = ?, baseline = ?, told_at = ?, unsaid_check = ?, changed_check = ?, unfinished = ?, let_go = ? WHERE id = ?`, p.Stopped, nullTime(p.StoppedAt), p.StopUnsaid,
		nullTime(p.HeldUntil), nullTime(p.NextCheck), p.Failures, p.Problem, p.Memo, p.Value, nullTime(p.ValueAt), p.Baseline, nullTime(p.ToldAt), p.Unsaid, changed, p.Unfinished, p.LetGo, id))
}

// beginLook 记下要去看这一件了：没看完就停了的，到 again 再看。这一件不在盯了的返回 ErrNotFound。
func (s *Store) beginLook(ctx context.Context, id int64, again time.Time) error {
	return changedOne(s.db.ExecContext(ctx, `UPDATE watches SET unfinished = unfinished + 1, next_check_at = ? WHERE id = ? AND deleted_at IS NULL AND paused = 0 AND stopped = ''`,
		again.Unix(), id))
}

// cancelLook 是好好地关掉、没看完的：当没去看过（before 是去看之前的样子）。这会儿主人改过的不动。
func (s *Store) cancelLook(ctx context.Context, id int64, before Progress, again time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE watches SET unfinished = ?, next_check_at = ? WHERE id = ? AND unfinished = ? AND next_check_at = ?`, before.Unfinished,
		nullTime(before.NextCheck), id, before.Unfinished+1, again.Unix())
	return err
}

// insertCheck 记下看了一次，返回编号。
func insertCheck(ctx context.Context, tx *sql.Tx, watch int64, c Check, first bool) (int64, error) {
	result, err := tx.ExecContext(ctx, `INSERT INTO watch_checks (watch_id, at, value, previous, change, wanted, note, evidence, url, problem, is_first)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, watch, c.At.Unix(), c.Value, c.Previous, c.Change, c.Wanted, c.Note, c.Evidence, c.URL, c.Problem, first)
	if err != nil {
		return 0, fmt.Errorf("记看了一次: %w", err)
	}
	return result.LastInsertId()
}

// checks 是一件每次看到了什么，新的在前；before 为 0 = 从最近一次开始。
func (s *Store) checks(ctx context.Context, watch, before int64, changedOnly bool, limit int) ([]Check, error) {
	return s.queryChecks(ctx, `WHERE c.watch_id = ?1 AND (?2 = 0 OR c.id < ?2) AND (NOT ?3 OR c.change <> '') ORDER BY c.id DESC LIMIT ?4`, watch, before, changedOnly, limit)
}

func (s *Store) queryChecks(ctx context.Context, where string, args ...any) ([]Check, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+checkColumns+` FROM watch_checks c `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读看过的: %w", err)
	}
	defer rows.Close()
	var list []Check
	for rows.Next() {
		var c Check
		var at int64
		if err := rows.Scan(&c.ID, &at, &c.Value, &c.Previous, &c.Change, &c.Wanted, &c.Note, &c.Evidence, &c.URL, &c.Problem); err != nil {
			return nil, fmt.Errorf("读看过的: %w", err)
		}
		c.At = time.Unix(at, 0).UTC()
		list = append(list, c)
	}
	return list, rows.Err()
}

// unsaid 是这一件从上次告诉他以后他要的变化（到 upTo 为止，upTo 是最新的那条）。
func (s *Store) unsaid(ctx context.Context, watch, upTo int64) (out Unsaid, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE((SELECT value FROM watch_checks WHERE id = ?2 AND watch_id = ?1), '')
		FROM watch_checks WHERE watch_id = ?1 AND id <= ?2 AND wanted = 1 AND told_with = 0`, watch, upTo).Scan(&out.Count, &out.Latest)
	return out, err
}

// markTold 记下到 upTo 为止的几条是一起告诉他的；with 是那条消息的编号里写的是哪一次（outreach.WatchMessage）。
func markTold(ctx context.Context, tx *sql.Tx, watch, upTo, with int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE watch_checks SET told_with = ? WHERE watch_id = ? AND id <= ? AND wanted = 1 AND told_with = 0`, with, watch, upTo)
	return err
}

// toldTogether 是编号里写着 check 的那条消息告诉他的几条，新的在前；还没来得及记下的，是到它为止没告诉过的。
func (s *Store) toldTogether(ctx context.Context, watch, check int64, limit int) ([]Check, error) {
	return s.queryChecks(ctx, `WHERE c.watch_id = ?1 AND c.wanted = 1 AND (c.told_with = ?2 OR c.told_with = 0 AND c.id <= ?2) ORDER BY c.id DESC LIMIT ?3`, watch, check, limit)
}

// deleteWatch 删掉一件（软删除）；没有这一行时 ErrNotFound。
func deleteWatch(ctx context.Context, tx *sql.Tx, id int64, at time.Time) error {
	return changedOne(tx.ExecContext(ctx, `UPDATE watches SET deleted_at = ?, updated_at = ? WHERE id = ?`, at.Unix(), at.Unix(), id))
}

func changedOne(result sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("改盯着的: %w", err)
	}
	affected, err := result.RowsAffected()
	if err == nil && affected == 0 {
		return ErrNotFound
	}
	return err
}

// ErasePerson 删掉这个人的全部（含删了的）、每次看到的和改动记录，彻底删账号时用。
func (s *Store) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, append([]string{`DELETE FROM watch_checks WHERE watch_id IN (SELECT id FROM watches WHERE person = ?)`,
		`DELETE FROM watches WHERE person = ?`}, changes.EraseStatements...)...)
}

// 找不回来的清理（cleanup 每天做一次）：
//
//   - 看了没变、没看成的，每件只留最近 keptPlain 条；第一次的、有变化的不清。
//   - 删掉满 KeepDeleted 的、停了满 KeepStopped 的整件清掉，每次看到的一起；改动记录里的内容跟着清。
//
// 一次最多清 cleanedChecks 条、cleanedWatches 件，再多的第二天接着清。清了什么都写进日志。定值；两个天数隐私政策里也写着
const (
	keptPlain      = 50
	KeepDeleted    = 30 * 24 * time.Hour
	KeepStopped    = 90 * 24 * time.Hour
	cleanedChecks  = 2000
	cleanedWatches = 50
)

// cleaned 是清掉了什么。
type cleaned struct {
	checks  int64
	watches []string // 编号
}

func (s *Store) cleanup(ctx context.Context, now time.Time) (cleaned, error) {
	var out cleaned
	result, err := s.db.ExecContext(ctx, `DELETE FROM watch_checks WHERE id IN (SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY watch_id ORDER BY id DESC) AS nth
		FROM watch_checks WHERE change = '' AND is_first = 0) WHERE nth > ? ORDER BY id LIMIT ?)`, keptPlain, cleanedChecks)
	if err != nil {
		return out, fmt.Errorf("清看过的: %w", err)
	}
	if out.checks, err = result.RowsAffected(); err != nil {
		return out, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `DELETE FROM watches WHERE id IN (SELECT id FROM watches WHERE deleted_at <= ?1 OR deleted_at IS NULL AND
		(stopped <> '' AND stopped_at <= ?2 OR paused = 1 AND updated_at <= ?2) ORDER BY id LIMIT ?3) RETURNING CAST(id AS TEXT)`,
		now.Add(-KeepDeleted).Unix(), now.Add(-KeepStopped).Unix(), cleanedWatches)
	if err != nil {
		return out, fmt.Errorf("清停了的、删了的: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return out, err
		}
		out.watches = append(out.watches, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(out.watches) == 0 {
		return out, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM watch_checks WHERE watch_id NOT IN (SELECT id FROM watches)`); err != nil {
		return out, fmt.Errorf("清看过的: %w", err)
	}
	if err := changes.ClearGone(ctx, tx, watchItem, "watches"); err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func (c cleaned) empty() bool { return c.checks == 0 && len(c.watches) == 0 }

func (c cleaned) ids() string { return strings.Join(c.watches, " ") }

func nullTime(t time.Time) sql.NullInt64 { return sql.NullInt64{Int64: t.Unix(), Valid: !t.IsZero()} }

func fromNull(value sql.NullInt64) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return time.Unix(value.Int64, 0).UTC()
}
