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

// ErrAttachmentNotFound 是没有这张图、这份文件（不是这个人的、或者没传过）。
var ErrAttachmentNotFound = errors.New("没有这张图片")

// Attachment 是 App 里发的一张图片，或者一份文件（Kind 不是空的；本身在 internal/attachments 的目录里）。
type Attachment struct {
	ID, Person, Thread string
	Kind               string // 空 = 图片；pdf、text = 文件（attachments.DocumentKind）
	Name               string // 文件原来的名字
	Pages, Runes       int    // PDF 有几页、文字文件有几个字
	Width, Height      int
	Bytes              int
	TakenAt            string // 照片自带的拍摄时间（见 attachments.Picture.TakenAt）；空 = 没有
	CreatedAt          time.Time
	FirstUse           bool // 占住之前没有记着哪一句用过它（只有 ClaimAttachments 填）
}

// AddAttachment 记下一张图片、一份文件。
func (s *SQLiteStore) AddAttachment(ctx context.Context, attachment Attachment) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO attachments (id, person, thread, kind, name, pages, runes, width, height, bytes, taken_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		attachment.ID, attachment.Person, attachment.Thread, attachment.Kind, attachment.Name, attachment.Pages, attachment.Runes, attachment.Width, attachment.Height, attachment.Bytes, attachment.TakenAt,
		attachment.CreatedAt.Unix())
	if err != nil {
		return fmt.Errorf("记图片: %w", err)
	}
	return nil
}

// AttachmentIDs 是所有人发过的图片的编号（删了的对话里的也算：恢复对话时还要用；彻底删了、文件还没删成的也算）。
func (s *SQLiteStore) AttachmentIDs(ctx context.Context) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT id FROM attachments UNION SELECT id FROM purged_images`)
}

// PersonSize 是导出这个人的对话大约多大：没删的对话里的图片、文件的编号，和说过的字一共多少字节。
func (s *SQLiteStore) PersonSize(ctx context.Context, person string) (attachments []string, textBytes int64, err error) {
	const kept = `NOT EXISTS (SELECT 1 FROM threads t WHERE t.person = x.person AND t.thread = x.thread AND t.deleted_at IS NOT NULL)`
	if attachments, err = sqliteschema.Strings(ctx, s.db, `SELECT id FROM attachments x WHERE person = ? AND `+kept, person); err != nil {
		return nil, 0, fmt.Errorf("读附件: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(LENGTH(CAST(messages AS BLOB))), 0) FROM transcript x WHERE person = ? AND `+kept, person).Scan(&textBytes); err != nil {
		return nil, 0, fmt.Errorf("数对话多大: %w", err)
	}
	return attachments, textBytes, nil
}

// AttachmentOf 是这个人的一张图片、一份文件。
func (s *SQLiteStore) AttachmentOf(ctx context.Context, person, id string) (Attachment, error) {
	attachment := Attachment{ID: id, Person: person}
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT thread, kind, name, pages, runes, width, height, bytes, taken_at, created_at FROM attachments t WHERE id = ? AND person = ? AND `+
		notDeletedThread, id, person). // 对话删了，里面的图片也不给

		Scan(&attachment.Thread, &attachment.Kind, &attachment.Name, &attachment.Pages, &attachment.Runes, &attachment.Width, &attachment.Height, &attachment.Bytes, &attachment.TakenAt, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Attachment{}, ErrAttachmentNotFound
	} else if err != nil {
		return Attachment{}, fmt.Errorf("读图片: %w", err)
	}
	attachment.CreatedAt = time.Unix(created, 0).UTC()
	return attachment, nil
}

// ClaimAttachments 占住这条对话里传的几张图、几份文件（要在一句话里带上），记成用上了，按 ids 的顺序交回；有一张不在了、不是这条对话里传的，就一张都不占，
// missing 是第几张（从 0 起；-1 = 都在）。和 DeleteUnusedAttachment 同时来时，要么占住了、它不删，要么已经删了、这里说不在了。
func (s *SQLiteStore) ClaimAttachments(ctx context.Context, person, thread string, ids []string, at time.Time) (claimed []Attachment, missing int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, -1, err
	}
	defer tx.Rollback()
	for i, id := range ids {
		attachment := Attachment{ID: id, Person: person, Thread: thread}
		err := tx.QueryRowContext(ctx, `SELECT kind, name, pages, runes, width, height, bytes, used_at IS NULL FROM attachments t WHERE id = ? AND person = ? AND thread = ? AND `+notDeletedThread,
			id, person, thread).Scan(&attachment.Kind, &attachment.Name, &attachment.Pages, &attachment.Runes, &attachment.Width, &attachment.Height, &attachment.Bytes, &attachment.FirstUse)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, i, nil
		}
		if err != nil {
			return nil, -1, fmt.Errorf("占住图片: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attachments SET used_at = COALESCE(used_at, ?) WHERE id = ?`, at.Unix(), id); err != nil {
			return nil, -1, fmt.Errorf("占住图片: %w", err)
		}
		claimed = append(claimed, attachment)
	}
	return claimed, -1, tx.Commit()
}

// ReleaseAttachments 放开刚占住的几张（那一句没有收下）：只放第一次用的（FirstUse），别的有哪一句用着。
func (s *SQLiteStore) ReleaseAttachments(ctx context.Context, claimed []Attachment) error {
	for _, attachment := range claimed {
		if !attachment.FirstUse {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE attachments SET used_at = NULL WHERE id = ?`, attachment.ID); err != nil {
			return fmt.Errorf("放开图片: %w", err)
		}
	}
	return nil
}

// pictureColumn 是会写着图片编号的一列；那张表按 person 分人。
type pictureColumn struct{ table, column string }

// pictureColumns 是对话库里会写着图片编号的全部几列：有一列里有，就是有哪一句用上了。加新的列、新的表时测试会要求先说清写不写图片的编号。
//
// 库以外的：说了、还没写进库的那一句，占住时就记了（ClaimAttachments）；交成小票的另存一份、另有编号（internal/expenses），不靠这里的文件；
// 工具的参数里只有编号的前几位（brain.Attachment.Number），说的都是同一条对话里带着的图。
var pictureColumns = []pictureColumn{
	{"transcript", "messages"},
	{"transcript", "pictures"},     // 一句带几张的，旧版重写消息时会丢掉第一张以外的，这里还有
	{"transcript", "files"},        // 主人发的文件，同上
	{"turns", "messages"},          // 还带给模型的几轮：和完整记录撞了编号的那几轮只在这里（TranscriptKeptError）
	{"conversations", "open_turn"}, // 没答完就断了的一轮：下次在这条对话里说话才接进记录
	{"turn_versions", "messages"},  // 换掉的旧回答
}

// markUsedAttachment 把 id（?1）这张记成用上了（?2 是什么时候记的）：pictureColumns 里有哪一列写着它的编号。
var markUsedAttachment = func() string {
	var places []string
	for _, at := range pictureColumns {
		places = append(places, `EXISTS (SELECT 1 FROM `+at.table+` p WHERE p.person = a.person AND instr(p.`+at.column+`, a.id) > 0)`)
	}
	return `UPDATE attachments AS a SET used_at = ?2 WHERE id = ?1 AND used_at IS NULL AND (` + strings.Join(places, ` OR `) + `)`
}()

// UnusedAttachments 是 before 或更早传的、没有记着用上了的图片的编号，早的在前：没发出去的，和旧版发出去的（旧版不记）。
// 到底用没用上由 DeleteUnusedAttachment 一张一张核对。
func (s *SQLiteStore) UnusedAttachments(ctx context.Context, before time.Time) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT id FROM attachments WHERE used_at IS NULL AND created_at <= ? ORDER BY created_at, id`, before.Unix())
}

// DeleteUnusedAttachment 核对这一张：对话里有它的编号就记成用上了，以后不再找；没有就删掉，文件（removeFile）和记录一起，文件没删成的记录也留着，
// 下次再来。找一张要翻这个人的全部对话，所以一次只看一张，别的读写插得进来。
func (s *SQLiteStore) DeleteUnusedAttachment(ctx context.Context, id string, now time.Time, removeFile func(id string) error) (deleted bool, err error) {
	if _, err := s.db.ExecContext(ctx, markUsedAttachment, id, now.Unix()); err != nil {
		return false, fmt.Errorf("找图片用在哪一句: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ? AND used_at IS NULL`, id) // 核对完到这里之间占住了的，不删
	if err != nil {
		return false, fmt.Errorf("删图片的记录: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return false, err
	}
	if err := removeFile(id); err != nil {
		return false, fmt.Errorf("删图片的文件: %w", err)
	}
	return true, tx.Commit()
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
const foundTurnsQuery = `SELECT t.thread, t.seq, t.at, t.messages, t.pictures, t.files, t.via, t.terminal_id, t.ending, t.answered_at, t.continued, t.tier,
	(SELECT COUNT(*) FROM turn_versions v WHERE v.person = t.person AND v.seq = t.seq), t.remerge = 1, t.outside_seen FROM transcript t`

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
		var data, pictures, files string
		var answer answerColumns
		if err := rows.Scan(&turn.Thread, &turn.Seq, &at, &data, &pictures, &files, &turn.Via, &turn.TerminalID, &turn.Ending, &answer.at, &turn.Continued, &turn.Tier, &turn.Versions,
			&turn.Remerge, &turn.OutsideSeen); err != nil {
			return nil, fmt.Errorf("找对话: %w", err)
		}
		turn.AnsweredAt, _ = answer.values()
		if at.Valid {
			turn.At = time.Unix(at.Int64, 0).UTC()
		}
		if turn.Messages, err = decodeMessages(data); err != nil {
			return nil, fmt.Errorf("第 %d 轮的消息解不开: %w", turn.Seq, err)
		}
		if err := restoreAttached(turn.Messages, pictures, files); err != nil {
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
