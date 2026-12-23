package notes

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/sqliteschema"
)

func viewerOf(store *SQLiteStore, person string) changes.Viewer {
	return changes.Viewer{Actor: person, Owners: store.Owners(person)}
}

// contents 是 person 现在记着的内容（新的在前）。
func contents(t *testing.T, store *SQLiteStore, person string) []string {
	t.Helper()
	list, _, err := store.List(t.Context(), person, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, note := range list {
		out = append(out, note.Content)
	}
	return out
}

// 记、改、忘、恢复都记下，撤得了、找得回来；删掉的那条从记录里还原得出原来的内容。
func TestUndoNoteChanges(t *testing.T) {
	store := openTestStore(t)
	log := store.ChangeLog()
	latest := func() changes.Change {
		t.Helper()
		list, err := log.List(t.Context(), viewerOf(store, "主人"), changes.Query{Limit: 1})
		if err != nil || len(list) != 1 {
			t.Fatalf("%d 条 %v", len(list), err)
		}
		return list[0]
	}
	check := func(what string, action changes.Action, after, undone []string) {
		t.Helper()
		change := latest()
		if change.Kind != changes.KindMemory || change.Action != action || change.Person != "主人" || change.Actor != "主人" {
			t.Errorf("%s 记成了 %+v", what, change)
		}
		if _, err := log.Undo(t.Context(), viewerOf(store, "主人"), change.ID); err != nil {
			t.Fatalf("撤销%s：%v", what, err)
		}
		if got := contents(t, store, "主人"); !slices.Equal(got, undone) {
			t.Errorf("撤销%s：%v，应为 %v", what, got, undone)
		}
		if _, err := log.Redo(t.Context(), viewerOf(store, "主人"), change.ID); err != nil {
			t.Fatalf("找回%s：%v", what, err)
		}
		if got := contents(t, store, "主人"); !slices.Equal(got, after) {
			t.Errorf("找回%s：%v，应为 %v", what, got, after)
		}
	}
	note, err := store.Save(t.Context(), NewNote{Person: "主人", Content: "不吃牛肉", Source: SourceModel, Resident: true})
	if err != nil {
		t.Fatal(err)
	}
	check("记住", changes.ActionCreated, []string{"不吃牛肉"}, nil)
	if _, err := store.SaveVector(t.Context(), note, "m", []float32{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Delete(t.Context(), "主人", note.ID); err != nil {
		t.Fatal(err)
	}
	change := latest()
	if forgotten, err := NoteInChange(change, change.Items[0], change.Items[0].Before); err != nil || forgotten != (Note{ID: note.ID, Person: "主人",
		Content: "不吃牛肉", Source: SourceModel, Resident: true, Judged: true, CreatedAt: note.CreatedAt}) {
		t.Errorf("忘掉的那条：%+v %v", forgotten, err)
	}
	if _, err := NoteInChange(change, change.Items[0], change.Items[0].After); !errors.Is(err, ErrNotFound) {
		t.Errorf("忘掉以后没有这一条：%v", err)
	}
	check("忘掉", changes.ActionDeleted, nil, []string{"不吃牛肉"})
	if _, err := store.Restore(t.Context(), "主人", note.ID); err != nil {
		t.Fatal(err)
	}
	check("恢复", changes.ActionRestored, []string{"不吃牛肉"}, nil)
	if vector, err := store.Vector(t.Context(), note.ID, "m"); err != nil || vector == nil {
		t.Errorf("内容没变，向量留着不用重算：%v %v", vector, err)
	}
	if _, err := log.Do(t.Context(), func(tx *sql.Tx, recorder *changes.Recorder) (changes.About, error) { // 改内容
		if err := recorder.Watch(t.Context(), noteItem, itemID(note.ID)); err != nil {
			return changes.About{}, err
		}
		_, err := tx.Exec(`UPDATE notes SET content = '什么肉都吃' WHERE id = ?`, note.ID)
		return aboutNote("主人", "主人", changes.ActionUpdated), err
	}); err != nil {
		t.Fatal(err)
	}
	check("修改", changes.ActionUpdated, []string{"什么肉都吃"}, []string{"不吃牛肉"})
	if vector, err := store.Vector(t.Context(), note.ID, "m"); err != nil || vector != nil {
		t.Errorf("内容变了，按旧内容算的向量要删掉：%v %v", vector, err)
	}
}

// 全家共用的：管理员家里谁都看得到、撤得了，记下是谁做的；别的账号看不到、撤不了。彻底删一个账号时他自己的一起删，共用的留着。
func TestSharedNoteChanges(t *testing.T) {
	store := openTestStore(t)
	store.household = func(person string) bool { return !strings.HasPrefix(person, "account:") }
	shared, err := store.Save(t.Context(), NewNote{Content: "垃圾周三扔", Source: SourceOwner})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(t.Context(), NewNote{Person: "account:b", Content: "B 的秘密", Source: SourceOwner}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Delete(t.Context(), "主人", shared.ID); err != nil {
		t.Fatal(err)
	}
	log := store.ChangeLog()
	mine, err := log.List(t.Context(), viewerOf(store, "老大"), changes.Query{Limit: 10})
	if err != nil || len(mine) != 2 || mine[0].Person != "" || mine[0].Actor != "主人" {
		t.Fatalf("家里别的人看：%+v %v", mine, err)
	}
	theirs, err := log.List(t.Context(), viewerOf(store, "account:b"), changes.Query{Limit: 10})
	if err != nil || len(theirs) != 1 || theirs[0].Person != "account:b" {
		t.Errorf("别的账号只看得到自己的：%+v %v", theirs, err)
	}
	if _, err := log.Undo(t.Context(), viewerOf(store, "account:b"), mine[0].ID); !errors.Is(err, changes.ErrNotFound) {
		t.Errorf("别的账号撤：%v", err)
	}
	if _, err := log.Undo(t.Context(), viewerOf(store, "老大"), mine[0].ID); err != nil {
		t.Errorf("家里别的人撤：%v", err)
	}
	if got := contents(t, store, "主人"); !slices.Equal(got, []string{"垃圾周三扔"}) {
		t.Errorf("撤回来了：%v", got)
	}
	if err := store.ErasePerson(t.Context(), "account:b"); err != nil {
		t.Fatal(err)
	}
	left, err := sqliteschema.Strings(t.Context(), store.db, `SELECT COALESCE(before_state, '') || COALESCE(after_state, '') FROM change_items`)
	if err != nil || len(left) != 3 || slices.ContainsFunc(left, func(state string) bool { return strings.Contains(state, "秘密") }) {
		t.Errorf("剩下的改动记录：%v %v", left, err)
	}
}

// 以前的库（没有改动记录的表）打开以后：原来记的都在，忘掉一条能撤；旧程序的写法照样写得进去（退回旧版用）。
func TestUpgradeAddsChangeLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	store, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DROP TABLE change_items; DROP TABLE changes; DROP TABLE goose_db_version_changes;
		INSERT INTO notes (content, created_at, person, source, resident) VALUES ('车停在 C3', 1795000000, '主人', 'owner', 0);
		INSERT INTO notes (content, created_at, deleted_at) VALUES ('旧的一条', 1795000000, 1795000001);`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if store, err = OpenSQLite(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := contents(t, store, "主人"); !slices.Equal(got, []string{"车停在 C3"}) {
		t.Errorf("原来记的：%v", got)
	}
	if _, err := store.Delete(t.Context(), "主人", 1); err != nil {
		t.Fatal(err)
	}
	list, err := store.ChangeLog().List(t.Context(), viewerOf(store, "主人"), changes.Query{Limit: 10})
	if err != nil || len(list) != 1 {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := store.ChangeLog().Undo(t.Context(), viewerOf(store, "主人"), list[0].ID); err != nil {
		t.Error(err)
	}
	if _, err := store.db.Exec(`INSERT INTO notes (content, created_at, person, source, resident) VALUES ('旧版里记的', 1795000002, '主人', 'model', 1)`); err != nil {
		t.Errorf("旧程序写不进新的库：%v", err)
	}
}

// 上一版的库（没有 essential、updated_at 两列）打开以后：原来记的都在、算没标过的，那时候的改动照样能撤；旧程序照样写得进去（退回旧版用）。
func TestUpgradeAddsEssential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	store, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	note, err := store.Save(t.Context(), NewNote{Person: "主人", Content: "对花生过敏", Source: SourceOwner, Resident: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DROP TABLE note_import_items; DROP TABLE note_imports; DROP TABLE note_tidies; DROP INDEX notes_deleted; ALTER TABLE notes DROP COLUMN seen_at; ALTER TABLE notes DROP COLUMN source_at; ALTER TABLE notes DROP COLUMN source_thread;
		ALTER TABLE notes DROP COLUMN topic; ALTER TABLE notes DROP COLUMN essential; ALTER TABLE notes DROP COLUMN updated_at;
		DELETE FROM goose_db_version WHERE version_id >= 4;
		UPDATE change_items SET after_state = json_remove(after_state, '$.judged');`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if store, err = OpenSQLite(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	kept, err := store.Resident(t.Context(), "主人", 10)
	if err != nil || len(kept) != 1 || kept[0].Content != note.Content || kept[0].Judged || kept[0].Essential || !kept[0].UpdatedAt.IsZero() {
		t.Fatalf("%+v %v", kept, err)
	}
	list, err := store.ChangeLog().List(t.Context(), viewerOf(store, "主人"), changes.Query{Limit: 10})
	if err != nil || len(list) != 1 || !list[0].Status.CanUndo {
		t.Errorf("上一版里记的改动应照样能撤：%+v %v", list, err)
	}
	if _, err := store.db.Exec(`INSERT INTO notes (content, created_at, person, source, resident) VALUES ('旧版里记的', 1795000002, '主人', 'model', 1)`); err != nil {
		t.Errorf("旧程序写不进新的库：%v", err)
	}
}
