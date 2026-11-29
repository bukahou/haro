package connectors

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// 主人自己填的地址，服务端替他去连（找授权信息、换令牌、调工具）：只许连公网的地址，不让服务端变成进内网的跳板
// （服务端能连到家里的局域网和集群）。按连接时真正连的 IP 判断（每次拨号都查，跳转、DNS 换了也拦得住）；不走代理。
// 常用服务的地址是写在代码里的，用服务端平常的客户端。

// nonPublic 是不算公网的地址段（netip 的 IsPrivate 等没覆盖的）：运营商级 NAT、基准测试段、文档段。
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001:db8::/32"),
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
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, address)
	}
	return &http.Client{Transport: transport}
}
