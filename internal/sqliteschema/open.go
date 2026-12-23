package sqliteschema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite" // 纯 Go 的 SQLite 驱动：编译进程序，不用装任何软件、不用起数据库服务
)

// Options 是打开一个库时各库不同的地方。
type Options struct {
	// Private：库里是家里人说过的话：目录 0700、库文件 0600（SQLite 自己建的文件是 0644；WAL 等附属文件沿用库文件的权限）。
	// 不设时目录按 0755 建
	Private bool
	// ForeignKeys：检查外键约束（SQLite 默认不检查）
	ForeignKeys bool
	// VersionTable 是表结构的版本记在哪张表；空 = goose 默认的那张。几个模块共用一个库文件时各用各的
	VersionTable string
	// Migrate 是给 goose 的额外设置（例如用 Go 写的迁移步骤），见 Migrate
	Migrate []goose.ProviderOption
	// Shared 是这个库里另外要有的、几个库共用的表结构（例如改动记录）：和自己的一起升，版本各记各的表
	Shared []Schema
}

// Schema 是一份几个库共用的表结构：迁移文件（放在 migrations/ 目录）和记版本的表（不能是 goose 默认的那张）。
type Schema struct {
	Files        fs.FS
	VersionTable string
}

// Querier 是 *sql.DB 和 *sql.Tx 共有的：读写在事务里、外都用同一个写法。事务开着时只能用那个事务：每个库只开一个连接，
// 用库的句柄会一直等下去。
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// BusyTimeout 是文件库里另一个连接拿着写锁时最多等多久再报忙（SQLite 的 busy_timeout）。
// 调用方等一次写库的期限照它定：再等下去就是库出了问题。
const BusyTimeout = 5 * time.Second

// 文件库统一的设置：等写锁最多 BusyTimeout；日志用 WAL（读写互不阻塞）；删掉的内容用 0 盖掉（不设的话只是把那一块标成空闲，
// 拿到库文件照样搜得到原文）。内存库用不着这几项。
var filePragmas = []string{fmt.Sprintf("busy_timeout(%d)", BusyTimeout.Milliseconds()), "journal_mode(WAL)", "secure_delete(1)"}

// OpenError 是库文件 Path 打不开：文件坏了、没有权限、表结构升不上去。
type OpenError struct {
	Path string
	Err  error
}

func (e *OpenError) Error() string { return e.Err.Error() }
func (e *OpenError) Unwrap() error { return e.Err }

// Open 打开（没有就建）path 上的 SQLite 库，并把表结构升到最新（migrations 是这个库的迁移文件，见 Migrate）。
// 目录没有就建；只开一个连接：SQLite 同时只有一个写者，内存库每个连接各是一份库。path 为空 = 只在内存里（进程退出就没了）。
// 打不开时返回 *OpenError，不动原来的文件。
func Open(ctx context.Context, path string, migrations fs.FS, options Options) (*sql.DB, error) {
	db, err := open(ctx, path, migrations, options)
	if err != nil {
		return nil, &OpenError{Path: path, Err: err}
	}
	return db, nil
}

func open(ctx context.Context, path string, migrations fs.FS, options Options) (*sql.DB, error) {
	lastWritten := LastWritten(path)
	location, err := prepareLocation(path, options)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", location)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := upgrade(ctx, db, path, migrations, options, lastWritten); err != nil {
		db.Close()
		return nil, err
	}
	if path != "" {
		if err := scrubOnce(ctx, db); err != nil { // 盘满之类：不耽误启动，下次启动再试
			slog.Default().Warn("整理库文件没成（以前删掉的内容还留在空闲的地方），下次启动再试", "db", path, "err", err)
		}
	}
	return db, nil
}

// upgrade 把自己的和共用的表结构都升到最新：先都备份好（库文件才有），再开始改。
func upgrade(ctx context.Context, db *sql.DB, path string, migrations fs.FS, options Options, lastWritten time.Time) error {
	type step struct {
		files   fs.FS
		options Options
	}
	steps := []step{{migrations, options}}
	for _, shared := range options.Shared {
		steps = append(steps, step{shared.Files, Options{VersionTable: shared.VersionTable}})
	}
	if path != "" {
		for _, step := range steps {
			if err := backupBeforeMigrate(ctx, db, step.files, path, step.options, lastWritten); err != nil {
				return err
			}
		}
	}
	for _, step := range steps {
		if err := Migrate(ctx, db, step.files, step.options.gooseOptions()...); err != nil {
			return fmt.Errorf("升级表结构（%s）: %w", step.options.label(), err)
		}
	}
	return nil
}

// scrubbed 记在库头的 user_version 里：整理过了。
const scrubbed = 1

// scrubOnce 把库文件整个重写一遍，只做一次：开着 secure_delete 之前删掉的内容还留在空闲的地方，重写才去得掉。
func scrubOnce(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version >= scrubbed {
		return err
	}
	for _, statement := range []string{`VACUUM`, fmt.Sprintf(`PRAGMA user_version = %d`, scrubbed), `PRAGMA wal_checkpoint(TRUNCATE)`} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return nil
}

// prepareLocation 建好目录（和要求只有自己能读的库文件），返回给驱动的 SQLite URI：
// 文件名、设置都按 URI 的规矩转义（文件名里有空格、问号、# 也打得开），驱动执行其中的 _pragma。
func prepareLocation(path string, options Options) (string, error) {
	var pragmas []string
	if path != "" {
		pragmas = append(pragmas, filePragmas...)
	}
	if options.ForeignKeys {
		pragmas = append(pragmas, "foreign_keys(1)")
	}
	settings := url.Values{"_pragma": pragmas}
	if path == "" {
		return (&url.URL{Scheme: "file", Opaque: ":memory:", RawQuery: settings.Encode()}).String(), nil
	}
	// 事务一开始就拿写锁（只读的事务除外）：几个模块共用一个库文件，先读后写的事务要是中途被别的连接写过，写的时候会当场报忙，不会等
	settings.Set("_txlock", "immediate")
	// URI 里的文件名要是绝对路径：相对路径会被当成主机名
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("库文件路径 %s: %w", path, err)
	}
	directoryMode := os.FileMode(0o755)
	if options.Private {
		directoryMode = 0o700
	}
	if err := os.MkdirAll(filepath.Dir(absolute), directoryMode); err != nil {
		return "", fmt.Errorf("创建库所在的目录: %w", err)
	}
	if options.Private {
		if err := createPrivately(absolute); err != nil {
			return "", fmt.Errorf("建库文件: %w", err)
		}
	}
	return (&url.URL{Scheme: "file", Path: absolute, RawQuery: settings.Encode()}).String(), nil
}

// createPrivately 先以 0600 建好空的库文件，SQLite 再打开它。已有的不碰、不打开：文件锁按进程算，关掉这个文件的任何一个描述符，
// 本进程在它上面的锁就全放了，同一个文件上先开的库就没有锁护着了。
func createPrivately(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}
