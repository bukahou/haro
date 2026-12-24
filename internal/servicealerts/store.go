package servicealerts

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// versionTable 是这里的表结构的版本记在哪张表（和账号在同一个库文件里，各记各的）。
const versionTable = "goose_db_version_servicealerts"

// KeepRecovered、KeepSilent 和下面几个：留多久、留多少（定值，隐私政策里写着）：恢复了的留 30 天；一直没说恢复的，90 天没再来过就删；一个来源最多记 500 件，满了去掉最久没来过的（恢复了的先去掉）。
const (
	KeepRecovered  = 30 * 24 * time.Hour
	KeepSilent     = 90 * 24 * time.Hour
	maxPerSource   = 500
	keepMessages   = KeepSilent
	stateFirstSQL  = `state = 'open'` // 排在后面去掉的
	alertColumnSQL = `a.id, a.person, a.source, a.event_id, a.language, a.severity, a.state, a.title, a.body, a.url, a.started_at, a.changed_at, a.recovered_at,
		a.recovery_heard_at, a.received_at, a.occurrence, a.told, a.sounded, a.recovery_told, a.owed_since`
)

// ErrNotFound 表示没有这一件。
var ErrNotFound = errors.New("没有这一件")

// Store 存收到的事、告诉他的每一条。
type Store struct{ db *sql.DB }

// OpenStore 打开账号的那个库文件，把这里的表升到最新。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{VersionTable: versionTable, ForeignKeys: true, Private: true})
	if err != nil {
		return nil, fmt.Errorf("打开集群里的服务说的事 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func millis(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixMilli()
}

func fromMillis(at int64) time.Time {
	if at == 0 {
		return time.Time{}
	}
	return time.UnixMilli(at).UTC()
}

// alerts 是 where（跟在 FROM service_alerts a 后面的那段）找到的几件。
func alerts(ctx context.Context, db queryer, where string, args ...any) ([]Alert, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+alertColumnSQL+` FROM service_alerts a `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("读服务说的事: %w", err)
	}
	defer rows.Close()
	var list []Alert
	for rows.Next() {
		var a Alert
		var started, changed, recovered, heard, received, owed int64
		if err := rows.Scan(&a.ID, &a.Person, &a.Source, &a.EventID, &a.Language, &a.Severity, &a.State, &a.Title, &a.Body, &a.URL, &started, &changed, &recovered,
			&heard, &received, &a.Occurrence, &a.told, &a.sounded, &a.recoveryTold, &owed); err != nil {
			return nil, fmt.Errorf("读服务说的事: %w", err)
		}
		a.StartedAt, a.ChangedAt, a.RecoveredAt = fromMillis(started), fromMillis(changed), fromMillis(recovered)
		a.recoveryHeardAt, a.ReceivedAt, a.owedSince = fromMillis(heard), fromMillis(received), fromMillis(owed)
		list = append(list, a)
	}
	return list, rows.Err()
}

// within 在一个事务里做 work；work 出错就都不算。
func (s *Store) within(ctx context.Context, work func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// receive 把 person 的一次通知（整理过的）合进记着的那一件。
func (s *Store) receive(ctx context.Context, person string, notice Notice, now time.Time) (alert Alert, result Result, err error) {
	err = s.within(ctx, func(tx *sql.Tx) error {
		known, err := alerts(ctx, tx, `WHERE a.person = ? AND a.source = ? AND a.event_id = ?`, person, notice.Source, notice.EventID)
		if err != nil {
			return err
		}
		if len(known) > 0 {
			alert = known[0]
		}
		alert, result = alert.receive(notice, now)
		alert.Person = person
		if alert.ID == 0 {
			if err := makeRoom(ctx, tx, person, notice.Source); err != nil {
				return err
			}
		}
		alert.ID, err = save(ctx, tx, alert)
		return err
	})
	return alert, result, err
}

// makeRoom：一个来源记满了，去掉最久没来过的（恢复了的先去掉）。
func makeRoom(ctx context.Context, tx *sql.Tx, person, source string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM service_alerts WHERE id IN (SELECT id FROM service_alerts WHERE person = ?1 AND source = ?2
		ORDER BY `+stateFirstSQL+`, received_at, id LIMIT MAX(0, (SELECT COUNT(*) FROM service_alerts WHERE person = ?1 AND source = ?2) - ?3))`, person, source, maxPerSource-1)
	if err != nil {
		return fmt.Errorf("给新来的腾位置: %w", err)
	}
	return nil
}

func save(ctx context.Context, tx *sql.Tx, a Alert) (id int64, err error) {
	err = tx.QueryRowContext(ctx, `INSERT INTO service_alerts (person, source, event_id, language, severity, state, title, body, url, started_at, changed_at, recovered_at,
			recovery_heard_at, received_at, occurrence, told, sounded, recovery_told, owed_since) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (person, source, event_id) DO UPDATE SET language = excluded.language, severity = excluded.severity, state = excluded.state, title = excluded.title,
			body = excluded.body, url = excluded.url, started_at = excluded.started_at, changed_at = excluded.changed_at, recovered_at = excluded.recovered_at,
			recovery_heard_at = excluded.recovery_heard_at, received_at = excluded.received_at, occurrence = excluded.occurrence, told = excluded.told,
			sounded = excluded.sounded, recovery_told = excluded.recovery_told, owed_since = excluded.owed_since
		RETURNING id`, a.Person, a.Source, a.EventID, a.Language, a.Severity, a.State, a.Title, a.Body, a.URL, millis(a.StartedAt), millis(a.ChangedAt), millis(a.RecoveredAt),
		millis(a.recoveryHeardAt), millis(a.ReceivedAt), a.Occurrence, a.told, a.sounded, a.recoveryTold, millis(a.owedSince)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("存服务说的事: %w", err)
	}
	return id, nil
}

// message 是告诉他的一条。
type message struct {
	id     int64
	person string
	aloud  bool
}

// item 是一条里的一件：那时候要说的是哪种、说的是第几次出事；alert 是它现在的样子。
type item struct {
	alert      Alert
	occurrence int
	telling    string
}

// waiting 是还没告诉成的，早的在前。
func (s *Store) waiting(ctx context.Context) ([]message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, person, aloud FROM service_messages WHERE delivered_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("读要告诉他的: %w", err)
	}
	defer rows.Close()
	var list []message
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.id, &m.person, &m.aloud); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

// idle 是没有正在告诉他的那些（上一条还没有结果的先不看），可能还有话要告诉他：告诉过、好了、说过好了的不在里面。
func (s *Store) idle(ctx context.Context) ([]Alert, error) {
	return alerts(ctx, s.db, `WHERE (a.told = '' OR a.recovery_told = 0) AND NOT EXISTS (SELECT 1 FROM service_message_items i JOIN service_messages m ON m.id = i.message_id
		WHERE i.alert_id = a.id AND m.delivered_at IS NULL) ORDER BY a.id`)
}

// lastMessages 是每个人最近一条出声的、只放 App 的各是什么时候。
func (s *Store) lastMessages(ctx context.Context) (map[messageClass]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT person, aloud, MAX(created_at) FROM service_messages GROUP BY person, aloud`)
	if err != nil {
		return nil, fmt.Errorf("读上一条什么时候告诉的: %w", err)
	}
	defer rows.Close()
	last := map[messageClass]time.Time{}
	for rows.Next() {
		var class messageClass
		var at int64
		if err := rows.Scan(&class.person, &class.aloud, &at); err != nil {
			return nil, err
		}
		last[class] = fromMillis(at)
	}
	return last, rows.Err()
}

// messageClass 是谁的、出不出声：两种各隔各的时间。
type messageClass struct {
	person string
	aloud  bool
}

// form 存下要告诉他的一条，里面的几件记成告诉过了（一起成）。
func (s *Store) form(ctx context.Context, class messageClass, told []Alert, tellings []string, now time.Time) error {
	return s.within(ctx, func(tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO service_messages (person, aloud, created_at) VALUES (?, ?, ?) RETURNING id`, class.person, class.aloud, now.UnixMilli()).Scan(&id); err != nil {
			return fmt.Errorf("存要告诉他的: %w", err)
		}
		for i, alert := range told {
			level := toldMinor
			if alert.Severity.severe() || tellings[i] == tellRecovered {
				level = toldSevere
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO service_message_items (message_id, alert_id, occurrence, telling) VALUES (?, ?, ?, ?)`, id, alert.ID, alert.Occurrence, tellings[i]); err != nil {
				return fmt.Errorf("存要告诉他的: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE service_alerts SET told = ?, recovery_told = ? WHERE id = ?`, level, alert.State == StateRecovered, alert.ID); err != nil {
				return fmt.Errorf("记下说过了: %w", err)
			}
		}
		return nil
	})
}

// items 是一条里的几件，先听说的在前。
func (s *Store) items(ctx context.Context, messageID int64) ([]item, error) {
	list, err := alerts(ctx, s.db, `JOIN service_message_items i ON i.alert_id = a.id WHERE i.message_id = ? ORDER BY a.id`, messageID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT alert_id, occurrence, telling FROM service_message_items WHERE message_id = ?`, messageID)
	if err != nil {
		return nil, fmt.Errorf("读要告诉他的: %w", err)
	}
	defer rows.Close()
	about := map[int64]item{}
	for rows.Next() {
		var id int64
		var told item
		if err := rows.Scan(&id, &told.occurrence, &told.telling); err != nil {
			return nil, err
		}
		about[id] = told
	}
	items := make([]item, 0, len(list))
	for _, alert := range list {
		if told, ok := about[alert.ID]; ok {
			told.alert = alert
			items = append(items, told)
		}
	}
	return items, rows.Err()
}

// delivered 记下这一条告诉成了。sounded：家里出了声；passed 是说的时候写成「已经恢复了」的几件（哪一件、第几次）：恢复不用再说。
func (s *Store) delivered(ctx context.Context, messageID int64, sounded bool, passed []item, now time.Time) error {
	return s.within(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE service_messages SET delivered_at = ? WHERE id = ?`, now.UnixMilli(), messageID); err != nil {
			return err
		}
		if sounded {
			if _, err := tx.ExecContext(ctx, `UPDATE service_alerts SET sounded = 1 WHERE id IN (SELECT i.alert_id FROM service_message_items i WHERE i.message_id = ? AND i.telling != ?
				AND i.occurrence = service_alerts.occurrence)`, messageID, tellRecovered); err != nil {
				return err
			}
		}
		for _, told := range passed {
			if _, err := tx.ExecContext(ctx, `UPDATE service_alerts SET recovery_told = 1 WHERE id = ? AND occurrence = ? AND state = ?`, told.alert.ID, told.occurrence, StateRecovered); err != nil {
				return err
			}
		}
		return nil
	})
}

// Query 是要哪些：State 空 = 都要；Before 是上一页最后一件（零值 = 从头开始）。
type Query struct {
	State State
	// UrgentFirst：还没恢复的在前，严重的在最上面，同样轻重的最近有变化的在前（给人看的清单）；不设 = 只照最近有变化的排
	UrgentFirst bool
	Before      Cursor
	Limit       int
}

// Cursor 是翻到了哪一件。
type Cursor struct {
	Urgency   int // 见 urgencyOf；不照轻重排时用不到
	ChangedAt time.Time
	ID        int64
}

// CursorOf 是这一件的位置。
func CursorOf(a Alert) Cursor { return Cursor{Urgency: urgencyOf(a), ChangedAt: a.ChangedAt, ID: a.ID} }

// severities 从轻到重；MaxUrgency 是最急的。
var severities = []Severity{SeverityInfo, SeverityWarning, SeverityCritical}

// MaxUrgency 是 Cursor.Urgency 最大的值。
var MaxUrgency = len(severities)

// urgencyOf 是排在多前面：恢复了的是 0，还没恢复的照轻重从 1 起。urgencySQL 是同一条规则。
func urgencyOf(a Alert) int {
	if a.State != StateOpen {
		return 0
	}
	return slices.Index(severities, a.Severity) + 1
}

var urgencySQL = func() string {
	expression := `CASE WHEN a.state <> '` + string(StateOpen) + `' THEN 0`
	for i, severity := range severities {
		expression += fmt.Sprintf(` WHEN a.severity = '%s' THEN %d`, severity, i+1)
	}
	return `(` + expression + ` ELSE 0 END)`
}()

// Alerts 是 person 的几件，照 query 说的排。
func (s *Store) Alerts(ctx context.Context, person string, query Query) ([]Alert, error) {
	where, args := []string{`a.person = ?`}, []any{person}
	if query.State != "" {
		where, args = append(where, `a.state = ?`), append(args, query.State)
	}
	keys, after := []string{`a.changed_at`, `a.id`}, []any{millis(query.Before.ChangedAt), query.Before.ID}
	if query.UrgentFirst {
		keys, after = append([]string{urgencySQL}, keys...), append([]any{query.Before.Urgency}, after...)
	}
	if query.Before.ID != 0 {
		where, args = append(where, `(`+strings.Join(keys, `, `)+`) < (?`+strings.Repeat(`, ?`, len(keys)-1)+`)`), append(args, after...)
	}
	return alerts(ctx, s.db, `WHERE `+strings.Join(where, ` AND `)+` ORDER BY `+strings.Join(keys, ` DESC, `)+` DESC LIMIT ?`, append(args, query.Limit)...)
}

// Alert 是 person 的一件；没有的、不是他的是 ErrNotFound。
func (s *Store) Alert(ctx context.Context, person string, id int64) (Alert, error) {
	list, err := alerts(ctx, s.db, `WHERE a.person = ? AND a.id = ?`, person, id)
	if err == nil && len(list) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Alert{}, err
	}
	return list[0], nil
}

// clean 删掉放够了的。
func (s *Store) clean(ctx context.Context, now time.Time) error {
	_, errAlerts := s.db.ExecContext(ctx, `DELETE FROM service_alerts WHERE (state = ? AND received_at < ?) OR received_at < ?`, StateRecovered, now.Add(-KeepRecovered).UnixMilli(), now.Add(-KeepSilent).UnixMilli())
	_, errMessages := s.db.ExecContext(ctx, `DELETE FROM service_messages WHERE delivered_at < ?`, now.Add(-keepMessages).UnixMilli())
	return errors.Join(errAlerts, errMessages)
}

// ErasePerson 删掉这个人的（彻底删账号时用）。
func (s *Store) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, `DELETE FROM service_messages WHERE person = ?`, `DELETE FROM service_alerts WHERE person = ?`)
}
