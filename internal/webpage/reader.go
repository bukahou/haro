// Package webpage 读一个公开的网页，取出上面看得见的字，一行一行的。不跑页面里的程序、不带登录信息：要登录才看得到的、打开以后才由程序填内容的
// 页面读不出来，如实说是哪一种（ReadError）。只连公网的地址（internal/publicnet），每一次跳转都重新核对。
package webpage

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
	"golang.org/x/net/publicsuffix"

	"github.com/bukahou/haro/internal/publicnet"
)

// 读一页的上限（定值）：平常的网页连同图片以外的部分几百 KB，几秒打得开。
const (
	maxBytes     = 3 << 20 // 按解压以后算
	maxRedirects = 5
	readTimeout  = 20 * time.Second
	// maxReading、maxOpening：同时去读的、同时解开的最多几页。一页下载下来最多几 MB，解开以后最多一百多 MB（见 slim.go），整个服务端只有 512 MiB
	maxReading = 4
	maxOpening = 1
)

// userAgent 是报给网站的名字：一个通用的说法，不写是谁、从哪来。
const userAgent = "Mozilla/5.0 (compatible; PageReader/1.0)"

// Problem 是为什么读不了。
type Problem string

const (
	ProblemAddress     Problem = "address"     // 不是能打开的网址
	ProblemPrivate     Problem = "private"     // 地址不在公网上（家里网络里的、本机的）
	ProblemUnreachable Problem = "unreachable" // 连不上、太慢、网站自己出错
	ProblemOffline     Problem = "offline"     // 多半是这边的网络断了，不是网站的事
	ProblemGone        Problem = "gone"        // 没有这一页（404、410）
	ProblemRefused     Problem = "refused"     // 网站不给看（要登录、拦了自动访问）
	ProblemNotText     Problem = "not_text"    // 不是网页，也不是纯文字（PDF、图片、下载的文件）
	ProblemTooLarge    Problem = "too_large"
	ProblemEmpty       Problem = "empty" // 打开是空的：多半要在浏览器里跑程序才有内容
	ProblemBusy        Problem = "busy"  // 这会儿在读别的网页，没轮上，不是网站的事
)

// ReadError 是读不了（errors.As 判断）。Err 是给日志看的，里面有网址。
type ReadError struct {
	Problem Problem
	Err     error
}

func (e *ReadError) Error() string {
	return "读网页（" + string(e.Problem) + "）: " + e.Err.Error()
}
func (e *ReadError) Unwrap() error { return e.Err }

func failed(problem Problem, format string, args ...any) error {
	return &ReadError{Problem: problem, Err: fmt.Errorf(format, args...)}
}

// Page 是读到的一页。
type Page struct {
	URL   string // 最后到的网址（跳转以后）
	Title string
	Lines []Line
}

// Reader 读网页。可以并发使用。
type Reader struct {
	client           *http.Client
	resolver         *net.Resolver // 判断域名查不到是网站的事还是这边的事（见 nameBroken）
	reading, opening chan struct{} // 占着的名额
}

// NewReader 建一个只连公网地址的。
func NewReader() *Reader { return NewReaderWith(publicnet.NewClient()) }

// NewReaderWith 用 client 去连（测试里换成连得上本机的）。
func NewReaderWith(client *http.Client) *Reader {
	limited := publicnet.LimitResponses(client, maxBytes)
	limited.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return failed(ProblemUnreachable, "跳转超过 %d 次", maxRedirects)
		}
		request.Header.Del("Referer") // 从哪一页跳来的不告诉下一个网站：网址里可能带着主人的东西
		_, err := parse(request.URL.String())
		return err
	}
	return &Reader{client: limited, resolver: net.DefaultResolver, reading: make(chan struct{}, maxReading), opening: make(chan struct{}, maxOpening)}
}

// CheckAddress 看是不是能打开的网址，返回去打开的写法（去掉 # 后面的）。连不连得上、在不在公网要真的去连才知道。
func CheckAddress(raw string) (string, error) {
	address, err := parse(raw)
	if err != nil {
		return "", err
	}
	return address.String(), nil
}

func parse(raw string) (*url.URL, error) {
	address, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil:
		return nil, failed(ProblemAddress, "%w", err)
	case address.Scheme != "http" && address.Scheme != "https":
		return nil, failed(ProblemAddress, "只打开 http、https 的网址，这个是 %q", address.Scheme)
	case address.Hostname() == "":
		return nil, failed(ProblemAddress, "没有主机名")
	case address.User != nil:
		return nil, failed(ProblemAddress, "网址里带着用户名")
	}
	address.Fragment, address.RawFragment = "", ""
	return address, nil
}

// Read 读一页。读不了时返回 *ReadError。
func (r *Reader) Read(ctx context.Context, raw string) (Page, error) {
	address, err := parse(raw)
	if err != nil {
		return Page{}, err
	}
	leave, err := enter(ctx, r.reading)
	if err != nil {
		return Page{}, err
	}
	defer leave()
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	body, err := r.fetch(ctx, address)
	if err != nil {
		return Page{}, err
	}
	leave, err = enter(ctx, r.opening)
	if err != nil {
		return Page{}, err
	}
	defer leave()
	page, err := open(ctx, body)
	if err != nil {
		return Page{}, err
	}
	page.URL = body.url
	return page, nil
}

// enter 占一个名额，返回还回去的；等到 ctx 结束还没轮上的是 ProblemBusy。
func enter(ctx context.Context, places chan struct{}) (leave func(), err error) {
	select {
	case places <- struct{}{}:
		return func() { <-places }, nil
	case <-ctx.Done():
		return nil, failed(ProblemBusy, "%w", ctx.Err())
	}
}

// download 是下载下来的一页：字已经换成 UTF-8。
type download struct {
	url    string // 跳转以后的
	isPage bool   // 网页；不是的是纯文字
	text   []byte
}

func (r *Reader) fetch(ctx context.Context, address *url.URL) (download, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return download{}, failed(ProblemAddress, "%w", err)
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "text/html, application/xhtml+xml, text/plain;q=0.8")
	response, err := r.client.Do(request)
	var lookup *net.DNSError
	if errors.As(err, &lookup) && lookup.IsTemporary && r.nameBroken(ctx, lookup.Name) {
		return download{}, failed(ProblemUnreachable, "%w", err)
	}
	if err != nil {
		return download{}, connectFailure(err)
	}
	defer response.Body.Close()
	if err := refusal(response.StatusCode); err != nil {
		return download{}, err
	}
	return receive(response)
}

// zoneTimeout：问上一级最多等多久。定值
const zoneTimeout = 5 * time.Second

// nameBroken 判断查 name 的地址时出的错是不是网站自己的（它的域名服务器坏了）：问得到上一级（.jp、.com），这边查域名就是好的。
func (r *Reader) nameBroken(ctx context.Context, name string) bool {
	zone, _ := publicsuffix.PublicSuffix(strings.ToLower(strings.TrimSuffix(name, ".")))
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), zoneTimeout)
	defer cancel()
	_, err := r.resolver.LookupNS(ctx, zone+".")
	var answered *net.DNSError
	return err == nil || errors.As(err, &answered) && answered.IsNotFound // 说「没有」也是答了
}

// connectFailure 是没连上、读到一半断了的原因。
func connectFailure(err error) error {
	var known *ReadError
	var lookup *net.DNSError
	switch {
	case errors.As(err, &known): // 跳转时退回的
		return known
	case errors.Is(err, publicnet.ErrNotPublic):
		return failed(ProblemPrivate, "%w", err)
	case errors.Is(err, publicnet.ErrTooLarge):
		return failed(ProblemTooLarge, "%w", err)
	case errors.Is(err, syscall.ENETUNREACH), errors.As(err, &lookup) && lookup.IsTemporary:
		return failed(ProblemOffline, "%w", err)
	}
	return failed(ProblemUnreachable, "%w", err)
}

// openFailure 是解开时出错的原因：标签太多的是太大，解了太久的同 connectFailure，别的是这一页的写法解不开（一层套一层套得太深）。
func openFailure(err error) error {
	switch {
	case errors.Is(err, errTooManyPieces):
		return failed(ProblemTooLarge, "%w", err)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return connectFailure(err)
	}
	return failed(ProblemNotText, "解不开: %w", err)
}

// refusal 是网站回的状态不行的原因；行的为 nil。
func refusal(status int) error {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound, status == http.StatusGone:
		return failed(ProblemGone, "网站回了 %d", status)
	case status >= 400 && status < 500:
		return failed(ProblemRefused, "网站回了 %d", status)
	}
	return failed(ProblemUnreachable, "网站回了 %d", status)
}

// receive 按网站声明的种类、字符集读出正文；没声明种类的看开头的内容判断。
func receive(response *http.Response) (download, error) {
	body := bufio.NewReader(response.Body)
	declared := response.Header.Get("Content-Type")
	if declared == "" {
		start, _ := body.Peek(512)
		declared = http.DetectContentType(start)
	}
	kind, _, err := mime.ParseMediaType(declared)
	if err != nil {
		return download{}, failed(ProblemNotText, "看不懂的种类 %q", declared)
	}
	out := download{url: response.Request.URL.String(), isPage: kind == "text/html" || kind == "application/xhtml+xml"}
	if !out.isPage && kind != "text/plain" {
		return download{}, failed(ProblemNotText, "是 %s", kind)
	}
	decoded, err := charset.NewReader(body, declared) // 声明里没写字符集的，看网页自己写的
	if err != nil {
		return download{}, connectFailure(err)
	}
	if out.text, err = io.ReadAll(decoded); err != nil {
		return download{}, connectFailure(err)
	}
	return out, nil
}

// open 取出下载下来的一页上看得见的字；ctx 结束就不接着解了。
func open(ctx context.Context, body download) (Page, error) {
	text := &stoppable{ctx: ctx, rest: bytes.NewReader(body.text)}
	var page Page
	var err error
	if body.isPage {
		var slim []byte
		if slim, err = slimmed(text); err != nil {
			return Page{}, openFailure(err)
		}
		document, err := html.Parse(&stoppable{ctx: ctx, rest: bytes.NewReader(slim)})
		if err != nil {
			return Page{}, openFailure(err)
		}
		page = textOf(document)
	} else if page.Lines, err = plainLines(text); err != nil {
		return Page{}, openFailure(err)
	}
	if len(page.Lines) == 0 {
		return Page{}, failed(ProblemEmpty, "一个字都没有")
	}
	return page, nil
}

// stoppable 在 ctx 结束以后不再给：解析器一小段一小段地读，这样停得下来。
type stoppable struct {
	ctx  context.Context
	rest *bytes.Reader
}

func (s *stoppable) Read(into []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.rest.Read(into)
}
