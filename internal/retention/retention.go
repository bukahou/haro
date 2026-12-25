// Package retention 定删掉、去掉的东西留多久再彻底删：哪些算到期只在这里判断，彻底删、找回、撤销、写给主人看的期限都问 Window。
//
// 平常满 30 天就到期。彻底删找不回来，第一次还会把以前早就删过的一起删掉，所以升到会彻底删的程序以后先等 FirstWait：这几天什么都不算到期，
// 只把满了期限的数一遍写进日志；找回、撤销照常，早就满了期限的也找得回来。等了多久记在每个要删的库里（housekeeping_removal_wait）：
// 重启、换机器接着数，退回旧程序再升上来也接着数。等够了、已经在清了，隔了很久（sqliteschema.LongIdle）才又数到的，重新等：换上了以前的备份，或者系统时间跳了，
// 刚彻底删掉的、以为没满期限的都在里面，要给主人留出找回来的时间。
package retention

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

const (
	// FirstWait 是第一次彻底删之前先等多久。定值：够主人看到说明、把还要的找回来
	FirstWait = 3 * 24 * time.Hour
	// countedAtOnce 是两次数之间最多算等了多久：系统时间往前跳了、旧程序跑了很多天，都只算这么多
	countedAtOnce = 24 * time.Hour
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Schema 是记着等了多久的那张表：要彻底删东西的库都带上。
var Schema = sqliteschema.Schema{Files: migrationFiles, VersionTable: "goose_db_version_retention"}

// Window 是删掉的留多久。nil = 一直留着。
type Window struct {
	keep, wait time.Duration
	now        func() time.Time

	mu   sync.RWMutex
	left time.Duration // 还要等多久才开始彻底删
	ends time.Time     // 按现在的钟，等到什么时候
}

// NewWindow：删掉的留 keep（不大于 0 = 一直留着），第一次彻底删之前先等 wait（平常是 FirstWait）。Count 数够了才有到期的。
func NewWindow(keep, wait time.Duration, now func() time.Time) *Window {
	return &Window{keep: keep, wait: wait, now: now, left: wait, ends: now().Add(wait)}
}

// Place 是一处要彻底删的东西：数到 now 为止它的库等了多久（平常就是 WaitedIn）。
type Place interface {
	WaitedToPurge(ctx context.Context, now time.Time) (time.Duration, error)
}

// PlaceFunc 把一个数等了多久的方法当成 Place。
type PlaceFunc func(ctx context.Context, now time.Time) (time.Duration, error)

// WaitedToPurge 实现 Place。
func (f PlaceFunc) WaitedToPurge(ctx context.Context, now time.Time) (time.Duration, error) {
	return f(ctx, now)
}

// WaitedIn 数到 now 为止等了多久，记进 db（带着 Schema 的）；第一次、等够了以后隔了很久才又数到的是 0。
func WaitedIn(ctx context.Context, db *sql.DB, now time.Time) (time.Duration, error) {
	return WaitedFor(ctx, db, "", now)
}

// WaitedFor 同 WaitedIn，是 what 这一类自己等了多久：库里别的几类早就等够了，后来又加一类要彻底删的，它照样从头等。
func WaitedFor(ctx context.Context, db *sql.DB, what string, now time.Time) (time.Duration, error) {
	var waited int64
	if err := db.QueryRowContext(ctx, `INSERT INTO housekeeping_removal_wait (what, started_at, counted_at, waited) VALUES (?5, ?1, ?1, 0)
		ON CONFLICT (what) DO UPDATE SET waited = CASE WHEN waited >= ?3 AND ?1 - counted_at > ?4 THEN 0 ELSE waited + MIN(MAX(?1 - counted_at, 0), ?2) END, counted_at = ?1 RETURNING waited`,
		now.Unix(), int64(countedAtOnce/time.Second), int64(FirstWait/time.Second), int64(sqliteschema.LongIdle/time.Second), what).Scan(&waited); err != nil {
		return 0, fmt.Errorf("记下彻底删之前等了多久: %w", err)
	}
	return time.Duration(waited) * time.Second, nil
}

// Count 问要彻底删东西的每一处等了多久，返回还要等多久（按等得最少的那处算）。没数成的照数之前的样子。启动时、每次要彻底删之前调用。
func (w *Window) Count(ctx context.Context, places ...Place) (time.Duration, error) {
	now := w.now()
	var left time.Duration
	for _, place := range places {
		waited, err := place.WaitedToPurge(ctx, now)
		if err != nil {
			return w.Left(), err
		}
		left = max(left, w.wait-waited)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.left, w.ends = left, now.Add(left)
	return left, nil
}

// Left 是还要等多久才开始彻底删（上次数的时候）；0 = 不用等了。
func (w *Window) Left() time.Duration {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.left
}

// FullBefore：在这时或更早删掉的已经满了期限；一直留着的是零值。
func (w *Window) FullBefore() time.Time {
	if w == nil || w.keep <= 0 {
		return time.Time{}
	}
	return w.now().Add(-w.keep)
}

// ExpiredBefore：在这时或更早删掉的到期了（要彻底删；还没删到的也不给找回）。零值 = 没有到期的（一直留着，或者还在等）。
func (w *Window) ExpiredBefore() time.Time {
	if w == nil || w.Left() > 0 {
		return time.Time{}
	}
	return w.FullBefore()
}

// Expired 判断 removed 那时删掉的到期没有。
func (w *Window) Expired(removed time.Time) bool {
	before := w.ExpiredBefore()
	return !before.IsZero() && !removed.After(before)
}

// Until 是 removed 那时删掉的最晚什么时候还找得回来；一直留着的是零值。
func (w *Window) Until(removed time.Time) time.Time {
	if w == nil || w.keep <= 0 {
		return time.Time{}
	}
	until := removed.Add(w.keep)
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.left > 0 && until.Before(w.ends) {
		return w.ends
	}
	return until
}

// Full 是满了期限的有几条、最早是什么时候删的。
type Full struct {
	Count  int
	Oldest time.Time // 一条都没有时为零值
}

// CountFull 数 table 里 before 或更早删的；deletedAt 是记着什么时候删的那一列（Unix 秒，没删的是 NULL）。
func CountFull(ctx context.Context, db sqliteschema.Querier, table, deletedAt string, before time.Time) (Full, error) {
	var full Full
	var oldest sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(`+deletedAt+`) FROM `+table+` WHERE `+deletedAt+` <= ?`, before.Unix()).Scan(&full.Count, &oldest); err != nil {
		return Full{}, fmt.Errorf("数 %s 里满了期限的: %w", table, err)
	}
	if oldest.Valid {
		full.Oldest = time.Unix(oldest.Int64, 0)
	}
	return full, nil
}
