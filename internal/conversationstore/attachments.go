package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// ErrAttachmentNotFound 是没有这张图（不是这个人的、或者没传过）。
var ErrAttachmentNotFound = errors.New("没有这张图片")

// Attachment 是 App 里发的一张图片（图片本身在 internal/attachments 的文件里）。
type Attachment struct {
	ID, Person, Thread string
	Width, Height      int
	Bytes              int
	TakenAt            string // 照片自带的拍摄时间（见 attachments.Picture.TakenAt）；空 = 没有
	CreatedAt          time.Time
}

// AddAttachment 记下一张图片。
func (s *SQLiteStore) AddAttachment(ctx context.Context, attachment Attachment) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO attachments (id, person, thread, width, height, bytes, taken_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		attachment.ID, attachment.Person, attachment.Thread, attachment.Width, attachment.Height, attachment.Bytes, attachment.TakenAt, attachment.CreatedAt.Unix())
	if err != nil {
		return fmt.Errorf("记图片: %w", err)
	}
	return nil
}

// AttachmentIDs 是所有人发过的图片的编号（删了的对话里的也算：恢复对话时还要用）。
func (s *SQLiteStore) AttachmentIDs(ctx context.Context) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT id FROM attachments`)
}

// AttachmentOf 是这个人的一张图片。
func (s *SQLiteStore) AttachmentOf(ctx context.Context, person, id string) (Attachment, error) {
	attachment := Attachment{ID: id, Person: person}
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT thread, width, height, bytes, taken_at, created_at FROM attachments t WHERE id = ? AND person = ? AND `+
		notDeletedThread, id, person). // 对话删了，里面的图片也不给

		Scan(&attachment.Thread, &attachment.Width, &attachment.Height, &attachment.Bytes, &attachment.TakenAt, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Attachment{}, ErrAttachmentNotFound
	} else if err != nil {
		return Attachment{}, fmt.Errorf("读图片: %w", err)
	}
	attachment.CreatedAt = time.Unix(created, 0).UTC()
	return attachment, nil
}

// ClaimAttachments 占住这条对话里传的几张图（要在一句话里带上），按 ids 的顺序交回；有一张不在了、不是这条对话里传的，就一张都不占，
// missing 是第几张（从 0 起；-1 = 都在）。和 DeleteUnsentAttachments 同时来时，要么占住了、它不删，要么已经删了、这里说不在了。
func (s *SQLiteStore) ClaimAttachments(ctx context.Context, person, thread string, ids []string, at time.Time) (claimed []Attachment, missing int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, -1, err
	}
	defer tx.Rollback()
	for i, id := range ids {
		attachment := Attachment{ID: id, Person: person, Thread: thread}
		err := tx.QueryRowContext(ctx, `UPDATE attachments AS t SET claimed_at = ? WHERE id = ? AND person = ? AND thread = ? AND `+notDeletedThread+`
			RETURNING width, height, bytes`, at.Unix(), id, person, thread).Scan(&attachment.Width, &attachment.Height, &attachment.Bytes)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, i, nil
		}
		if err != nil {
			return nil, -1, fmt.Errorf("占住图片: %w", err)
		}
		claimed = append(claimed, attachment)
	}
	return claimed, -1, tx.Commit()
}

// DeleteUnsentAttachments 删掉 before 或更早传的、到现在没有哪一句用上的图片的记录，返回它们的编号（文件由调用的一方删）。before 以后占住过的
// （正要发、刚发还没写进记录）不删。用没用上看这个人的对话记录：完整记录和还带给模型的每一轮的消息、图片的编号、换掉的旧回答。
func (s *SQLiteStore) DeleteUnsentAttachments(ctx context.Context, before time.Time) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `DELETE FROM attachments AS a WHERE created_at <= ?1 AND (claimed_at IS NULL OR claimed_at <= ?1)
		AND NOT EXISTS (SELECT 1 FROM transcript t WHERE t.person = a.person AND (instr(t.messages, a.id) > 0 OR instr(t.pictures, a.id) > 0))
		AND NOT EXISTS (SELECT 1 FROM turns h WHERE h.person = a.person AND instr(h.messages, a.id) > 0)
		AND NOT EXISTS (SELECT 1 FROM turn_versions v WHERE v.person = a.person AND instr(v.messages, a.id) > 0) RETURNING id`, before.Unix())
}

// FoundTurn 是搜到的一轮：在哪条对话、第几轮、这一轮的消息。
type FoundTurn struct {
	Thread string
	RecordedTurn
	Remerge bool // 并进背景记录以后换了回答，还没照新的再并
}

// notDeletedThread 是「不在删了的对话里」的条件（t 是 transcript）：语音那条没有 threads 的行，照算。
const notDeletedThread = `NOT EXISTS (SELECT 1 FROM threads h WHERE h.person = t.person AND h.thread = t.thread AND h.deleted_at IS NOT NULL)`

// SearchTurns 按文字找这个人以前的对话：主人说的或 haro 答的里含着 query（子串匹配，不分大小写，不按语言分词），
// 新的在前，最多 limit 轮；删了的对话里的不算。系统附注、工具的结果不算。
func (s *SQLiteStore) SearchTurns(ctx context.Context, person, query string, limit int) ([]FoundTurn, error) {
	pattern := sqliteschema.ContainsPattern(query)
	return s.foundTurns(ctx, foundTurnsQuery+`
		WHERE t.person = ? AND `+notDeletedThread+` AND EXISTS (SELECT 1 FROM json_each(t.messages) m
			WHERE json_extract(m.value, '$.role') IN ('user', 'assistant') AND COALESCE(json_extract(m.value, '$.synthetic'), 0) = 0
			AND json_extract(m.value, '$.text') LIKE ? ESCAPE '\')
		ORDER BY t.seq DESC LIMIT ?`, person, pattern, limit)
}

// TurnsBySeq 是这个人编号为 seqs 的几轮（带在哪条对话；删了的对话里的不给）。
func (s *SQLiteStore) TurnsBySeq(ctx context.Context, person string, seqs []int64) ([]FoundTurn, error) {
	if len(seqs) == 0 {
		return nil, nil
	}
	args := []any{person}
	for _, seq := range seqs {
		args = append(args, seq)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(seqs)), ", ")
	return s.foundTurns(ctx, foundTurnsQuery+`
		WHERE t.person = ? AND `+notDeletedThread+` AND t.seq IN (`+placeholders+`) ORDER BY t.seq DESC`, args...)
}

// foundTurnsQuery 是 foundTurns 要的那几列。
const foundTurnsQuery = `SELECT t.thread, t.seq, t.at, t.messages, t.pictures, t.via, t.terminal_id, t.ending, t.answered_at, t.continued, t.tier,
	(SELECT COUNT(*) FROM turn_versions v WHERE v.person = t.person AND v.seq = t.seq), t.remerge = 1 FROM transcript t`

// foundTurns 读几轮，query 用 foundTurnsQuery 开头。
func (s *SQLiteStore) foundTurns(ctx context.Context, query string, args ...any) ([]FoundTurn, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("找对话: %w", err)
	}
	defer rows.Close()
	var found []FoundTurn
	for rows.Next() {
		var turn FoundTurn
		var at sql.NullInt64
		var data, pictures string
		var answer answerColumns
		if err := rows.Scan(&turn.Thread, &turn.Seq, &at, &data, &pictures, &turn.Via, &turn.TerminalID, &turn.Ending, &answer.at, &turn.Continued, &turn.Tier, &turn.Versions,
			&turn.Remerge); err != nil {
			return nil, fmt.Errorf("找对话: %w", err)
		}
		turn.AnsweredAt, _ = answer.values()
		if at.Valid {
			turn.At = time.Unix(at.Int64, 0).UTC()
		}
		if turn.Messages, err = decodeMessages(data); err != nil {
			return nil, fmt.Errorf("第 %d 轮的消息解不开: %w", turn.Seq, err)
		}
		if err := restorePictures(turn.Messages, pictures); err != nil {
			return nil, fmt.Errorf("第 %d 轮: %w", turn.Seq, err)
		}
		found = append(found, turn)
	}
	return found, rows.Err()
}

// decodeMessages 解一轮存下的消息（JSON）。
func decodeMessages(data string) ([]brain.ChatMessage, error) {
	var messages []brain.ChatMessage
	if err := json.Unmarshal([]byte(data), &messages); err != nil {
		return nil, err
	}
	return messages, nil
}
