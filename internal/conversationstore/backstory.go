package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// ErrBackstoryItemNotFound 是没有这一条（不是这个人的、或者没有）。
var ErrBackstoryItemNotFound = errors.New("背景记录池里没有这一条")

// BackstoryItem 是背景记录池里的一条。
type BackstoryItem struct {
	ID      string
	Text    string
	Topic   memorytopic.Topic // 记忆页上放在哪一组；空 = 还没分
	Sources []TurnKey         // 来自哪几轮，旧的在前；空 = 不知道
	Edited  bool              // 主人在 App 里改过：后台不改、不删
	// CreatedAt 是第一次记下的时间，UpdatedAt 是最近一次改写；SeenAt 是主人什么时候看过，零值 = 没看过
	CreatedAt, UpdatedAt, SeenAt time.Time
	RemovedAt                    time.Time // 主人什么时候去掉的；零值 = 在用
}

// TurnKey 是哪条对话的哪一轮；Gone：那条对话删了（还能恢复）。
type TurnKey struct {
	Thread string
	Seq    int64
	Gone   bool
}

// Backstory 是一个人的背景记录池。
type Backstory struct {
	Items          []BackstoryItem // 只从删了的对话来的几条不在里面，恢复那条对话就回来
	MergedSeq      int64           // 并到这个人的第几轮了
	Enabled        bool            // 没设过时是开着的；关了就不带、也不更新
	Auto           bool            // 自动记：没设过时是开着的；关了不再整理，已经记下的照样带
	ConsolidatedAt *time.Time      // 最近一次整理；nil = 还没整理过
}

// liveBackstory 是「这一条在用」（i 是 backstory_items）：主人改过的、不知道从哪来的、至少有一轮在没删的对话里的。
const liveBackstory = `(i.edited = 1 OR NOT EXISTS (SELECT 1 FROM backstory_sources s WHERE s.item_id = i.id) OR EXISTS (SELECT 1 FROM backstory_sources s
	WHERE s.item_id = i.id AND ` + sourceKept + `))`

// sourceKept 是「这个来处（s 是 backstory_sources）的对话没删」。
const sourceKept = `NOT EXISTS (SELECT 1 FROM threads h WHERE h.person = s.person AND h.thread = s.thread AND h.deleted_at IS NOT NULL)`

// sourcesColumn 是一条的来处（JSON：[{thread, seq, gone}, …]，旧的在前），id 是它的编号那一列。
func sourcesColumn(id string) string {
	return `(SELECT json_group_array(json_object('thread', s.thread, 'seq', s.seq, 'gone', json(iif(` + sourceKept + `, 'false', 'true'))) ORDER BY s.seq)
		FROM backstory_sources s WHERE s.item_id = ` + id + `)`
}

// noteOldSources 补上旧程序写的条目的来处（它只写 source_* 两列），去掉已经没有的条目的。开库时做。那条对话已经删了的不补（和迁移 20 一样）：
// 旧程序只记着最近的一轮，分不清别的对话里提没提过，留着由主人自己去掉。
func (s *SQLiteStore) noteOldSources(ctx context.Context) error {
	for _, statement := range []string{
		`INSERT OR IGNORE INTO backstory_sources (item_id, person, seq, thread) SELECT id, person, source_seq, COALESCE(source_thread, '') FROM backstory_items
			WHERE source_seq IS NOT NULL AND created_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM threads h WHERE h.person = backstory_items.person AND h.thread = backstory_items.source_thread AND h.deleted_at IS NOT NULL)`,
		`DELETE FROM backstory_sources WHERE item_id NOT IN (SELECT id FROM backstory_items) AND item_id NOT IN (SELECT id FROM backstory_removed)`,
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("补背景记录的来处: %w", err)
		}
	}
	return nil
}

// BackstoryOf 是这个人的背景记录池（没有时是空的、开着的）。
func (s *SQLiteStore) BackstoryOf(ctx context.Context, person string) (Backstory, error) {
	backstory := Backstory{Enabled: true, Auto: true}
	var consolidated sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT merged_seq, enabled, auto, consolidated_at FROM backstory_state WHERE person = ?`, person).
		Scan(&backstory.MergedSeq, &backstory.Enabled, &backstory.Auto, &consolidated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Backstory{}, fmt.Errorf("读背景记录池: %w", err)
	}
	if consolidated.Valid {
		at := time.Unix(consolidated.Int64, 0).UTC()
		backstory.ConsolidatedAt = &at
	}
	backstory.Items, err = s.backstoryItems(ctx, `SELECT i.id, i.text, i.topic, `+sourcesColumn("i.id")+`, i.edited, i.created_at, i.updated_at, i.seen_at, NULL
		FROM backstory_items i WHERE i.person = ? AND `+liveBackstory+` ORDER BY i.position`, person)
	return backstory, err
}

// RemovedBackstory 是主人最近去掉的几条（最近的在前，after 以后去掉的），最多 limit 条。
func (s *SQLiteStore) RemovedBackstory(ctx context.Context, person string, after time.Time, limit int) ([]BackstoryItem, error) {
	return s.backstoryItems(ctx, `SELECT r.id, r.text, r.topic, `+sourcesColumn("r.id")+`, r.edited, r.created_at, r.updated_at, r.updated_at, r.removed_at
		FROM backstory_removed r WHERE r.person = ? AND r.removed_at > ? ORDER BY r.removed_at DESC, r.id LIMIT ?`, person, after.Unix(), limit)
}

func (s *SQLiteStore) backstoryItems(ctx context.Context, query string, args ...any) ([]BackstoryItem, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读背景记录池: %w", err)
	}
	defer rows.Close()
	var items []BackstoryItem
	for rows.Next() {
		var item BackstoryItem
		var sources string
		var created, seen, removed sql.NullInt64
		var updated int64
		if err := rows.Scan(&item.ID, &item.Text, &item.Topic, &sources, &item.Edited, &created, &updated, &seen, &removed); err != nil {
			return nil, fmt.Errorf("读背景记录池: %w", err)
		}
		if err := json.Unmarshal([]byte(sources), &item.Sources); err != nil {
			return nil, fmt.Errorf("背景 %s 的来处解不开: %w", item.ID, err)
		}
		item.UpdatedAt, item.SeenAt, item.RemovedAt = time.Unix(updated, 0).UTC(), unixTime(seen), unixTime(removed)
		if item.CreatedAt = unixTime(created); !created.Valid { // 旧程序写的
			item.CreatedAt = item.UpdatedAt
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func unixTime(at sql.NullInt64) time.Time {
	if !at.Valid {
		return time.Time{}
	}
	return time.Unix(at.Int64, 0).UTC()
}

// BackstoryPeople 是有背景记录池的人（启动时读进内存用）。
func (s *SQLiteStore) BackstoryPeople(ctx context.Context) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT person FROM backstory_state UNION SELECT person FROM backstory_items`)
}

// ReplaceGenerated 换掉这个人后台生成的、在用的条目（主人改过的原样留着、排在前面；只从删了的对话来的不动），记下整理的时间（consolidated 为 nil 时不改）。
// 沿用原来编号的（改写、合并过的）照它带着的记下、看过的时间存。
// merged 是这次并进去的几轮（TurnsToMerge 读出来的，旧的在前；只是整理时为空）：并到第几轮只往后记，不往回退；
// 读出来以后又换了回答的（重新回答、接着写），并进去的是旧的 —— 记下这一轮要照新的再并。
func (s *SQLiteStore) ReplaceGenerated(ctx context.Context, person string, generated []BackstoryItem, merged []FoundTurn,
	consolidated *time.Time, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	replaced, err := sqliteschema.Strings(ctx, tx, `SELECT i.id FROM backstory_items i WHERE i.person = ? AND i.edited = 0 AND `+liveBackstory, person)
	if err != nil {
		return fmt.Errorf("换背景记录池: %w", err)
	}
	ids, err := json.Marshal(replaced)
	if err != nil {
		return err
	}
	for _, statement := range []string{`DELETE FROM backstory_sources WHERE item_id IN (SELECT value FROM json_each(?))`, `DELETE FROM backstory_items WHERE id IN (SELECT value FROM json_each(?))`} {
		if _, err := tx.ExecContext(ctx, statement, string(ids)); err != nil {
			return fmt.Errorf("换背景记录池: %w", err)
		}
	}
	for _, item := range generated {
		if err := insertBackstory(ctx, tx, person, item, now); err != nil {
			return err
		}
	}
	var mergedSeq int64
	for _, turn := range merged {
		mergedSeq = max(mergedSeq, turn.Seq)
		if _, err := tx.ExecContext(ctx, `UPDATE transcript SET remerge = (answered_at IS NOT ?) WHERE person = ? AND seq = ? AND remerge >= 0`,
			answerColumnsOf(turn.AnsweredAt, nil).at, person, turn.Seq); err != nil {
			return fmt.Errorf("记并进去的几轮: %w", err)
		}
	}
	var consolidatedAt any
	if consolidated != nil {
		consolidatedAt = consolidated.Unix()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO backstory_state (person, merged_seq, consolidated_at) VALUES (?, ?, ?)
		ON CONFLICT (person) DO UPDATE SET merged_seq = MAX(backstory_state.merged_seq, excluded.merged_seq),
			consolidated_at = COALESCE(excluded.consolidated_at, backstory_state.consolidated_at)`,
		person, mergedSeq, consolidatedAt); err != nil {
		return fmt.Errorf("记背景记录池并到哪了: %w", err)
	}
	return tx.Commit()
}

// insertBackstory 存一条，排在最后。source_* 两列是给旧程序看的：写最近的那一轮。
func insertBackstory(ctx context.Context, tx *sql.Tx, person string, item BackstoryItem, now time.Time) error {
	var thread, seq any
	if len(item.Sources) > 0 {
		last := item.Sources[len(item.Sources)-1]
		thread, seq = last.Thread, last.Seq
	}
	var seen sql.NullInt64
	if !item.SeenAt.IsZero() {
		seen = sql.NullInt64{Int64: item.SeenAt.Unix(), Valid: true}
	}
	created, updated := item.CreatedAt, item.UpdatedAt
	if created.IsZero() {
		created = now
	}
	if updated.IsZero() {
		updated = now
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO backstory_items (id, person, text, topic, source_thread, source_seq, edited, position, created_at, updated_at, seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(position) + 1, 0) FROM backstory_items WHERE person = ?), ?, ?, ?)`,
		item.ID, person, item.Text, item.Topic, thread, seq, item.Edited, person, created.Unix(), updated.Unix(), seen); err != nil {
		return fmt.Errorf("存背景记录: %w", err)
	}
	for _, source := range item.Sources {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO backstory_sources (item_id, person, seq, thread) VALUES (?, ?, ?, ?)`, item.ID, person, source.Seq, source.Thread); err != nil {
			return fmt.Errorf("存背景记录的来处: %w", err)
		}
	}
	return nil
}

// EditBackstoryItem 是主人改一条（之后后台不改、不删它）；他改过的当然也看过。
func (s *SQLiteStore) EditBackstoryItem(ctx context.Context, person, id, text string, now time.Time) error {
	return changeBackstoryItem(ctx, s.db, `UPDATE backstory_items SET text = ?, edited = 1, updated_at = ?2, seen_at = COALESCE(seen_at, ?2) WHERE id = ?3 AND person = ?4`,
		text, now.Unix(), id, person)
}

// SetBackstoryTopic 换一条的分组；keep 为 true 时只补还没分的（后台补分组：主人刚换过的不动，没有这一条也不算错）。
func (s *SQLiteStore) SetBackstoryTopic(ctx context.Context, person, id string, topic memorytopic.Topic, keep bool) error {
	query := `UPDATE backstory_items SET topic = ? WHERE id = ? AND person = ?`
	if keep {
		query += ` AND topic = ''`
	}
	if err := changeBackstoryItem(ctx, s.db, query, topic, id, person); err != nil && !(keep && errors.Is(err, ErrBackstoryItemNotFound)) {
		return err
	}
	return nil
}

// MarkBackstorySeen 记下这几条看过了；已经看过的、不是他的不动。
func (s *SQLiteStore) MarkBackstorySeen(ctx context.Context, person string, ids []string, now time.Time) error {
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE backstory_items SET seen_at = ? WHERE person = ? AND seen_at IS NULL AND id IN (SELECT value FROM json_each(?))`, now.Unix(), person, string(list))
	return err
}

// DeleteBackstoryItem 是主人去掉一条（能找回，见 RestoreBackstoryItem）；它来自哪几轮，那几轮以后换了回答也不再并（不然去掉的又回来）。
func (s *SQLiteStore) DeleteBackstoryItem(ctx context.Context, person, id string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := removeBackstoryItem(ctx, tx, person, id, now); err != nil {
		return err
	}
	return tx.Commit()
}

func removeBackstoryItem(ctx context.Context, tx *sql.Tx, person, id string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE transcript SET remerge = -1 WHERE person = ? AND seq IN (SELECT seq FROM backstory_sources WHERE item_id = ? AND person = ?)`,
		person, id, person); err != nil {
		return fmt.Errorf("改背景记录池: %w", err)
	}
	if err := changeBackstoryItem(ctx, tx, `INSERT INTO backstory_removed (id, person, text, topic, edited, created_at, updated_at, removed_at)
		SELECT id, person, text, topic, edited, created_at, updated_at, ? FROM backstory_items WHERE id = ? AND person = ?`, now.Unix(), id, person); err != nil {
		return err
	}
	return changeBackstoryItem(ctx, tx, `DELETE FROM backstory_items WHERE id = ? AND person = ?`, id, person)
}

// RestoreBackstoryItem 找回 after 以后去掉的一条；没有、到期了的 ErrBackstoryItemNotFound。来的对话都删了的，不再跟着它们看不到、一起彻底删：他要留着的。
func (s *SQLiteStore) RestoreBackstoryItem(ctx context.Context, person, id string, after time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM backstory_sources WHERE item_id = ?1 AND person = ?2 AND NOT EXISTS (SELECT 1 FROM backstory_sources s WHERE s.item_id = ?1 AND `+sourceKept+`)`,
		id, person); err != nil {
		return fmt.Errorf("改背景记录池: %w", err)
	}
	if err := changeBackstoryItem(ctx, tx, `INSERT INTO backstory_items (id, person, text, topic, source_thread, source_seq, edited, position, created_at, updated_at, seen_at)
		SELECT r.id, r.person, r.text, r.topic, (SELECT s.thread FROM backstory_sources s WHERE s.item_id = r.id ORDER BY s.seq DESC LIMIT 1),
			(SELECT MAX(s.seq) FROM backstory_sources s WHERE s.item_id = r.id), r.edited, (SELECT COALESCE(MAX(position) + 1, 0) FROM backstory_items WHERE person = r.person),
			COALESCE(r.created_at, r.updated_at), r.updated_at, r.removed_at
		FROM backstory_removed r WHERE r.id = ? AND r.person = ? AND r.removed_at > ?`, id, person, after.Unix()); err != nil {
		return err
	}
	if err := changeBackstoryItem(ctx, tx, `DELETE FROM backstory_removed WHERE id = ? AND person = ?`, id, person); err != nil {
		return err
	}
	return tx.Commit()
}

// FullRemovedBackstory 数 before 或更早去掉的背景有几条、最早是什么时候去掉的。
func (s *SQLiteStore) FullRemovedBackstory(ctx context.Context, before time.Time) (retention.Full, error) {
	return retention.CountFull(ctx, s.db, "backstory_removed", "removed_at", before)
}

// PurgeBackstory 彻底删掉 before 或更早去掉的几条；找不回来。返回删了几条。
func (s *SQLiteStore) PurgeBackstory(ctx context.Context, before time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM backstory_sources WHERE item_id IN (SELECT id FROM backstory_removed WHERE removed_at <= ?)`, before.Unix()); err != nil {
		return 0, fmt.Errorf("彻底删去掉的背景: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM backstory_removed WHERE removed_at <= ?`, before.Unix())
	if err != nil {
		return 0, fmt.Errorf("彻底删去掉的背景: %w", err)
	}
	purged, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return purged, tx.Commit()
}

func changeBackstoryItem(ctx context.Context, db executor, query string, args ...any) error {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("改背景记录池: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return ErrBackstoryItemNotFound
	}
	return nil
}

// SetBackstoryEnabled 是主人在 App 里开、关背景记录池。
func (s *SQLiteStore) SetBackstoryEnabled(ctx context.Context, person string, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO backstory_state (person, enabled) VALUES (?, ?)
		ON CONFLICT (person) DO UPDATE SET enabled = excluded.enabled`, person, enabled)
	return err
}

// SetAutoMemory 是主人开、关自动记。打开时从现在说的开始：关着的那段时间说的、换了回答的都不补；背景记录池本身关着的也一起打开。
func (s *SQLiteStore) SetAutoMemory(ctx context.Context, person string, auto bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var was bool
	switch err := tx.QueryRowContext(ctx, `SELECT auto AND enabled FROM backstory_state WHERE person = ?`, person).Scan(&was); {
	case errors.Is(err, sql.ErrNoRows):
		was = true
	case err != nil:
		return fmt.Errorf("读自动记的开关: %w", err)
	}
	if was == auto {
		return nil
	}
	query := `INSERT INTO backstory_state (person, auto) VALUES (?1, 0) ON CONFLICT (person) DO UPDATE SET auto = 0`
	if auto {
		query = `INSERT INTO backstory_state (person, merged_seq) SELECT ?1, COALESCE(MAX(seq), 0) FROM transcript WHERE person = ?1
			ON CONFLICT (person) DO UPDATE SET auto = 1, enabled = 1, merged_seq = MAX(backstory_state.merged_seq, excluded.merged_seq)`
		if _, err := tx.ExecContext(ctx, `UPDATE transcript SET remerge = 0 WHERE person = ? AND remerge = 1`, person); err != nil {
			return fmt.Errorf("改自动记的开关: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, query, person); err != nil {
		return fmt.Errorf("改自动记的开关: %w", err)
	}
	return tx.Commit()
}

// PendingPerson 是有新轮次、闲下来了的一个人：最新一轮的编号。
type PendingPerson struct {
	Person  string
	LastSeq int64
}

// PeopleToMerge 是有还没并进背景记录池的轮次（换了回答、要重新并的也算），而且最近一次说话、换回答早于 idleBefore（闲下来了）的人；
// 关了背景记录池、关了自动记的不算。
// 无痕、删了的对话里的轮次，主人不让记的轮次不算。
func (s *SQLiteStore) PeopleToMerge(ctx context.Context, idleBefore time.Time) ([]PendingPerson, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.person, MAX(t.seq), MAX(MAX(t.at, COALESCE(t.answered_at / 1000, 0))) FROM transcript t
		LEFT JOIN backstory_state b ON b.person = t.person
		WHERE `+notIncognito+` AND `+notDeletedThread+` AND `+remembered+` AND COALESCE(b.enabled, 1) = 1 AND COALESCE(b.auto, 1) = 1 AND (t.seq > COALESCE(b.merged_seq, 0) OR t.remerge = 1)
		GROUP BY t.person`)
	if err != nil {
		return nil, fmt.Errorf("找要并的人: %w", err)
	}
	defer rows.Close()
	var people []PendingPerson
	for rows.Next() {
		var person PendingPerson
		var last sql.NullInt64
		if err := rows.Scan(&person.Person, &person.LastSeq, &last); err != nil {
			return nil, err
		}
		if last.Valid && time.Unix(last.Int64, 0).Before(idleBefore) {
			people = append(people, person)
		}
	}
	return people, rows.Err()
}

// TurnsToMerge 是这个人要并进背景记录池的轮次：换了回答、要重新并的，加上编号大于 after 的（旧的在前，最多 limit 轮）；
// 无痕、删了的对话里的，主人不让记的不算。
func (s *SQLiteStore) TurnsToMerge(ctx context.Context, person string, after int64, limit int) ([]FoundTurn, error) {
	return s.foundTurns(ctx, foundTurnsQuery+`
		WHERE t.person = ? AND (t.seq > ? OR t.remerge = 1) AND `+notIncognito+` AND `+notDeletedThread+` AND `+remembered+` ORDER BY t.seq LIMIT ?`, person, after, limit)
}
