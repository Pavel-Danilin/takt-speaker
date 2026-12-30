package main

import (
	"os"
	"strings"
	"time"
)

// DeviceProfile describes hardware-specific capabilities and tuned audio thresholds.
type DeviceProfile struct {
	ID                string
	Name              string
	ShortName         string
	MicsCount         int
	PowerWatts        int
	LEDMode           string // "aw20072_24rgb" or "aw20072_sysfs_24rgb"
	InputMode         string // "buttons_l09g"
	InputDev          string // defaults to /dev/input/event0 when empty
	AudioBackend      string // "pulse" (default) or "alsa"
	MicSwitchDev      string
	MicSwitchActiveLo bool // true if SW_MICROPHONE_INSERT=1 means muted
	NeedsWatchdog     bool
	VADThresholdRMS   float64
	WakeMinSilenceRMS float64
	WakeMinMusicRMS   float64
	WakeMusicMaxDur   time.Duration
	WakeTailSilence   time.Duration
}

func profileXiaomiL09G() DeviceProfile {
	return DeviceProfile{
		ID:                "xiaomi-l09g",
		Name:              "Xiaomi L09G",
		ShortName:         "L09G",
		MicsCount:         2,
		PowerWatts:        12,
		LEDMode:           "aw20072_24rgb",
		InputMode:         "buttons_l09g",
		InputDev:          "/dev/input/event0",
		AudioBackend:      "pulse",
		MicSwitchDev:      "/dev/input/event0",
		NeedsWatchdog:     false,
		VADThresholdRMS:   380.0,
		WakeMinSilenceRMS: 220.0,
		WakeMinMusicRMS:   230.0,
		WakeMusicMaxDur:   4000 * time.Millisecond,
		WakeTailSilence:   1000 * time.Millisecond,
	}
}

func profileXiaomiL09GGlobal() DeviceProfile {
	return DeviceProfile{
		ID:                "xiaomi-l09g-global",
		Name:              "Xiaomi L09G Global",
		ShortName:         "L09G-G",
		MicsCount:         2,
		PowerWatts:        12,
		LEDMode:           "aw20072_sysfs_24rgb",
		InputMode:         "buttons_l09g",
		InputDev:          "/dev/input/event1",
		AudioBackend:      "alsa",
		MicSwitchDev:      "/dev/input/event3",
		MicSwitchActiveLo: true,
		NeedsWatchdog:     false,
		VADThresholdRMS:   380.0,
		WakeMinSilenceRMS: 220.0,
		WakeMinMusicRMS:   230.0,
		WakeMusicMaxDur:   4000 * time.Millisecond,
		WakeTailSilence:   1000 * time.Millisecond,
	}
}

func detectProfileFromSignals(compatible string, hasAW20072, hasSysfsRing bool) DeviceProfile {
	return detectProfileFromSignalsExt(compatible, hasAW20072, hasSysfsRing, false)
}

func detectProfileFromSignalsExt(compatible string, hasAW20072, hasSysfsRing, hasAW20072Sysfs bool) DeviceProfile {
	_ = compatible
	_ = hasSysfsRing
	if !hasAW20072 && hasAW20072Sysfs {
		return profileXiaomiL09GGlobal()
	}
	return profileXiaomiL09G()
}

// DetectDeviceProfile inspects device-tree and LED hardware markers at runtime.
func DetectDeviceProfile() DeviceProfile {
	compatBytes, _ := os.ReadFile("/proc/device-tree/compatible")
	compat := strings.ReplaceAll(string(compatBytes), "\x00", " ")
	_, errAW := os.Stat(aw20072DevPath)
	_, errSys := os.Stat(sysfsLedBase + "/led36/brightness")
	_, errAWSys := os.Stat(aw20072SysfsDir + "/led_rgb")
	return detectProfileFromSignalsExt(compat, errAW == nil, errSys == nil, errAWSys == nil)
}
