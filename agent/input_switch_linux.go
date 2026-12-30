//go:build linux

package main

import (
	"os"
	"syscall"
	"unsafe"
)

// eviocgsw queries the kernel switch bitmask (SW_MICROPHONE_INSERT = bit 4).
// Returns (bitSet, ok).
func readMicSwitchBit(devPath string, swCode uint16) (bool, bool) {
	f, err := os.Open(devPath)
	if err != nil {
		return false, false
	}
	defer f.Close()
	// EVIOCGSW(8) = _IOR('E', 0x1b, 8) = 0x8008451b
	const eviocgsw8 = uintptr(0x8008451b)
	var bits [8]byte
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), eviocgsw8, uintptr(unsafe.Pointer(&bits[0])))
	if errno != 0 {
		return false, false
	}
	byteIdx := swCode / 8
	bitMask := byte(1 << (swCode % 8))
	if int(byteIdx) >= len(bits) {
		return false, false
	}
	return (bits[byteIdx] & bitMask) != 0, true
}
