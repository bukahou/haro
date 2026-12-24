//go:build !unix

package dataexport

import "math"

// freeBytes：服务端只在 Linux 上跑，别的系统只求编译得过，不拦。
func freeBytes(string) (int64, error) { return math.MaxInt64, nil }
