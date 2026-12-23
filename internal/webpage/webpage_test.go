package webpage

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/text/encoding/japanese"

	"github.com/bukahou/haro/internal/publicnet"
)

// site 是一个公网上的假网站（site.example）：别的地址照样走只连公网的那条路。
type site struct{ http.Handler }

func (s site) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Hostname() != "site.example" {
		return publicnet.NewClient().Transport.RoundTrip(request)
	}
	recorder := httptest.NewRecorder()
	s.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

func readerOf(handler http.HandlerFunc) *Reader {
	return NewReaderWith(&http.Client{Transport: site{handler}})
}

func texts(page Page) []string {
	var lines []string
	for _, line := range page.Lines {
		lines = append(lines, line.Text)
	}
	return lines
}

// 看得见的字按块一行一行取：脚本、样式、藏起来的不要；行内的标签不断行，表格一行是一行，换行标签断开。
func TestTextOfAPage(t *testing.T) {
	const body = `<!doctype html><html><head><title> 耳机 |
		甲店 </title><style>p{color:red}</style><script>var price = "1円"</script></head><body>
		<nav><ul><li><a href="/">首页</a></li><li>耳机</li></ul></nav>
		<div id="item"><h1>耳机 <small>X-1</small></h1><p>价格：<b>12,800</b><span>円</span>（税込）</p>
		<div hidden>藏着的一</div><div style="color:red; DISPLAY : none !important">藏着的二</div><p style="visibility:hidden">藏着的三</p>
		<noscript>请打开脚本</noscript><template><p>模板</p></template><!-- 注释 --><textarea>表单</textarea></div>
		<table><tr><th>尺寸</th><th>库存</th></tr><tr><td>M</td><td>有</td></tr></table>第一行<br>第二行<svg><title>图标</title><text>图里的字</text></svg></body></html>`
	page, err := readerOf(func(w http.ResponseWriter, r *http.Request) {
		if agent := r.Header.Get("User-Agent"); agent != userAgent || r.Header.Get("Cookie")+r.Header.Get("Referer") != "" {
			t.Errorf("报给网站的：%q", r.Header)
		}
		_, _ = io.WriteString(w, body)
	}).Read(t.Context(), "https://site.example/a#part")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"首页", "耳机", "耳机 X-1", "价格：12,800円（税込）", "尺寸 库存", "M 有", "第一行", "第二行"}
	if got := texts(page); !slices.Equal(got, want) || page.Title != "耳机 | 甲店" || page.URL != "https://site.example/a" {
		t.Errorf("%q %q %s", got, page.Title, page.URL)
	}
	if path := page.Lines[3].Path; path != " html body div#item p" {
		t.Errorf("价格那行的位置：%q", path)
	}
}

// 网页在哪一块：清单里的各条位置一样，几行共同在的那一块认得出来，别处的不在里面。
func TestContainer(t *testing.T) {
	page, err := readerOf(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<html><body><ul class="news top"><li class="b a"><a>一</a></li><li class="a b"><a>二</a></li><li id="x3"><a>三</a></li></ul><ul class="newsletter"><li>广告</li></ul></body></html>`)
	}).Read(t.Context(), "https://site.example/")
	if err != nil || len(page.Lines) != 4 {
		t.Fatal(page, err)
	}
	paths := func(lines ...int) (out []string) {
		for _, i := range lines {
			out = append(out, page.Lines[i].Path)
		}
		return out
	}
	if page.Lines[0].Path != page.Lines[1].Path {
		t.Errorf("清单里的两条：%q %q", page.Lines[0].Path, page.Lines[1].Path)
	}
	list := Container(paths(0, 2))
	if list != " html body ul.news.top" || !page.Lines[1].Within(list) || page.Lines[3].Within(list) {
		t.Errorf("共同在的那一块：%q", list)
	}
	if one := Container(paths(2)); one != " html body ul.news.top" {
		t.Errorf("只有一行：%q", one)
	}
	if shared := Container(paths(0, 3)); shared != " html body" || Container(nil) != "" {
		t.Errorf("离得远的：%q", shared)
	}
}

// 字符集照网站声明的、网页自己写的来；纯文字也读。
func TestCharsets(t *testing.T) {
	const text = "在庫あり 価格 12,800円"
	encoded := func(encode func(string) (string, error), content string) string {
		out, err := encode(content)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for name, c := range map[string]struct{ kind, body string }{
		"头里写的 Shift_JIS":  {"text/html; charset=Shift_JIS", encoded(japanese.ShiftJIS.NewEncoder().String, "<p>"+text+"</p>")},
		"网页里写的 Shift_JIS": {"text/html", encoded(japanese.ShiftJIS.NewEncoder().String, `<html><head><meta http-equiv="Content-Type" content="text/html; charset=Shift_JIS"></head><p>`+text+"</p>")},
		"网页里写的 EUC-JP":    {"text/html", encoded(japanese.EUCJP.NewEncoder().String, `<html><head><meta charset="euc-jp"></head><p>`+text+"</p>")},
		"UTF-8":           {"text/html; charset=utf-8", "<p>" + text + "</p>"},
		"哪都没写":            {"", "<html><head><title>x</title></head><p>" + text + "</p>"},
		"纯文字":             {"text/plain; charset=utf-8", "\n  " + text + "  \n\n"},
	} {
		page, err := readerOf(func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = []string{c.kind}
			_, _ = io.WriteString(w, c.body)
		}).Read(t.Context(), "http://site.example/")
		if err != nil || !slices.Equal(texts(page), []string{text}) {
			t.Errorf("%s：%q %v", name, texts(page), err)
		}
	}
}

func problemOf(err error) Problem {
	var known *ReadError
	if errors.As(err, &known) {
		return known.Problem
	}
	return ""
}

// 读不了的各有各的原因：网址不对、跳到内网、名字指到内网、没有这一页、不给看、不是网页、太大、空的、跳转个没完、网站出错。
func TestReadFailures(t *testing.T) {
	reader := readerOf(func(w http.ResponseWriter, r *http.Request) {
		status := map[string]int{"/404": 404, "/410": 410, "/403": 403, "/401": 401, "/429": 429, "/500": 500}
		switch path := r.URL.Path; {
		case status[path] != 0:
			w.WriteHeader(status[path])
			_, _ = io.WriteString(w, "<p>出错了</p>")
		case path == "/to-private":
			http.Redirect(w, r, "http://192.168.0.10/", http.StatusFound)
		case path == "/to-local":
			http.Redirect(w, r, "http://localhost:6443/", http.StatusFound)
		case path == "/to-file":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case path == "/loop":
			http.Redirect(w, r, "/loop?"+r.URL.RawQuery+"x", http.StatusFound)
		case path == "/pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = io.WriteString(w, "%PDF-1.7")
		case path == "/binary":
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte{0, 1, 2, 3, 255})
		case path == "/large":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, strings.Repeat("<p>字</p>", maxBytes/10+1))
		case path == "/deep":
			_, _ = io.WriteString(w, "<html><body>"+strings.Repeat("<div>", 5000)+"字")
		case path == "/empty":
			_, _ = io.WriteString(w, `<html><head><title>应用</title></head><body><div id="root"></div><script>start()</script></body></html>`)
		}
	})
	for address, want := range map[string]Problem{
		"ftp://site.example/": ProblemAddress, "site.example/a": ProblemAddress, "https://": ProblemAddress, "https://me:pw@site.example/": ProblemAddress,
		"http://127.0.0.1/": ProblemPrivate, "http://[::1]/": ProblemPrivate, "http://localhost/": ProblemPrivate, "http://169.254.169.254/latest/meta-data": ProblemPrivate,
		"https://site.example/to-private": ProblemPrivate, "https://site.example/to-local": ProblemPrivate, "https://site.example/to-file": ProblemAddress,
		"https://site.example/loop": ProblemUnreachable, "https://site.example/404": ProblemGone, "https://site.example/410": ProblemGone,
		"https://site.example/401": ProblemRefused, "https://site.example/403": ProblemRefused, "https://site.example/429": ProblemRefused,
		"https://site.example/500": ProblemUnreachable, "https://site.example/pdf": ProblemNotText, "https://site.example/binary": ProblemNotText,
		"https://site.example/large": ProblemTooLarge, "https://site.example/empty": ProblemEmpty, "https://site.example/deep": ProblemNotText,
	} {
		if _, err := reader.Read(t.Context(), address); problemOf(err) != want {
			t.Errorf("%s：%v，应是 %s", address, err, want)
		}
	}
	if address, err := CheckAddress(" https://site.example/a?b=1#c "); address != "https://site.example/a?b=1" || err != nil {
		t.Errorf("%q %v", address, err)
	}
}

// failing 是连不上的网络。
type failing struct{ err error }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// 这边的网络断了的，和网站连不上的分得开；一直不回的到时间就算连不上。
func TestOfflineIsNotTheSitesFault(t *testing.T) {
	for want, errs := range map[Problem][]error{
		ProblemOffline:     {&net.DNSError{Err: "server misbehaving", Name: "site.example", IsTemporary: true}, &net.OpError{Op: "dial", Err: syscall.ENETUNREACH}},
		ProblemUnreachable: {&net.DNSError{Err: "no such host", IsNotFound: true}, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, context.DeadlineExceeded},
	} {
		for _, err := range errs {
			reader := NewReaderWith(&http.Client{Transport: failing{err}})
			reader.resolver = names(t, map[string]dnsmessage.RCode{"example.": dnsmessage.RCodeServerFailure})
			if _, got := reader.Read(t.Context(), "https://site.example/"); problemOf(got) != want {
				t.Errorf("%v：%v，应是 %s", err, got, want)
			}
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := NewReaderWith(server.Client()).Read(ctx, server.URL); problemOf(err) != ProblemUnreachable {
		t.Errorf("一直不回：%v", err)
	}
}

// 跳到别的网站时不说是从哪一页来的，也不带 cookie。
func TestRedirectsTellNothing(t *testing.T) {
	var got http.Header
	_, err := readerOf(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			http.SetCookie(w, &http.Cookie{Name: "x", Value: "1"})
			http.Redirect(w, r, "/b", http.StatusFound)
			return
		}
		got = r.Header
		_, _ = io.WriteString(w, "<p>到了</p>")
	}).Read(t.Context(), "https://site.example/a?patient=1")
	if err != nil || got.Get("Referer")+got.Get("Cookie") != "" || got.Get("User-Agent") != userAgent {
		t.Errorf("%v %q", err, got)
	}
}

// names 是假的域名服务器：照 answer 给的回，没写的说没有这个域名。
func names(t *testing.T, answer map[string]dnsmessage.RCode) *net.Resolver {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buffer := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buffer)
			if err != nil {
				return
			}
			var message dnsmessage.Message
			if message.Unpack(buffer[:n]) != nil || len(message.Questions) != 1 {
				continue
			}
			code, ok := answer[message.Questions[0].Name.String()]
			if !ok {
				code = dnsmessage.RCodeNameError
			}
			message.Response, message.RCode, message.Additionals = true, code, nil
			packed, _ := message.Pack()
			_, _ = conn.WriteTo(packed, from)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", conn.LocalAddr().String())
	}}
}

// 网站的域名服务器坏了，这边别的域名都查得到：是网站的事；什么都查不到的才是这边的网络。
func TestBrokenNamesAreTheSitesFault(t *testing.T) {
	const shop, zone = "shop.example.co.jp.", "co.jp."
	for name, c := range map[string]struct {
		answer map[string]dnsmessage.RCode
		want   Problem
	}{
		"网站的坏了":  {map[string]dnsmessage.RCode{shop: dnsmessage.RCodeServerFailure}, ProblemUnreachable},
		"什么都查不到": {map[string]dnsmessage.RCode{shop: dnsmessage.RCodeServerFailure, zone: dnsmessage.RCodeServerFailure}, ProblemOffline},
		"没有这个域名": {nil, ProblemUnreachable},
	} {
		resolver := names(t, c.answer)
		reader := NewReaderWith(&http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{Resolver: resolver}).DialContext}})
		reader.resolver = resolver
		if _, err := reader.Read(t.Context(), "http://shop.example.co.jp/"); problemOf(err) != c.want {
			t.Errorf("%s：%v，应是 %s", name, err, c.want)
		}
	}
}
