package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 不让记的几轮，和彻底删掉到期的对话。

// remembered 是「主人没说这一轮别记」的条件（t 是 transcript）。
const remembered = `NOT EXISTS (SELECT 1 FROM unremembered_turns u WHERE u.person = t.person AND u.thread = t.thread AND u.at = t.at)`

// TurnsAt 是这条对话里说话的时间正好是 at 的那几轮的编号（正在答的那一轮还没有编号，不在里面）。
func (s *SQLiteStore) TurnsAt(ctx context.Context, person, thread string, at []time.Time) (map[time.Time]int64, error) {
	list, err := json.Marshal(unixSeconds(at))
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT at, MAX(seq) FROM transcript WHERE person = ? AND thread = ? AND at IN (SELECT value FROM json_each(?)) GROUP BY at`, person, thread, string(list))
	if err != nil {
		return nil, fmt.Errorf("按时间找对话: %w", err)
	}
	defer rows.Close()
	found := map[time.Time]int64{}
	for rows.Next() {
		var moment, seq int64
		if err := rows.Scan(&moment, &seq); err != nil {
			return nil, fmt.Errorf("按时间找对话: %w", err)
		}
		found[time.Unix(moment, 0).UTC()] = seq
	}
	return found, rows.Err()
}

// TurnTimes 是这几轮说话的时间（按编号；没有的、不知道时间的不在里面）。
func (s *SQLiteStore) TurnTimes(ctx context.Context, person string, seqs []int64) (map[int64]time.Time, error) {
	list, err := json.Marshal(seqs)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq, at FROM transcript WHERE person = ? AND at IS NOT NULL AND seq IN (SELECT value FROM json_each(?))`, person, string(list))
	if err != nil {
		return nil, fmt.Errorf("读说话的时间: %w", err)
	}
	defer rows.Close()
	times := map[int64]time.Time{}
	for rows.Next() {
		var seq, at int64
		if err := rows.Scan(&seq, &at); err != nil {
			return nil, fmt.Errorf("读说话的时间: %w", err)
		}
		times[seq] = time.Unix(at, 0).UTC()
	}
	return times, rows.Err()
}

func unixSeconds(at []time.Time) []int64 {
	seconds := make([]int64, 0, len(at))
	for _, moment := range at {
		seconds = append(seconds, moment.Unix())
	}
	return seconds
}

// Unremembered 是这条对话里主人说过别记的那几轮（说话的时间）。
func (s *SQLiteStore) Unremembered(ctx context.Context, person, thread string) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at FROM unremembered_turns WHERE person = ? AND thread = ?`, person, thread)
	if err != nil {
		return nil, fmt.Errorf("读不让记的几轮: %w", err)
	}
	defer rows.Close()
	marked := map[int64]bool{}
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return nil, fmt.Errorf("读不让记的几轮: %w", err)
		}
		marked[at] = true
	}
	return marked, rows.Err()
}

// MayBeSummarized 实现 brain.UnrememberedTurns：说过别记、还没确认摘要里没有了的几轮，连同原话，早的在前。正在答的那一轮还没有记录，不在里面。
func (s *SQLiteStore) MayBeSummarized(ctx context.Context, person, thread string) ([]brain.ConversationTurn, error) {
	found, err := s.foundTurns(ctx, foundTurnsQuery+` WHERE t.person = ? AND t.thread = ? AND EXISTS (SELECT 1 FROM unremembered_turns u
		WHERE u.person = t.person AND u.thread = t.thread AND u.at = t.at AND u.left_summary = 0) ORDER BY t.seq`, person, thread)
	if err != nil {
		return nil, err
	}
	turns := make([]brain.ConversationTurn, 0, len(found))
	for _, turn := range found {
		turns = append(turns, brain.ConversationTurn{Seq: int(turn.Seq), At: turn.At, Messages: turn.Messages, OutsideSeen: turn.OutsideSeen})
	}
	return turns, nil
}

// LeftSummary 实现 brain.UnrememberedTurns：这条对话里这几个时间说的那几轮，摘要里已经没有了。
func (s *SQLiteStore) LeftSummary(ctx context.Context, person, thread string, at []time.Time) error {
	list, err := json.Marshal(unixSeconds(at))
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE unremembered_turns SET left_summary = 1 WHERE person = ? AND thread = ? AND at IN (SELECT value FROM json_each(?))`, person, thread, string(list)); err != nil {
		return fmt.Errorf("记下摘要里没有了的几轮: %w", err)
	}
	return nil
}

// ForgetTurns 记下这条对话里这几个时间说的那几轮别记：不再并进背景记录、不按意思找，按它们算的向量删掉；从它们来的背景（主人没改过的）去掉（能找回）。
// 正在答的那一轮还没存进来的，标记先放着，存进来就生效。返回去掉了哪几条背景。
func (s *SQLiteStore) ForgetTurns(ctx context.Context, person, thread string, at []time.Time, now time.Time) (removed []BackstoryItem, err error) {
	list, err := json.Marshal(unixSeconds(at))
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	const these = ` WHERE person = ? AND thread = ? AND at IN (SELECT value FROM json_each(?))`
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO unremembered_turns (person, thread, at) SELECT ?, ?, value FROM json_each(?)`, person, thread, string(list)); err != nil {
		return nil, fmt.Errorf("记下不让记的几轮: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_vectors WHERE person = ? AND seq IN (SELECT seq FROM transcript`+these+`)`, person, person, thread, string(list)); err != nil {
		return nil, fmt.Errorf("删不让记的几轮的向量: %w", err)
	}
	ids, err := sqliteschema.Strings(ctx, tx, `SELECT DISTINCT i.id FROM backstory_items i JOIN backstory_sources s ON s.item_id = i.id
		WHERE i.person = ? AND i.edited = 0 AND s.seq IN (SELECT seq FROM transcript`+these+`)`, person, person, thread, string(list))
	if err != nil {
		return nil, fmt.Errorf("找从这几轮来的背景: %w", err)
	}
	for _, id := range ids {
		if err := removeBackstoryItem(ctx, tx, person, id, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil || len(ids) == 0 {
		return nil, err
	}
	chosen, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	return s.backstoryItems(ctx, `SELECT r.id, r.text, r.topic, `+sourcesColumn("r.id")+`, r.edited, r.created_at, r.updated_at, r.updated_at, r.removed_at
		FROM backstory_removed r WHERE r.person = ? AND r.id IN (SELECT value FROM json_each(?)) ORDER BY r.id`, person, string(chosen))
}

// RememberTurns 是主人又让记了：以后照常并进背景记录、按意思找。已经并过后面的了，这几轮标成要重新并；自动记关着时不标（关着的时候说的不补）。
func (s *SQLiteStore) RememberTurns(ctx context.Context, person, thread string, at []time.Time) error {
	list, err := json.Marshal(unixSeconds(at))
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const these = ` WHERE person = ? AND thread = ? AND at IN (SELECT value FROM json_each(?))`
	if _, err := tx.ExecContext(ctx, `UPDATE transcript SET remerge = 1`+these+` AND remerge <> 1 AND EXISTS (SELECT 1 FROM unremembered_turns u
			WHERE u.person = transcript.person AND u.thread = transcript.thread AND u.at = transcript.at)
		AND seq <= (SELECT merged_seq FROM backstory_state b WHERE b.person = transcript.person AND b.auto = 1)`, person, thread, string(list)); err != nil {
		return fmt.Errorf("改成又能记的几轮: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM unremembered_turns`+these, person, thread, string(list)); err != nil {
		return fmt.Errorf("改成又能记的几轮: %w", err)
	}
	return tx.Commit()
}

// lastSeq 是一个人（?1）用过的最大编号。
const lastSeq = `MAX(COALESCE((SELECT MAX(seq) FROM transcript WHERE person = ?1), 0), COALESCE((SELECT MAX(turn_count) FROM conversations WHERE person = ?1), 0),
	COALESCE((SELECT seq FROM last_seqs WHERE person = ?1), 0))`

// FullThreads 数 before 或更早删的对话有几条、最早是什么时候删的；WaitedToPurge 数第一次彻底删之前等了多久（见 retention）。
func (s *SQLiteStore) FullThreads(ctx context.Context, before time.Time) (retention.Full, error) {
	return retention.CountFull(ctx, s.db, "threads", "deleted_at", before)
}
func (s *SQLiteStore) WaitedToPurge(ctx context.Context, now time.Time) (time.Duration, error) {
	return retention.WaitedIn(ctx, s.db, now)
}

// BackstoryTakenByThreads 数在用的背景里，before 或更早删的对话彻底删时要跟着没的有几条（只从它们来的，见 PurgeThread）；已经去掉的另数（FullRemovedBackstory）。
func (s *SQLiteStore) BackstoryTakenByThreads(ctx context.Context, before time.Time) (count int, err error) {
	const due = `EXISTS (SELECT 1 FROM threads h WHERE h.person = s.person AND h.thread = s.thread AND h.deleted_at <= ?1)`
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM backstory_items i WHERE i.edited = 0 AND EXISTS (SELECT 1 FROM backstory_sources s WHERE s.item_id = i.id AND `+due+`)
		AND NOT EXISTS (SELECT 1 FROM backstory_sources s WHERE s.item_id = i.id AND NOT `+due+`)`, before.Unix()).Scan(&count); err != nil {
		return 0, fmt.Errorf("数跟着对话删的背景: %w", err)
	}
	return count, nil
}

// PurgedThread 是彻底删掉的一条对话。
type PurgedThread struct {
	Person, Thread string
	Seqs           []int64 // 它有哪几轮（内存里的索引跟着去掉）
	// Background 是跟着没的、在用的背景几条；Removed 是主人已经去掉的几条
	Background, Removed int
}

// PurgeThread 彻底删掉 before 或更早删的最早一条对话；找不回来。没有到期的时 ok 为 false。一次一条、一个事务：中间断了，要么整条都在、要么整条都没了。
//
// 一起删的：完整记录和向量、换掉的回答、带给模型的那几轮和摘要、等确认的操作、「找你」的记录、不让记的标记、图片的记录（文件由 RemovePurgedImages 随后删）、
// 只从它来的背景记录（主人改过的留着）。别的对话、别人的一条都不动。
func (s *SQLiteStore) PurgeThread(ctx context.Context, before time.Time) (purged PurgedThread, ok bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return purged, false, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT person, thread FROM threads WHERE deleted_at <= ? ORDER BY deleted_at, person, thread LIMIT 1`, before.Unix()).Scan(&purged.Person, &purged.Thread)
	if errors.Is(err, sql.ErrNoRows) {
		return purged, false, nil
	}
	if err != nil {
		return purged, false, fmt.Errorf("找到期的对话: %w", err)
	}
	person, thread := purged.Person, purged.Thread
	rows, err := tx.QueryContext(ctx, `SELECT seq FROM transcript WHERE person = ? AND thread = ? ORDER BY seq`, person, thread)
	if err != nil {
		return purged, false, fmt.Errorf("彻底删对话: %w", err)
	}
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return purged, false, errors.Join(err, rows.Close())
		}
		purged.Seqs = append(purged.Seqs, seq)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return purged, false, fmt.Errorf("彻底删对话: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO last_seqs (person, seq) SELECT ?1, `+lastSeq+` WHERE true ON CONFLICT (person) DO UPDATE SET seq = excluded.seq`, person); err != nil {
		return purged, false, fmt.Errorf("记下编到第几轮: %w", err)
	}
	// 只从它来的背景：主人改过的留着，别的对话也提到过的留着
	for table, count := range map[string]*int{"backstory_items": &purged.Background, "backstory_removed": &purged.Removed} {
		result, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE person = ?1 AND edited = 0 AND id IN (SELECT item_id FROM backstory_sources WHERE person = ?1 AND thread = ?2)
			AND id NOT IN (SELECT item_id FROM backstory_sources WHERE person = ?1 AND thread <> ?2)`, person, thread)
		if err != nil {
			return purged, false, fmt.Errorf("彻底删对话: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return purged, false, err
		}
		*count = int(affected)
	}
	const turns = ` WHERE person = ?1 AND seq IN (SELECT seq FROM transcript WHERE person = ?1 AND thread = ?2)`
	for _, statement := range []string{
		`INSERT OR IGNORE INTO purged_images (id, person) SELECT id, person FROM attachments WHERE person = ?1 AND thread = ?2`,
		`DELETE FROM transcript_vectors` + turns,
		`DELETE FROM turn_versions` + turns,
		`DELETE FROM outreach` + turns,
		`DELETE FROM backstory_sources WHERE person = ?1 AND thread = ?2`,
		`UPDATE backstory_items SET source_thread = NULL, source_seq = NULL WHERE person = ?1 AND source_thread = ?2`,
		`DELETE FROM confirmations WHERE person = ?1 AND thread = ?2`,
		`DELETE FROM unremembered_turns WHERE person = ?1 AND thread = ?2`,
		`DELETE FROM attachments WHERE person = ?1 AND thread = ?2`,
		`DELETE FROM turns WHERE person = ?1 AND thread = ?2`,
		`DELETE FROM conversations WHERE person = ?1 AND thread = ?2`,
		`DELETE FROM transcript WHERE person = ?1 AND thread = ?2`,
		`DELETE FROM threads WHERE person = ?1 AND thread = ?2`,
	} {
		if _, err := tx.ExecContext(ctx, statement, person, thread); err != nil {
			return purged, false, fmt.Errorf("彻底删对话: %w", err)
		}
	}
	return purged, true, tx.Commit()
}

// RemovePurgedImages 删掉彻底删了的对话里的图片文件；removeFile 对已经没有的文件不报错。没删成的留着记录，下次再来。
func (s *SQLiteStore) RemovePurgedImages(ctx context.Context, removeFile func(id string) error) (removed int, err error) {
	ids, err := sqliteschema.Strings(ctx, s.db, `SELECT id FROM purged_images ORDER BY id`)
	if err != nil {
		return 0, fmt.Errorf("读要删的图片: %w", err)
	}
	var failed []error
	for _, id := range ids {
		if err := removeFile(id); err != nil {
			failed = append(failed, fmt.Errorf("删图片 %s: %w", id, err))
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM purged_images WHERE id = ?`, id); err != nil {
			failed = append(failed, fmt.Errorf("去掉图片 %s 的记录: %w", id, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(failed...)
}
