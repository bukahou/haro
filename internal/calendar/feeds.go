package calendar

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/bukahou/haro/internal/recurrence"
	"github.com/bukahou/haro/internal/sealing"
)

// 日历订阅：本人打开以后有一个地址，加进手机、谷歌的日历里，haro 记的日程和提醒就显示在那边。来读的不登录，知道地址就读得到，
// 所以地址里的令牌就是钥匙：库里存哈希和加密的原文，⛔ 不写进日志、错误。

const (
	// feedTokenBytes 是令牌多长（随机数）
	feedTokenBytes = 32
	// feedReadEvery：上次读取的时间最多这么久写一次库
	feedReadEvery = time.Minute
	// feedKeepsYears：结束了多久的不再放进去
	feedKeepsYears = 1
)

// ErrFeedClosed 是订阅没开，或者地址不对、换掉了、关掉了：分不出来是哪一种。
var ErrFeedClosed = errors.New("没有这个订阅地址")

// FeedToken 是地址里的那段令牌。打印、写日志时不露出来，要真的值时写 string(token)。
type FeedToken string

// String 实现 fmt.Stringer。
func (FeedToken) String() string { return "[令牌]" }

func (t FeedToken) hash() []byte {
	sum := sha256.Sum256([]byte(t))
	return sum[:]
}

// Feed 是一个人的订阅。
type Feed struct {
	Token    FeedToken // 空 = 解不开（加密的密钥换过）：原来的地址照样读得到，只是不能再给他看，要看得见就换新的
	OpenedAt time.Time // 现在这个地址是什么时候开的
	ReadAt   time.Time // 上次被读取；零值 = 没读过
}

// Feeds 管每个人的订阅地址。
type Feeds struct {
	calendar *Service
	sealer   *sealing.Sealer
}

// NewFeeds 建好；key 是加密令牌的密钥（sealing.KeySize 字节）。
func NewFeeds(calendar *Service, key []byte) (*Feeds, error) {
	sealer, err := sealing.NewSealer(key)
	if err != nil {
		return nil, err
	}
	return &Feeds{calendar: calendar, sealer: sealer}, nil
}

// feedPurpose 把加密的令牌绑在是谁的上面。
func feedPurpose(person string) string { return "calendar-feed:" + person }

func (f *Feeds) db() *sql.DB { return f.calendar.store.db }

func (f *Feeds) moment() time.Time { return f.calendar.now().UTC().Truncate(time.Second) }

// newToken 出一个新的令牌，和它加密的样子。
func (f *Feeds) newToken(person string) (token FeedToken, sealed []byte) {
	random := make([]byte, feedTokenBytes)
	_, _ = rand.Read(random) // crypto/rand.Read 不会失败（失败时程序直接退出）
	token = FeedToken(base64.RawURLEncoding.EncodeToString(random))
	return token, f.sealer.Seal([]byte(token), feedPurpose(person))
}

// Feed 是 person 的订阅；没开的 ErrFeedClosed。
func (f *Feeds) Feed(ctx context.Context, person string) (Feed, error) {
	var sealed []byte
	var opened int64
	var read sql.NullInt64
	err := f.db().QueryRowContext(ctx, `SELECT sealed_token, opened_at, read_at FROM calendar_feeds WHERE person = ?`, person).Scan(&sealed, &opened, &read)
	if errors.Is(err, sql.ErrNoRows) {
		return Feed{}, ErrFeedClosed
	}
	if err != nil {
		return Feed{}, fmt.Errorf("读订阅地址: %w", err)
	}
	feed := Feed{OpenedAt: time.Unix(opened, 0).UTC()}
	if read.Valid {
		feed.ReadAt = time.Unix(read.Int64, 0).UTC()
	}
	token, err := f.sealer.Open(sealed, feedPurpose(person))
	if err != nil {
		f.calendar.logger.Error("日历订阅：存着的地址解不开，本人看不到了，换一个新的才行", "err", err)
		return feed, nil
	}
	feed.Token = FeedToken(token)
	return feed, nil
}

// Open 打开 person 的订阅；已经开着的照原来的地址给（重发、同时点两次不换）。
func (f *Feeds) Open(ctx context.Context, person string) (Feed, error) {
	token, sealed := f.newToken(person)
	if _, err := f.db().ExecContext(ctx, `INSERT INTO calendar_feeds (person, token_hash, sealed_token, opened_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (person) DO NOTHING`, person, token.hash(), sealed, f.moment().Unix()); err != nil {
		return Feed{}, fmt.Errorf("打开订阅: %w", err)
	}
	return f.Feed(ctx, person)
}

// Renew 换一个新的地址，旧的马上读不到；没开的 ErrFeedClosed。
func (f *Feeds) Renew(ctx context.Context, person string) (Feed, error) {
	token, sealed := f.newToken(person)
	result, err := f.db().ExecContext(ctx, `UPDATE calendar_feeds SET token_hash = ?, sealed_token = ?, opened_at = ?, read_at = NULL WHERE person = ?`,
		token.hash(), sealed, f.moment().Unix(), person)
	if err != nil {
		return Feed{}, fmt.Errorf("换订阅地址: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return Feed{}, errors.Join(err, ErrFeedClosed)
	}
	return f.Feed(ctx, person)
}

// Close 关掉 person 的订阅，地址马上读不到；本来就没开的也算成了。再打开是新的地址。
func (f *Feeds) Close(ctx context.Context, person string) error {
	if _, err := f.db().ExecContext(ctx, `DELETE FROM calendar_feeds WHERE person = ?`, person); err != nil {
		return fmt.Errorf("关掉订阅: %w", err)
	}
	return nil
}

// FeedVisit 是有人拿着对的地址来读：读的是谁的。
type FeedVisit struct {
	Person string
	hash   []byte
	readAt sql.NullInt64
}

// Visit 认一个令牌；不对的 ErrFeedClosed。这个人的账号还用不用得了由调用方看。
func (f *Feeds) Visit(ctx context.Context, token FeedToken) (FeedVisit, error) {
	visit := FeedVisit{hash: token.hash()}
	err := f.db().QueryRowContext(ctx, `SELECT person, read_at FROM calendar_feeds WHERE token_hash = ?`, visit.hash).Scan(&visit.Person, &visit.readAt)
	if errors.Is(err, sql.ErrNoRows) {
		return FeedVisit{}, ErrFeedClosed
	}
	if err != nil {
		return FeedVisit{}, fmt.Errorf("认订阅地址: %w", err)
	}
	return visit, nil
}

// NoteRead 记下这一次读取的时间，feedReadEvery 以内最多写一次库。
func (f *Feeds) NoteRead(ctx context.Context, visit FeedVisit) error {
	now := f.moment()
	if since := now.Sub(time.Unix(visit.readAt.Int64, 0)); visit.readAt.Valid && since >= 0 && since < feedReadEvery {
		return nil
	}
	_, err := f.db().ExecContext(ctx, `UPDATE calendar_feeds SET read_at = ? WHERE token_hash = ?`, now.Unix(), visit.hash)
	return err
}

// Write 把 person 的日程写成订阅用的那份 iCalendar；location 是家里的时区（要有名字的）。内容没变时每次写的一样。
func (f *Feeds) Write(ctx context.Context, into io.Writer, person string, location *time.Location) error {
	now := f.moment()
	since := now.AddDate(-feedKeepsYears, 0, 0)
	events, err := f.calendar.store.ownSince(ctx, person, since)
	if err != nil {
		return err
	}
	kept := events[:0]
	for _, event := range events {
		goesOn, err := f.goesOnAfter(event, since)
		if err != nil {
			f.calendar.logger.Warn("日历订阅：重复规则解不开，这一条不放", "event", event.ID, "err", err)
			continue
		}
		if goesOn {
			kept = append(kept, event)
		}
	}
	return WriteSubscriptionICS(into, kept, location, now)
}

// goesOnAfter 判断这条日程在 at 以后还有没有哪一次没结束。
func (f *Feeds) goesOnAfter(event Event, at time.Time) (bool, error) {
	if event.Rule == "" {
		return !event.End.Before(at) && !excluded(event, event.Start), nil
	}
	option, err := recurrence.ParseOption(event.Rule, f.calendar.ruleLocation(event))
	if err != nil {
		return false, err
	}
	if option.Count == 0 && option.Until.IsZero() { // 没有尽头的不用一次一次数过去
		return true, nil
	}
	ex, err := newExpander(event, f.calendar.location)
	if err != nil {
		return false, err
	}
	_, ok := ex.after(at.Add(-ex.duration).Add(-time.Second))
	return ok, nil
}
