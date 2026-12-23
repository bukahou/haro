package briefing

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"time"

	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/sqliteschema"
	"github.com/bukahou/haro/internal/weather"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// versionTable 是这里的表结构的版本记在哪张表（和同一个库文件里别的模块分开）。
const versionTable = "goose_db_version_briefing"

// keepDays：出过没有、每天的天气留几天。只看今天的和前一天的，多留几天好查问题。定值
const keepDays = 14

// Store 把出过哪一份、每天的天气存在 SQLite（和日程、提醒、记事同一个库文件）。
type Store struct{ db *sql.DB }

// OpenStore 打开（没有就建）库文件，把简报的表升到最新。path 为空 = 只在内存里。
func OpenStore(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteschema.Open(ctx, path, migrationFiles, sqliteschema.Options{VersionTable: versionTable})
	if err != nil {
		return nil, fmt.Errorf("打开简报的数据库 %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Outcome 是一份简报怎么出的。
type Outcome string

const (
	OutcomeNone   Outcome = ""       // 还没出
	OutcomeEmpty  Outcome = "empty"  // 那时没有要说的，没出
	OutcomePosted Outcome = "posted" // 家里没出声，只放进主对话
	OutcomeChimed Outcome = "chimed"
	OutcomeSpoken Outcome = "spoken"
)

// outcome 是这一份出过没有、怎么出的，和什么时候。
func (s *Store) outcome(ctx context.Context, person string, day time.Time, edition outreach.Edition) (outcome Outcome, at time.Time, err error) {
	var seconds int64
	err = s.db.QueryRowContext(ctx, `SELECT outcome, at FROM briefings WHERE person = ? AND day = ? AND edition = ?`,
		person, day.Format(time.DateOnly), edition).Scan(&outcome, &seconds)
	if errors.Is(err, sql.ErrNoRows) {
		return OutcomeNone, time.Time{}, nil
	}
	return outcome, time.Unix(seconds, 0), err
}

// record 记下这一份出过了，顺便去掉老的。
func (s *Store) record(ctx context.Context, person string, day time.Time, edition outreach.Edition, outcome Outcome, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO briefings (person, day, edition, outcome, at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET outcome = excluded.outcome, at = excluded.at`, person, day.Format(time.DateOnly), edition, outcome, at.Unix()); err != nil {
		return fmt.Errorf("记下出过简报: %w", err)
	}
	old := day.AddDate(0, 0, -keepDays).Format(time.DateOnly)
	for _, statement := range []string{`DELETE FROM briefings WHERE day < ?`, `DELETE FROM briefing_weather WHERE day < ?`} {
		if _, err := s.db.ExecContext(ctx, statement, old); err != nil {
			return fmt.Errorf("清老的简报记录: %w", err)
		}
	}
	return nil
}

// dayWeather 是一天的天气（最近一次查到的）；没有的项是 nil。
type dayWeather struct {
	place              string
	high, low          *float64
	rainChance, rainMM *float64
	fetchedAt          time.Time
}

// weatherOn 是这个人那一天最近一次查到的天气；没查过时 ok 为 false。
func (s *Store) weatherOn(ctx context.Context, person string, day time.Time) (found dayWeather, ok bool, err error) {
	var fetched int64
	err = s.db.QueryRowContext(ctx, `SELECT place, high, low, rain_chance, rain_mm, fetched_at FROM briefing_weather WHERE person = ? AND day = ?`,
		person, day.Format(time.DateOnly)).Scan(&found.place, &found.high, &found.low, &found.rainChance, &found.rainMM, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return dayWeather{}, false, nil
	}
	found.fetchedAt = time.Unix(fetched, 0)
	return found, err == nil, err
}

// keepWeather 存下查到的几天。同一个地方再查时没给的气温（那天快过完了，来源不再给最高温）留着原来的；搬了家的整个换掉。
func (s *Store) keepWeather(ctx context.Context, person, place string, days []weather.DayCast, at time.Time) error {
	for _, day := range days {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO briefing_weather (person, day, place, high, low, rain_chance, rain_mm, fetched_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT DO UPDATE SET high = CASE WHEN place = excluded.place THEN COALESCE(excluded.high, high) ELSE excluded.high END,
			low = CASE WHEN place = excluded.place THEN COALESCE(excluded.low, low) ELSE excluded.low END,
			rain_chance = excluded.rain_chance, rain_mm = excluded.rain_mm, place = excluded.place, fetched_at = excluded.fetched_at`,
			person, day.Date, place, day.High, day.Low, day.RainChancePercent, day.RainMillimeters, at.Unix()); err != nil {
			return fmt.Errorf("存天气: %w", err)
		}
	}
	return nil
}

// ErasePerson 删掉这个人的（彻底删账号时用）。
func (s *Store) ErasePerson(ctx context.Context, person string) error {
	return sqliteschema.ErasePerson(ctx, s.db, person, `DELETE FROM briefings WHERE person = ?`, `DELETE FROM briefing_weather WHERE person = ?`)
}
