package sqliteschema

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/fstest"
)

// 几个模块共用一个只有自己能读的库：后开的不能弄丢先开的那个连接的文件锁。锁丢了的话，别的进程（备份、命令行）打开看一眼再关掉，
// 会以为没有别人在用而删掉 WAL，之后提交的就没了。
func TestSecondStoreKeepsTheLocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")
	open := func(table string) {
		t.Helper()
		migrations := fstest.MapFS{"migrations/00001_first.sql": {Data: []byte("-- +goose Up\nCREATE TABLE " + table + " (v TEXT);\n")}}
		db, err := Open(t.Context(), path, migrations, Options{Private: true, VersionTable: "goose_db_version_" + table})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
	}
	open("one")
	open("two")
	file, err := os.OpenFile(path, os.O_RDWR, 0) // 查完之前不能关：关掉就放了锁
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	const (
		openFileGetLock = 36 // F_OFD_GETLK：按打开的文件算的锁，看得到本进程按进程算的那些
		sharedFirst     = 0x40000002
		sharedSize      = 510 // SQLite 的 SHARED 锁在哪一段（os.h 的 SHARED_FIRST、SHARED_SIZE）
	)
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Start: sharedFirst, Len: sharedSize}
	if err := syscall.FcntlFlock(file.Fd(), openFileGetLock, &lock); err != nil {
		t.Fatal(err)
	}
	if lock.Type == syscall.F_UNLCK {
		t.Error("两个连接都开着，库文件上却没有锁")
	}
}
