package main

import (
	"context"
	"encoding/binary"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPCM16ToFloat32LE(t *testing.T) {
	samples := []int16{0, 16384, -32768, 32767}
	in := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(in[i*2:i*2+2], uint16(s))
	}
	out := pcm16ToFloat32LE(in)
	if len(out) != len(samples)*4 {
		t.Fatalf("len(out)=%d, want %d", len(out), len(samples)*4)
	}
	want := []float32{0, 0.5, -1.0, float32(32767) / 32768.0}
	for i, w := range want {
		got := math.Float32frombits(binary.LittleEndian.Uint32(out[i*4 : i*4+4]))
		if math.Abs(float64(got-w)) > 1e-6 {
			t.Errorf("sample[%d]=%f, want %f", i, got, w)
		}
	}
}

func TestParseWakeWSJSON(t *testing.T) {
	if got, ok := parseWakeWSJSON([]byte(`{"text": "  шеф приём  ", "segment": 0}`)); !ok || got != "шеф приём" {
		t.Errorf("got (%q, %v), want (%q, true)", got, ok, "шеф приём")
	}
	if _, ok := parseWakeWSJSON([]byte(`{"text": "   "}`)); ok {
		t.Errorf("expected empty text to return ok=false")
	}
	if _, ok := parseWakeWSJSON([]byte(`not json`)); ok {
		t.Errorf("expected invalid json to return ok=false")
	}
}

func TestWakeThreshold(t *testing.T) {
	if got := wakeThreshold(false, 105); got != 220 {
		t.Errorf("silence low floor: got %.1f, want 220.0", got)
	}
	if got := wakeThreshold(false, 150); math.Abs(got-300) > 1e-6 {
		t.Errorf("silence noisy floor: got %.1f, want 300.0", got)
	}
	if got := wakeThreshold(true, 120); got != 230 {
		t.Errorf("music low floor: got %.1f, want 230.0", got)
	}
	if got := wakeThreshold(true, 200); math.Abs(got-270) > 1e-6 {
		t.Errorf("music loud floor: got %.1f, want 270.0", got)
	}
	if got := wakeThreshold(true, 700); got != 650 {
		t.Errorf("music capped floor: got %.1f, want 650.0", got)
	}
}

func TestCaptureQuestionDoesNotExitEarlyOnBeepWithoutText(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		chunks := 0
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage && string(msg) == "Done" {
				return
			}
			chunks++
			// Only emit recognized speech after the user actually speaks around 1.8s in.
			if chunks == 10 {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"text":"сделай тише"}`))
			}
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	w := NewLocalWakeWord("", addr, nil, nil, nil, nil)
	w.serverReady.Store(true)

	go func() {
		// Wait briefly for CaptureQuestion to register captureCh.
		time.Sleep(100 * time.Millisecond)
		pcm := make([]byte, 1280)
		// Initial loud beep / music tail (high RMS, no text emitted).
		for i := 0; i < 3; i++ {
			w.FeedPCM16kWithRMS(pcm, 300)
			time.Sleep(20 * time.Millisecond)
		}
		// Silence for 1.8s (> old 1.2s early-exit timeout) while user hasn't started talking yet.
		for i := 0; i < 5; i++ {
			w.FeedPCM16kWithRMS(pcm, 5)
			time.Sleep(360 * time.Millisecond)
		}
		// Now user actually speaks.
		for i := 0; i < 4; i++ {
			w.FeedPCM16kWithRMS(pcm, 180)
			time.Sleep(30 * time.Millisecond)
		}
		// Silence after speech to trigger normal completion.
		for i := 0; i < 4; i++ {
			w.FeedPCM16kWithRMS(pcm, 5)
			time.Sleep(400 * time.Millisecond)
		}
	}()

	got, err := w.CaptureQuestion(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("CaptureQuestion err: %v", err)
	}
	if got != "сделай тише" {
		t.Fatalf("CaptureQuestion got %q, want %q", got, "сделай тише")
	}
}

func TestWakeFinalAfterDoneIsNotLost(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage && string(msg) == "Done" {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"text":"окей гугл включи радио"}`))
				return
			}
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	gotCh := make(chan [2]string, 1)
	w := NewLocalWakeWord("", addr, nil, nil, nil, func(phrase, tail string) {
		gotCh <- [2]string{phrase, tail}
	})
	w.serverReady.Store(true)
	go w.feedLoop()
	defer w.Stop()

	conn, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/", nil)
	if err != nil {
		t.Fatalf("dial err: %v", err)
	}
	u := &wakeUtterance{conn: conn, doneCh: make(chan struct{})}
	w.mu.Lock()
	w.cur = u
	w.mu.Unlock()
	go w.readLoop(u)

	// Simulate finishUtterance detaching l.cur before sending Done (as happens on silence/maxDur).
	w.mu.Lock()
	w.cur = nil
	w.mu.Unlock()
	go w.finishUtterance(u)

	select {
	case got := <-gotCh:
		if got[0] != "окей гугл" || got[1] != "включи радио" {
			t.Fatalf("unexpected wake callback: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for wake callback from post-Done final result")
	}
}
