package sqliteschema

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// 升级表结构之前的备份和还原。备份放在库文件旁边，文件名写明是谁的迁移、从第几版开始
// （例如 notes.db.before-calendar-v1）：几个模块共用一个库文件时互不覆盖；一次迁移分几步、中途出错重启再试时，
// 最早那份（还没动过的样子）也留得住。

const (
	backupInfix = ".before-"
	// retiredInfix：还原时把这个库现有的备份改名成 <原名>.kept-<时间>：之后再升级是新的一次，不能当成上次升级在重试而不备份
	retiredInfix = ".kept-"
	// unfinishedSuffix：正在存、还没存完的
	unfinishedSuffix = ".unfinished"
	// keptBackups 是每个模块最多留最近几次升级之前的备份；MaxBackupAge 是最多留多久（隐私政策里也写着）：备份里有主人的内容，
	// 彻底删掉的东西不能一直留在里面。每个库最近的一份不管多旧都留着：没有它就退不回去了，下次升级存了新的才清掉
	keptBackups  = 3
	MaxBackupAge = 30 * 24 * time.Hour
	// retryWindow：同一版的备份在这段时间里已经有了，就当是同一次升级在重试，不再存（留着最早那份）
	retryWindow = 24 * time.Hour
)

func (o Options) gooseOptions() []goose.ProviderOption {
	if o.VersionTable == "" {
		return o.Migrate
	}
	return append(slices.Clone(o.Migrate), goose.WithTableName(o.VersionTable))
}

// label 是备份文件名里写的「谁的迁移」：各用各的版本表时取表名里自己的那段。
func (o Options) label() string {
	return cmp.Or(strings.TrimPrefix(o.VersionTable, defaultVersionTable+"_"), "schema")
}

func backupPath(path, label string, version int64) string {
	return path + backupInfix + label + "-v" + strconv.FormatInt(version, 10)
}

// backupBeforeMigrate 在有待跑的迁移时，先把库原样存一份（SQLite 的 VACUUM INTO：一致的快照，库开着也能做）。
// 迁移出了错（哪怕事务回滚了）、或迁移后发现数据不对，都能拿它还原（见 Restore）。库还是空的（第一次建）时不备份。
// 不管要不要迁移，都清掉过期的、太多的备份；库很多天没写过（lastWritten）时先不清：系统时间可能不对。清不掉的只记错误，之后每天再清（PruneExpired）。
func backupBeforeMigrate(ctx context.Context, db *sql.DB, files fs.FS, path string, options Options, lastWritten time.Time) error {
	provider, err := newProvider(db, files, options.gooseOptions()...)
	if err != nil {
		return err
	}
	pending, err := provider.HasPending(ctx)
	if err != nil {
		return err
	}
	if pending {
		current, err := provider.GetDBVersion(ctx)
		if err != nil {
			return err
		}
		if current > 0 {
			if err := saveBackup(ctx, db, backupPath(path, options.label(), current)); err != nil {
				return err
			}
		}
	}
	now := time.Now()
	if !lastWritten.IsZero() && now.Sub(lastWritten) > LongIdle {
		slog.Default().Warn("库很多天没写过，系统时间可能不对：这次不清旧的备份", "db", path, "last_written", lastWritten)
		return nil
	}
	if err := pruneBackups(path, options.label(), now); err != nil {
		slog.Default().Error("清旧的备份出错（之后再清）", "db", path, "err", err)
	}
	return nil
}

func saveBackup(ctx context.Context, db *sql.DB, backup string) error {
	switch info, err := os.Stat(backup); {
	case err == nil && time.Since(info.ModTime()) < retryWindow:
		slog.Default().Warn("升级表结构之前没有再备份：这一版不久前存过，当成同一次升级在重试", "backup", backup, "saved_at", info.ModTime())
		return nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	unfinished := backup + unfinishedSuffix // 存完再改名：存到一半断了，不会留下一份看着像样的
	if err := removeIfPresent(unfinished); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, unfinished); err != nil {
		return fmt.Errorf("迁移前备份到 %s: %w", backup, err)
	}
	if err := os.Chmod(unfinished, 0o600); err != nil {
		return err
	}
	return os.Rename(unfinished, backup)
}

// ownBackup 认自己存的备份（backupPath 的写法，还原时改过名的也算），label 是哪个模块；ownUnfinished 是存到一半断了的。
// 别的名字（主人自己拷的）不认得，⛔ 不清。
var (
	ownBackup     = regexp.MustCompile(`^\.before-([a-z]+)-v[0-9]+(\.kept-[0-9]{8}-[0-9]{6})?$`)
	ownUnfinished = regexp.MustCompile(`^\.before-[a-z]+-v[0-9]+\.unfinished$`)
)

// pruneBackups 清掉 label 这个模块过期的、多出来的备份；整个库最近的一份留着。
func pruneBackups(path, label string, now time.Time) error {
	backups, err := ownBackups(path)
	if err != nil {
		return err
	}
	var failed error
	kept := 0
	for i, backup := range backups { // 新的在前
		if ownBackup.FindStringSubmatch(backup.Path[len(path):])[1] != label {
			continue
		}
		if i == 0 || kept < keptBackups && now.Sub(backup.SavedAt) < MaxBackupAge {
			kept++
			continue
		}
		failed = errors.Join(failed, removeIfPresent(backup.Path))
	}
	return failed
}

// PruneExpired 清掉 path 这个库满了 MaxBackupAge 的备份（哪个模块的都算），最近的一份不管多旧都留着；返回清了几份。
// 不重启的话打开库时那一次清理轮不到，所以每天也清一次。
func PruneExpired(path string, now time.Time) (removed int, err error) {
	backups, err := ownBackups(path)
	if err != nil {
		return 0, err
	}
	if len(backups) > 0 {
		backups = backups[1:]
	}
	halves, err := filesBeside(path, ownUnfinished.MatchString)
	for _, backup := range append(backups, halves...) {
		if now.Sub(backup.SavedAt) < MaxBackupAge {
			continue
		}
		if failed := removeIfPresent(backup.Path); failed != nil {
			err = errors.Join(err, failed)
			continue
		}
		removed++
	}
	return removed, err
}

func ownBackups(path string) ([]Backup, error) { return filesBeside(path, ownBackup.MatchString) }

// Backup 是一份升级表结构之前的备份。
type Backup struct {
	Path    string
	SavedAt time.Time
}

// Backups 列出 path 这个库的备份，新的在前。
func Backups(path string) ([]Backup, error) {
	return filesBeside(path, func(suffix string) bool {
		return strings.HasPrefix(suffix, backupInfix) && !strings.HasSuffix(suffix, unfinishedSuffix)
	})
}

// filesBeside 是和 path 同一个目录、名字是 path 加上 wanted 认的那种后缀的文件，新的在前。
func filesBeside(path string, wanted func(suffix string) bool) ([]Backup, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var backups []Backup
	for _, entry := range entries {
		if suffix, beside := strings.CutPrefix(entry.Name(), filepath.Base(path)); !beside || !wanted(suffix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		backups = append(backups, Backup{Path: filepath.Join(filepath.Dir(path), entry.Name()), SavedAt: info.ModTime()})
	}
	slices.SortFunc(backups, func(a, b Backup) int { return b.SavedAt.Compare(a.SavedAt) })
	return backups, nil
}

// replacedInfix：还原时换下来的原来那份叫 <库>.replaced-<时间>。
const replacedInfix = ".replaced-"

// ReplacedFile 是还原时换下来的一个旧文件。
type ReplacedFile struct {
	Path string
	Size int64
}

// ReplacedFiles 列出 path 这个库还原时换下来的旧文件（连同附属文件）；目录看不了时为空。
func ReplacedFiles(path string) []ReplacedFile {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil
	}
	var files []ReplacedFile
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), filepath.Base(path)+replacedInfix) {
			continue
		}
		if info, err := entry.Info(); err == nil {
			files = append(files, ReplacedFile{Path: filepath.Join(filepath.Dir(path), entry.Name()), Size: info.Size()})
		}
	}
	return files
}

// sidecars 是 SQLite 放在库文件旁边的附属文件。还没合并进库的改动在 -wal 里：只换库文件、不管它的话，SQLite 会把旧的改动
// 重新套到还原好的库上，看着没有报错，其实没还原。
var sidecars = []string{"-wal", "-shm"}

// ErrInUse：有程序开着这个库。
var ErrInUse = errors.New("有程序开着这个库")

// Restore 把 path 这个库还原成 backup 的内容；原来的（连同附属文件）改名留着，返回它的新名字。有程序开着这个库时
// 返回 ErrInUse、什么都不动：它之后写的会进换下来的那份。这个库现有的备份也改名（见 retiredInfix），内容不动。
func Restore(path, backup string) (replaced string, err error) {
	if err := checkIntact(backup); err != nil {
		return "", err
	}
	if err := checkNotInUse(path); err != nil {
		return "", err
	}
	now := time.Now().Format("20060102-150405")
	replaced = path + replacedInfix + now
	restoring := path + ".restoring" // 先整份写好再换
	if err := copyFile(backup, restoring); err != nil {
		return "", errors.Join(err, removeIfPresent(restoring))
	}
	for _, suffix := range append(slices.Clone(sidecars), "") { // 附属文件先挪走：中途断了，也不会套到还原好的库上
		if err := os.Rename(path+suffix, replaced+suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	if err := os.Rename(restoring, path); err != nil {
		return replaced, err
	}
	return replaced, retireBackups(path, now)
}

// retireBackups 把这个库现有的备份改名（还原时）。
func retireBackups(path, now string) error {
	backups, err := Backups(path)
	if err != nil {
		return err
	}
	for _, backup := range backups {
		if strings.Contains(backup.Path[len(path):], retiredInfix) { // 以前还原时改过名的
			continue
		}
		if err := os.Rename(backup.Path, backup.Path+retiredInfix+now); err != nil {
			return err
		}
	}
	return nil
}

// checkNotInUse 试着独占地打开这个库：SQLite 说忙，就是有程序开着它。别的错（库坏了、文件不见了）不拦：正是要还原的时候。
func checkNotInUse(path string) error {
	if missing, err := Missing(path); err != nil || missing {
		return err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	location := url.URL{Scheme: "file", Path: absolute, RawQuery: url.Values{"_pragma": {"locking_mode(EXCLUSIVE)"}}.Encode()}
	db, err := sql.Open("sqlite", location.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`BEGIN EXCLUSIVE; ROLLBACK`)
	var failure *sqlite.Error
	if errors.As(err, &failure) && slices.Contains([]int{sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED}, failure.Code()&0xff) { // 低 8 位是主错误码
		return fmt.Errorf("%w：%s", ErrInUse, path)
	}
	return nil
}

// checkIntact 确认这份备份打得开、没有坏。
func checkIntact(backup string) error {
	if _, err := os.Stat(backup); err != nil {
		return err
	}
	db, err := openReadOnly(backup, "immutable=1") // 备份旁边不留附属文件
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&result); err != nil {
		return fmt.Errorf("备份 %s 打不开: %w", backup, err)
	}
	if result != "ok" {
		return fmt.Errorf("备份 %s 是坏的：%s", backup, result)
	}
	return nil
}

func copyFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	return errors.Join(err, target.Sync(), target.Close())
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
