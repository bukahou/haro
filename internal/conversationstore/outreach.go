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
	Person string
	Text   string    // haro 说的话（那一轮的回答，可能带情绪标记）
	Seq    int64     // 主对话里的第几轮
	At     time.Time // 什么时候找的（UTC）
	SeenAt time.Time // 什么时候看的；零值 = 还没看过
	// FromOutside：话里有字是模型看得到别人写的内容时写下的；Ending 是那一轮怎么结束的（没说完就断了的不是 brain.EndingCompleted）
	FromOutside bool
	Ending      brain.TurnEnding
	// Answer 是要紧的提醒有没有人应（Outreach.Important 的才有）
	Answer OutreachAnswer
}

// Seen 判断看过没有。
func (m OutreachMessage) Seen() bool { return !m.SeenAt.IsZero() }

// saveOutreach 在事务里记下这一轮对着的那一条；已经有了就只更新点开去哪（再说一遍时可能只剩一件了）、是哪一次提醒。家里还没说就先应了的，带上。
func saveOutreach(ctx context.Context, tx *sql.Tx, person string, turn brain.ConversationTurn) error {
	outreach := turn.Outreach
	_, err := tx.ExecContext(ctx, `INSERT INTO outreach (person, outreach_id, kind, seq, screen, target_id, occurrence_start, important, lead_seconds, due_at, at,
			acknowledged_at, seen_at) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11,
			(SELECT at FROM outreach_early_answers WHERE person = ?1 AND outreach_id = ?2), (SELECT at FROM outreach_early_answers WHERE person = ?1 AND outreach_id = ?2))
		ON CONFLICT (person, outreach_id) DO UPDATE SET screen = excluded.screen, target_id = excluded.target_id, occurrence_start = excluded.occurrence_start,
			important = excluded.important, lead_seconds = excluded.lead_seconds, due_at = excluded.due_at WHERE outreach.seq = excluded.seq`,
		person, outreach.ID, outreach.Kind, turn.Seq, outreach.Target.Screen, outreach.Target.ID, unixOrNull(outreach.Target.OccurrenceStart), outreach.Important,
		int64(outreach.Lead/time.Second), unixOrNull(outreach.Due), turn.At.Unix())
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

// OutreachQuery 是要这个人的哪些「找你」：两样都写 = 都满足的。
type OutreachQuery struct {
	Before      int64 // 只要第几轮以前的；0 = 从最新的开始
	Unseen      bool  // 只要没看过的
	Unconfirmed bool  // 只要没确认的（到现在也没应的）
	Limit       int
}

// unconfirmedOutreach 是「没确认」：数个数、列清单、告诉他，都照这一句。
const unconfirmedOutreach = `(o.unconfirmed_at IS NOT NULL AND o.acknowledged_at IS NULL)`

// OutreachMessages 是这个人的「找你」，新的在前。
func (s *SQLiteStore) OutreachMessages(ctx context.Context, person string, query OutreachQuery) ([]OutreachMessage, error) {
	return s.outreachMessages(ctx, `WHERE o.person = ?1 AND (?2 = 0 OR o.seq < ?2) AND (NOT ?3 OR o.seen_at IS NULL) AND (NOT ?4 OR `+unconfirmedOutreach+`)
		ORDER BY o.seq DESC LIMIT ?5`, person, query.Before, query.Unseen, query.Unconfirmed, query.Limit)
}

// OutreachBySeq 是这个人的这几轮里的「找你」，按轮次编号；不是的不在里面。
func (s *SQLiteStore) OutreachBySeq(ctx context.Context, person string, seqs []int64) (map[int64]OutreachMessage, error) {
	list, err := s.outreachMessages(ctx, `WHERE o.person = ? AND o.seq IN (SELECT value FROM json_each(?))`, person, jsonList(seqs))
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
	rows, err := s.db.QueryContext(ctx, `SELECT o.person, o.outreach_id, o.kind, o.seq, o.screen, o.target_id, o.occurrence_start, o.at, o.seen_at,
		o.important, o.lead_seconds, o.due_at, o.told_how, o.again_at, o.give_up_at, o.said_again_at, o.unconfirmed_at, o.acknowledged_at,
		t.messages, t.ending, t.outside_seen
		FROM outreach o JOIN transcript t ON t.person = o.person AND t.seq = o.seq `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读「找你」的消息: %w", err)
	}
	defer rows.Close()
	var list []OutreachMessage
	for rows.Next() {
		var message OutreachMessage
		var at int64
		var occurrence, seen sql.NullInt64
		var messages string
		var outside brain.OutsideSeen
		var answer outreachAnswerColumns
		if err := rows.Scan(&message.Person, &message.ID, &message.Kind, &message.Seq, &message.Target.Screen, &message.Target.ID, &occurrence, &at, &seen,
			&message.Important, &answer.lead, &answer.due, &answer.how, &answer.again, &answer.giveUp, &answer.saidAgain, &answer.unconfirmed, &answer.acked,
			&messages, &message.Ending, &outside); err != nil {
			return nil, fmt.Errorf("读「找你」的消息: %w", err)
		}
		message.At, message.Text, message.FromOutside = time.Unix(at, 0).UTC(), lastAnswer(messages), outside == brain.OutsideWasSeen
		message.Target.OccurrenceStart, message.SeenAt = timeOf(occurrence), timeOf(seen)
		answer.into(&message)
		list = append(list, message)
	}
	return list, rows.Err()
}

// CountOutreach 是这个人没看过的「找你」、没确认的要紧提醒各有几条（同一条可能两边都算）。
func (s *SQLiteStore) CountOutreach(ctx context.Context, person string) (unseen, unconfirmed int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE o.seen_at IS NULL), COUNT(*) FILTER (WHERE `+unconfirmedOutreach+`)
		FROM outreach o WHERE o.person = ? AND (o.seen_at IS NULL OR `+unconfirmedOutreach+`)`, person).Scan(&unseen, &unconfirmed)
	return unseen, unconfirmed, err
}

// MarkOutreachSeen 记下这个人的这几条在 at 看过了，返回这次才看过的是哪几条；早就看过的、不认识的编号不动。
func (s *SQLiteStore) MarkOutreachSeen(ctx context.Context, person string, ids []string, at time.Time) ([]brain.Outreach, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE outreach SET seen_at = ? WHERE person = ? AND seen_at IS NULL AND outreach_id IN (SELECT value FROM json_each(?))
		RETURNING outreach_id, kind, screen, target_id`, at.Unix(), person, jsonList(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seen []brain.Outreach
	for rows.Next() {
		var message brain.Outreach
		if err := rows.Scan(&message.ID, &message.Kind, &message.Target.Screen, &message.Target.ID); err != nil {
			return nil, err
		}
		seen = append(seen, message)
	}
	return seen, rows.Err()
}

// jsonList 把一串编号写成 json_each 认的样子（IN 的个数不定）。
func jsonList[T string | int64](values []T) string {
	if values == nil {
		return "[]"
	}
	data, err := json.Marshal(values)
	if err != nil {
		panic(err) // 字符串、整数的切片编不了 JSON 是不可能的
	}
	return string(data)
}
