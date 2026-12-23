// Package publicnet 是替主人去连他给的地址用的 HTTP 客户端（连接器、盯着的网页）：只许连公网的地址，不让服务端变成进内网的跳板
// （服务端能连到家里的局域网和集群）。按连接时真正连的 IP 判断（每次拨号都查，跳转、DNS 换了也拦得住）；不走代理。
// 写在代码里、配置里的地址用服务端平常的客户端。
package publicnet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// ErrNotPublic 表示要连的地址不是公网的（errors.Is 判断）。
var ErrNotPublic = errors.New("不是公网的地址：只连公网上的服务")

// nonPublic 是不算公网的地址段（netip 的 IsPrivate 等没覆盖的）：运营商级 NAT、基准测试段、文档段，
// 以及把 IPv4 包在里面的 IPv6 段（NAT64、Teredo、6to4：里面可能是内网的地址）。
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
}

// IsPublic 判断 address 是不是公网上的单播地址。
func IsPublic(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

// NewClient 是只连公网地址的 HTTP 客户端（不设总时限：调用方按 ctx 定期限，回答可能是一段流）。
func NewClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !IsPublic(ip) {
			return fmt.Errorf("%s %w", host, ErrNotPublic)
		}
		return nil
	}}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxResponseHeaderBytes = 64 << 10 // 平常几 KB（默认 10 MB）
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, address)
	}
	return &http.Client{Transport: transport}
}

// ErrTooLarge 表示对方的回答超过了上限（errors.Is 判断）。
var ErrTooLarge = errors.New("对方的回答太大")

// LimitResponses 返回一个每次回答最多 limit 字节的客户端（不改原来的），按解压之后算：对方回一个压得很小、解开几百 MB 的回答，会让服务端内存超限。
func LimitResponses(client *http.Client, limit int64) *http.Client {
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	limited := *client
	limited.Transport = limitedTransport{base: base, limit: limit}
	return &limited
}

type limitedTransport struct {
	base  http.RoundTripper
	limit int64
}

func (t limitedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = &limitedBody{ReadCloser: response.Body, left: t.limit, limit: t.limit}
	return response, nil
}

// limitedBody 读过上限就报错（Transport 已经解压，数的是解开以后的）。
type limitedBody struct {
	io.ReadCloser
	left, limit int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, fmt.Errorf("%w（超过 %d MiB）", ErrTooLarge, b.limit>>20)
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	return n, err
}
