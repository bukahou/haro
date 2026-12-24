package notes

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 搬过来的草稿（internal/memoryimport）：和记事在同一个库，点头那一下草稿变成记事、记一次改动，在同一个事务里。

// ImportState 是搬过来的一份到哪一步了；存进库里，也写进契约（MemoryImportState）。
type ImportState string

// 到哪一步了。
const (
	ImportSorting ImportState = "sorting"
	ImportReady   ImportState = "ready"
	ImportSaved   ImportState = "saved"
	ImportFailed  ImportState = "failed"
)

// ImportChoice 是存的时候这一条怎么办。
type ImportChoice string

// 怎么办。
const (
	ImportAdd     ImportChoice = "add"     // 记上
	ImportReplace ImportChoice = "replace" // 换掉已经记着的那条
	ImportSkip    ImportChoice = "skip"    // 不要
)

// ImportRelation 是和已经记着的、这一份里的哪一条的关系；空 = 都不沾。
type ImportRelation string

// 关系。
const (
	ImportDuplicate ImportRelation = "duplicate" // 说的是同一件事
	ImportRepeated  ImportRelation = "repeated"  // 和这一份里的另一条说的是同一件事
	ImportConflict  ImportRelation = "conflict"  // 说法不一样
)

// Import 是搬过来的一份。
type Import struct {
	ID, Person  string
	State       ImportState
	Problem     string // ImportFailed：为什么
	Comparing   bool   // 正在整理的：都整理完了，正在比对
	Done, Parts int    // 这一步分几段（比对的是几批）、做完几段
	Revision    int    // 草稿改过几次
	Compared    bool   // 和已经记着的比对过
	Unlisted    int    // 太多了、没列进来的几条
	Withheld    map[string]int
	Saved       int    // 存进去几条
	ChangeID    string // 存进去的是哪一次改动
	CreatedAt   time.Time
	Items       []ImportItem
}

// ImportItem 是草稿里的一条；Position 是它的编号。
type ImportItem struct {
	Position            int
	Text                string
	Topic               memorytopic.Topic
	Resident, Essential bool // 见 Note
	Choice              ImportChoice
	Relation            ImportRelation
	RelatedNote         int64 // 沾着的是哪条记事；0 = 是背景、他自己写的大段里的，或者这一份里的
	RelatedItem         int   // ImportRepeated：和这一份里的哪一条（Position）一样
	RelatedText         string
}

// ImportedNotes 是点头以后要存的：Add 新记的，Replace 换掉原来那条的（编号、记给谁照原来的），Demoted 给永远带着的腾地方的。
type ImportedNotes struct {
	ID       string
	Revision int
	Add      []NewNote
	Replace  []Note
	Demoted  []int64
}

// 搬过来的错误。
var (
	ErrImportNotFound = errors.New("没有这一份搬过来的")
	// ErrImportOpen：上一份还没了结，不能再开一份
	ErrImportOpen = errors.New("上一份搬过来的还没了结")
	// ErrImportChanged：草稿在别处又改过，或者已经不在等他点头了
	ErrImportChanged = errors.New("这一份草稿在别处改过了")
)

// ImportStore 存搬过来的草稿（SQLiteStore 实现）。after 是还算数的最早时间：在它或更早开始的已经过期，当成没有。
type ImportStore interface {
	// StartImport 开一份（正在整理）；还有没了结的（正在整理、等他点头）时 ErrImportOpen。没整理成的、过期的顺手删掉。
	StartImport(ctx context.Context, person, id string, parts int, after time.Time) (Import, error)
	// FindImport 取一份，连草稿；没有时 ErrImportNotFound。OpenImport 是这个人最近一份没存的（没有时为零值），不带草稿。
	FindImport(ctx context.Context, person, id string, after time.Time) (Import, error)
	OpenImport(ctx context.Context, person string, after time.Time) (Import, error)
	// ImportProgress 记下到了哪一步（comparing = 正在比对）、这一步 parts 段里做完几段；FinishImport 存下整理出来的草稿，等他点头；FailImport 记下没整理成。都只动正在整理的那份，不在了时 ErrImportNotFound。
	ImportProgress(ctx context.Context, id string, comparing bool, done, parts int) error
	FinishImport(ctx context.Context, finished Import) error
	FailImport(ctx context.Context, id, problem string) error
	// EditImportItem 改草稿里的一条（Text、Topic、Resident、Essential、Choice）；没有这一条、不在等他点头了时 ErrImportNotFound。
	EditImportItem(ctx context.Context, person, id string, item ImportItem) error
	DeleteImport(ctx context.Context, person, id string) error
	// ApplyImport 把草稿存成记事，算一次改动；Revision 对不上、已经不在等他点头了时 ErrImportChanged，什么都不动。
	ApplyImport(ctx context.Context, person string, imported ImportedNotes) error
	// FailUnfinishedImports 把 started（这次启动）以前的、还在整理的都记成没整理成（上次退出的时候还没整理完，原文没有留）。
	FailUnfinishedImports(ctx context.Context, problem string, started time.Time) (int64, error)
	// PurgeImports 删掉在 before 或更早开始的，连草稿。
	PurgeImports(ctx context.Context, before time.Time) (int64, error)
}

// deleteImports 删掉满足 where 的几份，连草稿。
func deleteImports(ctx context.Context, db sqliteschema.Querier, where string, args ...any) (int64, error) {
	if _, err := db.ExecContext(ctx, `DELETE FROM note_import_items WHERE import_id IN (SELECT id FROM note_imports WHERE `+where+`)`, args...); err != nil {
		return 0, fmt.Errorf("删搬过来的草稿: %w", err)
	}
	result, err := db.ExecContext(ctx, `DELETE FROM note_imports WHERE `+where, args...)
	if err != nil {
		return 0, fmt.Errorf("删搬过来的草稿: %w", err)
	}
	return result.RowsAffected()
}

// StartImport 实现 ImportStore。
func (s *SQLiteStore) StartImport(ctx context.Context, person, id string, parts int, after time.Time) (Import, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Import{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := deleteImports(ctx, tx, `person = ? AND (state = 'failed' OR created_at <= ?)`, person, after.Unix()); err != nil {
		return Import{}, err
	}
	var open bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM note_imports WHERE person = ? AND state IN ('sorting', 'ready'))`, person).Scan(&open); err != nil {
		return Import{}, fmt.Errorf("看有没有没了结的草稿: %w", err)
	}
	if open {
		return Import{}, ErrImportOpen
	}
	started := Import{ID: id, Person: person, State: ImportSorting, Parts: parts, CreatedAt: s.now().UTC().Truncate(time.Second)}
	if _, err := tx.ExecContext(ctx, `INSERT INTO note_imports (id, person, state, parts, created_at) VALUES (?, ?, ?, ?, ?)`, id, person, string(ImportSorting), parts,
		started.CreatedAt.Unix()); err != nil {
		return Import{}, fmt.Errorf("开一份搬过来的: %w", err)
	}
	return started, tx.Commit()
}

const importColumns = `id, person, state, problem, comparing, done, parts, revision, compared, unlisted, withheld, saved, change_id, created_at`

func importWhere(ctx context.Context, db sqliteschema.Querier, where string, args ...any) (Import, error) {
	var found Import
	var withheld string
	var created int64
	err := db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM note_imports WHERE `+where, args...).Scan(&found.ID, &found.Person, &found.State, &found.Problem, &found.Comparing, &found.Done,
		&found.Parts, &found.Revision, &found.Compared, &found.Unlisted, &withheld, &found.Saved, &found.ChangeID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Import{}, ErrImportNotFound
	}
	if err != nil {
		return Import{}, fmt.Errorf("读搬过来的草稿: %w", err)
	}
	if err := json.Unmarshal([]byte(withheld), &found.Withheld); err != nil {
		return Import{}, fmt.Errorf("读搬过来的草稿: %w", err)
	}
	found.CreatedAt = time.Unix(created, 0).UTC()
	return found, nil
}

// FindImport 实现 ImportStore。这一份和它的草稿在同一个事务里读：不会读到正好存完、草稿已经删了的一半。
func (s *SQLiteStore) FindImport(ctx context.Context, person, id string, after time.Time) (Import, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Import{}, err
	}
	defer func() { _ = tx.Rollback() }()
	found, err := importWhere(ctx, tx, `id = ? AND person = ? AND created_at > ?`, id, person, after.Unix())
	if err != nil {
		return Import{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT position, text, topic, resident, essential, choice, relation, related_note, related_item, related_text FROM note_import_items
		WHERE import_id = ? ORDER BY position`, id)
	if err != nil {
		return Import{}, fmt.Errorf("读搬过来的草稿: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item ImportItem
		var related, twin sql.NullInt64
		if err := rows.Scan(&item.Position, &item.Text, &item.Topic, &item.Resident, &item.Essential, &item.Choice, &item.Relation, &related, &twin, &item.RelatedText); err != nil {
			return Import{}, fmt.Errorf("读搬过来的草稿: %w", err)
		}
		item.RelatedNote, item.RelatedItem = related.Int64, int(twin.Int64)
		found.Items = append(found.Items, item)
	}
	return found, rows.Err()
}

// OpenImport 实现 ImportStore。
func (s *SQLiteStore) OpenImport(ctx context.Context, person string, after time.Time) (Import, error) {
	found, err := importWhere(ctx, s.db, `person = ? AND state <> 'saved' AND created_at > ? ORDER BY created_at DESC, id LIMIT 1`, person, after.Unix())
	if errors.Is(err, ErrImportNotFound) {
		return Import{}, nil
	}
	return found, err
}

// changeImport 改一份的状态；没改到（不在了、不是那个状态了）时 ErrImportNotFound。
func changeImport(ctx context.Context, db sqliteschema.Querier, query string, args ...any) error {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("改搬过来的草稿: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return cmp.Or(err, ErrImportNotFound)
	}
	return nil
}

// ImportProgress 实现 ImportStore。
func (s *SQLiteStore) ImportProgress(ctx context.Context, id string, comparing bool, done, parts int) error {
	return changeImport(ctx, s.db, `UPDATE note_imports SET comparing = ?, done = ?, parts = ? WHERE id = ? AND state = 'sorting'`, comparing, done, parts, id)
}

// FinishImport 实现 ImportStore。
func (s *SQLiteStore) FinishImport(ctx context.Context, finished Import) error {
	withheld, err := json.Marshal(finished.Withheld)
	if err != nil {
		return err
	}
	if finished.Withheld == nil {
		withheld = []byte("{}")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := changeImport(ctx, tx, `UPDATE note_imports SET state = 'ready', done = parts, compared = ?, unlisted = ?, withheld = ? WHERE id = ? AND state = 'sorting'`,
		finished.Compared, finished.Unlisted, string(withheld), finished.ID); err != nil {
		return err
	}
	for _, item := range finished.Items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_import_items (import_id, position, person, text, topic, resident, essential, choice, relation, related_note, related_item, related_text)
			SELECT id, ?, person, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM note_imports WHERE id = ?`, item.Position, item.Text, string(item.Topic), item.Resident, item.Essential, string(item.Choice),
			string(item.Relation), sql.NullInt64{Int64: item.RelatedNote, Valid: item.RelatedNote != 0}, sql.NullInt64{Int64: int64(item.RelatedItem), Valid: item.RelatedItem != 0}, item.RelatedText, finished.ID); err != nil {
			return fmt.Errorf("存搬过来的草稿: %w", err)
		}
	}
	return tx.Commit()
}

// FailImport 实现 ImportStore。
func (s *SQLiteStore) FailImport(ctx context.Context, id, problem string) error {
	return changeImport(ctx, s.db, `UPDATE note_imports SET state = 'failed', problem = ? WHERE id = ? AND state = 'sorting'`, problem, id)
}

// EditImportItem 实现 ImportStore。
func (s *SQLiteStore) EditImportItem(ctx context.Context, person, id string, item ImportItem) error {
	text := strings.TrimSpace(item.Text)
	if text == "" {
		return errors.New("内容为空")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := changeImport(ctx, tx, `UPDATE note_imports SET revision = revision + 1 WHERE id = ? AND person = ? AND state = 'ready'`, id, person); err != nil {
		return err
	}
	if err := changeImport(ctx, tx, `UPDATE note_import_items SET text = ?, topic = ?, resident = ?, essential = ?, choice = ? WHERE import_id = ? AND position = ?`,
		text, string(item.Topic), item.Resident, item.Essential, string(item.Choice), id, item.Position); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteImport 实现 ImportStore。
func (s *SQLiteStore) DeleteImport(ctx context.Context, person, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if deleted, err := deleteImports(ctx, tx, `id = ? AND person = ?`, id, person); err != nil || deleted == 0 {
		return cmp.Or(err, ErrImportNotFound)
	}
	return tx.Commit()
}

// FailUnfinishedImports 实现 ImportStore。
func (s *SQLiteStore) FailUnfinishedImports(ctx context.Context, problem string, started time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE note_imports SET state = 'failed', problem = ? WHERE state = 'sorting' AND created_at <= ?`, problem, started.Unix())
	if err != nil {
		return 0, fmt.Errorf("改搬过来的草稿: %w", err)
	}
	return result.RowsAffected()
}

// PurgeImports 实现 ImportStore。
func (s *SQLiteStore) PurgeImports(ctx context.Context, before time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	deleted, err := deleteImports(ctx, tx, `created_at <= ?`, before.Unix())
	if err != nil {
		return 0, err
	}
	return deleted, tx.Commit()
}

// importedNote 是点头存进来的那次改动里一起记下的（changes.About.Extra）。
type importedNote struct {
	Imported int `json:"imported"` // 几条
}

// ImportedInChange 是一次改动里搬过来了几条；不是搬过来的为 0。
func ImportedInChange(change changes.Change) int {
	var extra importedNote
	if change.Kind != changes.KindMemory || len(change.Extra) == 0 || json.Unmarshal(change.Extra, &extra) != nil {
		return 0
	}
	return extra.Imported
}

// ApplyImport 实现 ImportStore。
func (s *SQLiteStore) ApplyImport(ctx context.Context, person string, imported ImportedNotes) error {
	own, shared := s.owners(person)
	_, err := s.log.Do(ctx, func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) {
		about := aboutNote(person, person, changes.ActionCreated)
		if len(imported.Add) == 0 {
			about.Action = changes.ActionUpdated
		}
		about.Extra = importedNote{Imported: len(imported.Add) + len(imported.Replace)}
		changeID, err := recorder.ChangeID()
		if err != nil {
			return about, err
		}
		err = changeImport(ctx, tx, `UPDATE note_imports SET state = 'saved', saved = ?, change_id = ? WHERE id = ? AND person = ? AND state = 'ready' AND revision = ?`,
			len(imported.Add)+len(imported.Replace), changeID, imported.ID, person, imported.Revision)
		if errors.Is(err, ErrImportNotFound) {
			err = ErrImportChanged
		}
		if err != nil {
			return about, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM note_import_items WHERE import_id = ?`, imported.ID); err != nil {
			return about, fmt.Errorf("删搬过来的草稿: %w", err)
		}
		for _, note := range imported.Add {
			note.Source = SourceOwner
			added, err := s.insert(ctx, tx, note)
			if err != nil {
				return about, err
			}
			recorder.WatchNew(noteItem, itemID(added.ID))
		}
		for _, note := range imported.Replace { // 现在的内容是粘贴来的，不是原来那一轮说的
			if err := recorder.Watch(ctx, noteItem, itemID(note.ID)); err != nil {
				return about, err
			}
			if err := dropStaleVector(ctx, tx, note.ID, note.Content); err != nil {
				return about, err
			}
			result, err := tx.ExecContext(ctx, `UPDATE notes SET content = ?, source = ?, resident = ?, essential = ?, topic = ?,
				source_thread = NULL, source_at = NULL, updated_at = ? WHERE id = ? AND deleted_at IS NULL AND `+visible,
				note.Content, string(SourceOwner), note.Resident, note.Essential, string(note.Topic), s.now().Unix(), note.ID, own, shared)
			if err != nil {
				return about, err
			}
			if affected, err := result.RowsAffected(); err != nil || affected == 0 {
				return about, cmp.Or(err, ErrNotFound)
			}
		}
		return about, s.demote(ctx, tx, recorder, person, imported.Demoted)
	})
	return err
}
