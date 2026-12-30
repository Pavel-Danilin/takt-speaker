package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	surpCharUUID = "0000ff01-0000-1000-8000-00805f9b34fb"
	huePowerUUID = "932c32bd-0002-47a2-835a-a8d455b859dd"
	hueColorUUID = "932c32bd-0005-47a2-835a-a8d455b859dd"
)

// BLELightController sends direct GATT commands via BlueZ bluetoothctl (0 RUB, no Hue Bridge).
type BLELightController struct {
	getCfg func() SpeakerConfig
	mu     sync.Mutex
	seq    byte
}

func NewBLELightController(getCfg func() SpeakerConfig) *BLELightController {
	return &BLELightController{getCfg: getCfg}
}

func (b *BLELightController) writeGATT(ctx context.Context, mac, charUUID string, data []byte) error {
	mac = strings.TrimSpace(mac)
	if mac == "" {
		return errors.New("BLE MAC не задан")
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	hexParts := make([]string, len(data))
	for i, v := range data {
		hexParts[i] = fmt.Sprintf("0x%02x", v)
	}
	writeCmd := fmt.Sprintf("write \"%s\"", strings.Join(hexParts, " "))

	script := fmt.Sprintf(
		"sleep 0.2\necho \"connect %s\"\nsleep 4\necho \"menu gatt\"\necho \"select-attribute %s\"\nsleep 0.4\necho %q\nsleep 1\necho \"back\"\necho \"disconnect %s\"\nsleep 0.5\necho \"quit\"\n",
		mac, charUUID, writeCmd, mac,
	)
	cmd := exec.CommandContext(ctx, "sh", "-c", "("+script+") | bluetoothctl")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	txt := out.String()
	if strings.Contains(txt, "Failed to write") || strings.Contains(txt, "Failed to connect") {
		return fmt.Errorf("BLE error on %s", mac)
	}
	if err != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	return nil
}

func surpRGBPayload(r, g, b byte) []byte {
	p := []byte{0x31, r, g, b, 0x00, 0x00, 0xf0, 0x0f}
	var sum byte
	for _, v := range p {
		sum += v
	}
	return append(p, sum)
}

func namedRGB(color string) (byte, byte, byte, bool) {
	switch strings.ToLower(strings.TrimSpace(color)) {
	case "red", "красный", "красная":
		return 255, 20, 10, true
	case "blue", "синий", "синяя":
		return 10, 60, 255, true
	case "green", "зелёный", "зеленый", "зелёная", "зеленая":
		return 20, 255, 40, true
	case "purple", "фиолетовый", "фиолетовая":
		return 180, 20, 255, true
	case "yellow", "жёлтый", "желтый", "жёлтая", "желтая", "теплый", "тёплый":
		return 255, 170, 30, true
	case "white", "белый", "белая":
		return 255, 255, 255, true
	default:
		return 0, 0, 0, false
	}
}

func surpWrapV2(seq byte, payload []byte) []byte {
	n := byte(len(payload))
	header := []byte{0x00, seq, 0x80, 0x00, 0x00, n, n + 1, 0x0b}
	return append(header, payload...)
}

func (b *BLELightController) nextSeq() byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	if b.seq == 0 {
		b.seq = 1
	}
	return b.seq
}

func (b *BLELightController) GarlandPower(on bool) error {
	cfg := b.getCfg()
	if strings.TrimSpace(cfg.BridgeURL) != "" {
		return b.bridgePost("/api/garland/power", map[string]any{"on": on})
	}
	if strings.TrimSpace(cfg.SurpBLEMac) == "" {
		return errors.New("surp_ble_mac не задан")
	}
	payload := []byte{0x71, 0x24, 0x0f, 0xa4}
	if on {
		payload = []byte{0x71, 0x23, 0x0f, 0xa3}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return b.writeGATT(ctx, cfg.SurpBLEMac, surpCharUUID, surpWrapV2(b.nextSeq(), payload))
}

func (b *BLELightController) GarlandColor(color string) error {
	r, g, bl, ok := namedRGB(color)
	if !ok {
		return fmt.Errorf("неизвестный цвет %q", color)
	}
	cfg := b.getCfg()
	if strings.TrimSpace(cfg.BridgeURL) != "" {
		return b.bridgePost("/api/garland/color", map[string]any{"color": strings.ToLower(strings.TrimSpace(color))})
	}
	if strings.TrimSpace(cfg.SurpBLEMac) == "" {
		return errors.New("surp_ble_mac не задан")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return b.writeGATT(ctx, cfg.SurpBLEMac, surpCharUUID, surpWrapV2(b.nextSeq(), surpRGBPayload(r, g, bl)))
}

func (b *BLELightController) bridgePost(path string, payload map[string]any) error {
	cfg := b.getCfg()
	base := strings.TrimRight(strings.TrimSpace(cfg.BridgeURL), "/")
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	tok := strings.TrimSpace(cfg.BridgeToken)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return errors.New(sanitizeErrText(err, tok))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("hue bridge HTTP %d", resp.StatusCode)
	}
	return nil
}

func (b *BLELightController) HuePower(on bool) error {
	cfg := b.getCfg()
	if strings.TrimSpace(cfg.BridgeURL) != "" {
		return b.bridgePost("/api/hue/power", map[string]any{"on": on})
	}
	if strings.TrimSpace(cfg.HueBLEMac) == "" {
		return errors.New("hue_ble_mac не задан")
	}
	val := []byte{0x00}
	if on {
		val = []byte{0x01}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return b.writeGATT(ctx, cfg.HueBLEMac, huePowerUUID, val)
}

func (b *BLELightController) HueColor(color string) error {
	cfg := b.getCfg()
	if strings.TrimSpace(cfg.BridgeURL) != "" {
		return b.bridgePost("/api/hue/color", map[string]any{"color": strings.ToLower(strings.TrimSpace(color))})
	}
	if strings.TrimSpace(cfg.HueBLEMac) == "" {
		return errors.New("hue_ble_mac не задан")
	}
	// CIE xy uint16 little-endian presets for Philips Hue BLE (char ...0005).
	var xy []byte
	switch strings.ToLower(strings.TrimSpace(color)) {
	case "red":
		xy = []byte{0x00, 0xaf, 0x00, 0x4c}
	case "blue":
		xy = []byte{0x00, 0x24, 0x00, 0x0f}
	case "green":
		xy = []byte{0x00, 0x2b, 0x00, 0xb8}
	case "purple":
		xy = []byte{0x00, 0x45, 0x00, 0x1b}
	case "yellow":
		xy = []byte{0x00, 0x70, 0x00, 0x6b}
	default:
		xy = []byte{0x00, 0x50, 0x00, 0x54}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return b.writeGATT(ctx, cfg.HueBLEMac, hueColorUUID, xy)
}
