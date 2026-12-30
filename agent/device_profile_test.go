package main

import "testing"

func TestDetectProfileFromSignals(t *testing.T) {
	p2 := detectProfileFromSignals("amlogic, axg", true, false)
	if p2.ID != "xiaomi-l09g" {
		t.Fatalf("expected xiaomi-l09g, got %s", p2.ID)
	}
	if p2.NeedsWatchdog || p2.MicsCount != 2 || p2.PowerWatts != 12 || p2.InputMode != "buttons_l09g" {
		t.Fatalf("unexpected L09G profile fields: %+v", p2)
	}

	// Default safe fallback is Xiaomi L09G.
	p4 := detectProfileFromSignals("", false, false)
	if p4.ID != "xiaomi-l09g" {
		t.Fatalf("expected default xiaomi-l09g, got %s", p4.ID)
	}

	// Global L09G detected via AW20072 sysfs marker when /dev/aw20072 is absent.
	p5 := detectProfileFromSignalsExt("amlogic, axg", false, false, true)
	if p5.ID != "xiaomi-l09g-global" {
		t.Fatalf("expected xiaomi-l09g-global, got %s", p5.ID)
	}
	if p5.AudioBackend != "alsa" || p5.InputDev != "/dev/input/event1" || p5.MicSwitchDev != "/dev/input/event3" || p5.LEDMode != "aw20072_sysfs_24rgb" {
		t.Fatalf("unexpected Global L09G profile fields: %+v", p5)
	}
}
