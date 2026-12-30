package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBridgeClientDirectorAndShareBearer(t *testing.T) {
	const secret = "test-bridge-secret-123"
	var gotAuth, gotPath, gotTitle string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if gotAuth != "Bearer "+secret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if r.URL.Path == "/api/director/summary" {
			_, _ = w.Write([]byte(`{"summary":"Всё в порядке"}`))
			return
		}
		if r.URL.Path == "/api/tg/share_track" {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotTitle = body["title"]
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	bc := NewBridgeClient(func() SpeakerConfig {
		return SpeakerConfig{BridgeURL: srv.URL, BridgeToken: secret}
	})

	sum, err := bc.DirectorSummary(context.Background())
	if err != nil {
		t.Fatalf("DirectorSummary err: %v", err)
	}
	if sum != "Всё в порядке" || gotPath != "/api/director/summary" || gotAuth != "Bearer "+secret {
		t.Fatalf("unexpected summary=%q path=%q auth=%q", sum, gotPath, gotAuth)
	}

	msg, err := bc.ShareTrack(context.Background(), "Трек", "Артист", "https://music.yandex.ru/track/1")
	if err != nil {
		t.Fatalf("ShareTrack err: %v", err)
	}
	if !strings.Contains(msg, "Telegram") || gotTitle != "Трек" {
		t.Fatalf("unexpected msg=%q gotTitle=%q", msg, gotTitle)
	}

	// Ensure errors strip bearer tokens.
	bcBad := NewBridgeClient(func() SpeakerConfig {
		return SpeakerConfig{BridgeURL: srv.URL, BridgeToken: "wrong-secret-xyz"}
	})
	if _, err := bcBad.DirectorSummary(context.Background()); err == nil || strings.Contains(err.Error(), "wrong-secret-xyz") {
		t.Fatalf("expected sanitized auth error, got %v", err)
	}
}

func TestBridgeClientMissingConfig(t *testing.T) {
	bc := NewBridgeClient(func() SpeakerConfig { return SpeakerConfig{} })
	if _, err := bc.ShareTrack(context.Background(), "Song", "Artist", ""); err == nil {
		t.Fatalf("expected error when unconfigured")
	}
	if _, err := bc.ShareTrack(context.Background(), "", "", ""); err == nil {
		t.Fatalf("expected error on empty track")
	}
}
