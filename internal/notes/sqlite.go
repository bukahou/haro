package notes

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/embedding"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// SQLiteStore 是 Repository 的 SQLite 实现。时间按 UTC 的 Unix 秒存（迁移 2），给人看时才换成本地时间；
// 记给谁、来源、常驻和向量表是迁移 3（记事并进记忆）。
type SQLiteStore struct {
	db        *sql.DB
	log       *changes.Log             // 改动记录，和记事在同一个库
	household func(person string) bool // 是不是管理员家的人（看得到全家共用的）；nil = 不分账号，都是
}

// Option 是打开记事库时的设置。
type Option func(*SQLiteStore)

// WithHousehold 告诉记事库哪些人是管理员家的：全家共用的（person 为空，分账号之前记的）只给他们看、只让他们改。
// 不设 = 不分账号，每个人都是。
func WithHousehold(household func(person string) bool) Option {
	return func(s *SQLiteStore) { s.household = household }
}

var _ Repository = (*SQLiteStore)(nil)

// 记事库的表结构由迁移文件管理（sqliteschema）；迁移 2 要逐条转换时间，用 Go 写（notes_migrations.go）。
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// OpenSQLite 打开（必要时创建目录和文件）SQLite 数据库，并把表结构升到最新。
func OpenSQLite(ctx context.Context, path string, options ...Option) (*SQLiteStore, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles,
		sqliteschema.Options{Migrate: []goose.ProviderOption{goose.WithGoMigrations(unixTimeMigration)}, Shared: []sqliteschema.Schema{changes.Schema}})
	if err != nil {
		return nil, fmt.Errorf("打开记事本数据库 %s: %w", path, err)
	}
	store := &SQLiteStore{db: db, log: newChangeLog(db)}
	for _, option := range options {
		option(store)
	}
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
	content := strings.TrimSpace(note.Content)
	switch {
	case content == "":
		return Note{}, errors.New("内容为空")
	case !note.Source.Valid():
		return Note{}, fmt.Errorf("不认得的来源 %q", note.Source)
	}
	saved := Note{Person: note.Person, Content: content, Source: note.Source, Resident: note.Resident, Essential: note.Essential, Judged: true,
		CreatedAt: time.Now().UTC().Truncate(time.Second)}
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		about := aboutNote(note.Person, note.Person, changes.ActionCreated)
		result, err := tx.ExecContext(ctx, `INSERT INTO notes (content, created_at, person, source, resident, essential) VALUES (?, ?, ?, ?, ?, ?)`,
			content, saved.CreatedAt.Unix(), note.Person, string(note.Source), note.Resident, note.Essential)
		if err != nil {
			return about, err
		}
		if saved.ID, err = result.LastInsertId(); err != nil {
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

// demote 把 person 看得到的几条改成不常驻，记进同一次改动。
func (s *SQLiteStore) demote(ctx context.Context, tx *sql.Tx, recorder *changes.Recorder, person string, ids []int64) error {
	own, shared := s.owners(person)
	for _, id := range ids {
		if err := recorder.Watch(ctx, noteItem, itemID(id)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notes SET resident = 0, updated_at = ? WHERE id = ? AND `+visible, time.Now().Unix(), id, own, shared); err != nil {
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
		notes, err := queryNotes(ctx, tx, `UPDATE notes SET content = ?, resident = ?, essential = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL AND `+visible+
			` RETURNING `+noteColumns, content, note.Resident, essentialColumn(note.Essential, note.Judged), time.Now().Unix(), note.ID, own, shared)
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
const noteColumns = `id, content, created_at, updated_at, deleted_at, person, source, resident, essential`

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
	return s.mark(ctx, person, id, changes.ActionDeleted, `deleted_at IS NULL`, sql.NullInt64{Int64: time.Now().Unix(), Valid: true})
}

// Restore 恢复一条删掉的。
func (s *SQLiteStore) Restore(ctx context.Context, person string, id int64) (Note, error) {
	return s.mark(ctx, person, id, changes.ActionRestored, `deleted_at IS NOT NULL`, sql.NullInt64{})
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
		var updated, deleted sql.NullInt64
		var essential sql.NullBool
		var source string
		if err := rows.Scan(&note.ID, &note.Content, &created, &updated, &deleted, &note.Person, &source, &note.Resident, &essential); err != nil {
			return nil, err
		}
		note.Essential, note.Judged = essential.Bool, essential.Valid
		if updated.Valid {
			note.UpdatedAt = time.Unix(updated.Int64, 0).UTC()
		}
		note.Source = Source(source)
		note.CreatedAt = time.Unix(created, 0).UTC()
		if deleted.Valid {
			note.DeletedAt = time.Unix(deleted.Int64, 0).UTC()
		}
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

// ErasePerson 实现 Repository。
func (s *SQLiteStore) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, append([]string{
		`DELETE FROM note_vectors WHERE note_id IN (SELECT id FROM notes WHERE person = ?)`,
		`DELETE FROM notes WHERE person = ?`}, changes.EraseStatements...)...)
}
