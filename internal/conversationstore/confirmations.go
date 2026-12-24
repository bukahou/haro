package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 等主人确认的操作（实现 brain.ConfirmationStore，表 confirmations）。取走、作废、重新提出都是一条带条件的更新、看改了几行：
// 两处同时点时只有一处改得到，过没过期也在同一句里判断。

var _ brain.ConfirmationStore = (*SQLiteStore)(nil)

const confirmationColumns = `person, thread, action_id, source, terminal_id, tool, arguments, items, app_only, asked,
	proposed_at, expires_at, state, reason, decided_at, finished_at`

// stillOpen 是「还在等确认、没过期」的条件（一个 ?：现在）。
const stillOpen = `state = 'open' AND expires_at > ?`

func (s *SQLiteStore) confirmationContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), operationTimeout)
}

// AddConfirmation 实现 brain.ConfirmationStore。
func (s *SQLiteStore) AddConfirmation(record brain.ConfirmationRecord) error {
	items, err := json.Marshal(record.Items)
	if err != nil {
		return err
	}
	ctx, cancel := s.confirmationContext()
	defer cancel()
	result, err := s.db.ExecContext(ctx, `INSERT INTO confirmations (`+confirmationColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', NULL, NULL) ON CONFLICT DO NOTHING`,
		record.Person, record.Thread, record.ActionID, record.Source, record.TerminalID, record.Tool, string(record.Arguments), string(items),
		record.AppOnly, record.Asked, record.ProposedAt.UnixMilli(), record.ExpiresAt.UnixMilli(), brain.ConfirmationOpen)
	if err != nil {
		return fmt.Errorf("存要确认的操作: %w", err)
	}
	if added, err := result.RowsAffected(); err != nil || added > 0 {
		return err
	}
	return brain.ErrConfirmationExists
}

// LoadConfirmation 实现 brain.ConfirmationStore。
func (s *SQLiteStore) LoadConfirmation(person, thread, actionID string) (brain.ConfirmationRecord, bool, error) {
	found, err := s.confirmations(`WHERE person = ? AND thread = ? AND action_id = ?`, person, thread, actionID)
	if err != nil || len(found) == 0 {
		return brain.ConfirmationRecord{}, false, err
	}
	return found[0], true, nil
}

// OpenConfirmations 实现 brain.ConfirmationStore。
func (s *SQLiteStore) OpenConfirmations(person, thread string, now time.Time) ([]brain.ConfirmationRecord, error) {
	return s.confirmations(`WHERE person = ? AND thread = ? AND `+stillOpen+` ORDER BY proposed_at, rowid`, person, thread, now.UnixMilli())
}

// AllOpenConfirmations 实现 brain.ConfirmationStore。
func (s *SQLiteStore) AllOpenConfirmations(person string, now time.Time) ([]brain.ConfirmationRecord, error) {
	return s.confirmations(`WHERE person = ? AND `+stillOpen+` ORDER BY proposed_at, rowid`, person, now.UnixMilli())
}

func (s *SQLiteStore) confirmations(where string, args ...any) ([]brain.ConfirmationRecord, error) {
	ctx, cancel := s.confirmationContext()
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT `+confirmationColumns+` FROM confirmations `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读要确认的操作: %w", err)
	}
	defer rows.Close()
	var records []brain.ConfirmationRecord
	for rows.Next() {
		var record brain.ConfirmationRecord
		var arguments, items sql.NullString
		var proposed, expires int64
		var decided, finished sql.NullInt64
		if err := rows.Scan(&record.Person, &record.Thread, &record.ActionID, &record.Source, &record.TerminalID, &record.Tool, &arguments, &items,
			&record.AppOnly, &record.Asked, &proposed, &expires, &record.State, &record.Reason, &decided, &finished); err != nil {
			return nil, fmt.Errorf("读要确认的操作: %w", err)
		}
		if arguments.Valid {
			record.Arguments = json.RawMessage(arguments.String)
		}
		if items.Valid {
			if err := json.Unmarshal([]byte(items.String), &record.Items); err != nil {
				return nil, fmt.Errorf("操作 %s 的内容解不开: %w", record.ActionID, err)
			}
		}
		record.ProposedAt, record.ExpiresAt = time.UnixMilli(proposed).UTC(), time.UnixMilli(expires).UTC()
		record.DecidedAt, record.FinishedAt = timeOrZero(decided), timeOrZero(finished)
		records = append(records, record)
	}
	return records, rows.Err()
}

func timeOrZero(milli sql.NullInt64) time.Time {
	if !milli.Valid {
		return time.Time{}
	}
	return time.UnixMilli(milli.Int64).UTC()
}

// updateConfirmations 改几行，返回改了几行。
func (s *SQLiteStore) updateConfirmations(query string, args ...any) (int, error) {
	ctx, cancel := s.confirmationContext()
	defer cancel()
	result, err := s.db.ExecContext(ctx, `UPDATE confirmations SET `+query, args...)
	if err != nil {
		return 0, fmt.Errorf("改要确认的操作: %w", err)
	}
	changed, err := result.RowsAffected()
	return int(changed), err
}

// TakeConfirmation 实现 brain.ConfirmationStore。
func (s *SQLiteStore) TakeConfirmation(person, thread, actionID string, now time.Time) (bool, error) {
	taken, err := s.updateConfirmations(`state = ?, decided_at = ? WHERE person = ? AND thread = ? AND action_id = ? AND `+stillOpen,
		brain.ConfirmationConfirmed, now.UnixMilli(), person, thread, actionID, now.UnixMilli())
	return taken > 0, err
}

// FinishConfirmation 实现 brain.ConfirmationStore。
func (s *SQLiteStore) FinishConfirmation(person, thread, actionID string, state brain.ConfirmationState, reason brain.ConfirmationReason, now time.Time) error {
	_, err := s.updateConfirmations(`state = ?, reason = ?, finished_at = ? WHERE person = ? AND thread = ? AND action_id = ?`,
		state, reason, now.UnixMilli(), person, thread, actionID)
	return err
}

// CancelConfirmations 实现 brain.ConfirmationStore。
func (s *SQLiteStore) CancelConfirmations(person, thread string, actionIDs []string, reason brain.ConfirmationReason, now time.Time) (int, error) {
	if len(actionIDs) == 0 {
		return 0, nil
	}
	args := []any{brain.ConfirmationCancelled, reason, now.UnixMilli(), person, thread, now.UnixMilli()}
	return s.updateConfirmations(`state = ?, reason = ?, decided_at = ? WHERE person = ? AND thread = ? AND `+stillOpen+` AND action_id IN (`+
		placeholders(actionIDs, &args)+`)`, args...)
}

// MarkConfirmationsAsked 实现 brain.ConfirmationStore。
func (s *SQLiteStore) MarkConfirmationsAsked(person, thread string, actionIDs []string) error {
	if len(actionIDs) == 0 {
		return nil
	}
	args := []any{person, thread}
	_, err := s.updateConfirmations(`asked = 1 WHERE person = ? AND thread = ? AND action_id IN (`+placeholders(actionIDs, &args)+`)`, args...)
	return err
}

// placeholders 是几个编号的占位符，编号接在 args 后面。
func placeholders(ids []string, args *[]any) string {
	for _, id := range ids {
		*args = append(*args, id)
	}
	return strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
}

// ReopenConfirmation 实现 brain.ConfirmationStore。
func (s *SQLiteStore) ReopenConfirmation(person, thread, actionID string, items []brain.ActionItem, now, expiresAt time.Time) (bool, error) {
	data, err := json.Marshal(items)
	if err != nil {
		return false, err
	}
	reopened, err := s.updateConfirmations(`state = 'open', items = ?, proposed_at = ?, expires_at = ?, decided_at = NULL, source = ?, terminal_id = ''
		WHERE person = ? AND thread = ? AND action_id = ? AND arguments IS NOT NULL AND (state = 'expired' OR state = 'open' AND expires_at <= ?)`,
		string(data), now.UnixMilli(), expiresAt.UnixMilli(), brain.ViaApp, person, thread, actionID, now.UnixMilli())
	return reopened > 0, err
}

// RecoverConfirmations 在服务端启动时把上次没了结的收好：家里提出的、那一轮没说完就重启了的作废（主人可能没听到问话；
// App 里的照留，卡片已经在屏幕上）；取走了、没记下结果的写明不知道做没做成。只动 started（这次启动）以前的：没收好的之后再来时，
// 新的已经在问、在做了。返回各有几次。
func (s *SQLiteStore) RecoverConfirmations(started, now time.Time) (unheard, unknown int, err error) {
	if unheard, err = s.updateConfirmations(`state = ?, reason = ?, decided_at = ? WHERE state = 'open' AND source = ? AND asked = 0 AND proposed_at <= ?`,
		brain.ConfirmationCancelled, brain.ReasonNotAsked, now.UnixMilli(), brain.ViaTerminal, started.UnixMilli()); err != nil {
		return 0, 0, err
	}
	unknown, err = s.updateConfirmations(`reason = ?, finished_at = ? WHERE state = ? AND finished_at IS NULL AND decided_at <= ?`,
		brain.ReasonOutcomeUnknown, now.UnixMilli(), brain.ConfirmationConfirmed, started.UnixMilli())
	return unheard, unknown, err
}

// PruneConfirmations 清掉 before 之前处理完的、过期的几次里主人的内容（参数、要动的几条），只留结果；返回清了几次。
func (s *SQLiteStore) PruneConfirmations(before time.Time) (int, error) {
	return s.updateConfirmations(`arguments = NULL, items = NULL, state = CASE state WHEN 'open' THEN 'expired' ELSE state END
		WHERE (arguments IS NOT NULL OR items IS NOT NULL) AND COALESCE(decided_at, expires_at) < ? AND expires_at < ?`,
		before.UnixMilli(), before.UnixMilli())
}

// cancelThreadConfirmations 作废一条对话里还在等的（删对话时，和它同一个事务）。
func cancelThreadConfirmations(ctx context.Context, tx *sql.Tx, person, thread string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE confirmations SET state = ?, reason = ?, decided_at = ? WHERE person = ? AND thread = ? AND `+stillOpen,
		brain.ConfirmationCancelled, brain.ReasonThreadDeleted, now.UnixMilli(), person, thread, now.UnixMilli())
	return err
}
