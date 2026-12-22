// Package webaddress 是网址拿来对照、给人看的写法：同一个网页的几种写法要认成一个，出处里要写是哪个网站。
package webaddress

import (
	"net/url"
	"strings"
)

// Key 是网址拿来对照的写法：按结构解析后协议、主机名不分大小写，去掉 # 后面的部分和路径末尾的 /（模型抄网址时常差在这些
// 地方）；解析不出主机名的照原样（去掉首尾空白）。
func Key(raw string) string {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return raw
	}
	parsed.Scheme, parsed.Host = strings.ToLower(parsed.Scheme), strings.ToLower(parsed.Host)
	parsed.Fragment, parsed.RawFragment = "", ""
	parsed.Path, parsed.RawPath = strings.TrimSuffix(parsed.Path, "/"), strings.TrimSuffix(parsed.RawPath, "/")
	return parsed.String()
}

// Site 是给人看的网站名：主机名去掉开头的 www.。不是 http / https 的网址时为空。
func Site(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
}
