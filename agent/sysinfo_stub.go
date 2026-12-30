//go:build !linux

package main

func readDataFreeMB(_ string) int64 {
	return -1
}
