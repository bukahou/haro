package conversationstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/retention"
)

// 一句都没说过的对话：新对话里选了文件要先建好对话才传得上去，没发就走开的会留下一条空的。
//
// 怎样算空的只在 emptyThread 一处定：没有哪一处写着它（threadColumns）、没起过标题、没选过哪一档、没有占住了的和刚传的图片、文件，也没删。
// 语音那条在 threads 里没有行，怎样都不在里面。正在答的、还没存进库的由 chat.Service 另看。

// threadColumn 是写着「哪条对话」的一列；那张表按 person 分人。
type threadColumn struct{ table, column string }

// threadColumns 是对话库里有一行写着它就不算空的全部几列（图片、文件的记录 attachments 另有规矩）。加新的表时测试会要求先说清。
var threadColumns = []threadColumn{
	{"conversations", "thread"}, // 答到一半断了的、有摘要的
	{"turns", "thread"},
	{"transcript", "thread"},
	{"confirmations", "thread"},
	{"unremembered_turns", "thread"},
	{"backstory_items", "source_thread"},
	{"backstory_sources", "thread"},
}

// emptyThread 是「一句都没说过、什么都没动过」的条件（h 是 threads；?1：这时或更早建的、传的才算）。
var emptyThread = func() string {
	conditions := []string{`h.deleted_at IS NULL`, `h.created_at <= ?1`, `h.title = ''`, `h.tier = ''`,
		`NOT EXISTS (SELECT 1 FROM attachments a WHERE a.person = h.person AND a.thread = h.thread AND (a.used_at IS NOT NULL OR a.created_at > ?1))`}
	for _, at := range threadColumns {
		conditions = append(conditions, `NOT EXISTS (SELECT 1 FROM `+at.table+` x WHERE x.person = h.person AND x.`+at.column+` = h.thread)`)
	}
	return strings.Join(conditions, ` AND `)
}()

// EmptyThreads 是 before 或更早建的、一句都没说过的对话，早的在前。
func (s *SQLiteStore) EmptyThreads(ctx context.Context, before time.Time) ([]Thread, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.person, h.thread, h.incognito, h.created_at FROM threads h WHERE `+emptyThread+` ORDER BY h.created_at, h.person, h.thread`, before.Unix())
	if err != nil {
		return nil, fmt.Errorf("找一句都没说过的对话: %w", err)
	}
	defer rows.Close()
	var threads []Thread
	for rows.Next() {
		var thread Thread
		var created int64
		if err := rows.Scan(&thread.Person, &thread.ID, &thread.Incognito, &created); err != nil {
			return nil, fmt.Errorf("找一句都没说过的对话: %w", err)
		}
		thread.CreatedAt = time.Unix(created, 0).UTC()
		threads = append(threads, thread)
	}
	return threads, rows.Err()
}

// FullEmptyThreads 数 EmptyThreads 有几条、最早是什么时候建的；WaitedToClearEmpty 数第一次清之前等了多久（自己等自己的，见 retention.WaitedFor）。
func (s *SQLiteStore) FullEmptyThreads(ctx context.Context, before time.Time) (retention.Full, error) {
	var full retention.Full
	var oldest sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(h.created_at) FROM threads h WHERE `+emptyThread, before.Unix()).Scan(&full.Count, &oldest); err != nil {
		return full, fmt.Errorf("数一句都没说过的对话: %w", err)
	}
	if oldest.Valid {
		full.Oldest = time.Unix(oldest.Int64, 0).UTC()
	}
	return full, nil
}
func (s *SQLiteStore) WaitedToClearEmpty(ctx context.Context, now time.Time) (time.Duration, error) {
	return retention.WaitedFor(ctx, s.db, "empty_threads", now)
}

// DeleteEmptyThread 再核对一遍这一条还是空的（列出来以后可能说了话），是就彻底删掉，连同没发出去的图片、文件的记录（文件由 RemovePurgedImages 随后删）；
// 不是就什么都不动。一个事务：中间断了，要么都在、要么都没了。
func (s *SQLiteStore) DeleteEmptyThread(ctx context.Context, person, thread string, before time.Time) (deleted bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM threads AS h WHERE h.person = ?2 AND h.thread = ?3 AND `+emptyThread, before.Unix(), person, thread)
	if err != nil {
		return false, fmt.Errorf("清一句都没说过的对话: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return false, err
	}
	for _, statement := range []string{
		`INSERT OR IGNORE INTO purged_images (id, person) SELECT id, person FROM attachments WHERE person = ? AND thread = ?`,
		`DELETE FROM attachments WHERE person = ? AND thread = ?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, person, thread); err != nil {
			return false, fmt.Errorf("清一句都没说过的对话: %w", err)
		}
	}
	return true, tx.Commit()
}
