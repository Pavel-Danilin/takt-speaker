package main

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSplitForTTS(t *testing.T) {
	raw := "**Привет!** Сегодня в Москве +2 градуса. " +
		strings.Repeat("Очень длинное предложение для проверки разбиения русского текста, ", 6)
	chunks := splitForTTS(raw, 180)
	if len(chunks) < 2 {
		t.Fatalf("expected >=2 chunks, got %d: %#v", len(chunks), chunks)
	}
	for i, c := range chunks {
		if strings.Contains(c, "*") {
			t.Errorf("chunk %d still contains markdown: %q", i, c)
		}
		if utf8.RuneCountInString(c) > 180 {
			t.Errorf("chunk %d exceeds 180 runes (%d): %q", i, utf8.RuneCountInString(c), c)
		}
	}
	if got := splitForTTS("   **#**  ", 180); len(got) != 0 {
		t.Errorf("expected empty slice for punctuation-only markdown, got %#v", got)
	}
}

func TestExtractWAVPCM(t *testing.T) {
	// Minimal 44-byte RIFF/WAVE header + 4 bytes of PCM data at 24000 Hz.
	wav := make([]byte, 48)
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], 40)
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], 24000)
	binary.LittleEndian.PutUint32(wav[28:32], 48000)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], 4)
	copy(wav[44:48], []byte{1, 2, 3, 4})

	pcm, sr := extractWAVPCM(wav)
	if sr != 24000 || len(pcm) != 4 || pcm[0] != 1 || pcm[3] != 4 {
		t.Fatalf("unexpected wav parse: sr=%d len=%d pcm=%v", sr, len(pcm), pcm)
	}
	raw := []byte{9, 8, 7, 6}
	gotPCM, gotSR := extractWAVPCM(raw)
	if gotSR != 24000 || len(gotPCM) != 4 {
		t.Fatalf("unexpected raw fallback: sr=%d len=%d", gotSR, len(gotPCM))
	}
}

func TestIsCascadeGoodbye(t *testing.T) {
	for _, s := range []string{"пока", "Спасибо!", "хватит", "Всё", "отбой"} {
		if !isCascadeGoodbye(s) {
			t.Errorf("expected goodbye for %q", s)
		}
	}
	for _, s := range []string{"покажи погоду", "спасибо, а сколько сейчас времени", "расскажи дальше"} {
		if isCascadeGoodbye(s) {
			t.Errorf("expected NOT goodbye for %q", s)
		}
	}
}

func TestSanitizeErrText(t *testing.T) {
	err := errString(`Post "https://example.com/v1?key=SECRET123&alt=json": timeout`)
	got := sanitizeErrText(err, "SECRET123")
	if strings.Contains(got, "SECRET123") || !strings.Contains(got, "key=***") {
		t.Fatalf("secret leaked in %q", got)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestVoiceCascadeBargeInTriggersOnTwoFrames(t *testing.T) {
	vc := &VoiceCascade{bargeInCh: make(chan struct{}, 1)}
	vc.speaking.Store(true)
	vc.bargeInAfter = time.Now().Add(-10 * time.Millisecond)

	makePCM := func(amp int16) []byte {
		b := make([]byte, 1280)
		for i := 0; i < len(b); i += 2 {
			binary.LittleEndian.PutUint16(b[i:i+2], uint16(amp))
		}
		return b
	}

	// Speex AGC boosts speaker's own voice to ~5000 RMS — FeedMicPCM16k must NOT self-interrupt.
	vc.FeedMicPCM16k(makePCM(5000), true, false, AECStats{})
	vc.FeedMicPCM16k(makePCM(5000), true, false, AECStats{})
	select {
	case <-vc.bargeInCh:
		t.Fatalf("speex mode must not self-barge-in on loud RMS")
	default:
	}
	if !vc.IsSpeaking() {
		t.Fatalf("expected still speaking after loud speex frames")
	}

	// Wake-word Interrupt stops playback and preserves spoken tail.
	if !vc.Interrupt("  расскажи про луну  ") {
		t.Fatalf("expected Interrupt to return true while speaking")
	}
	select {
	case <-vc.bargeInCh:
	default:
		t.Fatalf("expected barge-in signal on Interrupt")
	}
	if vc.IsSpeaking() {
		t.Fatalf("expected speaking=false after Interrupt")
	}
	if got := vc.takeInterruptTail(); got != "расскажи про луну" {
		t.Fatalf("unexpected interrupt tail: %q", got)
	}
}
