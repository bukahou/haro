package outgoingmail

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// versionTable 是这里的表结构的版本记在哪张表（和同一个库文件里别的模块分开）。
const versionTable = "goose_db_version_mails"

// Store 把起草的、发过的存在 SQLite（和连接器同一个库文件）。
type Store struct{ db *sql.DB }

// OpenStore 打开（没有就建）库文件，把表升到最新。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{VersionTable: versionTable})
	if err != nil {
		return nil, fmt.Errorf("打开发邮件的数据库 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

const mailColumns = `m.id, m.person, m.thread, m.origin, v.version, m.version, m.state, m.reason, m.reply, m.saw_outside, m.proposed_at, m.expires_at, m.sending_at, m.finished_at,
	m.message_id, m.message_url, v.author, v.content, v.notes, v.created_at FROM mails m JOIN mail_versions v ON v.mail_id = m.id`

// latest 是最新的那一版。
const latest = ` AND v.version = m.version`

func queryMails(ctx context.Context, db sqliteschema.Querier, where string, args ...any) ([]Mail, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+mailColumns+` WHERE m.deleted_at IS NULL AND `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读邮件: %w", err)
	}
	defer rows.Close()
	var list []Mail
	for rows.Next() {
		var mail Mail
		var reply, content, notes string
		var proposed, expires, written int64
		var sending, finished sql.NullInt64
		if err := rows.Scan(&mail.ID, &mail.Person, &mail.Thread, &mail.Origin, &mail.Version, &mail.Latest, &mail.State, &mail.Reason, &reply, &mail.SawOutside, &proposed, &expires,
			&sending, &finished, &mail.MessageID, &mail.URL, &mail.Author, &content, &notes, &written); err != nil {
			return nil, fmt.Errorf("读邮件: %w", err)
		}
		if reply != "" {
			mail.Reply = &Reply{}
			if err := json.Unmarshal([]byte(reply), mail.Reply); err != nil {
				return nil, fmt.Errorf("读邮件 %s 回的是哪一封: %w", mail.ID, err)
			}
		}
		if err := errors.Join(json.Unmarshal([]byte(content), &mail.Content), json.Unmarshal([]byte(notes), &mail.Notes)); err != nil {
			return nil, fmt.Errorf("读邮件 %s 的内容: %w", mail.ID, err)
		}
		mail.ProposedAt, mail.ExpiresAt, mail.WrittenAt = time.Unix(proposed, 0).UTC(), time.Unix(expires, 0).UTC(), time.Unix(written, 0).UTC()
		mail.SendingAt, mail.FinishedAt = timeOf(sending), timeOf(finished)
		list = append(list, mail)
	}
	return list, rows.Err()
}

func timeOf(at sql.NullInt64) time.Time {
	if !at.Valid {
		return time.Time{}
	}
	return time.Unix(at.Int64, 0).UTC()
}

// find 取一封的第 version 版（0 = 最新的）。
func find(ctx context.Context, db sqliteschema.Querier, person, id string, version int) (Mail, error) {
	where, args := `m.person = ? AND m.id = ?`+latest, []any{person, id}
	if version > 0 {
		where, args = `m.person = ? AND m.id = ? AND v.version = ?`, append(args, version)
	}
	list, err := queryMails(ctx, db, where, args...)
	if err != nil {
		return Mail{}, err
	}
	if len(list) == 0 {
		return Mail{}, ErrNotFound
	}
	return list[0], nil
}

func (s *Store) writtenIn(ctx context.Context, person, thread string) (found bool, err error) {
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mails WHERE person = ? AND thread = ?)`, person, thread).Scan(&found); err != nil {
		return false, fmt.Errorf("找一条对话里起草的邮件: %w", err)
	}
	return found, nil
}

// open 是还在等他点的，先作废的在前。
func (s *Store) open(ctx context.Context, person string, now time.Time) ([]Mail, error) {
	return queryMails(ctx, s.db, `m.person = ? AND m.state = 'open' AND m.expires_at > ?`+latest+` ORDER BY m.expires_at, m.id`, person, now.Unix())
}

// expired 是过期了没发的，刚过期的在前，最多 limit 封。
func (s *Store) expired(ctx context.Context, person string, now time.Time, limit int) ([]Mail, error) {
	return queryMails(ctx, s.db, `m.person = ? AND m.state = 'open' AND m.expires_at <= ?`+latest+` ORDER BY m.expires_at DESC, m.id DESC LIMIT ?`, person, now.Unix(), limit)
}

// attempts 是他点过发送的（发出去了、没发成、不知道发出去没有、正在发），新的在前；before 不为空时接着那一封往前。
func (s *Store) attempts(ctx context.Context, person, before string, limit int) ([]Mail, error) {
	where, args := `m.person = ? AND m.sending_at IS NOT NULL AND m.state IN ('sending', 'sent', 'failed', 'unknown')`+latest, []any{person}
	if before != "" {
		where, args = where+` AND (m.sending_at, m.id) < (SELECT sending_at, id FROM mails WHERE id = ? AND person = ?)`, append(args, before, person)
	}
	return queryMails(ctx, s.db, where+` ORDER BY m.sending_at DESC, m.id DESC LIMIT ?`, append(args, limit)...)
}

// written 是要存的一版。
type written struct {
	author  Author
	content Content
	notes   Notes
}

func insertVersion(ctx context.Context, tx *sql.Tx, id string, version int, w written, now time.Time) error {
	content, err := json.Marshal(w.content)
	if err != nil {
		return err
	}
	notes, err := json.Marshal(w.notes)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mail_versions (mail_id, version, author, content, notes, created_at) VALUES (?, ?, ?, ?, ?, ?)`, id, version, w.author, string(content),
		string(notes), now.Unix()); err != nil {
		return fmt.Errorf("存邮件的一版: %w", err)
	}
	return nil
}

// insert 存下新起草的一封。
func (s *Store) insert(ctx context.Context, mail Mail, w written) error {
	var reply []byte
	if mail.Reply != nil {
		var err error
		if reply, err = json.Marshal(mail.Reply); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO mails (id, person, thread, origin, version, state, reply, saw_outside, proposed_at, expires_at) VALUES (?, ?, ?, ?, 1, 'open', ?, ?, ?, ?)`,
		mail.ID, mail.Person, mail.Thread, mail.Origin, string(reply), mail.SawOutside, mail.ProposedAt.Unix(), mail.ExpiresAt.Unix()); err != nil {
		return fmt.Errorf("存邮件: %w", err)
	}
	if err := insertVersion(ctx, tx, mail.ID, 1, w, mail.ProposedAt); err != nil {
		return err
	}
	return tx.Commit()
}

// changeable 是还能出新的一版、再来一次的（没点过，或者确定没发出去的）。
const changeable = `state IN ('open', 'failed', 'cancelled')`

// revise 出新的一版，接着等他点；base 不是最新的那一版、已经点了发送的不动，返回 false。sawOutside 为 true 时记下写的时候看过别人写的内容。
func (s *Store) revise(ctx context.Context, person, id string, base int, w written, sawOutside bool, now, expires time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	changed, err := changedOne(tx.ExecContext(ctx, `UPDATE mails SET version = version + 1, state = 'open', reason = '', saw_outside = MAX(saw_outside, ?), proposed_at = ?, expires_at = ?, sending_at = NULL,
		finished_at = NULL WHERE id = ? AND person = ? AND version = ? AND deleted_at IS NULL AND `+changeable, sawOutside, now.Unix(), expires.Unix(), id, person, base))
	if err != nil || !changed {
		return false, err
	}
	if err := insertVersion(ctx, tx, id, base+1, w, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// reopen 让过期的、确定没发出去的重新等他点，算新的一版（内容照抄第 version 版）；别的不动，返回 false。
func (s *Store) reopen(ctx context.Context, person, id string, version int, now, expires time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	reopened, err := changedOne(tx.ExecContext(ctx, `UPDATE mails SET version = version + 1, state = 'open', reason = '', proposed_at = ?1, expires_at = ?2, sending_at = NULL, finished_at = NULL
		WHERE id = ?3 AND person = ?4 AND version = ?5 AND deleted_at IS NULL AND (state = 'failed' OR state = 'open' AND expires_at <= ?1)`, now.Unix(), expires.Unix(), id, person, version))
	if err != nil || !reopened {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mail_versions (mail_id, version, author, content, notes, created_at)
		SELECT mail_id, version + 1, author, content, notes, created_at FROM mail_versions WHERE mail_id = ? AND version = ?`, id, version); err != nil {
		return false, fmt.Errorf("存邮件的一版: %w", err)
	}
	return true, tx.Commit()
}

// cancel 是不要了；只有还等着的才行。
func (s *Store) cancel(ctx context.Context, person, id string, now time.Time) (bool, error) {
	return changedOne(s.db.ExecContext(ctx, `UPDATE mails SET state = 'cancelled', finished_at = ? WHERE id = ? AND person = ? AND deleted_at IS NULL AND state = 'open'`, now.Unix(), id, person))
}

// take 把一封从「等着」换成「正在发」：还等着、没过期、就是第 version 版的才换得到，几处同时来只有一处换得到。today 以来已经点过发送的
// 到了 limit 封时 ErrDailyLimit（确定没发出去的不算）。
func (s *Store) take(ctx context.Context, person, id string, version int, now, today time.Time, limit int) (taken bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	taken, err = changedOne(tx.ExecContext(ctx, `UPDATE mails SET state = 'sending', sending_at = ?1 WHERE id = ?2 AND person = ?3 AND version = ?4 AND deleted_at IS NULL AND state = 'open' AND expires_at > ?1`,
		now.Unix(), id, person, version))
	if err != nil || !taken {
		return false, err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mails WHERE person = ? AND id <> ? AND sending_at >= ? AND state IN ('sending', 'sent', 'unknown')`, person, id, today.Unix()).Scan(&count); err != nil {
		return false, fmt.Errorf("数今天发了几封: %w", err)
	}
	if count >= limit {
		return false, ErrDailyLimit
	}
	return true, tx.Commit()
}

// finish 记下发得怎样。发到一半服务端重启、已经记成不知道的，后来有了结果照样写上。
func (s *Store) finish(ctx context.Context, id string, state State, reason Reason, sent Sent, now time.Time) error {
	changed, err := changedOne(s.db.ExecContext(ctx, `UPDATE mails SET state = ?, reason = ?, message_id = ?, message_url = ?, finished_at = ? WHERE id = ? AND state IN ('sending', 'unknown')`,
		state, reason, sent.MessageID, sent.URL, now.Unix(), id))
	if err == nil && !changed {
		return ErrNotFound
	}
	return err
}

// abandonSending 把 started（这次启动）以前点的、还写着「正在发」的都记成不知道发出去没有（上次停的时候没等到结果）。
func (s *Store) abandonSending(ctx context.Context, started, now time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE mails SET state = 'unknown', finished_at = ? WHERE state = 'sending' AND sending_at <= ?`, now.Unix(), started.Unix())
	if err != nil {
		return 0, fmt.Errorf("改发到一半的邮件: %w", err)
	}
	return result.RowsAffected()
}

// remove 删掉一封的内容，只留一行数一天发了几封；等着的、正在发的不删，返回 false。
func (s *Store) remove(ctx context.Context, person, id string, now time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	removed, err := changedOne(tx.ExecContext(ctx, `UPDATE mails SET deleted_at = ?1, thread = '', reply = '', message_id = '', message_url = '' WHERE id = ?2 AND person = ?3 AND deleted_at IS NULL
		AND state <> 'sending' AND NOT (state = 'open' AND expires_at > ?1)`, now.Unix(), id, person))
	if err != nil || !removed {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mail_versions WHERE mail_id = ?`, id); err != nil {
		return false, fmt.Errorf("删邮件: %w", err)
	}
	return true, tx.Commit()
}

// purge 清掉 unsent 以前就没再动的、没发出去的，和 deleted 以前删掉的记录剩下的那一行。发出去了的、不知道发出去没有的一直留着，等主人自己删。
func (s *Store) purge(ctx context.Context, unsent, deleted time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	const due = `(state IN ('open', 'failed', 'cancelled') AND MAX(expires_at, COALESCE(finished_at, 0)) <= ?1 OR deleted_at <= ?2)`
	if _, err := tx.ExecContext(ctx, `DELETE FROM mail_versions WHERE mail_id IN (SELECT id FROM mails WHERE `+due+`)`, unsent.Unix(), deleted.Unix()); err != nil {
		return 0, fmt.Errorf("清邮件: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM mails WHERE `+due, unsent.Unix(), deleted.Unix())
	if err != nil {
		return 0, fmt.Errorf("清邮件: %w", err)
	}
	purged, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return purged, tx.Commit()
}

// recipients 是这个人发出去过的（不知道发出去没有的不算）收件人，新的在前，最多 limit 封里的。
func (s *Store) recipients(ctx context.Context, person string, limit int) ([]Address, error) {
	sent, err := queryMails(ctx, s.db, `m.person = ? AND m.state = 'sent'`+latest+` ORDER BY m.sending_at DESC LIMIT ?`, person, limit)
	if err != nil {
		return nil, err
	}
	var known []Address
	for _, mail := range sent {
		for _, address := range mail.Content.Recipients() {
			if !contains(known, address) {
				known = append(known, address)
			}
		}
	}
	return known, nil
}

// ErasePerson 删掉这个人的全部（彻底删账号时用）。
func (s *Store) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, `DELETE FROM mail_versions WHERE mail_id IN (SELECT id FROM mails WHERE person = ?)`, `DELETE FROM mails WHERE person = ?`)
}

func changedOne(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("改邮件: %w", err)
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}
