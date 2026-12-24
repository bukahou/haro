package sqliteschema

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

const firstStep = "migrations/00001_items.sql"

// withStep 是原来的迁移再加一步。
func withStep(name, statement string) fstest.MapFS {
	return fstest.MapFS{firstStep: testMigrations[firstStep], "migrations/" + name: {Data: []byte("-- +goose Up\n" + statement)}}
}

func openAt(t *testing.T, path string, files fstest.MapFS, options Options) *sql.DB {
	t.Helper()
	db, err := Open(t.Context(), path, files, options)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// filled 建一个有一行「原来的」的库，返回它的路径。
func filled(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.db")
	db := openAt(t, path, testMigrations, Options{})
	if _, err := db.Exec(`INSERT INTO items (name) VALUES ('原来的')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if backups, err := Backups(path); err != nil || len(backups) != 0 {
		t.Fatalf("第一次建库不该有备份：%v %v", backups, err)
	}
	return path
}

func nameIn(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var name string
	if err := db.QueryRow(`SELECT name FROM items LIMIT 1`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// 有待跑的迁移时先备份：里面是迁移之前的样子（有原来的数据、没有新表）、只有自己能读；没有新迁移时不再存。
func TestBackupBeforeMigrate(t *testing.T) {
	path := filled(t)
	more := withStep("00002_more.sql", "CREATE TABLE more (id INTEGER PRIMARY KEY);")
	openAt(t, path, more, Options{}).Close()
	backup := backupPath(path, "schema", 1)
	if name := nameIn(t, backup); name != "原来的" {
		t.Errorf("备份里的数据：%q", name)
	}
	db, err := sql.Open("sqlite", backup)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var table string
	if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE name = 'more'`).Scan(&table); err == nil {
		t.Error("备份是迁移之前的：不该有新表")
	}
	info, err := os.Stat(backup)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("备份的权限：%v %v", info, err)
	}
	openAt(t, path, more, Options{}).Close()
	if backups, err := Backups(path); err != nil || len(backups) != 1 {
		t.Errorf("没有新迁移不再存：%v %v", backups, err)
	}
}

// 还原：没合并进库的改动（-wal）不能再套回来；原来的留着；坏的备份不收。
func TestRestore(t *testing.T) {
	path := filled(t)
	db := openAt(t, path, withStep("00002_break.sql", "UPDATE items SET name = '改坏了';"), Options{})
	if _, err := db.Exec(`UPDATE items SET name = '改坏了又改'`); err != nil {
		t.Fatal(err)
	}
	// 服务端被强制结束时留下的样子：库文件旁边还有 -wal
	copied := filepath.Join(t.TempDir(), "x.db")
	for _, suffix := range []string{"", "-wal", backupInfix + "schema-v1"} {
		if err := copyFile(path+suffix, copied+suffix); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	if info, err := os.Stat(copied + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("这个测试要有还没合并的 -wal：%v %v", info, err)
	}

	if err := os.WriteFile(copied+backupInfix+"bad-v1", []byte("不是数据库"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(copied, copied+backupInfix+"bad-v1"); err == nil {
		t.Error("坏的备份不能用来还原")
	}
	if _, err := Restore(copied, copied+backupInfix+"none-v1"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("没有这份备份：%v", err)
	}
	if name := nameIn(t, copied); name != "改坏了又改" {
		t.Fatalf("没还原成时原来的不动：%q", name)
	}
	replaced, err := Restore(copied, backupPath(copied, "schema", 1))
	if err != nil {
		t.Fatal(err)
	}
	if name := nameIn(t, copied); name != "原来的" {
		t.Errorf("还原之后：%q", name)
	}
	if name := nameIn(t, replaced); name != "改坏了又改" {
		t.Errorf("原来的应留着：%q", name)
	}
}

// 升级 → 发现不对、还原退回 → 用了一阵 → 当天再升级：再升级之前又存一份（这一阵新写的也有得还原），第一次那份也留着。
func TestUpgradeAfterRestoreIsBackedUpAgain(t *testing.T) {
	path := filled(t)
	breaking := withStep("00002_break.sql", "UPDATE items SET name = '改坏了';")
	openAt(t, path, breaking, Options{}).Close()
	if _, err := Restore(path, backupPath(path, "schema", 1)); err != nil {
		t.Fatal(err)
	}
	db := openAt(t, path, testMigrations, Options{}) // 退回旧版，接着用
	if _, err := db.Exec(`UPDATE items SET name = '还原之后记的'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	openAt(t, path, breaking, Options{}).Close()
	backups, err := Backups(path)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, backup := range backups {
		names = append(names, nameIn(t, backup.Path))
	}
	if !slices.Contains(names, "还原之后记的") || !slices.Contains(names, "原来的") {
		t.Errorf("备份里有：%v", names)
	}
}

// 有别的程序开着这个库时不还原：它之后写的都进了换下来的那份，看着还原好了，其实丢了。关了就能还原；库本来就是坏的也能还原。
func TestRestoreRefusesDatabaseInUse(t *testing.T) {
	path := filled(t)
	db := openAt(t, path, withStep("00002_break.sql", "UPDATE items SET name = '改坏了';"), Options{})
	backup := backupPath(path, "schema", 1)
	if _, err := Restore(path, backup); !errors.Is(err, ErrInUse) {
		t.Fatalf("开着的库应拒绝还原：%v", err)
	}
	if _, err := db.Exec(`INSERT INTO items (name) VALUES ('接着写')`); err != nil {
		t.Errorf("拒绝之后原来的照样能用：%v", err)
	}
	if backups, err := Backups(path); err != nil || len(backups) != 1 || backups[0].Path != backup {
		t.Errorf("拒绝之后备份不动：%v %v", backups, err)
	}
	db.Close()
	if err := os.WriteFile(path, []byte(strings.Repeat("坏", 4096)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(path, backup); err != nil {
		t.Fatalf("库坏了正是要还原的时候：%v", err)
	}
	if name := nameIn(t, path); name != "原来的" {
		t.Errorf("还原之后：%q", name)
	}
}

// 几个模块共用一个库文件：后面的迁移不盖掉前面的备份；一次升级分几步、中途出错重启再试，最早那份留得住。
func TestBackupsDoNotOverwriteEachOther(t *testing.T) {
	path := filled(t)
	openAt(t, path, withStep("00002_break.sql", "UPDATE items SET name = '改坏了';"), Options{}).Close()
	calendar := Options{VersionTable: "goose_db_version_calendar"}
	events := fstest.MapFS{"migrations/00001_events.sql": {Data: []byte("-- +goose Up\nCREATE TABLE events (id INTEGER PRIMARY KEY);")}}
	openAt(t, path, events, calendar).Close()
	events["migrations/00002_more.sql"] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE more (id INTEGER PRIMARY KEY);")}
	openAt(t, path, events, calendar).Close()
	if name := nameIn(t, backupPath(path, "schema", 1)); name != "原来的" {
		t.Errorf("前一个模块的备份被盖掉了：%q", name)
	}
	if name := nameIn(t, backupPath(path, "calendar", 1)); name != "改坏了" {
		t.Errorf("后一个模块的备份：%q", name)
	}

	path = filled(t)
	steps := withStep("00002_change.sql", "UPDATE items SET name = '第一步改过';")
	steps["migrations/00003_broken.sql"] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE (;")}
	for range 3 {
		if db, err := Open(context.Background(), path, steps, Options{}); err == nil {
			db.Close()
			t.Fatal("第三步写错了，应打开失败")
		}
	}
	if name := nameIn(t, backupPath(path, "schema", 1)); name != "原来的" {
		t.Errorf("重试之后最早那份：%q", name)
	}
}

// 备份最多留几份、最多留多久；别的模块的不动。
func TestOldBackupsArePruned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	now := time.Now()
	save := func(label string, version int64, age time.Duration) string {
		t.Helper()
		backup := backupPath(path, label, version)
		if err := os.WriteFile(backup, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(backup, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return backup
	}
	const day = 24 * time.Hour
	keep := []string{save("schema", 5, day), save("schema", 4, 2*day), save("schema", 3, 3*day), save("calendar", 1, 40*day)}
	drop := []string{save("schema", 2, 4*day), save("schema", 1, 40*day)}
	if err := pruneBackups(path, "schema", now); err != nil {
		t.Fatal(err)
	}
	for _, backup := range keep {
		if _, err := os.Stat(backup); err != nil {
			t.Errorf("应留着：%v", err)
		}
	}
	for _, backup := range drop {
		if _, err := os.Stat(backup); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("应清掉：%s", backup)
		}
	}
	path = filepath.Join(t.TempDir(), "y.db")
	only := save("schema", 1, 400*day)
	if err := pruneBackups(path, "schema", now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(only); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("过期了的，唯一的一份也清：%v", err)
	}
}

// 系统时间比上次写库晚很多天（多半是时间不对）：打开时不清备份；时间正常时照清。
func TestBackupsAreKeptWhenClockLooksWrong(t *testing.T) {
	old := time.Now().Add(-MaxBackupAge - 24*time.Hour)
	for name, c := range map[string]struct {
		lastWrite time.Time
		kept      bool
	}{"刚写过": {time.Now(), false}, "很多天没写过": {old, true}} {
		t.Run(name, func(t *testing.T) {
			path := filled(t)
			backup, newer := backupPath(path, "schema", 1), backupPath(path, "schema", 2)
			for _, file := range []string{backup, newer} {
				if err := os.WriteFile(file, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for file, at := range map[string]time.Time{backup: old, newer: old.Add(time.Hour), path: c.lastWrite} {
				if err := os.Chtimes(file, at, at); err != nil {
					t.Fatal(err)
				}
			}
			openAt(t, path, testMigrations, Options{}).Close()
			if _, err := os.Stat(backup); (err == nil) != c.kept {
				t.Errorf("该不该留着：%v，得到 %v", c.kept, err)
			}
		})
	}
}

// 每天那一次：只清自己存的、满期限的，最近的一份也清。
func TestExpiredBackupsArePruned(t *testing.T) {
	now := time.Now()
	const day = 24 * time.Hour
	for name, c := range map[string]struct {
		files map[string]time.Duration // 库名后面的 → 多久以前存的
		drop  []string
	}{
		"唯一的一份":   {files: map[string]time.Duration{".before-schema-v1": 31 * day}, drop: []string{".before-schema-v1"}},
		"有新的了":    {files: map[string]time.Duration{".before-schema-v1": 31 * day, ".before-schema-v2": 2 * day}, drop: []string{".before-schema-v1"}},
		"都过期了":    {files: map[string]time.Duration{".before-schema-v1": 60 * day, ".before-calendar-v3": 40 * day, ".before-todos-v1": 50 * day}, drop: []string{".before-schema-v1", ".before-calendar-v3", ".before-todos-v1"}},
		"差一点":     {files: map[string]time.Duration{".before-schema-v1": MaxBackupAge - time.Minute, ".before-schema-v2": day}},
		"还原时改过名的": {files: map[string]time.Duration{".before-schema-v1.kept-20261101-120000": 40 * day, ".before-schema-v1": day}, drop: []string{".before-schema-v1.kept-20261101-120000"}},
		"存到一半的":   {files: map[string]time.Duration{".before-schema-v1.unfinished": 40 * day, ".before-schema-v2.unfinished": day}, drop: []string{".before-schema-v1.unfinished"}},
		"不认得的": {files: map[string]time.Duration{".before-schema-v2": day, ".before-schema-v1.bak": 90 * day, ".before-搬家": 90 * day, ".before-schema-v1.kept-我的": 90 * day,
			".replaced-20260101-000000": 90 * day, "-wal": 90 * day, "": 90 * day}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			for suffix, age := range c.files {
				if err := errors.Join(os.WriteFile(path+suffix, nil, 0o600), os.Chtimes(path+suffix, now.Add(-age), now.Add(-age))); err != nil {
					t.Fatal(err)
				}
			}
			if removed, err := PruneExpired(path, now); err != nil || removed != len(c.drop) {
				t.Errorf("清了 %d 份：%v", removed, err)
			}
			for suffix := range c.files {
				if _, err := os.Stat(path + suffix); (err == nil) == slices.Contains(c.drop, suffix) {
					t.Errorf("%q：%v", suffix, err)
				}
			}
		})
	}
}

// 旧的备份清不掉（目录动不了）：库照样打得开。
func TestOpenSurvivesStuckBackups(t *testing.T) {
	path := filled(t)
	old := time.Now().Add(-MaxBackupAge - time.Hour)
	for _, version := range []int64{1, 2} { // 清不掉：是个有东西的目录
		stuck := backupPath(path, "schema", version)
		if err := errors.Join(os.MkdirAll(filepath.Join(stuck, "x"), 0o700), os.Chtimes(stuck, old, old)); err != nil {
			t.Fatal(err)
		}
	}
	openAt(t, path, testMigrations, Options{}).Close()
}
