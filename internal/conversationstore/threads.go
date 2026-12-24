package conversationstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 线程的信息（第 16 段）：App 里新建的对话各是一个线程；语音那条（brain.VoiceThread）没有这一行。

// ErrThreadNotFound 是没有这条线程（不是这个人的、或者没建过）。
var ErrThreadNotFound = errors.New("没有这条对话")

// Thread 是一条 App 里的对话。
type Thread struct {
	Person, ID string
	Title      string // 空 = 还没起标题（第一轮之后后台起）
	Incognito  bool
	CreatedAt  time.Time
	DeletedAt  *time.Time
	UpdatedAt  time.Time        // 最近一轮的时间（还没有轮次时是建的时间）
	LastText   string           // 最近一轮 haro 的回答（列表里显示一行）
	Tier       brain.AnswerTier // 这条对话用哪一档；没选过的是平常的
}

// CreateThread 给这个人建一条新的对话。
func (s *SQLiteStore) CreateThread(ctx context.Context, person, id string, incognito bool, now time.Time) (Thread, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO threads (person, thread, incognito, created_at) VALUES (?, ?, ?, ?)`,
		person, id, incognito, now.Unix()); err != nil {
		return Thread{}, fmt.Errorf("建对话: %w", err)
	}
	return s.ThreadOf(ctx, person, id)
}

// ThreadOf 是这个人的一条对话（删了的也给，DeletedAt 不为空）。
func (s *SQLiteStore) ThreadOf(ctx context.Context, person, id string) (Thread, error) {
	threads, err := s.threads(ctx, ` WHERE h.person = ? AND h.thread = ?`, person, id)
	if err != nil {
		return Thread{}, err
	}
	if len(threads) == 0 {
		return Thread{}, ErrThreadNotFound
	}
	return threads[0], nil
}

// Threads 是这个人的对话（新的在前）；withDeleted 为 false 时不含删了的。
func (s *SQLiteStore) Threads(ctx context.Context, person string, withDeleted bool) ([]Thread, error) {
	where := ` WHERE h.person = ?`
	if !withDeleted {
		where += ` AND h.deleted_at IS NULL`
	}
	return s.threads(ctx, where+` ORDER BY updated DESC, h.created_at DESC`, person)
}

func (s *SQLiteStore) threads(ctx context.Context, where string, args ...any) ([]Thread, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT h.person, h.thread, h.title, h.incognito, h.created_at, h.deleted_at, h.tier,
		COALESCE((SELECT MAX(t.at) FROM transcript t WHERE t.person = h.person AND t.thread = h.thread), h.created_at) AS updated,
		(SELECT t.messages FROM transcript t WHERE t.person = h.person AND t.thread = h.thread ORDER BY t.seq DESC LIMIT 1)
		FROM threads h`+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读对话: %w", err)
	}
	defer rows.Close()
	var threads []Thread
	for rows.Next() {
		var thread Thread
		var created, updated int64
		var deleted sql.NullInt64
		var last sql.NullString
		if err := rows.Scan(&thread.Person, &thread.ID, &thread.Title, &thread.Incognito, &created, &deleted, &thread.Tier, &updated, &last); err != nil {
			return nil, fmt.Errorf("读对话: %w", err)
		}
		thread.Tier = cmp.Or(thread.Tier, brain.TierDaily)
		thread.CreatedAt, thread.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
		if deleted.Valid {
			at := time.Unix(deleted.Int64, 0).UTC()
			thread.DeletedAt = &at
		}
		if last.Valid {
			thread.LastText = lastAnswer(last.String)
		}
		threads = append(threads, thread)
	}
	return threads, rows.Err()
}

// lastAnswer 是一轮里 haro 最后的回答（解不开时为空：列表里只是少一行预览）。
func lastAnswer(data string) string {
	var messages []brain.ChatMessage
	if json.Unmarshal([]byte(data), &messages) != nil {
		return ""
	}
	answer := ""
	for _, message := range messages {
		if message.Role == brain.RoleAssistant && message.Text != "" {
			answer = message.Text
		}
	}
	return answer
}

// SetThreadTitle 给一条对话起标题。
func (s *SQLiteStore) SetThreadTitle(ctx context.Context, person, id, title string) error {
	return updateThread(ctx, s.db, `UPDATE threads SET title = ? WHERE person = ? AND thread = ?`, title, person, id)
}

// SetThreadTier 定一条对话用哪一档。
func (s *SQLiteStore) SetThreadTier(ctx context.Context, person, id string, tier brain.AnswerTier) error {
	return updateThread(ctx, s.db, `UPDATE threads SET tier = ? WHERE person = ? AND thread = ? AND deleted_at IS NULL`, tier, person, id)
}

// DeleteThread 删一条对话（软删除：能恢复），里面还在等确认的操作一起作废（恢复以后也不再等）。
func (s *SQLiteStore) DeleteThread(ctx context.Context, person, id string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := updateThread(ctx, tx, `UPDATE threads SET deleted_at = ? WHERE person = ? AND thread = ? AND deleted_at IS NULL`,
		now.Unix(), person, id); err != nil {
		return err
	}
	if err := cancelThreadConfirmations(ctx, tx, person, id, now); err != nil {
		return fmt.Errorf("作废这条对话里等确认的操作: %w", err)
	}
	return tx.Commit()
}

// RestoreThread 恢复 after 以后删的对话；更早删的已经到期（多半彻底删了，也可能还没清到），当成没有。
func (s *SQLiteStore) RestoreThread(ctx context.Context, person, id string, after time.Time) error {
	return updateThread(ctx, s.db, `UPDATE threads SET deleted_at = NULL WHERE person = ? AND thread = ? AND deleted_at > ?`, person, id, after.Unix())
}

// executor 是库或者一个事务。
type executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func updateThread(ctx context.Context, db executor, query string, args ...any) error {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("改对话: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return ErrThreadNotFound
	}
	return nil
}

// RecordedTurn 是完整记录里的一轮（往前翻消息用）：编号、时间、这一轮的消息原样。
type RecordedTurn struct {
	Seq      int64
	At       time.Time // 零值 = 不知道
	Messages []brain.ChatMessage
	// Via、TerminalID：从哪来、哪台终端（见 brain.ConversationTurn）
	Via, TerminalID string
	Ending          brain.TurnEnding // 怎么结束的；空 = 不知道
	// AnsweredAt：回答换过（重新回答、接着写）时，现在这份是什么时候定下的；零值 = 没换过
	AnsweredAt time.Time
	Tier       brain.AnswerTier // 哪一档答的；空 = 不知道
	Continued  int              // 接着写过几次
	Versions   int              // 留着几份换掉的回答
	// OutsideSeen：模型在这一轮里看没看过别人写的内容（只有按编号、按文字找、并进背景记录的那几种读法给）
	OutsideSeen brain.OutsideSeen
}

// OwnerSpoke 判断这一轮主人开没开口（haro 自己来说的、提醒没有）。
func (t RecordedTurn) OwnerSpoke() bool {
	return slices.ContainsFunc(t.Messages, brain.ChatMessage.ByOwner)
}

// ToldFromOutside 见 brain.ConversationTurn.ToldFromOutside。
func (t RecordedTurn) ToldFromOutside() bool {
	return brain.ConversationTurn{Messages: t.Messages, OutsideSeen: t.OutsideSeen}.ToldFromOutside()
}

// ThreadTurns 往前翻一条对话的完整记录：编号小于 before 的最近 limit 轮（before 为 0 = 从最新的开始），旧的在前。
func (s *SQLiteStore) ThreadTurns(ctx context.Context, person, thread string, before int64, limit int) ([]RecordedTurn, error) {
	query := recordedTurnsQuery + ` WHERE person = ? AND thread = ?`
	args := []any{person, thread}
	if before > 0 {
		query += ` AND seq < ?`
		args = append(args, before)
	}
	turns, err := s.recordedTurns(ctx, person, query+` ORDER BY seq DESC LIMIT ?`, append(args, limit)...)
	slices.Reverse(turns)
	return turns, err
}

// ThreadTurnsAfter 是一条对话里编号大于 after 的最早 limit 轮（旧的在前）：看有没有新的一轮。
func (s *SQLiteStore) ThreadTurnsAfter(ctx context.Context, person, thread string, after int64, limit int) ([]RecordedTurn, error) {
	return s.recordedTurns(ctx, person, recordedTurnsQuery+` WHERE person = ? AND thread = ? AND seq > ?
		ORDER BY seq LIMIT ?`, person, thread, after, limit)
}

// recordedTurnsQuery 是 recordedTurns 要的那几列。
const recordedTurnsQuery = `SELECT seq, at, messages, pictures, files, via, terminal_id, ending, answered_at, continued, tier,
	(SELECT COUNT(*) FROM turn_versions v WHERE v.person = transcript.person AND v.seq = transcript.seq) FROM transcript`

// recordedTurns 读 query 查出的几轮（用 recordedTurnsQuery 开头），照查出的顺序。
func (s *SQLiteStore) recordedTurns(ctx context.Context, person, query string, args ...any) ([]RecordedTurn, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读对话记录: %w", err)
	}
	defer rows.Close()
	var turns []RecordedTurn
	for rows.Next() {
		var turn RecordedTurn
		var at sql.NullInt64
		var data, pictures, files string
		var answer answerColumns
		if err := rows.Scan(&turn.Seq, &at, &data, &pictures, &files, &turn.Via, &turn.TerminalID, &turn.Ending, &answer.at, &turn.Continued, &turn.Tier, &turn.Versions); err != nil {
			return nil, fmt.Errorf("读对话记录: %w", err)
		}
		turn.AnsweredAt, _ = answer.values()
		if at.Valid {
			turn.At = time.Unix(at.Int64, 0).UTC()
		}
		if err := json.Unmarshal([]byte(data), &turn.Messages); err != nil {
			return nil, fmt.Errorf("对话 %s #%d 的消息解不开: %w", person, turn.Seq, err)
		}
		if err := restoreAttached(turn.Messages, pictures, files); err != nil {
			return nil, fmt.Errorf("对话 %s #%d: %w", person, turn.Seq, err)
		}
		turns = append(turns, turn)
	}
	return turns, rows.Err()
}
