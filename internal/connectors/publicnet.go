package connectors

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// 主人自己填的地址，服务端替他去连（找授权信息、换令牌、调工具）：只许连公网的地址，不让服务端变成进内网的跳板
// （服务端能连到家里的局域网和集群）。按连接时真正连的 IP 判断（每次拨号都查，跳转、DNS 换了也拦得住）；不走代理。
// 常用服务的地址是写在代码里的，用服务端平常的客户端。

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

// publicAddress 判断 address 是不是公网上的单播地址。
func publicAddress(address netip.Addr) bool {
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

// publicOnlyClient 是只连公网地址的 HTTP 客户端（不设总时限：调用方按 ctx 定期限，MCP 的回答可能是一段流）。
func publicOnlyClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !publicAddress(ip) {
			return fmt.Errorf("%s 不是公网的地址：连接器只连公网上的服务", host)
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

// maxResponseBytes 是连接器的服务一次回答最多多大（按解压之后算）：对方回一个压得很小、解开几百 MB 的回答，会让服务端内存超限。
// 平常的工具结果几十 KB；定值。
const maxResponseBytes = 8 << 20

// errResponseTooLarge 是对方的回答超过 maxResponseBytes。
var errResponseTooLarge = fmt.Errorf("对方的回答太大（超过 %d MiB）", maxResponseBytes>>20)

// limitResponses 返回一个每次回答都有大小上限的客户端（不改原来的）。
func limitResponses(client *http.Client) *http.Client {
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	limited := *client
	limited.Transport = limitedTransport{base: base}
	return &limited
}

type limitedTransport struct{ base http.RoundTripper }

func (t limitedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = &limitedBody{ReadCloser: response.Body, left: maxResponseBytes}
	return response, nil
}

// limitedBody 读过上限就报错（Transport 已经解压，数的是解开以后的）。
type limitedBody struct {
	io.ReadCloser
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errResponseTooLarge
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	return n, err
}
