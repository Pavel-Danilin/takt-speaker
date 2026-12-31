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
		"/opt/marusya-*/init.d",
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
	for _, forbidden := range []string{"rm -rf /data/speakerlab", "S99sysmon", "vendor-disabled"} {
		if strings.Contains(cmd, forbidden) {
			t.Errorf("RU start command must never touch %q", forbidden)
		}
	}
	if strings.Index(cmd, "pidof voice-agent") > strings.Index(cmd, "printf 'V' > /dev/watchdog") {
		t.Error("watchdog disarm must run after waiting for voice-agent to exit")
	}
}

func TestBuildRUAutostartCommandSafety(t *testing.T) {
	cmd := buildRUAutostartCommand("standalone", 45)
	for _, must := range []string{
		`find / /data -xdev -name "S97voice-agent.sh"`,
		`grep -v '/data/ai-speaker/'`,
		`/data/ai-speaker/backup_init/`,
		`chmod 644 "$DIR/S95telemetry.sh" "$DIR/S97okcall.sh"`,
		`if pidof voice-agent`,
		`AUTOSTART_OK:$VA`,
	} {
		if !strings.Contains(cmd, must) {
			t.Errorf("RU autostart command missing %q", must)
		}
	}
	for _, forbidden := range []string{"vendor-disabled", "boot-core", "dropbear", "S99sysmon", "-watchdog"} {
		if strings.Contains(cmd, forbidden) {
			t.Errorf("RU autostart command must never touch/use %q", forbidden)
		}
	}
}

func TestFlasherNeverUsesBusyBoxTarZFlag(t *testing.T) {
	// Ensure our KWS extraction streams decompressed tar from Go into `tar -xf -` (no `-z` flag on speaker).
	cmd := buildGlobalStartCommand("/data/ai-speaker/ai-speaker-agent.new", "standalone", 45)
	if strings.Contains(cmd, "tar -xzf") {
		t.Fatal("start command must not invoke BusyBox tar -z")
	}
}
