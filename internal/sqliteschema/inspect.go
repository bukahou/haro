package sqliteschema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Missing 表示这个库文件不在，或者是空文件：打开它就会新建一个空的库。
func Missing(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return info.Size() == 0, nil
}

// LongIdle：库这么久没写过，就当系统时间可能不对（跳到了以后），先不按时间删东西。定值：服务端平常天天写库
const LongIdle = 7 * 24 * time.Hour

// LastWritten 是这个库上次写的时间（库文件和 -wal 里晚的那个）；没有这个文件时为零值。
func LastWritten(path string) time.Time {
	var latest time.Time
	for _, file := range []string{path, path + "-wal"} {
		if info, err := os.Stat(file); err == nil && info.Size() > 0 && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
}

// housekeepingPrefix 是程序自己记的状态（不是主人的内容）的表名开头，例如 housekeeping_removal_wait。
const housekeepingPrefix = "housekeeping_"

// HasData 表示库里有内容：除了记表结构版本的表、程序自己记的状态，有一张表里有行。只读地看，不改文件。
func HasData(ctx context.Context, path string) (bool, error) {
	db, err := openReadOnly(path, "")
	if err != nil {
		return false, err
	}
	defer db.Close()
	tables, err := Strings(ctx, db, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return false, err
	}
	for _, table := range tables {
		if strings.HasPrefix(table, "sqlite_") || strings.HasPrefix(table, defaultVersionTable) || strings.HasPrefix(table, housekeepingPrefix) {
			continue
		}
		var filled bool
		quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"` // 表名不能用参数，按 SQL 标识符的写法加引号
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+quoted+`)`).Scan(&filled); err != nil {
			return false, fmt.Errorf("读 %s 的表 %s: %w", path, table, err)
		}
		if filled {
			return true, nil
		}
	}
	return false, nil
}

// Strings 跑一条只取一列文字的查询。
func Strings(ctx context.Context, db Querier, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// openReadOnly 只读地打开库文件；extra 是附加的 URI 参数（例如 immutable=1：旁边不留附属文件）。
func openReadOnly(path, extra string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	query := "mode=ro"
	if extra != "" {
		query += "&" + extra
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: absolute, RawQuery: query}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
