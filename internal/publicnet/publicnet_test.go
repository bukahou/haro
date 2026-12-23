package publicnet

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

// 只连公网：局域网、本机、运营商 NAT、文档段，和把内网地址包在里面的 IPv6 段都不连。
func TestIsPublic(t *testing.T) {
	for address, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "192.168.0.10": false, "10.244.1.2": false,
		"127.0.0.1": false, "::1": false, "0.0.0.0": false, "169.254.169.254": false, "100.64.0.1": false, "203.0.113.5": false, "::ffff:192.168.0.1": false,
		"64:ff9b::c0a8:1": false, "fd00::1": false} {
		if got := IsPublic(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s：%v", address, got)
		}
	}
}

// 名字指到内网的、直接写内网地址的都连不上：看的是真正要连的地址，不是名字。平常的客户端连得上，说明那边确实开着。
func TestClientRefusesPrivateAddresses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "内网的东西") }))
	defer server.Close()
	port := netip.MustParseAddrPort(server.Listener.Addr().String()).Port()
	if response, err := http.Get(server.URL); err != nil {
		t.Fatal(err)
	} else {
		response.Body.Close()
	}
	for _, host := range []string{"127.0.0.1", "localhost"} {
		address := "http://" + netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port).String()
		if host == "localhost" {
			address = "http://localhost" + address[len("http://127.0.0.1"):]
		}
		if response, err := NewClient().Get(address); !errors.Is(err, ErrNotPublic) {
			t.Errorf("%s：%v %v", address, response, err)
		}
	}
}

// 回答有大小上限，按解压以后的数；没到上限的照原样。
func TestLimitResponses(t *testing.T) {
	const limit = 1 << 20
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size := limit - 1
		if r.URL.Path == "/over" {
			size += 2
		}
		_, _ = w.Write(bytes.Repeat([]byte("a"), size))
	}))
	defer server.Close()
	client := LimitResponses(server.Client(), limit)
	for path, tooLarge := range map[string]bool{"/under": false, "/over": true} {
		response, err := client.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		read, err := io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if errors.Is(err, ErrTooLarge) != tooLarge || read < limit-1 || read > limit {
			t.Errorf("%s：读了 %d 字节 %v", path, read, err)
		}
	}
}
