package retention

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/sqliteschema"
)

const (
	month = 30 * 24 * time.Hour
	day   = 24 * time.Hour
)

// place 是一个带着 Schema 的库。
type place struct{ db *sql.DB }

func (p place) WaitedToPurge(ctx context.Context, now time.Time) (time.Duration, error) {
	return WaitedIn(ctx, p.db, now)
}

func open(t *testing.T, path string) place {
	t.Helper()
	db, err := sqliteschema.Open(t.Context(), path, migrationFiles, sqliteschema.Options{VersionTable: Schema.VersionTable})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return place{db}
}

// 从第一次启动算起头三天什么都不算到期，早就满了期限的也找得回来；满三天起照常。重启接着数。
func TestNothingExpiresInTheFirstThreeDays(t *testing.T) {
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	path := filepath.Join(t.TempDir(), "a.db")
	stored := open(t, path)
	window := NewWindow(month, FirstWait, clock)
	longAgo, recent := start.Add(-300*day), start.Add(-29*day)
	if window.Expired(longAgo) { // 还没数过：不能当成到期
		t.Error("还没数过就有到期的")
	}
	for _, step := range []struct {
		at      time.Duration
		restart bool
		left    time.Duration
	}{{0, false, 3 * day}, {time.Hour, true, 71 * time.Hour}, {day, false, 2 * day}, {day + time.Minute, true, 2*day - time.Minute}, {2 * day, false, day}, {3*day - time.Second, true, time.Second}} {
		if now = start.Add(step.at); step.restart {
			_ = stored.db.Close()
			stored, window = open(t, path), NewWindow(month, FirstWait, clock)
		}
		left, err := window.Count(t.Context(), stored)
		if err != nil || left != step.left {
			t.Fatalf("第 %v：还要等 %v，应是 %v：%v", step.at, left, step.left, err)
		}
		if !window.ExpiredBefore().IsZero() || window.Expired(longAgo) {
			t.Errorf("第 %v：不该有到期的", step.at)
		}
		if until := window.Until(longAgo); !until.Equal(start.Add(3 * day)) {
			t.Errorf("第 %v：早就删的留到 %v，应是等完那一刻", step.at, until)
		}
		if until := window.Until(recent); !until.Equal(start.Add(3 * day)) { // 满 30 天那天还在等
			t.Errorf("第 %v：刚要到期的留到 %v", step.at, until)
		}
		if until := window.Until(now); !until.Equal(now.Add(month)) {
			t.Errorf("第 %v：刚删的留到 %v", step.at, until)
		}
		if !window.FullBefore().Equal(now.Add(-month)) {
			t.Errorf("满了期限的照样数得出来：%v", window.FullBefore())
		}
	}
	now = start.Add(3 * day)
	if left, err := window.Count(t.Context(), stored); err != nil || left != 0 {
		t.Fatalf("满三天还要等 %v：%v", left, err)
	}
	if !window.Expired(longAgo) || !window.Expired(now.Add(-month)) || window.Expired(now.Add(-month+time.Second)) || !window.ExpiredBefore().Equal(now.Add(-month)) {
		t.Errorf("满三天起照平常算：%v", window.ExpiredBefore())
	}
	_ = stored.db.Close()
	stored, window = open(t, path), NewWindow(month, FirstWait, clock)
	if left, err := window.Count(t.Context(), stored); err != nil || left != 0 {
		t.Errorf("等过了，重启不用再等：%v %v", left, err)
	}
}

// 系统时间往前跳、往回拨、旧程序跑了很多天：都不会提前，也不从头算。
func TestClockJumpsDoNotShortenTheWait(t *testing.T) {
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	for name, test := range map[string]struct {
		at   []time.Duration
		left time.Duration
	}{
		"平常":     {[]time.Duration{0, day, 2 * day}, day},
		"往前跳一年":  {[]time.Duration{0, day, 365 * day}, day},
		"一开始就跳":  {[]time.Duration{0, 400 * day}, 2 * day},
		"跳了又拨回来": {[]time.Duration{0, 365 * day, day, 2 * day}, day},
		"第一次启动时钟是错的（晚了）": {[]time.Duration{0, -300 * day, -299 * day}, 2 * day},
		"退回旧程序十天再升":      {[]time.Duration{0, time.Hour, 10 * day}, 2*day - time.Hour},
	} {
		now := start
		window, stored := NewWindow(month, FirstWait, func() time.Time { return now }), open(t, "")
		var left time.Duration
		for _, at := range test.at {
			now = start.Add(at)
			var err error
			if left, err = window.Count(t.Context(), stored); err != nil {
				t.Fatal(err)
			}
		}
		if left != test.left || window.Left() != test.left {
			t.Errorf("%s：还要等 %v，应是 %v", name, left, test.left)
		}
	}
}

type broken struct{}

func (broken) WaitedToPurge(context.Context, time.Time) (time.Duration, error) {
	return 0, errors.New("盘满了")
}

// 按等得最少的那个库算（有一个换成了以前的备份，就重新等）；记不进去的照旧等；没有期限的、nil 的永远不到期。
func TestTheShortestWaitDecides(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	window := NewWindow(month, FirstWait, func() time.Time { return now })
	old, fresh := open(t, ""), open(t, "")
	for range 4 {
		if _, err := window.Count(t.Context(), old); err != nil {
			t.Fatal(err)
		}
		now = now.Add(day)
	}
	if window.Left() != 0 {
		t.Fatalf("对照：只有它时等够了：%v", window.Left())
	}
	if left, err := window.Count(t.Context(), old, fresh); err != nil || left != FirstWait {
		t.Errorf("换了一个库还要等 %v：%v", left, err)
	}
	if left, err := window.Count(t.Context(), old, broken{}); err == nil || left != FirstWait || window.Expired(now.Add(-300*day)) {
		t.Errorf("记不进去的照旧等：%v %v", left, err)
	}
	forever := NewWindow(0, 0, func() time.Time { return now })
	for name, window := range map[string]*Window{"没有期限": forever, "nil": nil} {
		if window.Expired(now.Add(-9000*day)) || !window.ExpiredBefore().IsZero() || !window.Until(now).IsZero() {
			t.Errorf("%s：不该到期", name)
		}
	}
}

// 等够了、清过以后，隔七天以上才又数到（换上了以前的备份、系统时间往前跳了很久）：重新等三天，来得及把还要的找回来。平常每天数、停几天再开的不重新等。
func TestWaitsAgainAfterALongGap(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	window, stored := NewWindow(month, FirstWait, func() time.Time { return now }), open(t, "")
	count := func(after, want time.Duration) {
		t.Helper()
		now = now.Add(after)
		if left, err := window.Count(t.Context(), stored); err != nil || left != want {
			t.Errorf("隔 %v：还要等 %v，应是 %v：%v", after, left, want, err)
		}
	}
	for _, step := range []struct{ after, want time.Duration }{{0, 3 * day}, {day, 2 * day}, {day, day}, {day, 0}, {day, 0}, {7 * day, 0}, {7*day + time.Second, 3 * day}, {day, 2 * day},
		{20 * day, day}, {day, 0}, {-30 * day, 0}, {day, 0}} {
		count(step.after, step.want)
	}
}
