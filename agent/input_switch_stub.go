//go:build !linux

package main

func readMicSwitchBit(devPath string, swCode uint16) (bool, bool) {
	return false, false
}
