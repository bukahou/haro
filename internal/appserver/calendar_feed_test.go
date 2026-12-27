package appserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/sealing"
)

// feedFixture 是开着日历订阅的 App 接口；日志（全部级别，连同标准库的）都收在 logs 里。
type feedFixture struct {
	fixture
	events *calendar.Service
	feeds  *troubledFeeds
	users  *troubledAccounts
	logs   *lockedBuffer
	from   int // 每个请求换一个来源，免得碰上限流
}

type lockedBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// troubledFeeds、troubledAccounts 照原样转给真的那个；哪一步的错误不为空就在那一步出错。
type troubledFeeds struct {
	CalendarFeeds
	visiting, writing, noting error
}

func (f *troubledFeeds) Visit(ctx context.Context, token calendar.FeedToken) (calendar.FeedVisit, error) {
	if f.visiting != nil {
		return calendar.FeedVisit{}, f.visiting
	}
	return f.CalendarFeeds.Visit(ctx, token)
}

func (f *troubledFeeds) Write(ctx context.Context, into io.Writer, person string, location *time.Location) error {
	if f.writing != nil {
		return f.writing
	}
	return f.CalendarFeeds.Write(ctx, into, person, location)
}

func (f *troubledFeeds) NoteRead(ctx context.Context, visit calendar.FeedVisit) error {
	if f.noting != nil {
		return f.noting
	}
	return f.CalendarFeeds.NoteRead(ctx, visit)
}

type troubledAccounts struct {
	*accounts.Store
	listing error
}

func (a *troubledAccounts) List(ctx context.Context) ([]accounts.Account, error) {
	if a.listing != nil {
		return nil, a.listing
	}
	return a.Store.List(ctx)
}

func newFeedFixture(t *testing.T) *feedFixture {
	t.Helper()
	f := &feedFixture{logs: &lockedBuffer{}}
	store, err := calendar.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	previous, output := slog.Default(), log.Writer()
	slog.SetDefault(logger) // 标准库的 log 也跟着进来
	t.Cleanup(func() { slog.SetDefault(previous); log.SetOutput(output) })
	f.events = calendar.NewService(store, calendar.Options{Location: tokyo, Logger: logger})
	feeds, err := calendar.NewFeeds(f.events, make([]byte, sealing.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	f.feeds, f.users = &troubledFeeds{CalendarFeeds: feeds}, &troubledAccounts{}
	f.fixture = newChatFixtureWith(t, echoModel{}, nil, func(options *Options) {
		f.users.Store = options.Accounts.(*accounts.Store)
		options.Calendar, options.CalendarFeeds, options.PublicURL, options.TimeZone, options.Logger, options.Accounts = f.events, f.feeds, "https://haro.example.com/", "Asia/Tokyo", logger, f.users
	})
	return f
}

// fetch 像日历 App 那样来取（不登录），address 是订阅地址或者路径；返回状态、头（去掉每次都不同的 Date）、正文。
func (f *feedFixture) fetch(t *testing.T, method, address string, headers ...string) (int, http.Header, string) {
	t.Helper()
	for _, scheme := range []string{"https", "webcal"} {
		address = strings.TrimPrefix(address, scheme+"://haro.example.com")
	}
	request, err := http.NewRequest(method, f.server.URL+address, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.from++
	request.Header.Set("CF-Connecting-IP", fmt.Sprintf("203.0.113.%d", f.from%250))
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	response.Header.Del("Date")
	return response.StatusCode, response.Header, string(body)
}

const subscriptionPath = "/api/v1/calendar/subscription"

// opened 打开 token 这个账号的订阅，返回 https 的地址。
func (f *feedFixture) opened(t *testing.T, token string) string {
	t.Helper()
	status, body := f.call(t, "PUT", subscriptionPath, token, "")
	address, _ := body["https_url"].(string)
	if status != 200 || body["enabled"] != true || address == "" {
		t.Fatalf("打开：%d %v", status, body)
	}
	return address
}

// 管理：默认关着；打开、再点一次是同一个地址，两种写法；换新的、关掉、再开；没开的换不了；各人各的；说明按语言写；没登录的 401。
func TestCalendarSubscriptionOverHTTP(t *testing.T) {
	f := newFeedFixture(t)
	owner, guest := f.adminKey.AccessToken, f.member(t, "客人")
	if _, config := f.call(t, "GET", "/api/v1/client-config", "", ""); config["features"].(map[string]any)["calendar_subscription"] != true {
		t.Errorf("开关：%v", config["features"])
	}
	for language, part := range map[string]string{"zh": "备注、要办的、从手机日历同步进来的都不在里面", "ja": "メモ、やること", "en": "Notes, to-dos"} {
		status, body := f.call(t, "GET", subscriptionPath, owner, "", "Accept-Language", language)
		if note, _ := body["note"].(string); status != 200 || body["enabled"] != false || !strings.Contains(note, part) {
			t.Errorf("默认关着（%s）：%d %v", language, status, body)
		}
		for _, key := range []string{"https_url", "webcal_url", "opened_at", "last_read_at"} {
			if value, given := body[key]; !given || value != nil {
				t.Errorf("没开时 %s 应写明是 null：%v", key, value)
			}
		}
	}
	if status, body := f.call(t, "POST", subscriptionPath+"/renew", owner, "", "Accept-Language", "zh"); status != 409 || body["code"] != "conflict" || body["detail"] != "订阅还没打开" {
		t.Errorf("没开的换新的：%d %v", status, body)
	}
	address := f.opened(t, owner)
	_, body := f.call(t, "GET", subscriptionPath, owner, "")
	if !strings.HasPrefix(address, "https://haro.example.com/api/v1/calendar/feed/") || !strings.HasSuffix(address, ".ics") ||
		body["webcal_url"] != strings.Replace(address, "https://", "webcal://", 1) || body["https_url"] != address || body["opened_at"] == nil || body["last_read_at"] != nil {
		t.Errorf("开着：%v", body)
	}
	if again := f.opened(t, owner); again != address {
		t.Error("再点一次换了地址")
	}
	if theirs := f.opened(t, guest); theirs == address {
		t.Error("两个人的地址一样")
	}
	if status, _, _ := f.fetch(t, "GET", address); status != 200 {
		t.Errorf("取：%d", status)
	}
	if _, body := f.call(t, "GET", subscriptionPath, owner, ""); body["last_read_at"] == nil {
		t.Errorf("取过了：%v", body)
	}
	status, renewed := f.call(t, "POST", subscriptionPath+"/renew", owner, "")
	if status != 200 || renewed["https_url"] == address || renewed["https_url"] == nil || renewed["last_read_at"] != nil {
		t.Errorf("换新的：%d %v", status, renewed)
	}
	for range 2 {
		if status, _ := f.call(t, "DELETE", subscriptionPath, owner, ""); status != 204 {
			t.Errorf("关：%d", status)
		}
	}
	if _, body := f.call(t, "GET", subscriptionPath, owner, ""); body["enabled"] != false || body["https_url"] != nil {
		t.Errorf("关了：%v", body)
	}
	if back := f.opened(t, owner); back == address || back == renewed["https_url"] {
		t.Error("再开应是新的地址")
	}
	for _, request := range [][2]string{{"GET", subscriptionPath}, {"PUT", subscriptionPath}, {"DELETE", subscriptionPath}, {"POST", subscriptionPath + "/renew"}} {
		if status, _ := f.call(t, request[0], request[1], "", ""); status != 401 {
			t.Errorf("没登录 %s %s：%d", request[0], request[1], status)
		}
	}
}

// 地址本身：不登录就取得到，头写对；没变的回 304，也算读过；HEAD 只有头；改了日程就不再是 304。
func TestCalendarFeedOverHTTP(t *testing.T) {
	f := newFeedFixture(t)
	owner := f.adminKey.AccessToken
	start := time.Now().UTC().Truncate(time.Hour).Add(24 * time.Hour)
	event := fmt.Sprintf(`{"title":"看牙医","notes":"带上医保卡","location":"三楼","start":%q,"end":%q,"all_day":false,"alerts":[600],"alert_terminal":false,"alert_phone":true}`,
		start.Format(time.RFC3339), start.Add(time.Hour).Format(time.RFC3339))
	if status, body := f.call(t, "POST", "/api/v1/calendar/events", owner, event); status != 201 {
		t.Fatalf("%d %v", status, body)
	}
	address := f.opened(t, owner)
	status, header, body := f.fetch(t, "GET", address)
	if status != 200 || !strings.Contains(body, "SUMMARY:看牙医\r\nLOCATION:三楼") || strings.Contains(body, "医保卡") || strings.Contains(body, "VALARM") || !strings.Contains(body, "TZID:Asia/Tokyo") {
		t.Errorf("内容：%d %s", status, body)
	}
	for key, want := range map[string]string{"Content-Type": "text/calendar; charset=utf-8", "Cache-Control": "private, no-cache", "X-Content-Type-Options": "nosniff", "X-Robots-Tag": "noindex",
		"Referrer-Policy": "no-referrer", "Content-Length": fmt.Sprint(len(body))} {
		if header.Get(key) != want {
			t.Errorf("%s：%q，应是 %q", key, header.Get(key), want)
		}
	}
	tag := header.Get("ETag")
	if _, again, _ := f.fetch(t, "GET", address); tag == "" || again.Get("ETag") != tag {
		t.Errorf("没变的 ETag 要一样：%q %q", tag, again.Get("ETag"))
	}
	if status, head, body := f.fetch(t, "HEAD", address); status != 200 || body != "" || head.Get("ETag") != tag || head.Get("Content-Length") != header.Get("Content-Length") {
		t.Errorf("HEAD：%d %v %q", status, head, body)
	}
	f.call(t, "POST", subscriptionPath+"/renew", owner, "") // 清掉读过的时间，看 304 记不记
	address = f.opened(t, owner)
	for _, known := range []string{tag, "W/" + tag, `"别的", ` + tag} { // 中间的 CDN 压缩过的会变成弱的写法
		if status, header, body := f.fetch(t, "GET", address, "If-None-Match", known); status != 304 || body != "" || header.Get("ETag") != tag || header.Get("Cache-Control") != "private, no-cache" {
			t.Errorf("没变的（%s）：%d %v %q", known, status, header, body)
		}
	}
	if _, body := f.call(t, "GET", subscriptionPath, owner, ""); body["last_read_at"] == nil {
		t.Error("304 也算读过")
	}
	f.call(t, "POST", "/api/v1/calendar/events", owner, strings.Replace(event, "看牙医", "再看一次", 1))
	if status, _, body := f.fetch(t, "GET", address, "If-None-Match", tag); status != 200 || !strings.Contains(body, "再看一次") {
		t.Errorf("改了以后：%d %s", status, body)
	}
}

// 给不了的都是同一个 404，头、正文一个字都不差，看不出是哪一种：随便写的、换掉的、关掉的、账号停用的、正在注销的、没开这个功能的、方法不对的、
// 不是 .ics 的。撤销注销、恢复账号以后照旧能用。
func TestCalendarFeedRefusalsLookTheSame(t *testing.T) {
	f := newFeedFixture(t)
	ctx, owner := t.Context(), f.adminKey.AccessToken
	member := func(name string) (accounts.Account, string) {
		t.Helper()
		token := f.member(t, name)
		account, err := f.store.BySubject(ctx, "sub-"+name)
		if err != nil {
			t.Fatal(err)
		}
		return account, f.opened(t, token)
	}
	replaced := f.opened(t, owner)
	f.call(t, "POST", subscriptionPath+"/renew", owner, "")
	good := f.opened(t, owner)
	closedToken := f.member(t, "关掉的")
	closed := f.opened(t, closedToken)
	f.call(t, "DELETE", subscriptionPath, closedToken, "")
	disabledAccount, disabled := member("停用的")
	closingAccount, closing := member("注销的")
	for _, address := range []string{good, disabled, closing} { // 对照：原来都取得到
		if status, _, _ := f.fetch(t, "GET", address); status != 200 {
			t.Fatalf("对照：%d", status)
		}
	}
	if _, err := f.store.Disable(ctx, disabledAccount.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CloseAccount(ctx, closingAccount.ID, nil); err != nil {
		t.Fatal(err)
	}
	const random = "/api/v1/calendar/feed/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA.ics"
	wantStatus, wantHeader, wantBody := f.fetch(t, "GET", random)
	if wantStatus != 404 || !strings.Contains(wantBody, `"code":"not_found"`) || wantHeader.Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("随便写的：%d %v %s", wantStatus, wantHeader, wantBody)
	}
	same := func(name, method, address string) {
		t.Helper()
		status, header, body := f.fetch(t, method, address)
		if status != wantStatus || fmt.Sprint(header) != fmt.Sprint(wantHeader) || body != wantBody {
			t.Errorf("%s 和随便写的不一样：%d %v %s", name, status, header, body)
		}
	}
	same("换掉的", "GET", replaced)
	same("关掉的", "GET", closed)
	same("账号停用的", "GET", disabled)
	same("正在注销的", "GET", closing)
	same("没有 .ics", "GET", strings.TrimSuffix(good, ".ics"))
	same("后面多一段", "GET", good+"/x.ics")
	same("空的", "GET", "/api/v1/calendar/feed/.ics")
	same("只有前面那段", "GET", "/api/v1/calendar/feed/")
	for _, method := range []string{"POST", "PUT", "DELETE", "PATCH", "OPTIONS"} {
		same(method, method, good)
	}
	if status, _, _ := f.fetch(t, "HEAD", replaced); status != 404 {
		t.Errorf("HEAD：%d", status)
	}
	if _, err := f.store.ReopenAccount(ctx, closingAccount.ID); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := f.fetch(t, "GET", closing); status != 200 {
		t.Errorf("撤销注销以后：%d", status)
	}

	off := newChatFixture(t) // 没开这个功能
	plain := &feedFixture{fixture: off}
	for _, address := range []string{good, random} {
		if status, header, body := plain.fetch(t, "GET", address); status != 404 || body != wantBody || fmt.Sprint(header) != fmt.Sprint(wantHeader) {
			t.Errorf("没开的服务端：%d %v %s", status, header, body)
		}
	}
	for _, request := range [][2]string{{"GET", subscriptionPath}, {"PUT", subscriptionPath}, {"DELETE", subscriptionPath}, {"POST", subscriptionPath + "/renew"}} {
		if status, body := off.call(t, request[0], request[1], off.adminKey.AccessToken, ""); status != http.StatusNotImplemented || body["code"] != "not_implemented" {
			t.Errorf("没开的 %s %s：%d %v", request[0], request[1], status, body)
		}
	}
	if _, config := off.call(t, "GET", "/api/v1/client-config", "", ""); config["features"].(map[string]any)["calendar_subscription"] != false {
		t.Errorf("没开的开关：%v", config["features"])
	}
}

// 令牌不出现在日志里、也不出现在出错的回答里：正常的、不对的、每一步出错的、方法不对的、被限流的都看一遍；出了错日志里要看得出出过事。
func TestFeedTokenNeverReachesTheLogs(t *testing.T) {
	f := newFeedFixture(t)
	address := f.opened(t, f.adminKey.AccessToken)
	token := strings.TrimSuffix(address[strings.LastIndex(address, "/")+1:], ".ics")
	if len(token) != 43 {
		t.Fatalf("对照：令牌是 %d 个字", len(token))
	}
	broken := errors.New("database disk image is malformed (11)")
	for name, c := range map[string]struct {
		trouble func(on error)
		status  int
	}{
		"正常的":     {func(error) {}, 200},
		"认令牌出错":   {func(on error) { f.feeds.visiting = on }, 500},
		"读账号出错":   {func(on error) { f.users.listing = on }, 500},
		"写内容出错":   {func(on error) { f.feeds.writing = on }, 500},
		"记读过的没记上": {func(on error) { f.feeds.noting = on }, 200},
	} {
		before := len(f.logs.String())
		c.trouble(broken)
		status, header, body := f.fetch(t, "GET", address)
		c.trouble(nil)
		written := f.logs.String()[before:]
		if status != c.status || strings.Contains(fmt.Sprint(header), token) || (status != 200 && strings.Contains(body, token)) {
			t.Errorf("%s：%d %v", name, status, header)
		}
		if wrong := name != "正常的"; wrong != strings.Contains(written, "日历订阅") {
			t.Errorf("%s：日志里写的是 %q", name, written)
		}
		if name == "记读过的没记上" && !strings.Contains(body, "END:VCALENDAR") {
			t.Errorf("照样给内容：%s", body)
		}
	}
	for name, request := range map[string][2]string{"换掉一个字": {"GET", strings.Replace(address, token, token[:42]+"-", 1)}, "方法不对": {"POST", address}, "带着查询": {"GET", address + "?x=1"},
		"没有后缀": {"GET", strings.TrimSuffix(address, ".ics")}, "后面多一段": {"GET", address + "/" + token}, "前面写错": {"GET", strings.Replace(address, "/feed/", "/feeds/", 1)},
		"大写的路径": {"GET", strings.Replace(address, "/feed/", "/Feed/", 1)}, "编过码的": {"GET", strings.Replace(address, "/feed/", "/%66eed/", 1)}, "带着登录": {"PUT", strings.Replace(address, "/feed/", "/subscription/", 1)}} {
		if _, header, body := f.fetch(t, request[0], request[1]); strings.Contains(body, token) || strings.Contains(fmt.Sprint(header), token) {
			t.Errorf("%s 的回答里有令牌：%v %s", name, header, body)
		}
	}
	for range feedPerMinute {
		if status, header, body := f.fetch(t, "GET", address, "CF-Connecting-IP", "198.51.100.7"); status == 429 && strings.Contains(fmt.Sprint(header)+body, token) {
			t.Error("限流的回答里有令牌")
		}
	}
	f.call(t, "GET", subscriptionPath, f.adminKey.AccessToken, "")
	f.call(t, "POST", subscriptionPath+"/renew", f.adminKey.AccessToken, "")
	logs := f.logs.String()
	if strings.Contains(logs, token) {
		t.Errorf("日志里有令牌：%s", logs)
	}
	if !strings.Contains(logs, broken.Error()) { // 对照：日志真的收着
		t.Error("出了错日志里什么都没有")
	}
}

// 限流单独一档：来取订阅的用光了，别的接口照常；别的来源不受影响。
func TestCalendarFeedHasItsOwnRateLimit(t *testing.T) {
	f := newFeedFixture(t)
	address := f.opened(t, f.adminKey.AccessToken)
	const source = "198.51.100.9"
	served, refused := 0, 0
	for range feedPerMinute {
		switch status, header, body := f.fetch(t, "GET", address, "CF-Connecting-IP", source); status {
		case 200:
			served++
		case 429:
			if refused++; header.Get("Retry-After") == "" || !strings.Contains(body, `"code":"rate_limited"`) {
				t.Errorf("429 照旧的写法：%v %s", header, body)
			}
		default:
			t.Errorf("%d %s", status, body)
		}
	}
	if served < feedPerMinute/2 || refused == 0 {
		t.Errorf("给了 %d 次，拦了 %d 次", served, refused)
	}
	if status, _ := f.call(t, "GET", "/api/v1/me", f.adminKey.AccessToken, "", "CF-Connecting-IP", source); status != 200 {
		t.Errorf("同一个来源的别的接口：%d", status)
	}
	if status, _, _ := f.fetch(t, "GET", address, "CF-Connecting-IP", "198.51.100.10"); status != 200 {
		t.Errorf("别的来源：%d", status)
	}
}

// 加密的密钥换过：写明看不到了、换一个新的，不当成没开；原来的地址照样能用。
func TestSubscriptionAfterTheKeyChanged(t *testing.T) {
	f := newFeedFixture(t)
	address := f.opened(t, f.adminKey.AccessToken)
	material := make([]byte, sealing.KeySize)
	material[0] = 1
	feeds, err := calendar.NewFeeds(f.events, material)
	if err != nil {
		t.Fatal(err)
	}
	f.feeds.CalendarFeeds = feeds
	status, body := f.call(t, "GET", subscriptionPath, f.adminKey.AccessToken, "", "Accept-Language", "zh")
	if note, _ := body["note"].(string); status != 200 || body["enabled"] != true || body["https_url"] != nil || body["webcal_url"] != nil || !strings.Contains(note, "换一个新的") {
		t.Errorf("%d %v", status, body)
	}
	if status, _, _ := f.fetch(t, "GET", address); status != 200 {
		t.Errorf("原来的地址：%d", status)
	}
	if status, body := f.call(t, "POST", subscriptionPath+"/renew", f.adminKey.AccessToken, ""); status != 200 || body["https_url"] == nil {
		t.Errorf("换新的：%d %v", status, body)
	}
}
