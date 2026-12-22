package brain_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// execOn 在另一条连接上对库文件执行一句（弄坏写库、看原始的内容）。
func execOn(t *testing.T, path, statement string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

// copyDatabase 复制这一刻已经提交了的库：等于进程这时被强制结束。
func copyDatabase(t *testing.T, path string) string {
	t.Helper()
	copied := filepath.Join(t.TempDir(), "killed.db")
	execOn(t, path, `VACUUM INTO ?`, copied)
	return copied
}
