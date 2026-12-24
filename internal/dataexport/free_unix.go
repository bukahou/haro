//go:build unix

package dataexport

import "syscall"

// freeBytes 是 dir 所在的盘还能写多少。
func freeBytes(dir string) (int64, error) {
	var state syscall.Statfs_t
	if err := syscall.Statfs(dir, &state); err != nil {
		return 0, err
	}
	return int64(state.Bavail) * int64(state.Bsize), nil
}
