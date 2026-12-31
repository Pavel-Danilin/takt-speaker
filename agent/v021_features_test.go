package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestV021ConfigPersonalityVoiceMicStationsScenes(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	store, err := NewConfigStore(cfgPath)
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}

	preset := "concise"
	voice := "Puck"
	sens := 80
	phrases := []string{"эй железяка", "окей такт"}
	stations := []CustomRadioStation{{Title: "Лоу-фай", URL: "https://example.com/lofi.mp3"}}
	favs := []string{"light.kitchen", "switch.kettle"}
	scenes := []CustomScene{{
		ID:          "sc_cinema",
		Name:        "Кино",
		VoicePhrase: "включи кино",
		PinToHome:   true,
		Actions: []SceneAction{
			{Kind: "ha_service", EntityID: "light.living", Domain: "light", Service: "turn_off"},
			{Kind: "volume", Value: "35"},
		},
	}}

	if err := store.ApplyPatch(ConfigPatch{
		AssistantPreset: &preset,
		VoiceName:       &voice,
		MicSensitivity:  &sens,
		WakePhrases:     &phrases,
		CustomStations:  &stations,
		SmartFavorites:  &favs,
		CustomScenes:    &scenes,
	}); err != nil {
		t.Fatalf("ApplyPatch valid: %v", err)
	}

	reloaded, err := NewConfigStore(cfgPath)
	if err != nil {
		t.Fatalf("reload ConfigStore: %v", err)
	}
	snap := reloaded.Snapshot()
	if snap.EffectiveMicSensitivity() != 80 {
		t.Fatalf("mic sensitivity = %d, want 80", snap.EffectiveMicSensitivity())
	}
	if snap.EffectiveVoiceName("gemini-live-1") != "Puck" {
		t.Fatalf("voice = %q, want Puck", snap.EffectiveVoiceName("gemini-live-1"))
	}
	if !strings.Contains(snap.EffectiveSystemPrompt(), "1 предложение") {
		t.Fatalf("concise prompt not applied: %q", snap.EffectiveSystemPrompt())
	}
	if len(snap.CustomStations) != 1 || snap.CustomStations[0].Title != "Лоу-фай" {
		t.Fatalf("custom stations lost: %+v", snap.CustomStations)
	}
	if len(snap.CustomScenes) != 1 || snap.CustomScenes[0].VoicePhrase != "включи кино" {
		t.Fatalf("custom scenes lost: %+v", snap.CustomScenes)
	}

	// Custom prompt override
	customPreset := "custom"
	customPrompt := "Отвечай как космический бортовой компьютер."
	if err := store.ApplyPatch(ConfigPatch{AssistantPreset: &customPreset, SystemPrompt: &customPrompt}); err != nil {
		t.Fatalf("custom prompt patch: %v", err)
	}
	if got := store.Snapshot().EffectiveSystemPrompt(); got != customPrompt {
		t.Fatalf("custom prompt = %q, want %q", got, customPrompt)
	}

	// Validation guards
	badVoice := "UnknownVoice"
	if err := store.ApplyPatch(ConfigPatch{VoiceName: &badVoice}); err == nil {
		t.Fatal("expected error for unknown voice")
	}
	badStations := []CustomRadioStation{{Title: "Bad", URL: "ftp://bad.example/stream"}}
	if err := store.ApplyPatch(ConfigPatch{CustomStations: &badStations}); err == nil {
		t.Fatal("expected error for non-http station URL")
	}
	longPrompt := strings.Repeat("а", 1201)
	if err := store.ApplyPatch(ConfigPatch{SystemPrompt: &longPrompt}); err == nil {
		t.Fatal("expected error for >1200 rune prompt")
	}
}

func TestV021WakeSensitivityAndPhraseFilter(t *testing.T) {
	w := NewLocalWakeWord("", "", nil, nil, nil, nil)
	w.SetSensitivity(50)
	base := w.threshold(false, 80)

	w.SetSensitivity(100)
	hi := w.threshold(false, 80)
	if hi >= base*0.6 {
		t.Fatalf("high sensitivity should lower threshold: base=%.1f hi=%.1f", base, hi)
	}

	w.SetSensitivity(1)
	lo := w.threshold(false, 80)
	if lo <= base*1.8 {
		t.Fatalf("low sensitivity should raise threshold: base=%.1f lo=%.1f", base, lo)
	}

	w.SetEnabledPhrases([]string{"окей такт"})
	if got, ok := w.matchPhrase("Окей, Такт включи свет"); !ok || got != "окей такт" {
		t.Fatalf("expected enabled phrase match, got (%q, %v)", got, ok)
	}
	if got, ok := w.matchPhrase("эй железяка привет"); ok {
		t.Fatalf("disabled phrase should not match, got %q", got)
	}
}

func TestV021SmartHomeEntitiesAndCustomSceneAPI(t *testing.T) {
	var called []string
	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-ha-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/states" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"entity_id": "light.kitchen", "state": "off", "attributes": map[string]any{"friendly_name": "Кухня"}},
				{"entity_id": "switch.kettle", "state": "on", "attributes": map[string]any{"friendly_name": "Чайник"}},
				{"entity_id": "sensor.temp", "state": "22.5", "attributes": map[string]any{"friendly_name": "Датчик"}},
				{"entity_id": "scene.cinema", "state": "scening", "attributes": map[string]any{"friendly_name": "Кино"}},
			})
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/services/") {
			called = append(called, r.URL.Path)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
			return
		}
		http.NotFound(w, r)
	}))
	defer haSrv.Close()

	store, err := NewConfigStore(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	haURL := haSrv.URL
	haTok := "test-ha-token"
	scenes := []CustomScene{{
		ID:          "sc_morning",
		Name:        "Доброе утро",
		VoicePhrase: "доброе утро",
		PinToHome:   true,
		Actions: []SceneAction{
			{Kind: "ha_service", EntityID: "light.kitchen", Domain: "light", Service: "turn_on"},
			{Kind: "ha_service", EntityID: "switch.kettle", Domain: "switch", Service: "turn_on"},
		},
	}}
	if err := store.ApplyPatch(ConfigPatch{HAURL: &haURL, HAToken: &haTok, CustomScenes: &scenes}); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}

	ha := NewSmartHomeClient(func() SpeakerConfig { return store.Snapshot() })
	entities, err := ha.FetchEntities(context.Background())
	if err != nil {
		t.Fatalf("FetchEntities: %v", err)
	}
	if len(entities) != 3 {
		t.Fatalf("expected 3 controllable entities (sensor filtered), got %d: %+v", len(entities), entities)
	}

	// Offline voice scene matching
	sc, turnOn, ok := MatchCustomScene("окей такт доброе утро", store.Snapshot().CustomScenes)
	if !ok || !turnOn || sc.ID != "sc_morning" {
		t.Fatalf("MatchCustomScene on failed: sc=%+v on=%v ok=%v", sc, turnOn, ok)
	}
	scOff, turnOnOff, okOff := MatchCustomScene("выключи доброе утро", store.Snapshot().CustomScenes)
	if !okOff || turnOnOff || scOff.ID != "sc_morning" {
		t.Fatalf("MatchCustomScene off failed: sc=%+v on=%v ok=%v", scOff, turnOnOff, okOff)
	}

	// WebServer API endpoints check
	ws := NewWebServer(store, nil, nil, nil, nil, nil, nil, nil)
	ws.ha = ha
	ws.radio = NewRadioPlayer(nil, nil)
	ws.radio.SetCustomStationsProvider(func() []CustomRadioStation {
		return []CustomRadioStation{{Title: "Моя Волна FM", URL: "https://example.com/my.mp3"}}
	})
	h := ws.Handler()

	// 1. GET /api/status (also establishes session + CSRF)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/status", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/status HTTP %d", rec.Code)
	}
	var stResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &stResp)
	if stResp["version"] != "0.2.4" || stResp["ha_configured"] != true || stResp["bridge_configured"] != false || stResp["kws_ready"] != false {
		t.Fatalf("unexpected /api/status flags: %v", stResp)
	}
	csrf, _ := stResp["csrf_token"].(string)
	cookies := rec.Result().Cookies()

	// 2. GET /api/ha/entities
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ha/entities", nil)
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "light.kitchen") {
		t.Fatalf("/api/ha/entities failed: %d %s", rec2.Code, rec2.Body.String())
	}

	// 3. POST /api/scenes/run (turn on + auto-invert off)
	for _, onVal := range []bool{true, false} {
		body, _ := json.Marshal(map[string]any{"id": "sc_morning", "on": onVal})
		rec3 := httptest.NewRecorder()
		req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/scenes/run", bytes.NewReader(body))
		req3.Header.Set("Content-Type", "application/json")
		req3.Header.Set("X-CSRF-Token", csrf)
		for _, ck := range cookies {
			req3.AddCookie(ck)
		}
		h.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusOK {
			t.Fatalf("/api/scenes/run (on=%v) HTTP %d: %s", onVal, rec3.Code, rec3.Body.String())
		}
	}
	if len(called) != 4 || called[0] != "/api/services/light/turn_on" || called[2] != "/api/services/light/turn_off" {
		t.Fatalf("unexpected HA calls: %v", called)
	}
}
