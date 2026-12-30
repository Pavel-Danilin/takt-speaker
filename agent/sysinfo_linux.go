//go:build linux

package main

import "syscall"

func readDataFreeMB(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int64(st.Bavail*uint64(st.Bsize)) / (1024 * 1024)
}
