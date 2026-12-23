package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// haro 来找主人的消息：记录在 outreach 表（对着哪一轮、点开去哪、看没看过），说的话在那一轮里。记录和那一轮写在同一个事务里
// （saveOutreach 由 saveConversation 调用），所以有记录就有那一轮。

var _ brain.OutreachTurns = (*SQLiteStore)(nil)

// OutreachMessage 是一条「haro 找你」。
type OutreachMessage struct {
	brain.Outreach
	Text   string    // haro 说的话（那一轮的回答，可能带情绪标记）
	Seq    int64     // 主对话里的第几轮
	At     time.Time // 什么时候找的（UTC）
	SeenAt time.Time // 什么时候看的；零值 = 还没看过
}

// Seen 判断看过没有。
func (m OutreachMessage) Seen() bool { return !m.SeenAt.IsZero() }

// saveOutreach 在事务里记下这一轮对着的那一条；已经有了就只更新点开去哪（再说一遍时可能只剩一件了）。
func saveOutreach(ctx context.Context, tx *sql.Tx, person string, turn brain.ConversationTurn) error {
	outreach := turn.Outreach
	_, err := tx.ExecContext(ctx, `INSERT INTO outreach (person, outreach_id, kind, seq, screen, target_id, at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (person, outreach_id) DO UPDATE SET screen = excluded.screen, target_id = excluded.target_id WHERE outreach.seq = excluded.seq`,
		person, outreach.ID, outreach.Kind, turn.Seq, outreach.Target.Screen, outreach.Target.ID, turn.At.Unix())
	return err
}

// OutreachSeq 实现 brain.OutreachTurns。
func (s *SQLiteStore) OutreachSeq(person, id string) (seq int, ok bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	err = s.db.QueryRowContext(ctx, `SELECT seq FROM outreach WHERE person = ? AND outreach_id = ?`, person, id).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return seq, err == nil, err
}

// RewriteTurn 实现 brain.OutreachTurns。
func (s *SQLiteStore) RewriteTurn(person string, seq int, turn brain.ConversationTurn) error {
	messages, err := json.Marshal(turn.Messages)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	result, err := s.db.ExecContext(ctx, `UPDATE transcript SET messages = ?, ending = ? WHERE person = ? AND seq = ?`, string(messages), turn.Ending, person, seq)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 1 {
		return err
	}
	return fmt.Errorf("完整的对话记录里没有 %s 的第 %d 轮", person, seq)
}

// OutreachMessages 是这个人的「找你」，新的在前：before 是只要第几轮以前的（0 = 从最新的开始），unseen 只要没看过的，最多 limit 条。
func (s *SQLiteStore) OutreachMessages(ctx context.Context, person string, before int64, unseen bool, limit int) ([]OutreachMessage, error) {
	return s.outreachMessages(ctx, `WHERE o.person = ?1 AND (?2 = 0 OR o.seq < ?2) AND (NOT ?3 OR o.seen_at IS NULL) ORDER BY o.seq DESC LIMIT ?4`,
		person, before, unseen, limit)
}

// OutreachBySeq 是这个人的这几轮里的「找你」，按轮次编号；不是的不在里面。
func (s *SQLiteStore) OutreachBySeq(ctx context.Context, person string, seqs []int64) (map[int64]OutreachMessage, error) {
	listed, err := json.Marshal(seqs)
	if err != nil {
		return nil, err
	}
	list, err := s.outreachMessages(ctx, `WHERE o.person = ? AND o.seq IN (SELECT value FROM json_each(?))`, person, string(listed))
	if err != nil {
		return nil, err
	}
	bySeq := make(map[int64]OutreachMessage, len(list))
	for _, message := range list {
		bySeq[message.Seq] = message
	}
	return bySeq, nil
}

func (s *SQLiteStore) outreachMessages(ctx context.Context, where string, args ...any) ([]OutreachMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT o.outreach_id, o.kind, o.seq, o.screen, o.target_id, o.at, o.seen_at, t.messages
		FROM outreach o JOIN transcript t ON t.person = o.person AND t.seq = o.seq `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读「找你」的消息: %w", err)
	}
	defer rows.Close()
	var list []OutreachMessage
	for rows.Next() {
		var message OutreachMessage
		var at int64
		var seen sql.NullInt64
		var messages string
		if err := rows.Scan(&message.ID, &message.Kind, &message.Seq, &message.Target.Screen, &message.Target.ID, &at, &seen, &messages); err != nil {
			return nil, fmt.Errorf("读「找你」的消息: %w", err)
		}
		message.At, message.Text = time.Unix(at, 0).UTC(), lastAnswer(messages)
		if seen.Valid {
			message.SeenAt = time.Unix(seen.Int64, 0).UTC()
		}
		list = append(list, message)
	}
	return list, rows.Err()
}

// UnseenOutreach 是这个人没看过的「找你」有几条。
func (s *SQLiteStore) UnseenOutreach(ctx context.Context, person string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM outreach WHERE person = ? AND seen_at IS NULL`, person).Scan(&count)
	return count, err
}

// MarkOutreachSeen 记下这个人的这几条在 at 看过了；早就看过的、不认识的编号不动。
func (s *SQLiteStore) MarkOutreachSeen(ctx context.Context, person string, ids []string, at time.Time) error {
	listed, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE outreach SET seen_at = ? WHERE person = ? AND seen_at IS NULL AND outreach_id IN (SELECT value FROM json_each(?))`,
		at.Unix(), person, string(listed))
	return err
}
