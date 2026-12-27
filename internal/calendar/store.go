package calendar

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// versionTable 是日历表结构的版本记在哪张表（和提醒、记事的分开）。
const versionTable = "goose_db_version_calendar"

// Store 把日程存在 SQLite（和提醒、记事同一个库文件）。
type Store struct{ db *sql.DB }

// OpenStore 打开（没有就建）库文件，把日历的表升到最新。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles,
		sqliteschema.Options{VersionTable: versionTable, Shared: []sqliteschema.Schema{changes.Schema, retention.Schema}})
	if err != nil {
		return nil, fmt.Errorf("打开日历的数据库 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

const eventColumns = `id, person, title, location, notes, starts_at, ends_at, all_day, rrule, exdates, alerts, alert_terminal, alert_phone,
	source, calendar, calendar_name, external_id, origin, language, split_from, alerts_defaulted, from_outside, important, created_at, updated_at, deleted_at`

// put 存一条（新的或整条替换）。
func (s *Store) put(ctx context.Context, event Event) error { return putEvent(ctx, s.db, event) }

func putEvent(ctx context.Context, db sqliteschema.Querier, event Event) error {
	exdates, alerts, err := encodeLists(event)
	if err != nil {
		return err
	}
	var rule, deleted any
	if event.Rule != "" {
		rule = event.Rule
	}
	if event.DeletedAt != nil {
		deleted = event.DeletedAt.Unix()
	}
	_, err = db.ExecContext(ctx, `INSERT INTO events (`+eventColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET title = excluded.title, location = excluded.location, notes = excluded.notes,
			starts_at = excluded.starts_at, ends_at = excluded.ends_at, all_day = excluded.all_day, rrule = excluded.rrule,
			exdates = excluded.exdates, alerts = excluded.alerts, alert_terminal = excluded.alert_terminal, alert_phone = excluded.alert_phone,
			alerts_defaulted = excluded.alerts_defaulted, from_outside = excluded.from_outside, important = excluded.important, calendar_name = excluded.calendar_name, updated_at = excluded.updated_at, deleted_at = excluded.deleted_at`,
		event.ID, event.Person, event.Title, event.Location, event.Notes, event.Start.Unix(), event.End.Unix(), event.AllDay, rule,
		exdates, alerts, event.AlertTerminal, event.AlertPhone, event.Source, event.Calendar, event.CalendarName, event.ExternalID,
		event.Origin, event.Language, event.SplitFrom, event.AlertsDefaulted, event.FromOutside, event.Important, event.CreatedAt.Unix(), event.UpdatedAt.Unix(), deleted)
	if err != nil {
		return fmt.Errorf("存日程: %w", err)
	}
	return nil
}

func encodeLists(event Event) (exdates, alerts string, err error) {
	ex := make([]int64, 0, len(event.Exdates))
	for _, at := range event.Exdates {
		ex = append(ex, at.Unix())
	}
	leads := make([]int64, 0, len(event.Alerts))
	for _, lead := range event.Alerts {
		leads = append(leads, int64(lead.Seconds()))
	}
	exData, err := json.Marshal(ex)
	if err != nil {
		return "", "", err
	}
	leadData, err := json.Marshal(leads)
	return string(exData), string(leadData), err
}

// get 是一条日程（删了的也给）。
func (s *Store) get(ctx context.Context, id string) (Event, error) { return getEvent(ctx, s.db, id) }

func getEvent(ctx context.Context, db sqliteschema.Querier, id string) (Event, error) {
	events, err := queryEvents(ctx, db, `SELECT `+eventColumns+` FROM events WHERE id = ?`, id)
	if err != nil {
		return Event{}, err
	}
	if len(events) == 0 {
		return Event{}, ErrNotFound
	}
	return events[0], nil
}

// live 是这个人在用的日程（没删的），可能和 [from, to) 有交集的：一次的看时间，重复的都给（展开时再筛）。
// 前后各放宽一天：全天的存成 UTC 的 0 点，和当地的日期最多差十几个小时；刚好在边上的由展开时细看。
func (s *Store) live(ctx context.Context, person string, from, to time.Time) ([]Event, error) {
	from, to = from.AddDate(0, 0, -1), to.AddDate(0, 0, 1)
	return s.query(ctx, `SELECT `+eventColumns+` FROM events WHERE person = ? AND deleted_at IS NULL
		AND (rrule IS NOT NULL OR (starts_at < ? AND ends_at > ?)) AND starts_at < ? ORDER BY starts_at`,
		person, to.Unix(), from.Unix(), to.Unix())
}

// ownSince 是这个人 haro 自己记的（没删的）里，一次的在 since 以后才结束的、重复的全部。先后固定：内容没变时每次一样。
func (s *Store) ownSince(ctx context.Context, person string, since time.Time) ([]Event, error) {
	return s.query(ctx, `SELECT `+eventColumns+` FROM events WHERE person = ? AND deleted_at IS NULL AND source = ? AND (rrule IS NOT NULL OR ends_at >= ?)
		ORDER BY starts_at, id`, person, SourceHaro, since.Unix())
}

// armed 是所有人在用的、设了要在终端响的 haro 日程（启动核对用）。
func (s *Store) armed(ctx context.Context) ([]Event, error) {
	return s.query(ctx, `SELECT `+eventColumns+` FROM events WHERE deleted_at IS NULL AND source = ? AND alert_terminal = 1 AND alerts != '[]'`,
		SourceHaro)
}

// fromReminder 是语音定提醒时建的、和 reminder 同一个人、同一句话、同一个开始和重复规则的日程（没删的）。
func (s *Store) fromReminder(ctx context.Context, reminder reminders.Reminder) ([]Event, error) {
	return s.query(ctx, `SELECT `+eventColumns+` FROM events WHERE person = ? AND origin = ? AND deleted_at IS NULL
		AND title = ? AND starts_at = ? AND COALESCE(rrule, '') = ? ORDER BY created_at`,
		reminder.Person, OriginReminder, reminder.Text, reminder.StartsAt.Unix(), reminder.Rule)
}

// reminderEvents 是这个人语音定的提醒的日程（没删的）的编号。
func (s *Store) reminderEvents(ctx context.Context, person string) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT id FROM events WHERE person = ? AND origin = ? AND deleted_at IS NULL`, person, OriginReminder)
}

// synced 是这个人从一个系统日历同步进来、还在用的日程。
func (s *Store) synced(ctx context.Context, person, calendar string) ([]Event, error) {
	return s.query(ctx, `SELECT `+eventColumns+` FROM events WHERE person = ? AND source = ? AND calendar = ? AND deleted_at IS NULL`,
		person, SourceSystem, calendar)
}

// syncedOne 是系统日历里的一条（按系统的编号；删了的也给）。
func (s *Store) syncedOne(ctx context.Context, person, calendar, externalID string) (Event, error) {
	events, err := s.query(ctx, `SELECT `+eventColumns+` FROM events WHERE person = ? AND source = ? AND calendar = ? AND external_id = ?`,
		person, SourceSystem, calendar, externalID)
	if err != nil {
		return Event{}, err
	}
	if len(events) == 0 {
		return Event{}, ErrNotFound
	}
	return events[0], nil
}

// recordSync 记下一个系统日历同步的时间。
func (s *Store) recordSync(ctx context.Context, person, calendar, name string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO calendar_syncs (person, calendar, name, synced_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (person, calendar) DO UPDATE SET name = excluded.name, synced_at = excluded.synced_at`, person, calendar, name, at.Unix())
	return err
}

// unsync 去掉一个系统日历同步进来的日程、删掉它的同步记录（同一个事务）；返回去掉了几条。没同步过时 ErrNotFound。
func (s *Store) unsync(ctx context.Context, person, calendar string, at time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	record, err := tx.ExecContext(ctx, `DELETE FROM calendar_syncs WHERE person = ? AND calendar = ?`, person, calendar)
	if err != nil {
		return 0, err
	}
	if n, err := record.RowsAffected(); err != nil || n == 0 {
		return 0, cmp.Or(err, ErrNotFound)
	}
	events, err := tx.ExecContext(ctx, `UPDATE events SET deleted_at = ?, updated_at = ? WHERE person = ? AND source = ? AND calendar = ?
		AND deleted_at IS NULL`, at.Unix(), at.Unix(), person, SourceSystem, calendar)
	if err != nil {
		return 0, err
	}
	removed, err := events.RowsAffected()
	if err != nil {
		return 0, err
	}
	return removed, tx.Commit()
}

// Sync 是一个系统日历最近一次同步。
type Sync struct {
	Calendar, Name string
	SyncedAt       time.Time
}

// syncs 是这个人同步过的系统日历。
func (s *Store) syncs(ctx context.Context, person string) ([]Sync, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT calendar, name, synced_at FROM calendar_syncs WHERE person = ? ORDER BY name`, person)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var syncs []Sync
	for rows.Next() {
		var sync Sync
		var at int64
		if err := rows.Scan(&sync.Calendar, &sync.Name, &at); err != nil {
			return nil, err
		}
		sync.SyncedAt = time.Unix(at, 0).UTC()
		syncs = append(syncs, sync)
	}
	return syncs, rows.Err()
}

func (s *Store) query(ctx context.Context, query string, args ...any) ([]Event, error) {
	return queryEvents(ctx, s.db, query, args...)
}

func queryEvents(ctx context.Context, db sqliteschema.Querier, query string, args ...any) ([]Event, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("读日程: %w", err)
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		var event Event
		var starts, ends, created, updated int64
		var rule sql.NullString
		var exdates, alerts string
		var deleted sql.NullInt64
		if err := rows.Scan(&event.ID, &event.Person, &event.Title, &event.Location, &event.Notes, &starts, &ends, &event.AllDay, &rule,
			&exdates, &alerts, &event.AlertTerminal, &event.AlertPhone, &event.Source, &event.Calendar, &event.CalendarName, &event.ExternalID,
			&event.Origin, &event.Language, &event.SplitFrom, &event.AlertsDefaulted, &event.FromOutside, &event.Important, &created, &updated, &deleted); err != nil {
			return nil, fmt.Errorf("读日程: %w", err)
		}
		event.Start, event.End = time.Unix(starts, 0).UTC(), time.Unix(ends, 0).UTC()
		event.CreatedAt, event.UpdatedAt, event.Rule = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC(), rule.String
		if deleted.Valid {
			at := time.Unix(deleted.Int64, 0).UTC()
			event.DeletedAt = &at
		}
		var ex, leads []int64
		if err := errors.Join(json.Unmarshal([]byte(exdates), &ex), json.Unmarshal([]byte(alerts), &leads)); err != nil {
			return nil, fmt.Errorf("日程 %s 的排除日期 / 提醒解不开: %w", event.ID, err)
		}
		for _, at := range ex {
			event.Exdates = append(event.Exdates, time.Unix(at, 0).UTC())
		}
		for _, lead := range leads {
			event.Alerts = append(event.Alerts, time.Duration(lead)*time.Second)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// deletedBefore 是 before 或更早删的日程的编号。
func (s *Store) deletedBefore(ctx context.Context, before time.Time) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT id FROM events WHERE deleted_at <= ? ORDER BY deleted_at, id`, before.Unix())
}

// Full 数 before 或更早删的有几条、最早是什么时候删的。
func (s *Store) Full(ctx context.Context, before time.Time) (retention.Full, error) {
	return retention.CountFull(ctx, s.db, "events", "deleted_at", before)
}

// purge 彻底删掉 before 或更早删的（due 是它们的编号），连同改动记录里存着的内容：它们自己的，和别的日程的改动里记着的「和它们撞了」。
func (s *Store) purge(ctx context.Context, before time.Time, due []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE deleted_at <= ?`, before.Unix()); err != nil { // 在用的是 NULL，比不出来，不会删
		return fmt.Errorf("彻底删日程: %w", err)
	}
	if err := errors.Join(forgetConflicts(ctx, tx, due), changes.ClearGone(ctx, tx, eventItem, "events")); err != nil {
		return err
	}
	return tx.Commit()
}

// forgetConflicts 去掉改动记录里写着和 gone 这几条撞了的：那里存着它们的标题和时间。
func forgetConflicts(ctx context.Context, tx *sql.Tx, gone []string) error {
	ids, err := json.Marshal(gone)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT c.id, c.extra FROM changes c, json_each(?) gone WHERE c.extra <> '' AND instr(c.extra, gone.value) > 0`, string(ids))
	if err != nil {
		return fmt.Errorf("找记着撞了的改动: %w", err)
	}
	kept := map[string]string{}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return errors.Join(err, rows.Close())
		}
		var extra changeExtra
		if err := json.Unmarshal([]byte(data), &extra); err != nil {
			return errors.Join(fmt.Errorf("改动 %s 里记的解不开: %w", id, err), rows.Close())
		}
		extra.Conflicts = slices.DeleteFunc(extra.Conflicts, func(conflict Conflict) bool { return slices.Contains(gone, conflict.EventID) })
		kept[id] = ""
		if len(extra.Conflicts) > 0 {
			left, err := json.Marshal(extra)
			if err != nil {
				return errors.Join(err, rows.Close())
			}
			kept[id] = string(left)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("找记着撞了的改动: %w", err)
	}
	for id, extra := range kept {
		if _, err := tx.ExecContext(ctx, `UPDATE changes SET extra = ? WHERE id = ?`, extra, id); err != nil {
			return fmt.Errorf("去掉记着撞了的: %w", err)
		}
	}
	return nil
}

// ErasePerson 删掉这个人的全部日程、同步记录、订阅地址和改动记录（彻底删账号时用；终端那边的提醒由提醒的调度自己删）。
func (s *Store) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, append([]string{`DELETE FROM calendar_feeds WHERE person = ?`, `DELETE FROM calendar_syncs WHERE person = ?`,
		`DELETE FROM events WHERE person = ?`}, changes.EraseStatements...)...)
}
