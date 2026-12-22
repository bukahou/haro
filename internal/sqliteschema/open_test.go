package sqliteschema

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/fstest"
	"time"
)

var testMigrations = fstest.MapFS{"migrations/00001_items.sql": {Data: []byte(`-- +goose Up
CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL);`)}}

func pragma(t *testing.T, db *sql.DB, name string) string {
	t.Helper()
	var value string
	if err := db.QueryRow("PRAGMA " + name).Scan(&value); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}

// 文件库：没有的目录自动建（文件名里有空格、问号、#、中文也打得开），统一的等锁时间与 WAL，只开一个连接，表结构升到最新；
// 再打开是同一个库。
func TestOpenFileDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "新 目录", "a b?c#d.db")
	db, err := Open(ctx, path, testMigrations, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("库文件应建在给的路径上：%v", err)
	}
	if got := pragma(t, db, "busy_timeout"); got != strconv.FormatInt(BusyTimeout.Milliseconds(), 10) {
		t.Errorf("等锁时间：%s", got)
	}
	if got := pragma(t, db, "journal_mode"); got != "wal" {
		t.Errorf("日志模式：%s", got)
	}
	if got := pragma(t, db, "foreign_keys"); got != "0" {
		t.Errorf("没要求时不检查外键：%s", got)
	}
	if got := db.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("只开一个连接：%d", got)
	}
	if _, err := db.Exec(`INSERT INTO items (name) VALUES ('第一件')`); err != nil {
		t.Fatalf("表结构应已升到最新：%v", err)
	}
	db.Close()

	again, err := Open(ctx, path, testMigrations, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	var count int
	if err := again.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil || count != 1 {
		t.Errorf("再打开应是同一个库：%d %v", count, err)
	}
}

// 存家里人说过的话的库：目录 0700、文件 0600；要求时检查外键。
func TestOpenPrivateDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "talk.db")
	db, err := Open(context.Background(), path, testMigrations, Options{Private: true, ForeignKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("目录应是 0700：%v %v", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("库文件应是 0600：%v %v", info.Mode().Perm(), err)
	}
	if got := pragma(t, db, "foreign_keys"); got != "1" {
		t.Errorf("要求时应检查外键：%s", got)
	}
}

// 路径为空：只在内存里，一直是同一份库（只有一个连接）。
func TestOpenMemoryDatabase(t *testing.T) {
	db, err := Open(context.Background(), "", testMigrations, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 3 {
		if _, err := db.Exec(`INSERT INTO items (name) VALUES ('一件')`); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil || count != 3 {
		t.Errorf("内存库应一直是同一份：%d %v", count, err)
	}
	if got := pragma(t, db, "journal_mode"); got != "memory" {
		t.Errorf("内存库不用 WAL：%s", got)
	}
}

// 迁移失败：报错，不交出半升级的库。
func TestOpenFailsWhenMigrationFails(t *testing.T) {
	broken := fstest.MapFS{"migrations/00001_broken.sql": {Data: []byte("-- +goose Up\nCREATE TABLE (;")}}
	if db, err := Open(context.Background(), filepath.Join(t.TempDir(), "x.db"), broken, Options{}); err == nil {
		db.Close()
		t.Error("迁移写错了应打开失败")
	}
}

// 删掉的内容不留在库文件里：以前（没开 secure_delete 时）删的，第一次打开时整理掉；之后删的当场盖掉。关掉以后直接搜文件。
func TestDeletedContentIsGoneFromTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	old, err := sql.Open("sqlite", path) // 以前的做法：没有 secure_delete
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(t.Context(), old, testMigrations); err != nil {
		t.Fatal(err)
	}
	fill := func(db *sql.DB, name string) {
		t.Helper()
		for range 200 {
			if _, err := db.Exec(`INSERT INTO items (name) VALUES (?)`, name); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`DELETE FROM items WHERE name = ?`, name); err != nil {
			t.Fatal(err)
		}
	}
	fill(old, "以前删掉的白鹭")
	old.Close()
	contains := func(name string) bool {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(data, []byte(name))
	}
	if !contains("以前删掉的白鹭") {
		t.Fatal("这个测试要能在文件里搜到以前删掉的（对照）")
	}
	db, err := Open(t.Context(), path, testMigrations, Options{})
	if err != nil {
		t.Fatal(err)
	}
	fill(db, "刚刚删掉的白鹭")
	db.Close()
	for _, name := range []string{"以前删掉的白鹭", "刚刚删掉的白鹭"} {
		if contains(name) {
			t.Errorf("文件里还搜得到「%s」", name)
		}
	}
}

// 两个句柄开着同一个库文件（记事、日历、提醒就是这样）：一边的事务先读后写，中途另一边要写就等着，事务写得成、提交得了。
func TestReadThenWriteTransactionIsNotBeatenByAnotherConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	open := func() *sql.DB {
		db, err := Open(t.Context(), path, testMigrations, Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	one, other := open(), open()
	tx, err := one.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := other.Exec(`INSERT INTO items (name) VALUES ('另一边')`)
		wrote <- err
	}()
	select {
	case err := <-wrote:
		t.Errorf("事务开着时另一边应等着，却写完了：%v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := tx.Exec(`INSERT INTO items (name) VALUES ('这一边')`); err != nil {
		t.Fatalf("先读后写：%v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-wrote:
		if err != nil {
			t.Errorf("提交以后另一边应写得成：%v", err)
		}
	case <-time.After(BusyTimeout):
		t.Error("提交以后另一边还没写成")
	}
}

// 共用的表结构和自己的一起升，版本各记各的；同一个文件由两个句柄先后打开、内存里各开一份都有；以后升级时也先备份。
func TestSharedSchema(t *testing.T) {
	shared := func(files fstest.MapFS) Options {
		return Options{VersionTable: "goose_db_version_items", Shared: []Schema{{Files: files, VersionTable: "goose_db_version_log"}}}
	}
	first := fstest.MapFS{"migrations/00001_log.sql": {Data: []byte("-- +goose Up\nCREATE TABLE log (id INTEGER PRIMARY KEY);")}}
	path := filepath.Join(t.TempDir(), "x.db")
	for _, location := range []string{path, path, "", ""} {
		db, err := Open(t.Context(), location, testMigrations, shared(first))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO log DEFAULT VALUES`); err != nil {
			t.Errorf("%q 应有共用的表：%v", location, err)
		}
		db.Close()
	}
	second := fstest.MapFS{"migrations/00001_log.sql": first["migrations/00001_log.sql"],
		"migrations/00002_more.sql": {Data: []byte("-- +goose Up\nALTER TABLE log ADD COLUMN more TEXT NOT NULL DEFAULT '';")}}
	db, err := Open(t.Context(), path, testMigrations, shared(second))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if backups, err := Backups(path); err != nil || len(backups) != 1 || backups[0].Path != backupPath(path, "log", 1) {
		t.Errorf("升共用的表之前应先备份：%+v %v", backups, err)
	}
}
