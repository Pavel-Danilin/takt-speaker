package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSurpWrapV2Packets(t *testing.T) {
	gotOn := surpWrapV2(1, []byte{0x71, 0x23, 0x0f, 0xa3})
	wantOn := []byte{0x00, 0x01, 0x80, 0x00, 0x00, 0x04, 0x05, 0x0b, 0x71, 0x23, 0x0f, 0xa3}
	if !bytes.Equal(gotOn, wantOn) {
		t.Fatalf("ON mismatch:\n got=% x\nwant=% x", gotOn, wantOn)
	}

	gotOff := surpWrapV2(2, []byte{0x71, 0x24, 0x0f, 0xa4})
	wantOff := []byte{0x00, 0x02, 0x80, 0x00, 0x00, 0x04, 0x05, 0x0b, 0x71, 0x24, 0x0f, 0xa4}
	if !bytes.Equal(gotOff, wantOff) {
		t.Fatalf("OFF mismatch:\n got=% x\nwant=% x", gotOff, wantOff)
	}

	gotBlue := surpWrapV2(2, surpRGBPayload(0x00, 0x00, 0xff))
	wantBlue := []byte{0x00, 0x02, 0x80, 0x00, 0x00, 0x09, 0x0a, 0x0b, 0x31, 0x00, 0x00, 0xff, 0x00, 0x00, 0xf0, 0x0f, 0x2f}
	if !bytes.Equal(gotBlue, wantBlue) {
		t.Fatalf("BLUE mismatch:\n got=% x\nwant=% x", gotBlue, wantBlue)
	}
}

func TestGarlandViaBridge(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		bodies = append(bodies, m)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	b := NewBLELightController(func() SpeakerConfig {
		return SpeakerConfig{BridgeURL: srv.URL, BridgeToken: "tok"}
	})
	if err := b.GarlandColor("yellow"); err != nil {
		t.Fatalf("GarlandColor bridge err: %v", err)
	}
	if err := b.GarlandPower(false); err != nil {
		t.Fatalf("GarlandPower bridge err: %v", err)
	}
	if len(paths) != 2 || paths[0] != "/api/garland/color" || paths[1] != "/api/garland/power" {
		t.Fatalf("unexpected bridge paths: %v", paths)
	}
	if bodies[0]["color"] != "yellow" || bodies[1]["on"] != false {
		t.Fatalf("unexpected bridge payloads: %v", bodies)
	}
}
