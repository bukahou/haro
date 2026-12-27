package appserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/calendar"
)

// 日历订阅：一个网址，加进手机、谷歌的日历里，haro 记的日程和提醒就显示在那边。管理的几个接口要登录；地址本身不登录，地址里的令牌就是钥匙：
// ⛔ 不能进日志、错误的回答。所以来读的请求整条路由自己处理，不交给会写路径的地方（契约校验、生成的代码出错时都会写）。

const (
	// feedPrefix 下面不管什么方法、什么写法的路径都归 calendarFeed。公网只放行 PathPrefix 这一段，要在它下面
	feedPrefix = PathPrefix + "calendar/feed/"
	feedSuffix = ".ics"
	// feedNoteTimeout：记上次读取的时间最多等多久；记不成照样给内容
	feedNoteTimeout = 2 * time.Second
)

// CalendarFeeds 是日历的订阅地址（calendar.Feeds 实现）。
type CalendarFeeds interface {
	Feed(ctx context.Context, person string) (calendar.Feed, error)
	Open(ctx context.Context, person string) (calendar.Feed, error)
	Renew(ctx context.Context, person string) (calendar.Feed, error)
	Close(ctx context.Context, person string) error
	Visit(ctx context.Context, token calendar.FeedToken) (calendar.FeedVisit, error)
	NoteRead(ctx context.Context, visit calendar.FeedVisit) error
	Write(ctx context.Context, into io.Writer, person string, location *time.Location) error
}

// --- 管理（要登录）

// subscription 做一件事（看、打开、换新的），写成给 App 的样子；出错时交回回答。
func (s *Server) subscription(ctx context.Context, what string, do func(feeds CalendarFeeds, person string) (calendar.Feed, error)) (appapi.CalendarSubscription, *problemReply) {
	account, denied := s.me(ctx)
	if denied != nil {
		return appapi.CalendarSubscription{}, denied
	}
	if s.opts.CalendarFeeds == nil {
		reply := s.notImplemented(ctx)
		return appapi.CalendarSubscription{}, &reply
	}
	language := s.languageOf(ctx)
	out := appapi.CalendarSubscription{Note: s.texts.say(language, "calendar.subscription_note", nil)}
	feed, err := do(s.opts.CalendarFeeds, account.OwnerPerson)
	if errors.Is(err, calendar.ErrFeedClosed) {
		return out, nil
	}
	if err != nil {
		reply := s.internalError(ctx, what, err)
		return appapi.CalendarSubscription{}, &reply
	}
	out.Enabled, out.OpenedAt, out.LastReadAt = true, &feed.OpenedAt, timeOrNil(feed.ReadAt)
	if feed.Token == "" {
		out.Note = s.texts.say(language, "calendar.subscription_unreadable", nil)
		return out, nil
	}
	address, err := feedAddress(s.opts.PublicURL, feed.Token)
	if err != nil {
		reply := s.internalError(ctx, "拼订阅地址", errors.New("App 接口的公开地址解析不了")) // err 里有整个地址，不写进日志
		return appapi.CalendarSubscription{}, &reply
	}
	out.HttpsUrl = new(address.String())
	address.Scheme = "webcal"
	out.WebcalUrl = new(address.String())
	return out, nil
}

// feedAddress 是令牌对应的订阅地址；publicURL 是 App 接口的公开根地址。
func feedAddress(publicURL string, token calendar.FeedToken) (*url.URL, error) {
	root, err := url.Parse(publicURL)
	if err != nil {
		return nil, err
	}
	return root.JoinPath(feedPrefix, string(token)+feedSuffix), nil
}

// GetCalendarSubscription 实现 appapi.StrictServerInterface。
func (s *Server) GetCalendarSubscription(ctx context.Context, _ appapi.GetCalendarSubscriptionRequestObject) (appapi.GetCalendarSubscriptionResponseObject, error) {
	out, problem := s.subscription(ctx, "读日历订阅", func(feeds CalendarFeeds, person string) (calendar.Feed, error) { return feeds.Feed(ctx, person) })
	if problem != nil {
		return *problem, nil
	}
	return appapi.GetCalendarSubscription200JSONResponse(out), nil
}

// OpenCalendarSubscription 实现 appapi.StrictServerInterface。
func (s *Server) OpenCalendarSubscription(ctx context.Context, _ appapi.OpenCalendarSubscriptionRequestObject) (appapi.OpenCalendarSubscriptionResponseObject, error) {
	out, problem := s.subscription(ctx, "打开日历订阅", func(feeds CalendarFeeds, person string) (calendar.Feed, error) { return feeds.Open(ctx, person) })
	if problem != nil {
		return *problem, nil
	}
	return appapi.OpenCalendarSubscription200JSONResponse(out), nil
}

// RenewCalendarSubscription 实现 appapi.StrictServerInterface。
func (s *Server) RenewCalendarSubscription(ctx context.Context, _ appapi.RenewCalendarSubscriptionRequestObject) (appapi.RenewCalendarSubscriptionResponseObject, error) {
	out, problem := s.subscription(ctx, "换日历订阅的地址", func(feeds CalendarFeeds, person string) (calendar.Feed, error) { return feeds.Renew(ctx, person) })
	switch {
	case problem != nil:
		return *problem, nil
	case !out.Enabled:
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "calendar.subscription_closed", nil)), nil
	}
	return appapi.RenewCalendarSubscription200JSONResponse(out), nil
}

// CloseCalendarSubscription 实现 appapi.StrictServerInterface。
func (s *Server) CloseCalendarSubscription(ctx context.Context, _ appapi.CloseCalendarSubscriptionRequestObject) (appapi.CloseCalendarSubscriptionResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.CalendarFeeds == nil {
		return s.notImplemented(ctx), nil
	}
	if err := s.opts.CalendarFeeds.Close(ctx, account.OwnerPerson); err != nil {
		return s.internalError(ctx, "关掉日历订阅", err), nil
	}
	return appapi.CloseCalendarSubscription204Response{}, nil
}

// --- 地址本身（不登录）

// calendarFeed 是订阅的内容。地址不对、换掉了、关掉了、账号用不了了的都回同一个 404；日志里只写出了什么事，不写是哪个地址、谁的。
func (s *Server) calendarFeed(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Cache-Control", "private, no-cache") // 中间的缓存不留，每次来问变没变
	header.Set("X-Robots-Tag", "noindex")
	header.Set("Referrer-Policy", "no-referrer")
	token, isFeed := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, feedPrefix), feedSuffix)
	if s.opts.CalendarFeeds == nil || !isFeed || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	}
	content, visit, err := s.feedContent(r.Context(), calendar.FeedToken(token))
	if errors.Is(err, calendar.ErrFeedClosed) {
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	}
	if err != nil {
		if r.Context().Err() == nil { // 来取的那边自己断开了的不算出错
			s.logger.Error("日历订阅：来取内容时出错", "err", err)
		}
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	noting, done := context.WithTimeout(context.WithoutCancel(r.Context()), feedNoteTimeout)
	defer done()
	if err := s.opts.CalendarFeeds.NoteRead(noting, visit); err != nil {
		s.logger.Warn("日历订阅：上次读取的时间没记上，照样给内容", "err", err)
	}
	sum := sha256.Sum256(content)
	header.Set("Content-Type", "text/calendar; charset=utf-8")
	header.Set("ETag", `"`+hex.EncodeToString(sum[:16])+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content)) // 没变的回 304；HEAD 只回头
}

// feedContent 认令牌、看账号还在不在用、写出内容。给不了的都是 calendar.ErrFeedClosed，不分是哪一种。
func (s *Server) feedContent(ctx context.Context, token calendar.FeedToken) ([]byte, calendar.FeedVisit, error) {
	visit, err := s.opts.CalendarFeeds.Visit(ctx, token)
	if err != nil {
		return nil, visit, err
	}
	list, err := s.accounts.List(ctx)
	if err != nil {
		return nil, visit, err
	}
	inUse := func(account accounts.Account) bool {
		return account.OwnerPerson == visit.Person && account.Status == accounts.StatusActive && account.DeletionDueAt.IsZero()
	}
	if !slices.ContainsFunc(list, inUse) {
		return nil, visit, calendar.ErrFeedClosed
	}
	var content bytes.Buffer
	if err := s.opts.CalendarFeeds.Write(ctx, &content, visit.Person, s.namedZone()); err != nil {
		return nil, visit, err
	}
	return content.Bytes(), visit, nil
}

// namedZone 是家里的时区，有名字的（写进 iCalendar 用；本机的时区叫「Local」，别处不认）。
func (s *Server) namedZone() *time.Location {
	if named, err := time.LoadLocation(s.opts.TimeZone); err == nil && s.opts.TimeZone != "" {
		return named
	}
	return s.opts.Calendar.Location()
}
