package main

import (
	"fmt"
	"log"
	"math"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"
	"unsafe"
)

const (
	aw20072DevPath    = "/dev/aw20072"
	aw20072SysfsDir   = "/sys/bus/i2c/devices/1-003b"
	aw20072IoctlSet   = uintptr(0xc0107a01) // _IOWR('z', 1, 16)
	aw20072IoctlGetN  = uintptr(0x80047a02) // _IOR('z', 2, 4)
	ledCount          = 24
	ledBufBytes       = ledCount * 3
	sysfsLedBase      = "/sys/class/leds"
	sysfsLedChannels  = 36 // optional generic 12-RGB-LED sysfs ring fallback
)

type ledMultiCtrl struct {
	Offset uint32
	Count  uint32
	Ptr    uintptr
}

// LEDController animates the 24-LED AW20072 ring via /dev/aw20072 ioctl,
// AW20072 sysfs (/sys/bus/i2c/devices/1-003b/led_rgb on Global L09G),
// or a generic sysfs RGB ring fallback.
type LEDController struct {
	mu          sync.Mutex
	state       string
	idleLED     bool
	flashSide   string
	flashVol    int
	flashLimit  bool
	flashUntil  time.Time
	fd          *os.File
	awSysfsMode bool
	awSysfsInit bool
	awSysfsTick int
	lastAW      [ledCount]uint32
	sysfsBase   string
	sysfsMode   bool
	sysfsInit   bool
	sysfsTick   int
	hasMicLED   bool
	lastMicMut  bool
	micLEDInit  bool
	lastSysfs   [sysfsLedChannels]byte
	stop        chan struct{}
}

func NewLEDController() *LEDController {
	c := &LEDController{
		state:   "idle",
		idleLED: true,
		stop:    make(chan struct{}),
	}
	f, err := os.OpenFile(aw20072DevPath, os.O_RDONLY, 0)
	if err != nil {
		if _, errAW := os.Stat(aw20072SysfsDir + "/led_rgb"); errAW == nil {
			c.awSysfsMode = true
			_ = os.WriteFile(aw20072SysfsDir+"/led_hwen", []byte("1\n"), 0o644)
			log.Printf("[led] AW20072 sysfs ring ready (24 RGB LEDs, %s/led_rgb)", aw20072SysfsDir)
			go c.loop()
			return c
		}
		if _, err1 := os.Stat(sysfsLedBase + "/led1/brightness"); err1 == nil {
			if _, err36 := os.Stat(sysfsLedBase + "/led36/brightness"); err36 == nil {
				c.sysfsMode = true
				c.sysfsBase = sysfsLedBase
				if _, err37 := os.Stat(sysfsLedBase + "/led37/brightness"); err37 == nil {
					if _, err39 := os.Stat(sysfsLedBase + "/led39/brightness"); err39 == nil {
						c.hasMicLED = true
					}
				}
				log.Printf("[led] sysfs ring ready (12 RGB LEDs, %s/led1..36, micLED=%v)", sysfsLedBase, c.hasMicLED)
				go c.loop()
				return c
			}
		}
		log.Printf("[led] open %s failed (continuing headless): %v", aw20072DevPath, err)
		return c
	}
	c.fd = f
	var n uint32
	if err := aw20072Ioctl(f.Fd(), aw20072IoctlGetN, unsafe.Pointer(&n)); err != nil {
		log.Printf("[led] ioctl get num_leds warning: %v", err)
	} else {
		log.Printf("[led] /dev/aw20072 ready (num_leds=%d)", n)
	}
	go c.loop()
	return c
}

func (c *LEDController) SetState(state string) {
	c.mu.Lock()
	if c.state != state {
		c.state = state
	}
	c.mu.Unlock()
}

// SetIdleLED toggles the ambient breathing ring while in idle state (e.g., off for bedroom).
func (c *LEDController) SetIdleLED(enabled bool) {
	c.mu.Lock()
	c.idleLED = enabled
	c.mu.Unlock()
}

// FlashArc briefly highlights the left/right edge of the 24-LED ring.
func (c *LEDController) FlashArc(side string, d time.Duration) {
	c.FlashVolume(side, 0, false, d)
}

// FlashVolume displays the volume ring scale (1..24 LEDs) or double-pulse alert at min/max limit.
func (c *LEDController) FlashVolume(side string, volPct int, hitLimit bool, d time.Duration) {
	c.mu.Lock()
	c.flashSide = side
	c.flashVol = volPct
	c.flashLimit = hitLimit
	c.flashUntil = time.Now().Add(d)
	c.mu.Unlock()
}

func (c *LEDController) Close() {
	close(c.stop)
	if c.fd != nil {
		var off [ledBufBytes]byte
		_ = c.writeFrame(&off)
		_ = c.fd.Close()
		c.fd = nil
	} else if c.awSysfsMode {
		var off [ledBufBytes]byte
		c.writeAWSysfs(&off, true)
	} else if c.sysfsMode {
		var off [ledBufBytes]byte
		c.writeSysfs(&off, true)
		c.setMicLED(false, true)
	}
}

func encodeAW20072RGB(r, g, b uint8) uint32 {
	return (uint32(r) << 16) | (uint32(g) << 8) | uint32(b)
}

var awSpreadOrder = [ledCount]int{
	0, 12, 6, 18, 3, 15, 9, 21,
	1, 13, 7, 19, 4, 16, 10, 22,
	2, 14, 8, 20, 5, 17, 11, 23,
}

func (c *LEDController) writeAWSysfs(buf *[ledBufBytes]byte, force bool) {
	if !c.awSysfsMode {
		return
	}
	if !force {
		c.awSysfsTick++
		if c.awSysfsTick%3 != 0 {
			return
		}
	}
	rgbPath := aw20072SysfsDir + "/led_rgb"
	for _, i := range awSpreadOrder {
		val := encodeAW20072RGB(buf[i*3], buf[i*3+1], buf[i*3+2])
		if !force && c.awSysfsInit {
			prev := c.lastAW[i]
			if val == prev {
				continue
			}
			dr := int(val>>16&0xff) - int(prev>>16&0xff)
			dg := int(val>>8&0xff) - int(prev>>8&0xff)
			db := int(val&0xff) - int(prev&0xff)
			if dr < 0 {
				dr = -dr
			}
			if dg < 0 {
				dg = -dg
			}
			if db < 0 {
				db = -db
			}
			if val != 0 && prev != 0 && dr < 4 && dg < 4 && db < 4 {
				continue
			}
		}
		_ = os.WriteFile(rgbPath, []byte(fmt.Sprintf("%d %d\n", i, val)), 0o644)
		c.lastAW[i] = val
	}
	c.awSysfsInit = true
}

func (c *LEDController) setMicLED(muted, force bool) {
	if !c.hasMicLED {
		return
	}
	if !force && c.micLEDInit && c.lastMicMut == muted {
		return
	}
	r := "0"
	if muted {
		r = "180"
	}
	_ = os.WriteFile(c.sysfsBase+"/led37/brightness", []byte(r), 0o644)
	_ = os.WriteFile(c.sysfsBase+"/led38/brightness", []byte("0"), 0o644)
	_ = os.WriteFile(c.sysfsBase+"/led39/brightness", []byte("0"), 0o644)
	c.lastMicMut = muted
	c.micLEDInit = true
}

func mapRing24To12(buf *[ledBufBytes]byte) [sysfsLedChannels]byte {
	var out [sysfsLedChannels]byte
	for i := 0; i < 12; i++ {
		src := (i * 2) * 3
		dst := i * 3
		out[dst] = buf[src]
		out[dst+1] = buf[src+1]
		out[dst+2] = buf[src+2]
	}
	return out
}

func (c *LEDController) writeSysfs(buf *[ledBufBytes]byte, force bool) {
	if !c.sysfsMode {
		return
	}
	if !force {
		c.sysfsTick++
		if c.sysfsTick%2 == 1 {
			return
		}
	}
	next := mapRing24To12(buf)
	for i := 0; i < sysfsLedChannels; i++ {
		if !force && c.sysfsInit && next[i] == c.lastSysfs[i] {
			continue
		}
		path := fmt.Sprintf("%s/led%d/brightness", c.sysfsBase, i+1)
		_ = os.WriteFile(path, []byte(strconv.Itoa(int(next[i]))), 0o644)
	}
	c.lastSysfs = next
	c.sysfsInit = true
}

func (c *LEDController) writeFrame(buf *[ledBufBytes]byte) error {
	if c.awSysfsMode {
		c.writeAWSysfs(buf, false)
		return nil
	}
	if c.sysfsMode {
		c.writeSysfs(buf, false)
		return nil
	}
	if c.fd == nil {
		return nil
	}
	req := ledMultiCtrl{
		Offset: 0,
		Count:  ledBufBytes,
		Ptr:    uintptr(unsafe.Pointer(&buf[0])),
	}
	err := aw20072Ioctl(c.fd.Fd(), aw20072IoctlSet, unsafe.Pointer(&req))
	runtime.KeepAlive(buf)
	return err
}

func (c *LEDController) loop() {
	ticker := time.NewTicker(45 * time.Millisecond)
	defer ticker.Stop()
	var tick float64
	var buf [ledBufBytes]byte

	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
			tick += 0.16
			c.mu.Lock()
			st := c.state
			idleLED := c.idleLED
			fs := c.flashSide
			fv := c.flashVol
			fl := c.flashLimit
			fu := c.flashUntil
			c.mu.Unlock()
			now := time.Now()
			renderPattern(st, tick, idleLED, &buf)
			if c.hasMicLED {
				c.setMicLED(st == "muted", false)
			}
			if fs != "" && now.Before(fu) {
				if fv > 0 || fl {
					applyVolumeRing(fs, fv, fl, now, &buf)
				} else {
					applyFlashArc(fs, &buf)
				}
			}
			if err := c.writeFrame(&buf); err != nil {
				log.Printf("[led] ioctl set error: %v", err)
			}
		}
	}
}

func setLED(buf *[ledBufBytes]byte, idx int, r, g, b uint8) {
	if idx < 0 {
		idx = ((idx % ledCount) + ledCount) % ledCount
	}
	i := (idx % ledCount) * 3
	buf[i] = r
	buf[i+1] = g
	buf[i+2] = b
}

func applyFlashArc(side string, buf *[ledBufBytes]byte) {
	center := 6
	var br, bg, bb uint8 = 180, 235, 255
	if side == "voldown" {
		center = 18
		br, bg, bb = 255, 200, 120
	}
	for d := -3; d <= 3; d++ {
		k := 1.0 - math.Abs(float64(d))/4.0
		setLED(buf, center+d, uint8(float64(br)*k), uint8(float64(bg)*k), uint8(float64(bb)*k))
	}
}

func applyVolumeRing(side string, volPct int, hitLimit bool, now time.Time, buf *[ledBufBytes]byte) {
	if hitLimit {
		center := 6
		if side == "voldown" {
			center = 18
		}
		on := (now.UnixMilli()/90)%2 == 0
		for d := -3; d <= 3; d++ {
			if on {
				k := 1.0 - math.Abs(float64(d))/4.0
				setLED(buf, center+d, uint8(255*k), uint8(130*k), uint8(50*k))
			} else {
				setLED(buf, center+d, 0, 0, 0)
			}
		}
		return
	}
	for i := range buf {
		buf[i] = 0
	}
	lit := (volPct*ledCount + 50) / 100
	if lit < 1 {
		lit = 1
	} else if lit > ledCount {
		lit = ledCount
	}
	for i := 0; i < lit; i++ {
		setLED(buf, i, 80, 185, 255)
	}
	center := 6
	var ar, ag, ab uint8 = 220, 250, 255
	if side == "voldown" {
		center = 18
		ar, ag, ab = 255, 210, 120
	}
	for d := -1; d <= 1; d++ {
		setLED(buf, center+d, ar, ag, ab)
	}
}

func renderPattern(state string, t float64, idleLED bool, buf *[ledBufBytes]byte) {
	switch state {
	case "listening":
		// Rotating cyan/blue arc
		head := math.Mod(t*3.2, float64(ledCount))
		for i := 0; i < ledCount; i++ {
			d := math.Abs(float64(i) - head)
			if d > float64(ledCount)/2 {
				d = float64(ledCount) - d
			}
			k := math.Max(0.08, 1.0-d/5.5)
			setLED(buf, i, uint8(10*k), uint8(140*k), uint8(255*k))
		}
	case "thinking":
		// Soft violet-blue orbit
		head := math.Mod(t*4.2, float64(ledCount))
		for i := 0; i < ledCount; i++ {
			d := math.Abs(float64(i) - head)
			if d > float64(ledCount)/2 {
				d = float64(ledCount) - d
			}
			k := math.Max(0.05, 1.0-d/4.0)
			setLED(buf, i, uint8(140*k), uint8(40*k), uint8(255*k))
		}
	case "speaking":
		// Pulsing mint-cyan voice glow
		pulse := 0.45 + 0.55*(0.5+0.5*math.Sin(t*2.4))
		for i := 0; i < ledCount; i++ {
			wave := 0.7 + 0.3*math.Sin(t*1.5+float64(i)*0.5)
			k := pulse * wave
			setLED(buf, i, uint8(20*k), uint8(210*k), uint8(230*k))
		}
	case "takt_lead":
		// Bright amber/emerald alert pulse for incoming Takt lead
		blink := 0.35 + 0.65*(0.5+0.5*math.Sin(t*4.5))
		for i := 0; i < ledCount; i++ {
			if i%2 == 0 {
				setLED(buf, i, uint8(255*blink), uint8(140*blink), 0)
			} else {
				setLED(buf, i, 0, uint8(220*blink), uint8(90*blink))
			}
		}
	case "muted":
		// Dim solid red
		for i := 0; i < ledCount; i++ {
			setLED(buf, i, 48, 4, 4)
		}
	case "error":
		blink := uint8(20 + 180*(0.5+0.5*math.Sin(t*5.0)))
		for i := 0; i < ledCount; i++ {
			setLED(buf, i, blink, 0, 0)
		}
	default: // idle: noticeable soft warm-moon breathing, or off for bedroom mode
		if !idleLED {
			for i := range buf {
				buf[i] = 0
			}
			return
		}
		p := 0.5 + 0.5*math.Sin(t*0.85)
		p = p * p
		v := uint8(6.0 + 76.0*p)
		for i := 0; i < ledCount; i++ {
			setLED(buf, i, v, uint8(float64(v)*0.94), uint8(float64(v)*0.85))
		}
	}
}
