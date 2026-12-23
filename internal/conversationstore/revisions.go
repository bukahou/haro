package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// answerColumns 是一份回答什么时候定下的、花了多少（turns、transcript、turn_versions 共用的几列）。
type answerColumns struct {
	at, micros sql.NullInt64
	currency   string
}

func answerColumnsOf(at time.Time, cost *money.Amount) answerColumns {
	columns := answerColumns{}
	if !at.IsZero() {
		columns.at = sql.NullInt64{Int64: at.UnixMilli(), Valid: true}
	}
	if cost != nil {
		columns.micros, columns.currency = sql.NullInt64{Int64: cost.Micros, Valid: true}, cost.Currency
	}
	return columns
}

func (c answerColumns) values() (at time.Time, cost *money.Amount) {
	if c.at.Valid {
		at = time.UnixMilli(c.at.Int64).UTC()
	}
	if c.micros.Valid {
		cost = &money.Amount{Micros: c.micros.Int64, Currency: c.currency}
	}
	return at, cost
}

// ReviseTurn 实现 brain.ConversationStore：在一个事务里换掉一轮的回答 —— record 是换好以后的对话（里面编号 seq 的那一轮已经是新的），
// previous 是换掉的那份（nil = 不留旧版本，例如接着写）。
//   - 完整记录里这个编号已经是另一轮、或者没有这一轮：什么都不改，返回错误；
//   - 换掉的那份存成旧版本，最多留 brain.MaxAnswerVersions 份，多了去掉最旧的；
//   - 算好的向量删掉（马上会按新的重算）；已经并进背景记录的，记下要照新的再并这一轮（后面并过的不重来，见 ReplaceGenerated）。
func (s *SQLiteStore) ReviseTurn(record brain.ConversationRecord, seq int, previous *brain.ConversationTurn) error {
	revised := record.Turn(seq)
	if revised == nil {
		return fmt.Errorf("要存的对话里没有第 %d 轮", seq)
	}
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if previous != nil {
		if err := archiveAnswer(ctx, tx, record.Person, seq, *previous); err != nil {
			return err
		}
	}
	kept, err := saveConversation(ctx, tx, record)
	if err != nil {
		return err
	}
	for _, other := range kept {
		if other == int64(seq) { // 事务撤回：旧版本也不留
			return &TranscriptKeptError{Person: record.Person, Seqs: []int64{other}}
		}
	}
	// 普通的保存只在同一轮的说法变短时改记录，不改这几项；换了一份回答，照新的写
	answer := answerColumnsOf(revised.AnsweredAt, revised.Cost)
	if _, err := tx.ExecContext(ctx, `UPDATE transcript SET outside_seen = ?, ending = ?, cost_micros = ?, cost_currency = ?, continued = ?, tier = ?
		WHERE person = ? AND seq = ?`, revised.OutsideSeen, revised.Ending, answer.micros, answer.currency, revised.Continued, revised.Tier, record.Person, seq); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_vectors WHERE person = ? AND seq = ?`, record.Person, seq); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE transcript SET remerge = 1 WHERE person = ? AND seq = ? AND remerge = 0
		AND seq <= (SELECT merged_seq FROM backstory_state b WHERE b.person = transcript.person)`, record.Person, seq); err != nil {
		return err
	}
	return tx.Commit()
}

// archiveAnswer 把换掉的那份回答存成这一轮的旧版本，只留最近 brain.MaxAnswerVersions 份。
func archiveAnswer(ctx context.Context, tx *sql.Tx, person string, seq int, previous brain.ConversationTurn) error {
	messages, err := json.Marshal(previous.Messages)
	if err != nil {
		return err
	}
	at := previous.AnsweredAt
	if at.IsZero() {
		at = previous.At
	}
	answer := answerColumnsOf(at, previous.Cost)
	if _, err := tx.ExecContext(ctx, `INSERT INTO turn_versions (person, seq, version, at, messages, ending, outside_seen, cost_micros, cost_currency, tier)
		SELECT ?, ?, COALESCE(MAX(version), 0) + 1, ?, ?, ?, ?, ?, ?, ? FROM turn_versions WHERE person = ? AND seq = ?`,
		person, seq, answer.at, string(messages), previous.Ending, previous.OutsideSeen, answer.micros, answer.currency, previous.Tier, person, seq); err != nil {
		return fmt.Errorf("存换掉的回答: %w", err)
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM turn_versions WHERE person = ? AND seq = ? AND version NOT IN
		(SELECT version FROM turn_versions WHERE person = ? AND seq = ? ORDER BY version DESC LIMIT ?)`,
		person, seq, person, seq, brain.MaxAnswerVersions)
	return err
}

// TurnVersion 是一轮换掉了的一份回答。
type TurnVersion struct {
	Version  int
	At       time.Time // 什么时候答的；零值 = 不知道
	Messages []brain.ChatMessage
	Ending   brain.TurnEnding
	Cost     *money.Amount    // nil = 不知道
	Tier     brain.AnswerTier // 哪一档答的；空 = 不知道
}

// TurnVersions 是一轮换掉了的回答，旧的在前；没有这一轮（不在这条对话里）时 found 是 false。
func (s *SQLiteStore) TurnVersions(ctx context.Context, person, thread string, seq int64) (versions []TurnVersion, found bool, err error) {
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM transcript WHERE person = ? AND thread = ? AND seq = ?)`,
		person, thread, seq).Scan(&found); err != nil || !found {
		return nil, false, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT version, at, messages, ending, cost_micros, cost_currency, tier FROM turn_versions
		WHERE person = ? AND seq = ? ORDER BY version`, person, seq)
	if err != nil {
		return nil, true, fmt.Errorf("读换掉的回答: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var version TurnVersion
		var answer answerColumns
		var data string
		if err := rows.Scan(&version.Version, &answer.at, &data, &version.Ending, &answer.micros, &answer.currency, &version.Tier); err != nil {
			return nil, true, fmt.Errorf("读换掉的回答: %w", err)
		}
		version.At, version.Cost = answer.values()
		if version.Messages, err = decodeMessages(data); err != nil {
			return nil, true, fmt.Errorf("第 %d 轮的第 %d 份回答解不开: %w", seq, version.Version, err)
		}
		versions = append(versions, version)
	}
	return versions, true, rows.Err()
}
