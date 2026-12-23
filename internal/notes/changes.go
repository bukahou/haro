package notes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 记事的改动记录（internal/changes）：每次记、改、忘、恢复都记，和记事在同一个事务里。全家共用的那几条属于谁为空，做的人照写。

// noteItem 是改动记录里记事的名字（存进库里，不能改）。
const noteItem = "note"

// itemID 是一条记事在改动记录里的编号。
func itemID(id int64) string { return strconv.FormatInt(id, 10) }

func newChangeLog(store *SQLiteStore) *changes.Log {
	return changes.NewLog(store.db, store.now, []changes.Kind{changes.KindMemory}, changes.Register(noteItem, changes.Subject[noteState](noteSubject{store})))
}

// ChangeLog 实现 Repository。
func (s *SQLiteStore) ChangeLog() *changes.Log { return s.log }

func aboutNote(owner, actor string, action changes.Action) changes.About {
	return changes.About{Person: owner, Actor: actor, Kind: changes.KindMemory, Action: action}
}

// noteState 是一条记事的样子（改动记录里存的）。记的时间不会变，也写着：给主人看忘掉的那条时要用。
type noteState struct {
	Content   string `json:"content"`
	Source    Source `json:"source"`
	Resident  bool   `json:"resident,omitempty"`
	Essential bool   `json:"essential,omitempty"`
	Judged    bool   `json:"judged,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

// NoteInChange 把改动记录里的一个样子（changes.Item 的 Before、After、Current）还原成记事；state 为 nil（那时没有这一条）时 ErrNotFound。
func NoteInChange(change changes.Change, item changes.Item, state json.RawMessage) (Note, error) {
	if item.Type != noteItem || state == nil {
		return Note{}, ErrNotFound
	}
	id, err := strconv.ParseInt(item.ID, 10, 64)
	if err != nil {
		return Note{}, fmt.Errorf("改动记录里记事的编号 %q: %w", item.ID, err)
	}
	var stored noteState
	if err := json.Unmarshal(state, &stored); err != nil {
		return Note{}, fmt.Errorf("改动记录里的记事解不开: %w", err)
	}
	return Note{ID: id, Person: change.Person, Content: stored.Content, Source: stored.Source, Resident: stored.Resident,
		Essential: stored.Essential, Judged: stored.Judged, CreatedAt: time.Unix(stored.CreatedAt, 0).UTC()}, nil
}

// noteSubject 是记事这一种东西：现在什么样、写回去（changes.Subject）。
type noteSubject struct{ store *SQLiteStore }

func (noteSubject) Current(ctx context.Context, tx *sql.Tx, id string) (*noteState, error) {
	notes, err := queryNotes(ctx, tx, `SELECT `+noteColumns+` FROM notes WHERE id = ? AND deleted_at IS NULL`, id)
	if err != nil || len(notes) == 0 {
		return nil, err
	}
	note := notes[0]
	return &noteState{Content: note.Content, Source: note.Source, Resident: note.Resident, Essential: note.Essential, Judged: note.Judged,
		CreatedAt: note.CreatedAt.Unix()}, nil
}

// Check：彻底删了的、到期该彻底删了的写不回去；忘掉的最晚留到什么时候。
func (s noteSubject) Check(ctx context.Context, tx *sql.Tx, id string, target *noteState) (time.Time, error) {
	var deleted sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM notes WHERE id = ?`, id).Scan(&deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && target != nil && deleted.Valid && deleted.Int64 <= s.store.expiredBefore():
		return time.Time{}, changes.ErrExpired
	case err != nil || target == nil || !deleted.Valid || s.store.keep <= 0:
		return time.Time{}, err
	}
	return timeOf(deleted).Add(s.store.keep), nil
}

// Write 写回一个样子；内容变了的，按旧内容算的向量在同一个事务里删掉（后台按写回去的内容重算）。
func (s noteSubject) Write(ctx context.Context, tx *sql.Tx, id string, target *noteState) error {
	if target == nil {
		return changeOne(tx.ExecContext(ctx, `UPDATE notes SET deleted_at = ? WHERE id = ?`, s.store.now().Unix(), id))
	}
	if err := dropStaleVector(ctx, tx, id, target.Content); err != nil {
		return err
	}
	return changeOne(tx.ExecContext(ctx, `UPDATE notes SET content = ?, source = ?, resident = ?, essential = ?, updated_at = ?, deleted_at = NULL WHERE id = ?`,
		target.Content, string(target.Source), target.Resident, essentialColumn(target.Essential, target.Judged), s.store.now().Unix(), id))
}

// changeOne 核对正好改到了那一条；行已经彻底没了时是 changes.ErrExpired。
func changeOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err == nil && affected == 0 {
		return changes.ErrExpired
	}
	return err
}
