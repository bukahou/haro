package conversationstore

import (
	"context"
	"database/sql"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

// 要紧的提醒有没有人应（outreach 表的后几列，见迁移 18）：什么时候再说、等到什么时候、应没应。怎么走由 internal/outreach 定，这里只管存。

// OutreachAnswer 是一条要紧的提醒走到哪了。
type OutreachAnswer struct {
	ToldHow        string    // 第一遍怎么告诉的（internal/outreach 定的几种）；空 = 还没告诉成
	AgainAt        time.Time // 什么时候再说一遍；零值 = 不用再说了
	GiveUpAt       time.Time // 等到什么时候标没确认；零值 = 不等了
	SaidAgainAt    time.Time // 第二遍是什么时候；零值 = 没说过
	UnconfirmedAt  time.Time // 什么时候标的没确认
	AcknowledgedAt time.Time // 什么时候应过的；零值 = 还没应
}

// Acknowledged 判断应过没有；Unconfirmed 是标了没确认、到现在也没应。
func (a OutreachAnswer) Acknowledged() bool { return !a.AcknowledgedAt.IsZero() }

// Unconfirmed 见 Acknowledged。
func (a OutreachAnswer) Unconfirmed() bool { return !a.UnconfirmedAt.IsZero() && !a.Acknowledged() }

// earlyAnswerKept：家里还没说就先应了的，记这么久。提醒到点后最多半小时就说完或算错过，一天足够。定值
const earlyAnswerKept = 24 * time.Hour

// OutreachMessageOf 是这个人的一条「找你」；没有时 ok 为 false。
func (s *SQLiteStore) OutreachMessageOf(ctx context.Context, person, id string) (message OutreachMessage, ok bool, err error) {
	list, err := s.outreachMessages(ctx, `WHERE o.person = ? AND o.outreach_id = ?`, person, id)
	if err != nil || len(list) == 0 {
		return OutreachMessage{}, false, err
	}
	return list[0], true, nil
}

// OutreachStanding 是这一条第一遍告诉成了没有、应过没有（家里还没说就先应了的也算）。
func (s *SQLiteStore) OutreachStanding(ctx context.Context, person, id string) (told, answered bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM outreach WHERE person = ?1 AND outreach_id = ?2 AND told_how != ''),
		EXISTS (SELECT 1 FROM outreach WHERE person = ?1 AND outreach_id = ?2 AND acknowledged_at IS NOT NULL)
		OR EXISTS (SELECT 1 FROM outreach_early_answers WHERE person = ?1 AND outreach_id = ?2)`, person, id).Scan(&told, &answered)
	return told, answered, err
}

// AwaitOutreachAnswer 记下第一遍告诉过了、从现在起等他应：again 再说一遍（零值 = 不再说），giveUp 标没确认。不要紧的、已经应过的、
// 早就在等的不动。
func (s *SQLiteStore) AwaitOutreachAnswer(ctx context.Context, person, id, how string, again, giveUp time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outreach SET told_how = ?, again_at = ?, give_up_at = ? WHERE person = ? AND outreach_id = ? AND important
		AND told_how = '' AND acknowledged_at IS NULL AND unconfirmed_at IS NULL`, how, unixOrNull(again), unixOrNull(giveUp), person, id)
	return err
}

// OutreachSaidAgain 记下第二遍在 at 说过了，等到 giveUp；at 是零值 = 不说第二遍了，原来等到什么时候照旧。已经应过的不动。
func (s *SQLiteStore) OutreachSaidAgain(ctx context.Context, person, id string, at, giveUp time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outreach SET again_at = NULL, said_again_at = ?, give_up_at = COALESCE(?, give_up_at)
		WHERE person = ? AND outreach_id = ? AND acknowledged_at IS NULL AND give_up_at IS NOT NULL`, unixOrNull(at), unixOrNull(giveUp), person, id)
	return err
}

// GiveUpOutreachAnswer 标成没确认。how 是那时没能告诉他的（第一遍就没说成）怎么记；空 = 说过了、没人应。应过的不动。
func (s *SQLiteStore) GiveUpOutreachAnswer(ctx context.Context, person, id, how string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outreach SET told_how = CASE ?1 WHEN '' THEN told_how ELSE ?1 END, again_at = NULL, give_up_at = NULL, unconfirmed_at = ?2
		WHERE person = ?3 AND outreach_id = ?4 AND important AND acknowledged_at IS NULL AND unconfirmed_at IS NULL`, how, at.Unix(), person, id)
	return err
}

// AcknowledgeOutreach 记下这一条在 at 应过了；seen 时也算看过。应过的再记一次不变；没有这一条时 found 为 false。
func (s *SQLiteStore) AcknowledgeOutreach(ctx context.Context, person, id string, at time.Time, seen bool) (found bool, err error) {
	return acknowledgeOutreach(ctx, s.db, person, id, at, seen)
}

func acknowledgeOutreach(ctx context.Context, db sqliteschema.Querier, person, id string, at time.Time, seen bool) (found bool, err error) {
	result, err := db.ExecContext(ctx, `UPDATE outreach SET acknowledged_at = COALESCE(acknowledged_at, ?1), seen_at = CASE WHEN ?2 THEN COALESCE(seen_at, ?1) ELSE seen_at END,
		again_at = NULL, give_up_at = NULL WHERE person = ?3 AND outreach_id = ?4`, at.Unix(), seen, person, id)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// AcknowledgeEarly 是家里还没说、先应了的：那一条这会儿刚好有了就记在它上面，没有就先记着（saveOutreach 存下那一条时带上）。
func (s *SQLiteStore) AcknowledgeEarly(ctx context.Context, person, id string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	found, err := acknowledgeOutreach(ctx, tx, person, id, at, true)
	if err != nil {
		return err
	}
	if !found {
		if err := forgetOldEarlyAnswers(ctx, tx, at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO outreach_early_answers (person, outreach_id, at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
			person, id, at.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// forgetOldEarlyAnswers 清掉早就没用了的「先应了」（见 earlyAnswerKept）。
func forgetOldEarlyAnswers(ctx context.Context, db sqliteschema.Querier, now time.Time) error {
	_, err := db.ExecContext(ctx, `DELETE FROM outreach_early_answers WHERE at < ?`, now.Add(-earlyAnswerKept).Unix())
	return err
}

// AcknowledgeHeard 是本人在 at 说了话：正等着他应的、这几种告诉法的（hows）和说过第二遍的，都算应了；返回是哪几条。
func (s *SQLiteStore) AcknowledgeHeard(ctx context.Context, person string, at time.Time, hows ...string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE outreach SET acknowledged_at = ?, again_at = NULL, give_up_at = NULL
		WHERE person = ? AND give_up_at IS NOT NULL AND (said_again_at IS NOT NULL OR told_how IN (SELECT value FROM json_each(?))) RETURNING outreach_id`,
		at.Unix(), person, jsonList(hows))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// AwaitingOutreach 是所有人正等着应的，先到时候的在前。
func (s *SQLiteStore) AwaitingOutreach(ctx context.Context) ([]OutreachMessage, error) {
	return s.outreachMessages(ctx, `WHERE o.give_up_at IS NOT NULL ORDER BY COALESCE(o.again_at, o.give_up_at), o.seq`)
}

// UnconfirmedOutreach 是这个人的「没确认」（到现在也没应的），早的在前；用 except 这种告诉法的不算。
func (s *SQLiteStore) UnconfirmedOutreach(ctx context.Context, person, except string) ([]OutreachMessage, error) {
	return s.outreachMessages(ctx, `WHERE o.person = ? AND o.unconfirmed_at IS NOT NULL AND o.acknowledged_at IS NULL AND o.told_how != ? ORDER BY o.seq`, person, except)
}

// OpenOutreachFor 是点开去 screen 的 target 那一件、还没人应的（正等着的、没确认的）。
func (s *SQLiteStore) OpenOutreachFor(ctx context.Context, screen, target string) ([]OutreachMessage, error) {
	return s.outreachMessages(ctx, `WHERE (o.give_up_at IS NOT NULL OR o.unconfirmed_at IS NOT NULL AND o.acknowledged_at IS NULL) AND o.screen = ? AND o.target_id = ?`, screen, target)
}

// outreachAnswerColumns 接 outreachMessages 读出来的要紧那几列。
type outreachAnswerColumns struct {
	how                                               string
	due, again, giveUp, saidAgain, unconfirmed, acked sql.NullInt64
	lead                                              int64
}

func (c *outreachAnswerColumns) into(message *OutreachMessage) {
	message.Lead, message.Due = time.Duration(c.lead)*time.Second, timeOf(c.due)
	message.Answer = OutreachAnswer{ToldHow: c.how, AgainAt: timeOf(c.again), GiveUpAt: timeOf(c.giveUp), SaidAgainAt: timeOf(c.saidAgain),
		UnconfirmedAt: timeOf(c.unconfirmed), AcknowledgedAt: timeOf(c.acked)}
}

func unixOrNull(at time.Time) sql.NullInt64 {
	return sql.NullInt64{Int64: at.Unix(), Valid: !at.IsZero()}
}

func timeOf(at sql.NullInt64) time.Time {
	if !at.Valid {
		return time.Time{}
	}
	return time.Unix(at.Int64, 0).UTC()
}
