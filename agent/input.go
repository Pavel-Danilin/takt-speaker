package main

import (
	"encoding/binary"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	inputEventDev     = "/dev/input/event0"
	l09gMuteSysfsPath = "/sys/bus/i2c/devices/1-000a/mute_status"
	evKey             = 1
	evSw              = 5

	codeKeyDelete    = 111
	codeKeyVolDown   = 114
	codeKeyVolUp     = 115
	codeKeyMenu      = 139 // Global L09G keys-mil09g Play/Pause button
	codeKeyPlayPause = 164
	codeKeyMicMute   = 248 // Global L09G mic_state event3
	codeBtnTouch     = 330
	codeSwMicInsert  = 4
)

type ButtonEvent struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Code  uint16 `json:"code"`
}

func mapKeyCode(code uint16) string {
	switch code {
	case codeKeyVolUp:
		return "volup"
	case codeKeyVolDown:
		return "voldown"
	case codeKeyPlayPause, codeKeyMenu:
		return "playpause"
	case codeKeyDelete:
		return "action"
	case codeBtnTouch:
		return "touch"
	default:
		return ""
	}
}

// IsMicHardwareMuted queries SW_MICROPHONE_INSERT via evtest (exit 10 = mic ON, exit 0 = mic OFF/muted).
func IsMicHardwareMuted() bool {
	return IsMicHardwareMutedForProfile(profileXiaomiL09G())
}

func readL09GMuteSysfs() (muted bool, ok bool) {
	raw, err := os.ReadFile(l09gMuteSysfsPath)
	if err != nil {
		return false, false
	}
	s := strings.TrimSpace(string(raw))
	if s == "1" {
		return true, true
	}
	if s == "0" {
		return false, true
	}
	return false, false
}

// IsMicHardwareMutedForProfile reads SW_MICROPHONE_INSERT via Linux EVIOCGSW ioctl first,
// falling back to evtest if unavailable.
func IsMicHardwareMutedForProfile(p DeviceProfile) bool {
	if muted, ok := readL09GMuteSysfs(); ok {
		return muted
	}
	dev := p.MicSwitchDev
	if dev == "" {
		dev = inputEventDev
	}
	if bitSet, ok := readMicSwitchBit(dev, codeSwMicInsert); ok {
		if p.MicSwitchActiveLo {
			return bitSet
		}
		return !bitSet
	}
	err := exec.Command("evtest", "--query", dev, "EV_SW", "SW_MICROPHONE_INSERT").Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 10 {
		return false
	}
	return false
}

// StartMicSwitchListener listens to EV_SW/SW_MICROPHONE_INSERT / KEY_MICMUTE on the specified device
// and polls L09G Global mute_status sysfs when present.
func StartMicSwitchListener(devPath string, activeLo bool, onSwitch func(muted bool)) {
	var stateMu sync.Mutex
	lastMuted, hasSysfs := readL09GMuteSysfs()
	notifyIfChanged := func(m bool, source string) {
		stateMu.Lock()
		changed := m != lastMuted
		lastMuted = m
		stateMu.Unlock()
		if changed {
			log.Printf("[input] %s muted=%v", source, m)
			if onSwitch != nil {
				onSwitch(m)
			}
		}
	}
	if hasSysfs {
		log.Printf("[input] L09G mute_status sysfs monitor ready (initial muted=%v)", lastMuted)
		go func() {
			t := time.NewTicker(350 * time.Millisecond)
			defer t.Stop()
			for range t.C {
				if m, ok := readL09GMuteSysfs(); ok {
					notifyIfChanged(m, "mute_status sysfs changed")
				}
			}
		}()
	}
	f, err := os.Open(devPath)
	if err != nil {
		log.Printf("[input] open mic switch %s failed: %v", devPath, err)
		return
	}
	log.Printf("[input] mic switch listener ready on %s (activeLo=%v)", devPath, activeLo)
	go func() {
		defer f.Close()
		var buf [24]byte
		for {
			if _, err := io.ReadFull(f, buf[:]); err != nil {
				log.Printf("[input] read mic switch %s ended: %v", devPath, err)
				return
			}
			evType := binary.LittleEndian.Uint16(buf[16:18])
			evCode := binary.LittleEndian.Uint16(buf[18:20])
			evVal := int32(binary.LittleEndian.Uint32(buf[20:24]))
			if evType == evSw && evCode == codeSwMicInsert {
				bitSet := evVal != 0
				muted := !bitSet
				if activeLo {
					muted = bitSet
				}
				log.Printf("[input] mic_switch raw=%d muted=%v", evVal, muted)
				if onSwitch != nil {
					onSwitch(muted)
				}
			} else if evType == evKey && evCode == codeKeyMicMute && (evVal == 0 || evVal == 1) {
				if hasSysfs {
					time.Sleep(30 * time.Millisecond)
					if m, ok := readL09GMuteSysfs(); ok {
						notifyIfChanged(m, "mic_mute key -> sysfs")
					}
					continue
				}
				bitSet := evVal != 0
				muted := !bitSet
				if activeLo {
					muted = bitSet
				}
				log.Printf("[input] mic_mute key raw=%d muted=%v", evVal, muted)
				if onSwitch != nil {
					onSwitch(muted)
				}
			}
		}
	}()
}

// StartInputListener reads 24-byte Linux arm64 input_event packets from /dev/input/event0.
func StartInputListener(onEvent func(ButtonEvent)) {
	StartInputListenerForDevice(inputEventDev, onEvent)
}

// StartInputListenerForDevice reads 24-byte Linux arm64 input_event packets from the given event device.
func StartInputListenerForDevice(devPath string, onEvent func(ButtonEvent)) {
	if devPath == "" {
		devPath = inputEventDev
	}
	f, err := os.Open(devPath)
	if err != nil {
		log.Printf("[input] open %s failed: %v", devPath, err)
		return
	}
	log.Printf("[input] button listener ready on %s", devPath)
	go func() {
		defer f.Close()
		var buf [24]byte
		for {
			if _, err := io.ReadFull(f, buf[:]); err != nil {
				log.Printf("[input] read %s ended: %v", devPath, err)
				return
			}
			evType := binary.LittleEndian.Uint16(buf[16:18])
			evCode := binary.LittleEndian.Uint16(buf[18:20])
			evVal := int32(binary.LittleEndian.Uint32(buf[20:24]))

			if evType == evKey && (evVal == 1 || evVal == 0) {
				name := mapKeyCode(evCode)
				if name != "" {
					st := "up"
					if evVal == 1 {
						st = "down"
					}
					onEvent(ButtonEvent{Name: name, State: st, Code: evCode})
				} else if evVal == 1 {
					log.Printf("[input] unmapped key code=%d", evCode)
				}
			} else if evType == evSw && evCode == codeSwMicInsert {
				st := "off"
				if evVal != 0 {
					st = "on"
				}
				onEvent(ButtonEvent{Name: "mic_switch", State: st, Code: evCode})
			}
		}
	}()
}
