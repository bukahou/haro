//go:build !linux

package pdfpages

// limitSelf：别的系统上只有 Count 的时限（服务端只在 Linux 上跑）。
func limitSelf() {}
