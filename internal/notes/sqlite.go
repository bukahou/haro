package notes

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/embedding"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// SQLiteStore 是 Repository 的 SQLite 实现。时间按 UTC 的 Unix 秒存（迁移 2），给人看时才换成本地时间；
// 记给谁、来源、常驻和向量表是迁移 3（记事并进记忆）。
type SQLiteStore struct {
	db        *sql.DB
	log       *changes.Log             // 改动记录，和记事在同一个库
	household func(person string) bool // 是不是管理员家的人（看得到全家共用的）；nil = 不分账号，都是
	kept      *retention.Window        // 忘掉的留多久（见 WithRetention）；nil = 一直留着
	now       func() time.Time
}

// Option 是打开记事库时的设置。
type Option func(*SQLiteStore)

// WithHousehold 告诉记事库哪些人是管理员家的：全家共用的（person 为空，分账号之前记的）只给他们看、只让他们改。
// 不设 = 不分账号，每个人都是。
func WithHousehold(household func(person string) bool) Option {
	return func(s *SQLiteStore) { s.household = household }
}

// WithRetention 告诉记事库忘掉的留多久再彻底删（Purge 的调用方也按它算）：改动记录据此写明最晚什么时候找得回来，过了的不给找回。
func WithRetention(kept *retention.Window) Option { return func(s *SQLiteStore) { s.kept = kept } }

// WithClock 换掉钟（测试用）。
func WithClock(now func() time.Time) Option { return func(s *SQLiteStore) { s.now = now } }

var _ Repository = (*SQLiteStore)(nil)

// 记事库的表结构由迁移文件管理（sqliteschema）；迁移 2 要逐条转换时间，用 Go 写（notes_migrations.go）。
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// OpenSQLite 打开（必要时创建目录和文件）SQLite 数据库，并把表结构升到最新。
func OpenSQLite(ctx context.Context, path string, options ...Option) (*SQLiteStore, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles,
		sqliteschema.Options{Migrate: []goose.ProviderOption{goose.WithGoMigrations(unixTimeMigration)}, Shared: []sqliteschema.Schema{changes.Schema, retention.Schema}})
	if err != nil {
		return nil, fmt.Errorf("打开记事本数据库 %s: %w", path, err)
	}
	store := &SQLiteStore{db: db, now: time.Now}
	for _, option := range options {
		option(store)
	}
	store.log = newChangeLog(store)
	return store, nil
}

// Owners 实现 Repository。
func (s *SQLiteStore) Owners(person string) []string {
	if s.household != nil && !s.household(person) {
		return []string{person}
	}
	return []string{person, ""}
}

// owners 是 visible 的两个参数：看不到全家共用的人，两个都是他自己。
func (s *SQLiteStore) owners(person string) (own, shared string) {
	owners := s.Owners(person)
	return owners[0], owners[len(owners)-1]
}

// Close 关闭数据库。
func (s *SQLiteStore) Close() error { return s.db.Close() }

// Save 记一条。
func (s *SQLiteStore) Save(ctx context.Context, note NewNote, demoted ...int64) (Note, error) {
	var saved Note
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (about changes.About, err error) {
		about = aboutNote(note.Person, note.Person, changes.ActionCreated)
		if saved, err = s.insert(ctx, tx, note); err != nil {
			return about, err
		}
		recorder.WatchNew(noteItem, itemID(saved.ID))
		return about, s.demote(ctx, tx, recorder, note.Person, demoted)
	})
	if err != nil {
		return Note{}, err
	}
	return saved, nil
}

// insert 在事务里加一条。
func (s *SQLiteStore) insert(ctx context.Context, tx *sql.Tx, note NewNote) (Note, error) {
	content := strings.TrimSpace(note.Content)
	switch {
	case content == "":
		return Note{}, errors.New("内容为空")
	case !note.Source.Valid():
		return Note{}, fmt.Errorf("不认得的来源 %q", note.Source)
	}
	saved := Note{Person: note.Person, Content: content, Source: note.Source, Resident: note.Resident, Essential: note.Essential, Judged: true,
		Topic: note.Topic, SaidIn: note.SaidIn, SaidAt: note.SaidAt.UTC().Truncate(time.Second), CreatedAt: s.now().UTC().Truncate(time.Second)}
	if note.Source == SourceOwner { // 他自己让记的，不用再看
		saved.SeenAt = saved.CreatedAt
	}
	saidIn, saidAt := saidColumns(note.SaidIn, note.SaidAt)
	result, err := tx.ExecContext(ctx, `INSERT INTO notes (content, created_at, person, source, resident, essential, topic, source_thread, source_at, seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, content, saved.CreatedAt.Unix(), note.Person, string(note.Source), note.Resident, note.Essential, string(note.Topic),
		saidIn, saidAt, unixOrNull(saved.SeenAt))
	if err != nil {
		return Note{}, err
	}
	saved.ID, err = result.LastInsertId()
	return saved, err
}

// demote 把 person 看得到的几条改成不常驻，记进同一次改动。
func (s *SQLiteStore) demote(ctx context.Context, tx *sql.Tx, recorder *changes.Recorder, person string, ids []int64) error {
	own, shared := s.owners(person)
	for _, id := range ids {
		if err := recorder.Watch(ctx, noteItem, itemID(id)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET resident = 0, updated_at = ? WHERE id = ? AND `+visible, s.now().Unix(), id, own, shared); err != nil {
			return err
		}
	}
	return nil
}

// Update 实现 Repository。
func (s *SQLiteStore) Update(ctx context.Context, person string, note Note, demoted ...int64) (Note, error) {
	content := strings.TrimSpace(note.Content)
	if content == "" {
		return Note{}, errors.New("内容为空")
	}
	own, shared := s.owners(person)
	var updated Note
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		if err := recorder.Watch(ctx, noteItem, itemID(note.ID)); err != nil {
			return changes.About{}, err
		}
		if err := dropStaleVector(ctx, tx, note.ID, content); err != nil {
			return changes.About{}, err
		}
		thread, at := saidColumns(note.SaidIn, note.SaidAt)
		notes, err := queryNotes(ctx, tx, `UPDATE notes SET content = ?, source = ?, resident = ?, essential = ?, source_thread = ?, source_at = ?, updated_at = ?
			WHERE id = ? AND deleted_at IS NULL AND `+visible+` RETURNING `+noteColumns, content, string(note.Source), note.Resident, essentialColumn(note.Essential, note.Judged),
			thread, at, s.now().Unix(), note.ID, own, shared)
		switch {
		case err != nil:
			return changes.About{}, err
		case len(notes) == 0:
			return changes.About{}, ErrNotFound
		}
		updated = notes[0]
		return aboutNote(updated.Person, person, changes.ActionUpdated), s.demote(ctx, tx, recorder, person, demoted)
	})
	if err != nil {
		return Note{}, err
	}
	return updated, nil
}

// dropStaleVector 在要把这一条改成 content 的事务里，去掉按旧内容算的向量（内容没变的留着）。
func dropStaleVector(ctx context.Context, tx *sql.Tx, id any, content string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM note_vectors WHERE note_id IN (SELECT id FROM notes WHERE id = ? AND content != ?)`, id, content)
	return err
}

// essentialColumn 是 essential 那一列的值：没标过的是 NULL。
func essentialColumn(essential, judged bool) sql.NullBool {
	return sql.NullBool{Bool: essential, Valid: judged}
}

// noteColumns 是读一条记事的列（query 按这个顺序读）。
const noteColumns = `id, content, created_at, updated_at, deleted_at, person, source, resident, essential, topic, source_thread, source_at, seen_at`

// unixOrNull 是存成 Unix 秒的时间；零值是 NULL。
func unixOrNull(at time.Time) sql.NullInt64 {
	return sql.NullInt64{Int64: at.Unix(), Valid: !at.IsZero()}
}

// saidColumns 是 source_thread、source_at 两列的值：不知道是哪一轮说的都是 NULL。
func saidColumns(thread string, at time.Time) (sql.NullString, sql.NullInt64) {
	return sql.NullString{String: thread, Valid: !at.IsZero()}, unixOrNull(at)
}

func timeOf(at sql.NullInt64) time.Time {
	if !at.Valid {
		return time.Time{}
	}
	return time.Unix(at.Int64, 0).UTC()
}

// visible 是「这个人能看到的」条件（两个参数：owners(person)）。
const visible = `person IN (?, ?)`

// List 返回这个人能看到的最近 limit 条（没删掉的，新的在前）和一共有几条；before 不为 0 时从编号为 before 的那条之后接着
// 往前（按同一个顺序：建的时间、编号）。
func (s *SQLiteStore) List(ctx context.Context, person string, before int64, limit int) ([]Note, int, error) {
	own, shared := s.owners(person)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE deleted_at IS NULL AND `+visible, own, shared).
		Scan(&total); err != nil {
		return nil, 0, err
	}
	query := `SELECT ` + noteColumns + ` FROM notes WHERE deleted_at IS NULL AND ` + visible
	args := []any{own, shared}
	if before > 0 {
		query += ` AND (created_at, id) < (SELECT created_at, id FROM notes WHERE id = ?)`
		args = append(args, before)
	}
	notes, err := s.query(ctx, query+` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, limit)...)
	return notes, total, err
}

// Search 返回这个人能看到的、内容里含有 text 的 limit 条（没删掉的，新的在前）。
func (s *SQLiteStore) Search(ctx context.Context, person, text string, limit int) ([]Note, error) {
	own, shared := s.owners(person)
	return s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE deleted_at IS NULL AND `+visible+`
		AND content LIKE ? ESCAPE '\' ORDER BY created_at DESC, id DESC LIMIT ?`, own, shared, sqliteschema.ContainsPattern(text), limit)
}

// Deleted 返回这个人能看到的、最近删掉的 limit 条。
func (s *SQLiteStore) Deleted(ctx context.Context, person string, limit int) ([]Note, error) {
	own, shared := s.owners(person)
	return s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE deleted_at IS NOT NULL AND `+visible+`
		ORDER BY deleted_at DESC, id DESC LIMIT ?`, own, shared, limit)
}

// Resident 返回这个人能看到的常驻记事（没删掉的，新的在前），最多 limit 条。
func (s *SQLiteStore) Resident(ctx context.Context, person string, limit int) ([]Note, error) {
	own, shared := s.owners(person)
	return s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE deleted_at IS NULL AND resident = 1 AND `+visible+`
		ORDER BY created_at DESC, id DESC LIMIT ?`, own, shared, limit)
}

// Get 按编号取这个人能看到的几条（删掉的也给），按 ids 的顺序；没有的编号不出现。
func (s *SQLiteStore) Get(ctx context.Context, person string, ids []int64) ([]Note, error) {
	own, shared := s.owners(person)
	byID := map[int64]Note{}
	for _, id := range ids {
		found, err := s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE id = ? AND `+visible, id, own, shared)
		if err != nil {
			return nil, err
		}
		for _, note := range found {
			byID[note.ID] = note
		}
	}
	var notes []Note
	for _, id := range ids {
		if note, ok := byID[id]; ok {
			notes = append(notes, note)
			delete(byID, id)
		}
	}
	return notes, nil
}

// Delete 软删除一条：只打标记，数据还在，可以恢复。
func (s *SQLiteStore) Delete(ctx context.Context, person string, id int64) (Note, error) {
	return s.mark(ctx, person, id, changes.ActionDeleted, `deleted_at IS NULL`, sql.NullInt64{Int64: s.now().Unix(), Valid: true})
}

// Restore 恢复一条删掉的；到期该彻底删了的（还没清到）当成没有。
func (s *SQLiteStore) Restore(ctx context.Context, person string, id int64) (Note, error) {
	return s.mark(ctx, person, id, changes.ActionRestored, fmt.Sprintf(`deleted_at > %d`, s.kept.ExpiredBefore().Unix()), sql.NullInt64{})
}

// mark 把这个人能看到的、满足 state 的那一条的 deleted_at 改成 deletedAt，和改动记录一起提交，交回改完的那一条；
// 没有这样的一条时返回 ErrNotFound。出错就是出错（交回原来的错误，什么都没改），不会把它说成「没有这一条」。
func (s *SQLiteStore) mark(ctx context.Context, person string, id int64, action changes.Action, state string, deletedAt sql.NullInt64) (Note, error) {
	own, shared := s.owners(person)
	var marked Note
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		if err := recorder.Watch(ctx, noteItem, itemID(id)); err != nil {
			return changes.About{}, err
		}
		notes, err := queryNotes(ctx, tx, `UPDATE notes SET deleted_at = ? WHERE id = ? AND `+visible+` AND `+state+
			` RETURNING `+noteColumns, deletedAt, id, own, shared)
		switch {
		case err != nil:
			return changes.About{}, err
		case len(notes) == 0:
			return changes.About{}, ErrNotFound
		}
		marked = notes[0]
		return aboutNote(marked.Person, person, action), nil
	})
	if err != nil {
		return Note{}, err
	}
	return marked, nil
}

// combinedNote 是合起来的那次改动里一起记下的（changes.About.Extra）。
type combinedNote struct {
	Combined bool `json:"combined"`
}

// CombinedInChange 判断一次改动是不是 haro 把说同一件事的几条合起来了。
func CombinedInChange(change changes.Change) bool {
	var extra combinedNote
	return change.Kind == changes.KindMemory && len(change.Extra) > 0 && json.Unmarshal(change.Extra, &extra) == nil && extra.Combined
}

// Combine 实现 Repository。
func (s *SQLiteStore) Combine(ctx context.Context, person string, into Note, content string, dropped []Note) (Note, error) {
	if content = strings.TrimSpace(content); content == "" {
		return Note{}, errors.New("内容为空")
	}
	var combined Note
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		about := aboutNote(person, person, changes.ActionUpdated)
		about.Extra = combinedNote{Combined: true}
		now := s.now().Unix()
		const unchanged = ` WHERE id = ? AND person = ? AND content = ? AND deleted_at IS NULL`
		if err := recorder.Watch(ctx, noteItem, itemID(into.ID)); err != nil {
			return about, err
		}
		if err := dropStaleVector(ctx, tx, into.ID, content); err != nil {
			return about, err
		}
		found, err := queryNotes(ctx, tx, `UPDATE notes SET content = ?, updated_at = ?`+unchanged+` RETURNING `+noteColumns, content, now, into.ID, person, into.Content)
		if err != nil {
			return about, err
		}
		if len(found) == 0 {
			return about, ErrNotFound
		}
		combined = found[0]
		for _, note := range dropped {
			if err := recorder.Watch(ctx, noteItem, itemID(note.ID)); err != nil {
				return about, err
			}
			result, err := tx.ExecContext(ctx, `UPDATE notes SET deleted_at = ?`+unchanged, now, note.ID, person, note.Content)
			if err != nil {
				return about, err
			}
			if affected, err := result.RowsAffected(); err != nil || affected == 0 {
				return about, cmp.Or(err, ErrNotFound)
			}
		}
		return about, nil
	})
	if err != nil {
		return Note{}, err
	}
	return combined, nil
}

// SetTopic 实现 Repository。
func (s *SQLiteStore) SetTopic(ctx context.Context, person string, id int64, topic memorytopic.Topic) error {
	own, shared := s.owners(person)
	result, err := s.db.ExecContext(ctx, `UPDATE notes SET topic = ? WHERE id = ? AND deleted_at IS NULL AND `+visible, topic, id, own, shared)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return cmp.Or(err, ErrNotFound)
	}
	return nil
}

// Untopiced 实现 Repository。全家共用的由管理员家的人补（花费算他的）。
func (s *SQLiteStore) Untopiced(ctx context.Context, person string, limit int) ([]Note, error) {
	own, shared := s.owners(person)
	return s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE deleted_at IS NULL AND topic = '' AND `+visible+` ORDER BY created_at DESC, id DESC LIMIT ?`, own, shared, limit)
}

// FillTopic 实现 Repository。
func (s *SQLiteStore) FillTopic(ctx context.Context, person string, id int64, topic memorytopic.Topic) error {
	own, shared := s.owners(person)
	_, err := s.db.ExecContext(ctx, `UPDATE notes SET topic = ? WHERE id = ? AND topic = '' AND `+visible, topic, id, own, shared)
	return err
}

// unseen 是模型自己记的、主人还没看过的。
const unseen = `source = 'model' AND seen_at IS NULL`

// NewByModel 实现 Repository。
func (s *SQLiteStore) NewByModel(ctx context.Context, person string, since time.Time, limit int) ([]Note, error) {
	own, shared := s.owners(person)
	return s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE deleted_at IS NULL AND `+visible+` AND (`+unseen+` OR source = 'model' AND created_at >= ?)
		ORDER BY created_at DESC, id DESC LIMIT ?`, own, shared, since.Unix(), limit)
}

// Unseen 实现 Repository。
func (s *SQLiteStore) Unseen(ctx context.Context, person string) (count int, err error) {
	own, shared := s.owners(person)
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE deleted_at IS NULL AND `+visible+` AND `+unseen, own, shared).Scan(&count)
	return count, err
}

// MarkSeen 实现 Repository。
func (s *SQLiteStore) MarkSeen(ctx context.Context, person string, ids []int64) error {
	own, shared := s.owners(person)
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE notes SET seen_at = ? WHERE seen_at IS NULL AND id IN (SELECT value FROM json_each(?)) AND `+visible, s.now().Unix(), string(list), own, shared)
	return err
}

// SaidIn 实现 Repository。
func (s *SQLiteStore) SaidIn(ctx context.Context, person, thread string, at []time.Time) ([]Note, error) {
	seconds := make([]int64, 0, len(at))
	for _, moment := range at {
		seconds = append(seconds, moment.Unix())
	}
	list, err := json.Marshal(seconds)
	if err != nil {
		return nil, err
	}
	return s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE deleted_at IS NULL AND person = ? AND source_thread = ? AND source_at IN (SELECT value FROM json_each(?))
		ORDER BY id`, person, thread, string(list))
}

// Tidied 实现 Repository。
func (s *SQLiteStore) Tidied(ctx context.Context, person string) (digest string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT digest FROM note_tidies WHERE person = ?`, person).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return digest, err
}

// SetTidied 实现 Repository。
func (s *SQLiteStore) SetTidied(ctx context.Context, person, digest string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO note_tidies (person, digest, at) VALUES (?, ?, ?) ON CONFLICT (person) DO UPDATE SET digest = excluded.digest, at = excluded.at`,
		person, digest, s.now().Unix())
	return err
}

// WrittenIn 实现 Repository。
func (s *SQLiteStore) WrittenIn(ctx context.Context, person, thread string) (found bool, err error) {
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM notes WHERE person = ? AND source_thread = ?)`, person, thread).Scan(&found); err != nil {
		return false, fmt.Errorf("找从一条对话记下的: %w", err)
	}
	return found, nil
}

// People 实现 Repository。
func (s *SQLiteStore) People(ctx context.Context) ([]string, error) {
	return sqliteschema.Strings(ctx, s.db, `SELECT DISTINCT person FROM notes WHERE person <> '' ORDER BY person`)
}

// Purge 实现 Repository。
func (s *SQLiteStore) Purge(ctx context.Context, before time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM note_vectors WHERE note_id IN (SELECT id FROM notes WHERE deleted_at <= ?)`, before.Unix()); err != nil {
		return 0, fmt.Errorf("彻底删忘掉的: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM notes WHERE deleted_at <= ?`, before.Unix()) // 没忘掉的是 NULL，比不出来，不会删
	if err != nil {
		return 0, fmt.Errorf("彻底删忘掉的: %w", err)
	}
	purged, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := changes.ClearGone(ctx, tx, noteItem, "notes"); err != nil {
		return 0, err
	}
	return purged, tx.Commit()
}

// Full 实现 Repository。
func (s *SQLiteStore) Full(ctx context.Context, before time.Time) (retention.Full, error) {
	return retention.CountFull(ctx, s.db, "notes", "deleted_at", before)
}

// WaitedToPurge 实现 retention.Place。
func (s *SQLiteStore) WaitedToPurge(ctx context.Context, now time.Time) (time.Duration, error) {
	return retention.WaitedIn(ctx, s.db, now)
}

// Unindexed 返回还没有这个模型的向量的记事（没删掉的，旧的在前），最多 limit 条。
func (s *SQLiteStore) Unindexed(ctx context.Context, model string, limit int) ([]Note, error) {
	return s.query(ctx, `SELECT `+noteColumns+` FROM notes WHERE deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM note_vectors v WHERE v.note_id = notes.id AND v.model = ?)
		ORDER BY id LIMIT ?`, model, limit)
}

// SaveVector 实现 Repository。
func (s *SQLiteStore) SaveVector(ctx context.Context, indexed Note, model string, vector []float32) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO note_vectors (note_id, model, vector)
		SELECT id, ?, ? FROM notes WHERE id = ? AND content = ? AND deleted_at IS NULL
		ON CONFLICT (note_id) DO UPDATE SET model = excluded.model, vector = excluded.vector`, model, embedding.EncodeVector(vector), indexed.ID, indexed.Content)
	if err != nil {
		return false, err
	}
	saved, err := result.RowsAffected()
	return saved > 0, err
}

// Vectors 返回没删掉的记事里这个模型的全部向量。
func (s *SQLiteStore) Vectors(ctx context.Context, model string) ([]NoteVector, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT n.id, n.person, v.vector FROM notes n JOIN note_vectors v ON v.note_id = n.id
		WHERE n.deleted_at IS NULL AND v.model = ? ORDER BY n.id`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var vectors []NoteVector
	for rows.Next() {
		var item NoteVector
		var data []byte
		if err := rows.Scan(&item.ID, &item.Person, &data); err != nil {
			return nil, err
		}
		if item.Vector, err = embedding.DecodeVector(data); err != nil {
			return nil, fmt.Errorf("记事 %d 的向量: %w", item.ID, err)
		}
		vectors = append(vectors, item)
	}
	return vectors, rows.Err()
}

// Vector 返回一条记事这个模型的向量（删掉的也给）；没有时为 nil。
func (s *SQLiteStore) Vector(ctx context.Context, id int64, model string) ([]float32, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT vector FROM note_vectors WHERE note_id = ? AND model = ?`, id, model).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return embedding.DecodeVector(data)
}

func (s *SQLiteStore) query(ctx context.Context, sqlText string, args ...any) ([]Note, error) {
	return queryNotes(ctx, s.db, sqlText, args...)
}

func queryNotes(ctx context.Context, db sqliteschema.Querier, sqlText string, args ...any) ([]Note, error) {
	rows, err := db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []Note
	for rows.Next() {
		var note Note
		var created int64
		var updated, deleted, said, seen sql.NullInt64
		var essential sql.NullBool
		var thread sql.NullString
		if err := rows.Scan(&note.ID, &note.Content, &created, &updated, &deleted, &note.Person, &note.Source, &note.Resident, &essential, &note.Topic, &thread, &said,
			&seen); err != nil {
			return nil, err
		}
		note.Essential, note.Judged = essential.Bool, essential.Valid
		note.UpdatedAt, note.DeletedAt, note.SaidAt, note.SeenAt = timeOf(updated), timeOf(deleted), timeOf(said), timeOf(seen)
		note.SaidIn, note.CreatedAt = thread.String, time.Unix(created, 0).UTC()
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

// ErasePerson 实现 Repository。
func (s *SQLiteStore) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, append([]string{
		`DELETE FROM note_vectors WHERE note_id IN (SELECT id FROM notes WHERE person = ?)`,
		`DELETE FROM notes WHERE person = ?`, `DELETE FROM note_tidies WHERE person = ?`,
		`DELETE FROM note_import_items WHERE person = ?`, `DELETE FROM note_imports WHERE person = ?`}, changes.EraseStatements...)...)
}
