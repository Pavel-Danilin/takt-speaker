package main

import (
	"strings"
	"testing"
)

func TestParseFreeDataMB(t *testing.T) {
	cases := []struct {
		out  string
		want int
	}{
		{"aarch64\n/dev/ubi0_0 120 42 78 35% /data\nSPEAKERLAB_OK\nKWS_MISSING\n", 78},
		{"aarch64\n/dev/block/data\n    110 70 40 64% /data\nNO_SPEAKERLAB\n", 40},
		{"broken output", -1},
	}
	for _, tc := range cases {
		if got := parseFreeDataMB(tc.out); got != tc.want {
			t.Errorf("parseFreeDataMB() = %d, want %d", got, tc.want)
		}
	}
}

func TestBuildRUStartCommandSpeakerLab123Safety(t *testing.T) {
	cmd := buildRUStartCommand("/tmp/ai-speaker-agent.new", "standalone", 45)
	for _, must := range []string{
		"vendor-service",
		"/vendor/etc/init.d",
		"/etc/init.d",
		"S97voice-agent.sh",
		"S95telemetry.sh",
		"S97okcall.sh",
		"pidof voice-agent",
		"printf 'V' > /dev/watchdog",
		"chmod 755 /data/ai-speaker/ai-speaker-agent",
	} {
		if !strings.Contains(cmd, must) {
			t.Errorf("RU start command missing %q: %s", must, cmd)
		}
	}
	// Never touch protected SpeakerLab or sysmon files
	for _, forbidden := range []string{"rm -rf /data/speakerlab", "S99sysmon"} {
		if strings.Contains(cmd, forbidden) {
			t.Errorf("RU start command must never touch %q", forbidden)
		}
	}
	// Watchdog magic close must happen AFTER waiting for voice-agent exit
	if strings.Index(cmd, "pidof voice-agent") > strings.Index(cmd, "printf 'V' > /dev/watchdog") {
		t.Error("watchdog disarm must run after waiting for voice-agent to exit")
	}
}

func TestFlasherNeverUsesBusyBoxTarZFlag(t *testing.T) {
	// Ensure our KWS extraction streams decompressed tar from Go into `tar -xf -` (no `-z` flag on speaker).
	cmd := buildGlobalStartCommand("/data/ai-speaker/ai-speaker-agent.new", "standalone", 45)
	if strings.Contains(cmd, "tar -xzf") {
		t.Fatal("start command must not invoke BusyBox tar -z")
	}
}
