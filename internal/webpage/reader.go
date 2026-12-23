// Package webpage 读一个公开的网页，取出上面看得见的字，一行一行的。不跑页面里的程序、不带登录信息：要登录才看得到的、打开以后才由程序填内容的
// 页面读不出来，如实说是哪一种（ReadError）。只连公网的地址（internal/publicnet），每一次跳转都重新核对。
package webpage

import (
	"bufio"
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

	"github.com/bukahou/haro/internal/publicnet"
)

// 读一页的上限（定值）：平常的网页连同图片以外的部分几百 KB，几秒打得开。
const (
	maxBytes     = 3 << 20 // 按解压以后算
	maxRedirects = 5
	readTimeout  = 20 * time.Second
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
type Reader struct{ client *http.Client }

// NewReader 建一个只连公网地址的。
func NewReader() *Reader { return NewReaderWith(publicnet.NewClient()) }

// NewReaderWith 用 client 去连（测试里换成连得上本机的）。
func NewReaderWith(client *http.Client) *Reader {
	limited := publicnet.LimitResponses(client, maxBytes)
	limited.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return failed(ProblemUnreachable, "跳转超过 %d 次", maxRedirects)
		}
		_, err := parse(request.URL.String())
		return err
	}
	return &Reader{client: limited}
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
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return Page{}, failed(ProblemAddress, "%w", err)
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "text/html, application/xhtml+xml, text/plain;q=0.8")
	response, err := r.client.Do(request)
	if err != nil {
		return Page{}, connectFailure(err)
	}
	defer response.Body.Close()
	if err := refusal(response.StatusCode); err != nil {
		return Page{}, err
	}
	page, err := read(response)
	if err != nil {
		return Page{}, err
	}
	page.URL = response.Request.URL.String()
	return page, nil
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

// parseFailure 是读正文时出错的原因：断了、太大、太慢的同 connectFailure，别的是这一页的写法解不开（一层套一层套得太深）。
func parseFailure(err error) error {
	var network net.Error
	if errors.Is(err, publicnet.ErrTooLarge) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) {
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

// read 按网站声明的种类、字符集读出正文；没声明种类的看开头的内容判断。
func read(response *http.Response) (Page, error) {
	body := bufio.NewReader(response.Body)
	declared := response.Header.Get("Content-Type")
	if declared == "" {
		start, _ := body.Peek(512)
		declared = http.DetectContentType(start)
	}
	kind, _, err := mime.ParseMediaType(declared)
	if err != nil {
		return Page{}, failed(ProblemNotText, "看不懂的种类 %q", declared)
	}
	isPage := kind == "text/html" || kind == "application/xhtml+xml"
	if !isPage && kind != "text/plain" {
		return Page{}, failed(ProblemNotText, "是 %s", kind)
	}
	decoded, err := charset.NewReader(body, declared) // 声明里没写字符集的，看网页自己写的
	if err != nil {
		return Page{}, connectFailure(err)
	}
	var page Page
	if isPage {
		document, err := html.Parse(decoded)
		if err != nil {
			return Page{}, parseFailure(err)
		}
		page = textOf(document)
	} else if page.Lines, err = plainLines(decoded); err != nil {
		return Page{}, connectFailure(err)
	}
	if len(page.Lines) == 0 {
		return Page{}, failed(ProblemEmpty, "一个字都没有")
	}
	return page, nil
}
