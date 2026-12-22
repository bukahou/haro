package changes

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

// 测试用的一种东西：架子上的一样物件，删掉只打标记。
var shelfSchema = fstest.MapFS{"migrations/00001_shelf.sql": {Data: []byte(`-- +goose Up
CREATE TABLE shelf (id TEXT PRIMARY KEY, name TEXT NOT NULL, place TEXT NOT NULL DEFAULT '', deleted INTEGER NOT NULL DEFAULT 0);`)}}

type thingState struct {
	Name  string `json:"name"`
	Place string `json:"place,omitempty"`
}

const thing = "thing"

type shelf struct {
	db  *sql.DB
	log *Log
	now time.Time
	// blocked 不为 nil 时写不回去（例如时间过了）；until 是最晚到什么时候
	blocked error
	until   time.Time
}

func openShelf(t *testing.T, path string, kinds ...Kind) *shelf {
	t.Helper()
	db, err := sqliteschema.Open(t.Context(), path, shelfSchema, sqliteschema.Options{VersionTable: "goose_db_version_shelf",
		Shared: []sqliteschema.Schema{Schema}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if len(kinds) == 0 {
		kinds = []Kind{KindEvent}
	}
	s := &shelf{db: db, now: time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)}
	s.log = NewLog(db, func() time.Time { return s.now }, kinds, Register(thing, Subject[thingState](s)))
	return s
}

func (s *shelf) Current(ctx context.Context, tx *sql.Tx, id string) (*thingState, error) {
	var state thingState
	err := tx.QueryRowContext(ctx, `SELECT name, place FROM shelf WHERE id = ? AND deleted = 0`, id).Scan(&state.Name, &state.Place)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &state, err
}

func (s *shelf) Check(_ context.Context, _ *sql.Tx, _ string, target *thingState) (time.Time, error) {
	if target == nil {
		return time.Time{}, nil
	}
	return s.until, s.blocked
}

func (s *shelf) Write(ctx context.Context, tx *sql.Tx, id string, target *thingState) error {
	statement, args := `UPDATE shelf SET deleted = 1 WHERE id = ?`, []any{id}
	if target != nil {
		statement, args = `UPDATE shelf SET name = ?, place = ?, deleted = 0 WHERE id = ?`, []any{target.Name, target.Place, id}
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil || affected == 0 {
		return errors.Join(err, ErrExpired)
	}
	return nil
}

var owner = Viewer{Actor: "主人", Owners: []string{"主人"}}

// put 记一次改动：把 names 里的每一样写成这个名字（空 = 删掉）。
func (s *shelf) put(t *testing.T, action Action, names ...[2]string) Change {
	t.Helper()
	change, err := s.log.Do(t.Context(), func(tx *sql.Tx, recorder *Recorder) (About, error) {
		for _, pair := range names {
			if err := recorder.Watch(t.Context(), thing, pair[0]); err != nil {
				return About{}, err
			}
		}
		for _, pair := range names {
			statement, args := `INSERT INTO shelf (id, name) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET name = excluded.name, deleted = 0`, []any{pair[0], pair[1]}
			if pair[1] == "" {
				statement, args = `UPDATE shelf SET deleted = 1 WHERE id = ?`, []any{pair[0]}
			}
			if _, err := tx.ExecContext(t.Context(), statement, args...); err != nil {
				return About{}, err
			}
		}
		return About{Person: "主人", Actor: "主人", Kind: s.log.kinds[0], Action: action}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return change
}

func (s *shelf) nameOf(t *testing.T, id string) string {
	t.Helper()
	var name string
	err := s.db.QueryRowContext(t.Context(), `SELECT name FROM shelf WHERE id = ? AND deleted = 0`, id).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return name
}

func (s *shelf) status(t *testing.T, id string) Status {
	t.Helper()
	change, err := s.log.Get(t.Context(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	return change.Status
}

func (s *shelf) undo(t *testing.T, id string) Change {
	t.Helper()
	change, err := s.log.Undo(t.Context(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	return change
}

// 新增、修改、删除、恢复都撤得了，撤了还能再找回来；撤销、找回本身也各记一条。
func TestUndoAndRedoEachAction(t *testing.T) {
	for name, c := range map[string]struct {
		prepare           []string // 之前依次写成什么（空 = 删掉）
		action            Action
		to                string
		undone            Action // 撤销记成做了什么
		redone            Action // 找回记成做了什么
		wantUndone, again string
	}{
		"新增": {nil, ActionCreated, "杯子", ActionDeleted, ActionRestored, "", "杯子"},
		"修改": {[]string{"杯子"}, ActionUpdated, "大杯子", ActionUpdated, ActionUpdated, "杯子", "大杯子"},
		"删除": {[]string{"杯子"}, ActionDeleted, "", ActionRestored, ActionDeleted, "杯子", ""},
		"恢复": {[]string{"杯子", ""}, ActionRestored, "杯子", ActionDeleted, ActionRestored, "", "杯子"},
	} {
		t.Run(name, func(t *testing.T) {
			s := openShelf(t, "")
			for _, before := range c.prepare {
				s.put(t, ActionUpdated, [2]string{"a", before})
			}
			change := s.put(t, c.action, [2]string{"a", c.to})
			if change.ID == "" || change.Status.State != StateCurrent || !change.Status.CanUndo {
				t.Fatalf("刚改完应能撤：%+v", change.Status)
			}
			undone := s.undo(t, change.ID)
			if got := s.nameOf(t, "a"); got != c.wantUndone {
				t.Errorf("撤销以后是 %q，应为 %q", got, c.wantUndone)
			}
			if undone.Status.State != StateUndone || undone.Status.CanUndo || !undone.Status.CanRedo {
				t.Errorf("撤销以后：%+v", undone.Status)
			}
			if _, err := s.log.Undo(t.Context(), owner, change.ID); !errors.Is(err, ErrUndone) {
				t.Errorf("再撤一次：%v", err)
			}
			if redone, err := s.log.Redo(t.Context(), owner, change.ID); err != nil || redone.Status.State != StateCurrent {
				t.Errorf("找回：%+v %v", redone.Status, err)
			}
			if got := s.nameOf(t, "a"); got != c.again {
				t.Errorf("找回以后是 %q，应为 %q", got, c.again)
			}
			if _, err := s.log.Redo(t.Context(), owner, change.ID); !errors.Is(err, ErrNotUndone) {
				t.Errorf("没撤销的再找回：%v", err)
			}
			list, err := s.log.List(t.Context(), owner, Query{Limit: 2})
			if err != nil || len(list) != 2 || list[0].Action != c.redone || list[1].Action != c.undone || list[1].Undoes != change.ID {
				t.Errorf("撤销、找回各记一条（%s、%s）：%+v %v", c.undone, c.redone, list, err)
			}
		})
	}
}

// 之后又动过的撤不了、什么都不改：不管那次动有没有记下来（没记的：系统日历同步、旧版程序改的）。
func TestUndoComparesContent(t *testing.T) {
	for name, meddle := range map[string]func(t *testing.T, s *shelf){
		"记下的改动": func(t *testing.T, s *shelf) { s.put(t, ActionUpdated, [2]string{"a", "后来的"}) },
		"没记下的": func(t *testing.T, s *shelf) {
			if _, err := s.db.Exec(`UPDATE shelf SET name = '后来的' WHERE id = 'a'`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := openShelf(t, "")
			s.put(t, ActionCreated, [2]string{"a", "杯子"})
			change := s.put(t, ActionUpdated, [2]string{"a", "大杯子"})
			meddle(t, s)
			if _, err := s.log.Undo(t.Context(), owner, change.ID); !errors.Is(err, ErrChanged) {
				t.Errorf("之后又动过：%v", err)
			}
			if got := s.nameOf(t, "a"); got != "后来的" {
				t.Errorf("后来的内容被盖掉了：%q", got)
			}
			if status := s.status(t, change.ID); status.State != StateChanged || status.CanUndo || status.CanRedo {
				t.Errorf("应标成之后又动过：%+v", status)
			}
		})
	}
	t.Run("改回了改完时的样子", func(t *testing.T) { // 对照：内容一样就能撤
		s := openShelf(t, "")
		s.put(t, ActionCreated, [2]string{"a", "杯子"})
		change := s.put(t, ActionUpdated, [2]string{"a", "大杯子"})
		s.put(t, ActionUpdated, [2]string{"a", "后来的"})
		s.put(t, ActionUpdated, [2]string{"a", "大杯子"})
		s.undo(t, change.ID)
		if got := s.nameOf(t, "a"); got != "杯子" {
			t.Errorf("得到 %q", got)
		}
	})
}

// 连着改两次：先撤后一次，再撤前一次，都成功；顺序反过来不行。
func TestUndoStepByStep(t *testing.T) {
	s := openShelf(t, "")
	s.put(t, ActionCreated, [2]string{"a", "一"})
	first := s.put(t, ActionUpdated, [2]string{"a", "二"})
	second := s.put(t, ActionUpdated, [2]string{"a", "三"})
	if _, err := s.log.Undo(t.Context(), owner, first.ID); !errors.Is(err, ErrChanged) {
		t.Errorf("还没撤后一次：%v", err)
	}
	s.undo(t, second.ID)
	s.undo(t, first.ID)
	if got := s.nameOf(t, "a"); got != "一" {
		t.Errorf("都撤了应回到最早：%q", got)
	}
	if status := s.status(t, second.ID); status.CanRedo { // 前一次也撤了：后一次改前的样子已经不在了
		t.Errorf("后一次不能单独找回：%+v", status)
	}
}

// 后来删掉了和撤销掉了分得开：前者不能「找回」（去撤那次删除），撤销掉的可以。
func TestDeletedLaterIsNotUndone(t *testing.T) {
	s := openShelf(t, "")
	created := s.put(t, ActionCreated, [2]string{"a", "杯子"})
	deleted := s.put(t, ActionDeleted, [2]string{"a", ""})
	if status := s.status(t, created.ID); status.State != StateDeleted || status.CanUndo || status.CanRedo {
		t.Errorf("后来删了：%+v", status)
	}
	s.undo(t, deleted.ID)
	s.undo(t, created.ID)
	if status := s.status(t, created.ID); status.State != StateUndone || !status.CanRedo {
		t.Errorf("撤销掉的：%+v", status)
	}
	list, err := s.log.List(t.Context(), owner, Query{Limit: 1})
	if err != nil || len(list) != 1 {
		t.Fatal(err)
	}
	s.undo(t, list[0].ID) // 撤销那次「撤销」：等于找回
	if got := s.nameOf(t, "a"); got != "杯子" {
		t.Errorf("撤销了「撤销」：%q", got)
	}
	if status := s.status(t, created.ID); status.State != StateCurrent {
		t.Errorf("又回来了：%+v", status)
	}
	if _, err := s.log.Redo(t.Context(), owner, list[0].ID); err != nil { // 再找回那次「撤销」：又没了，还算撤销掉的
		t.Fatal(err)
	}
	if status := s.status(t, created.ID); status.State != StateUndone || !status.CanRedo {
		t.Errorf("还算撤销掉的：%+v", status)
	}
}

// 一次改动动了好几条：一起撤、一起找回；有一条之后又动过的，一条都不撤。没变的那条不记，全没变的不记。
func TestChangeOfSeveralItems(t *testing.T) {
	s := openShelf(t, "")
	s.put(t, ActionCreated, [2]string{"a", "杯子"}, [2]string{"b", "碗"}, [2]string{"c", "盘"})
	change := s.put(t, ActionUpdated, [2]string{"d", "新的"}, [2]string{"a", "大杯子"}, [2]string{"b", ""}, [2]string{"c", "盘"})
	if len(change.Items) != 3 || change.Items[0].ID != "d" {
		t.Fatalf("没变的那条不该在里面，主要的在前：%+v", change.Items)
	}
	names := func() string {
		var all []string
		for _, id := range []string{"a", "b", "c", "d"} {
			all = append(all, s.nameOf(t, id))
		}
		return strings.Join(all, "|")
	}
	s.undo(t, change.ID)
	if got := names(); got != "杯子|碗|盘|" {
		t.Errorf("撤销：%s", got)
	}
	if _, err := s.log.Redo(t.Context(), owner, change.ID); err != nil {
		t.Fatal(err)
	}
	if got := names(); got != "大杯子||盘|新的" {
		t.Errorf("找回：%s", got)
	}
	s.put(t, ActionUpdated, [2]string{"a", "后来的"})
	if _, err := s.log.Undo(t.Context(), owner, change.ID); !errors.Is(err, ErrChanged) {
		t.Errorf("有一条动过：%v", err)
	}
	if got := names(); got != "后来的||盘|新的" {
		t.Errorf("一条都不该撤：%s", got)
	}
	if same := s.put(t, ActionUpdated, [2]string{"a", "后来的"}); same.ID != "" {
		t.Errorf("没有变化的不记：%+v", same)
	}
	s.put(t, ActionDeleted, [2]string{"d", ""})
	if status := s.status(t, change.ID); status.State != StateDeleted {
		t.Errorf("另建的那条后来删了：%+v", status)
	}
}

// 同时撤同一条很多次：只有一次成功，记录里只多一条。
func TestUndoAtTheSameTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	one, other := openShelf(t, path), openShelf(t, path) // 两个句柄开着同一个文件
	one.put(t, ActionCreated, [2]string{"a", "杯子"})
	change := one.put(t, ActionUpdated, [2]string{"a", "大杯子"})
	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := 0
	for i := range 8 {
		s := []*shelf{one, other}[i%2]
		wg.Go(func() {
			_, err := s.log.Undo(t.Context(), owner, change.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case !errors.Is(err, ErrUndone):
				t.Errorf("没抢到的应说已经撤销了：%v", err)
			}
		})
	}
	wg.Wait()
	list, err := one.log.List(t.Context(), owner, Query{Limit: 10})
	if succeeded != 1 || err != nil || len(list) != 3 || one.nameOf(t, "a") != "杯子" {
		t.Errorf("成功 %d 次，记录 %d 条，%v", succeeded, len(list), err)
	}
}

// 看不到、撤不了别人的；全家共用的（属于谁为空）家里人都行，记下是谁做的。
func TestOnlyOwnersSeeAndUndo(t *testing.T) {
	s := openShelf(t, "")
	change := s.put(t, ActionCreated, [2]string{"a", "杯子"})
	stranger := Viewer{Actor: "别人", Owners: []string{"别人"}}
	if _, err := s.log.Get(t.Context(), stranger, change.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人看：%v", err)
	}
	if list, err := s.log.List(t.Context(), stranger, Query{Limit: 10}); err != nil || len(list) != 0 {
		t.Errorf("别人列：%+v %v", list, err)
	}
	if _, err := s.log.Undo(t.Context(), stranger, change.ID); !errors.Is(err, ErrNotFound) || s.nameOf(t, "a") != "杯子" {
		t.Errorf("别人撤：%v", err)
	}
	if _, err := s.log.Undo(t.Context(), Viewer{Actor: "谁都不是"}, change.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("名下什么都没有：%v", err)
	}
	if _, err := s.db.Exec(`UPDATE changes SET person = ''`); err != nil {
		t.Fatal(err)
	}
	family := Viewer{Actor: "家里人", Owners: []string{"家里人", ""}}
	if _, err := s.log.Undo(t.Context(), family, change.ID); err != nil {
		t.Fatal(err)
	}
	if list, err := s.log.List(t.Context(), family, Query{Limit: 1}); err != nil || len(list) != 1 || list[0].Actor != "家里人" || list[0].Person != "" {
		t.Errorf("记下是谁撤的：%+v %v", list, err)
	}
}

// 写不回去（时间过了、找不回来了）的：不能撤，说得出原因，什么都不改；最晚到什么时候照模块说的给。
func TestSubjectDecidesWhetherItCanBeWrittenBack(t *testing.T) {
	s := openShelf(t, "")
	s.put(t, ActionCreated, [2]string{"a", "杯子"})
	change := s.put(t, ActionDeleted, [2]string{"a", ""})
	s.until = s.now.Add(time.Hour)
	if status := s.status(t, change.ID); !status.CanUndo || !status.Until.Equal(s.until) {
		t.Errorf("还能撤，到 %v 为止：%+v", s.until, status)
	}
	s.blocked = ErrPast
	if status := s.status(t, change.ID); status.State != StateCurrent || status.CanUndo || !errors.Is(status.Reason, ErrPast) {
		t.Errorf("写不回去：%+v", status)
	}
	if _, err := s.log.Undo(t.Context(), owner, change.ID); !errors.Is(err, ErrPast) || s.nameOf(t, "a") != "" {
		t.Errorf("撤：%v", err)
	}
	broken := errors.New("算不出来")
	s.blocked = broken // 问的时候出错：正在做的改动、清单照样成
	s.put(t, ActionUpdated, [2]string{"b", "碗"})
	s.put(t, ActionUpdated, [2]string{"b", "大碗"})
	list, err := s.log.List(t.Context(), owner, Query{Limit: 10})
	if err != nil || len(list) != 4 || !errors.Is(list[0].Status.Reason, broken) { // 没撤成的不记
		t.Errorf("%d 条 %v", len(list), err)
	}
}

// 彻底删一样东西：提到它的每一条改动，内容都清掉（记的、改的、删的），之后撤不了；改动本身还列得出来，还在的（只打了删除标记的
// 也算）不动。
func TestClearGoneRemovesContentEverywhere(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	s := openShelf(t, path)
	created := s.put(t, ActionCreated, [2]string{"a", "只有这里有的秘密"})
	updated := s.put(t, ActionUpdated, [2]string{"a", "只有这里有的秘密二"})
	deleted := s.put(t, ActionDeleted, [2]string{"a", ""})
	s.put(t, ActionCreated, [2]string{"b", "碗"})
	other := s.put(t, ActionDeleted, [2]string{"b", ""})
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM shelf WHERE id = 'a'`); err != nil {
		t.Fatal(err)
	}
	if err := ClearGone(t.Context(), tx, thing, "shelf"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM change_items WHERE COALESCE(before_state, '') || COALESCE(after_state, '') LIKE '%秘密%'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("内容还留着 %d 处 %v", left, err)
	}
	for id, want := range map[string]State{created.ID: StateDeleted, updated.ID: StateDeleted, deleted.ID: StateCurrent} {
		if status := s.status(t, id); status.State != want || status.CanUndo || !errors.Is(status.Reason, ErrExpired) {
			t.Errorf("清掉以后：%+v，应为 %s", status, want)
		}
		if _, err := s.log.Undo(t.Context(), owner, id); !errors.Is(err, ErrExpired) {
			t.Errorf("清掉以后撤：%v", err)
		}
	}
	if status := s.status(t, other.ID); !status.CanUndo { // 对照
		t.Errorf("别的东西照样能撤：%+v", status)
	}
}

// 彻底删账号：这个人的改动整条删掉；全家共用的留着，做的人清空；别人的不动。
func TestErasePerson(t *testing.T) {
	s := openShelf(t, "")
	s.put(t, ActionCreated, [2]string{"a", "杯子"})
	shared := s.put(t, ActionCreated, [2]string{"b", "碗"})
	others := s.put(t, ActionCreated, [2]string{"c", "盘"})
	for id, statement := range map[string]string{shared.ID: `UPDATE changes SET person = '' WHERE id = ?`,
		others.ID: `UPDATE changes SET person = '别人', actor = '别人' WHERE id = ?`} {
		if _, err := s.db.Exec(statement, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := sqliteschema.ErasePerson(t.Context(), s.db, "主人", EraseStatements...); err != nil {
		t.Fatal(err)
	}
	everyone := Viewer{Owners: []string{"主人", "", "别人"}}
	list, err := s.log.List(t.Context(), everyone, Query{Limit: 10})
	if err != nil || len(list) != 2 || list[0].Actor != "别人" || list[1].Actor != "" {
		t.Fatalf("剩下的：%+v %v", list, err)
	}
	var items int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM change_items`).Scan(&items); err != nil || items != 2 {
		t.Errorf("动到的也要一起删，剩 %d 条 %v", items, err)
	}
}

// 列的时候按类别、动作筛，往前翻不重不漏；两个库的合在一起按时间排，编号各找各的。
func TestBookMergesSources(t *testing.T) {
	events, money := openShelf(t, ""), openShelf(t, "", KindExpense)
	var want []string
	for i := range 6 {
		s := []*shelf{events, money}[i%2]
		s.now = s.now.Add(time.Duration(i) * time.Minute)
		want = append(want, s.put(t, ActionCreated, [2]string{string(rune('a' + i)), "东西"}).ID)
	}
	want = append(want, events.put(t, ActionDeleted, [2]string{"a", ""}).ID, events.put(t, ActionDeleted, [2]string{"c", ""}).ID) // 同一毫秒里的两条
	slices.SortFunc(want, func(a, b string) int { return strings.Compare(b, a) })
	book := NewBook(shelfSource{events}, shelfSource{money})
	var got []string
	for before := ""; ; {
		page, err := book.Changes(t.Context(), "主人", Query{Before: before, Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range page {
			got = append(got, change.ID)
		}
		if len(page) < 3 {
			break
		}
		before = page[2].ID
	}
	if !slices.Equal(got, want) {
		t.Errorf("翻完得到 %v\n应为 %v", got, want)
	}
	for name, c := range map[string]struct {
		query Query
		want  int
	}{
		"只看账目": {Query{Kinds: []Kind{KindExpense}, Limit: 10}, 3}, "只看删掉的": {Query{Actions: []Action{ActionDeleted}, Limit: 10}, 2},
		"没有的类别": {Query{Kinds: []Kind{KindMemory}, Limit: 10}, 0}, "一条都不要": {Query{}, 0},
	} {
		if list, err := book.Changes(t.Context(), "主人", c.query); err != nil || len(list) != c.want {
			t.Errorf("%s：%d 条 %v", name, len(list), err)
		}
	}
	list, _ := book.Changes(t.Context(), "主人", Query{Kinds: []Kind{KindExpense}, Limit: 1})
	if _, err := book.UndoChange(t.Context(), "主人", list[0].ID); err != nil || money.nameOf(t, list[0].Items[0].ID) != "" {
		t.Errorf("撤另一个库里的：%v", err)
	}
	if change, err := book.RedoChange(t.Context(), "主人", list[0].ID); err != nil || change.Status.State != StateCurrent {
		t.Errorf("找回：%+v %v", change.Status, err)
	}
	if _, err := book.Change(t.Context(), "主人", "没有的"); !errors.Is(err, ErrNotFound) {
		t.Errorf("没有这个编号：%v", err)
	}
}

type shelfSource struct{ s *shelf }

func (s shelfSource) ChangeKinds() []Kind { return s.s.log.Kinds() }
func (s shelfSource) Changes(ctx context.Context, person string, query Query) ([]Change, error) {
	return s.s.log.List(ctx, viewerOf(person), query)
}
func (s shelfSource) Change(ctx context.Context, person, id string) (Change, error) {
	return s.s.log.Get(ctx, viewerOf(person), id)
}
func (s shelfSource) UndoChange(ctx context.Context, person, id string) (Change, error) {
	return s.s.log.Undo(ctx, viewerOf(person), id)
}
func (s shelfSource) RedoChange(ctx context.Context, person, id string) (Change, error) {
	return s.s.log.Redo(ctx, viewerOf(person), id)
}

func viewerOf(person string) Viewer { return Viewer{Actor: person, Owners: []string{person}} }

// 提交以后告诉 observer：做的每次改动、撤销都有；没提交成的、没变化的没有。一起记下的事（Extra）原样取得回来。
func TestObserve(t *testing.T) {
	s := openShelf(t, "")
	var seen []Change
	ctx := Observe(t.Context(), func(change Change) { seen = append(seen, change) })
	save := func(name string, fail error) (Change, error) {
		return s.log.Do(ctx, func(tx *sql.Tx, recorder *Recorder) (About, error) {
			if err := recorder.Watch(ctx, thing, "a"); err != nil {
				return About{}, err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO shelf (id, name) VALUES ('a', ?) ON CONFLICT (id) DO UPDATE SET name = excluded.name`, name)
			return About{Person: "主人", Actor: "主人", Kind: KindEvent, Action: ActionCreated, Extra: []string{"撞了"}}, errors.Join(err, fail)
		})
	}
	if _, err := save("没成的", errors.New("坏了")); err == nil || s.nameOf(t, "a") != "" {
		t.Errorf("出错时什么都不改：%v", err)
	}
	created, err := save("杯子", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := save("杯子", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.log.Undo(ctx, owner, created.ID); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0].ID != created.ID || seen[1].Undoes != created.ID {
		t.Errorf("应收到两次（记的、撤的）：%+v", seen)
	}
	if again, err := s.log.Get(t.Context(), owner, created.ID); err != nil || string(again.Extra) != `["撞了"]` {
		t.Errorf("一起记下的：%s %v", again.Extra, err)
	}
}

// 以前的版本记的样子少几个字段：按现在的结构补成零值再比，照样能撤。
func TestOldRecordsWithoutNewFields(t *testing.T) {
	s := openShelf(t, "")
	s.put(t, ActionCreated, [2]string{"a", "杯子"})
	change := s.put(t, ActionUpdated, [2]string{"a", "大杯子"})
	if _, err := s.db.Exec(`UPDATE change_items SET before_state = '{ "name": "杯子", "没有了的字段": 1 }', after_state = '{ "name": "大杯子" }' WHERE change_id = ?`, change.ID); err != nil {
		t.Fatal(err)
	}
	s.undo(t, change.ID)
	if got := s.nameOf(t, "a"); got != "杯子" {
		t.Errorf("得到 %q", got)
	}
}
