package main

import (
	"encoding/binary"
	"testing"
)

func TestMapKeyCode(t *testing.T) {
	cases := map[uint16]string{
		codeKeyVolUp:     "volup",
		codeKeyVolDown:   "voldown",
		codeKeyPlayPause: "playpause",
		codeKeyDelete:    "action",
		codeBtnTouch:     "touch",
		999:              "",
	}
	for code, want := range cases {
		if got := mapKeyCode(code); got != want {
			t.Fatalf("mapKeyCode(%d) = %q, want %q", code, got, want)
		}
	}
}

func TestApplyDucking(t *testing.T) {
	a := &AudioEngine{curGain: 1.0, targetGain: 1.0}
	pcm := make([]byte, 4*100)
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:i+2], uint16(int16(10000)))
	}
	// Full gain returns exact slice
	outFull := a.applyDucking(pcm)
	if int16(binary.LittleEndian.Uint16(outFull[0:2])) != 10000 {
		t.Fatalf("expected 10000 at full gain")
	}
	// Duck target ramps smoothly downward without clipping
	a.SetDuck(0.15)
	outDuck := a.applyDucking(pcm)
	first := int16(binary.LittleEndian.Uint16(outDuck[0:2]))
	last := int16(binary.LittleEndian.Uint16(outDuck[len(outDuck)-4 : len(outDuck)-2]))
	if !(last < first && last >= 1500) {
		t.Fatalf("expected monotonic ramp down, got first=%d last=%d", first, last)
	}
}

func TestRenderPattern(t *testing.T) {
	var buf [ledBufBytes]byte
	renderPattern("takt_lead", 0.5, &buf)
	if buf[0] == 0 && buf[4] == 0 {
		t.Fatalf("expected non-zero RGB channels in takt_lead")
	}
	renderPattern("muted", 0.0, &buf)
	if buf[0] != 48 || buf[1] != 4 || buf[2] != 4 {
		t.Fatalf("unexpected muted RGB: %v", buf[:3])
	}
}

func TestVoiceEpochDiscard(t *testing.T) {
	a := &AudioEngine{
		voiceCh: make(chan voiceChunk, 16),
		musicCh: make(chan []byte, 4),
		stopCh:  make(chan struct{}),
	}
	a.PushVoice([]byte{1, 2, 3, 4})
	if len(a.voiceCh) != 1 {
		t.Fatalf("expected 1 queued voice chunk, got %d", len(a.voiceCh))
	}
	oldChunk := <-a.voiceCh
	a.ClearVoice()
	if oldChunk.epoch == a.voiceEpoch.Load() {
		t.Fatalf("expected ClearVoice to increment voiceEpoch")
	}
	// Stale chunk with old epoch must be ignored without panicking
	a.writeVoiceChunk(oldChunk)
	if a.voiceStarted {
		t.Fatalf("expected stale voice chunk to be discarded")
	}
}

func TestShouldSendMic(t *testing.T) {
	cases := []struct {
		hwMuted  bool
		micMuted bool
		want     bool
	}{
		{hwMuted: false, micMuted: false, want: true},
		{hwMuted: true, micMuted: false, want: false},
		{hwMuted: false, micMuted: true, want: false},
		{hwMuted: true, micMuted: true, want: false},
	}
	for _, tc := range cases {
		if got := shouldSendMic(tc.hwMuted, tc.micMuted); got != tc.want {
			t.Fatalf("shouldSendMic(%v, %v) = %v, want %v", tc.hwMuted, tc.micMuted, got, tc.want)
		}
	}
}

func TestResolveLEDState(t *testing.T) {
	cases := []struct {
		requested string
		hwMuted   bool
		micMuted  bool
		want      string
	}{
		{requested: "idle", hwMuted: false, micMuted: false, want: "idle"},
		{requested: "listening", hwMuted: false, micMuted: false, want: "listening"},
		{requested: "muted", hwMuted: false, micMuted: false, want: "muted"},
		{requested: "idle", hwMuted: true, micMuted: false, want: "muted"},
		{requested: "listening", hwMuted: true, micMuted: false, want: "muted"},
		{requested: "thinking", hwMuted: true, micMuted: false, want: "muted"},
		{requested: "speaking", hwMuted: true, micMuted: false, want: "muted"},
		{requested: "error", hwMuted: true, micMuted: false, want: "error"},
		{requested: "takt_lead", hwMuted: true, micMuted: false, want: "takt_lead"},
		{requested: "idle", hwMuted: false, micMuted: true, want: "muted"},
		{requested: "listening", hwMuted: false, micMuted: true, want: "muted"},
		{requested: "error", hwMuted: false, micMuted: true, want: "error"},
		{requested: "takt_lead", hwMuted: false, micMuted: true, want: "takt_lead"},
		{requested: "listening", hwMuted: true, micMuted: true, want: "muted"},
		{requested: "takt_lead", hwMuted: true, micMuted: true, want: "takt_lead"},
	}
	for _, tc := range cases {
		got := resolveLEDState(tc.requested, tc.hwMuted, tc.micMuted)
		if got != tc.want {
			t.Fatalf("resolveLEDState(%q, %v, %v) = %q, want %q", tc.requested, tc.hwMuted, tc.micMuted, got, tc.want)
		}
	}
}
