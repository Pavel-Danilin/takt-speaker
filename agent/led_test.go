package main

import "testing"

func TestMapRing24To12(t *testing.T) {
	var buf [ledBufBytes]byte
	// Even LEDs should map directly; odd LEDs are skipped.
	buf[0], buf[1], buf[2] = 10, 20, 30       // LED 0 -> out[0..2]
	buf[3], buf[4], buf[5] = 99, 98, 97       // LED 1 (skipped)
	buf[6], buf[7], buf[8] = 40, 50, 60       // LED 2 -> out[3..5]
	buf[66], buf[67], buf[68] = 200, 150, 100 // LED 22 -> out[33..35]

	got := mapRing24To12(&buf)
	if got[0] != 10 || got[1] != 20 || got[2] != 30 {
		t.Fatalf("led0 mismatch: got [%d,%d,%d]", got[0], got[1], got[2])
	}
	if got[3] != 40 || got[4] != 50 || got[5] != 60 {
		t.Fatalf("led2 mismatch: got [%d,%d,%d]", got[3], got[4], got[5])
	}
	if got[33] != 200 || got[34] != 150 || got[35] != 100 {
		t.Fatalf("led22 mismatch: got [%d,%d,%d]", got[33], got[34], got[35])
	}
}

func TestEncodeAW20072RGB(t *testing.T) {
	if got := encodeAW20072RGB(0, 255, 0); got != 65280 {
		t.Fatalf("expected green 65280, got %d", got)
	}
	if got := encodeAW20072RGB(0x12, 0x34, 0x56); got != 0x123456 {
		t.Fatalf("expected 0x123456, got 0x%x", got)
	}
}
