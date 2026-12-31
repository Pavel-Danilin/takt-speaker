package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

//go:embed webui
var webuiFS embed.FS

type sessionEntry struct {
	CSRF    string    `json:"csrf"`
	Expires time.Time `json:"expires"`
}

const sessionTTL = 365 * 24 * time.Hour

func (w *WebServer) sessionFilePath() string {
	if w.cfg == nil || w.cfg.path == "" {
		return ""
	}
	return w.cfg.path + ".sessions.json"
}

func (w *WebServer) loadSessionsLocked() {
	p := w.sessionFilePath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var saved map[string]sessionEntry
	if json.Unmarshal(raw, &saved) != nil {
		return
	}
	now := time.Now()
	for k, v := range saved {
		if now.Before(v.Expires) {
			w.sessions[k] = v
		}
	}
}

func (w *WebServer) saveSessionsLocked() {
	p := w.sessionFilePath()
	if p == "" {
		return
	}
	now := time.Now()
	active := make(map[string]sessionEntry, len(w.sessions))
	for k, v := range w.sessions {
		if now.Before(v.Expires) {
			active[k] = v
		}
	}
	raw, err := json.Marshal(active)
	if err != nil {
		return
	}
	_ = os.WriteFile(p, raw, 0600)
}

type WebServer struct {
	cfg       *ConfigStore
	timers    *TimerManager
	audio     *AudioEngine
	led       *LEDController
	radio        *RadioPlayer
	ym           *YandexMusicNative
	gemini       *GeminiLiveClient
	voiceCascade *VoiceCascade
	wake         *LocalWakeWord
	cascade      *CascadeLLM
	costs     *CostTracker
	ha        *SmartHomeClient
	ble       *BLELightController
	bridge    *BridgeClient
	profile   DeviceProfile
	runMode   string
	startAt   time.Time
	isWSConn  func() bool
	isHwMute  func() bool
	isSwMute  func() bool
	setSwMut  func(bool)

	mu        sync.Mutex
	ledState  string
	sessions  map[string]sessionEntry
	failCount int
	lockUntil time.Time
}

func NewWebServer(
	cfg *ConfigStore,
	timers *TimerManager,
	audio *AudioEngine,
	led *LEDController,
	isWSConn func() bool,
	isHwMute func() bool,
	isSwMute func() bool,
	setSwMut func(bool),
) *WebServer {
	w := &WebServer{
		cfg:      cfg,
		timers:   timers,
		audio:    audio,
		led:      led,
		startAt:  time.Now(),
		isWSConn: isWSConn,
		isHwMute: isHwMute,
		isSwMute: isSwMute,
		setSwMut: setSwMut,
		ledState: "idle",
		sessions: make(map[string]sessionEntry),
	}
	w.loadSessionsLocked()
	return w
}

func (w *WebServer) SetLEDState(st string) {
	w.mu.Lock()
	w.ledState = st
	w.mu.Unlock()
}

func (w *WebServer) GetLEDState() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ledState
}

func isAllowedHost(hostHeader string) bool {
	h := strings.TrimSpace(strings.ToLower(hostHeader))
	if h == "" {
		return false
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	h = strings.Trim(h, "[]")
	if h == "localhost" || strings.HasSuffix(h, ".local") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil
}

func isSameOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func (w *WebServer) newSession(rw http.ResponseWriter) string {
	sidBytes := make([]byte, 24)
	csrfBytes := make([]byte, 16)
	_, _ = rand.Read(sidBytes)
	_, _ = rand.Read(csrfBytes)
	sid := hex.EncodeToString(sidBytes)
	csrf := hex.EncodeToString(csrfBytes)

	w.mu.Lock()
	w.sessions[sid] = sessionEntry{
		CSRF:    csrf,
		Expires: time.Now().Add(sessionTTL),
	}
	w.saveSessionsLocked()
	w.mu.Unlock()

	http.SetCookie(rw, &http.Cookie{
		Name:     "takt_sid",
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	return csrf
}

func (w *WebServer) ensureSession(rw http.ResponseWriter, r *http.Request) (authenticated bool, csrf string) {
	if c, err := r.Cookie("takt_sid"); err == nil && c.Value != "" {
		w.mu.Lock()
		se, ok := w.sessions[c.Value]
		if ok && time.Now().Before(se.Expires) {
			w.mu.Unlock()
			return true, se.CSRF
		}
		delete(w.sessions, c.Value)
		w.mu.Unlock()
	}
	if !w.cfg.HasPIN() {
		return true, w.newSession(rw)
	}
	return false, ""
}

func (w *WebServer) checkSession(r *http.Request) (authenticated bool, csrf string) {
	c, err := r.Cookie("takt_sid")
	if err != nil || c.Value == "" {
		return false, ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	se, ok := w.sessions[c.Value]
	if !ok || time.Now().After(se.Expires) {
		delete(w.sessions, c.Value)
		return false, ""
	}
	return true, se.CSRF
}

func (w *WebServer) requireWriteAuth(rw http.ResponseWriter, r *http.Request) bool {
	if !isAllowedHost(r.Host) || !isSameOrigin(r) {
		writeJSON(rw, http.StatusForbidden, map[string]string{"error": "недопустимый Host/Origin"})
		return false
	}
	if r.Method != http.MethodDelete {
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if !strings.HasPrefix(ct, "application/json") {
			writeJSON(rw, http.StatusUnsupportedMediaType, map[string]string{"error": "требуется application/json"})
			return false
		}
	}
	auth, csrf := w.checkSession(r)
	if !auth {
		if w.cfg.HasPIN() {
			writeJSON(rw, http.StatusUnauthorized, map[string]string{"error": "требуется PIN"})
		} else {
			writeJSON(rw, http.StatusForbidden, map[string]string{"error": "нет активной сессии CSRF"})
		}
		return false
	}
	if csrf == "" || r.Header.Get("X-CSRF-Token") != csrf {
		writeJSON(rw, http.StatusForbidden, map[string]string{"error": "неверный CSRF-токен"})
		return false
	}
	return true
}

func (w *WebServer) clearSessions() {
	w.mu.Lock()
	w.sessions = make(map[string]sessionEntry)
	w.mu.Unlock()
}

func (w *WebServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", w.handleStatus)
	mux.HandleFunc("/api/auth/login", w.handleLogin)
	mux.HandleFunc("/api/auth/logout", w.handleLogout)
	mux.HandleFunc("/api/auth/pin", w.handleSetPIN)
	mux.HandleFunc("/api/volume", w.handleVolume)
	mux.HandleFunc("/api/led", w.handleLED)
	mux.HandleFunc("/api/mic", w.handleMic)
	mux.HandleFunc("/api/timers", w.handleTimers)
	mux.HandleFunc("/api/timers/", w.handleTimerDelete)
	mux.HandleFunc("/api/config", w.handleConfig)
	mux.HandleFunc("/api/radio", w.handleRadio)
	mux.HandleFunc("/api/ask", w.handleAsk)
	mux.HandleFunc("/api/talk", w.handleTalk)
	mux.HandleFunc("/api/smart/hue", w.handleSmartHue)
	mux.HandleFunc("/api/smart/garland", w.handleSmartGarland)
	mux.HandleFunc("/api/smart/scene", w.handleSmartScene)
	mux.HandleFunc("/api/smart/ambilight", w.handleSmartAmbilight)
	mux.HandleFunc("/api/ha/entities", w.handleHAEntities)
	mux.HandleFunc("/api/ha/action", w.handleHAAction)
	mux.HandleFunc("/api/scenes/run", w.handleSceneRun)

	sub, err := fs.Sub(webuiFS, "webui")
	if err != nil {
		log.Printf("[webui] fs.Sub err: %v", err)
		return mux
	}
	fileSrv := http.FileServer(http.FS(sub))
	mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		if !isAllowedHost(r.Host) {
			http.Error(rw, "Forbidden host", http.StatusForbidden)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".webp") {
			rw.Header().Set("Cache-Control", "public, max-age=86400")
		}
		fileSrv.ServeHTTP(rw, r)
	})
	return mux
}

func (w *WebServer) Start(addr string) {
	if addr == "" {
		return
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           w.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("[webui] listening on http://%s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[webui] server error: %v", err)
		}
	}()
}

func writeJSON(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(code)
	_ = json.NewEncoder(rw).Encode(v)
}

func (w *WebServer) handleStatus(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !isAllowedHost(r.Host) {
		writeJSON(rw, http.StatusForbidden, map[string]string{"error": "недопустимый Host"})
		return
	}
	auth, csrf := w.ensureSession(rw, r)
	wsConn := false
	if w.isWSConn != nil {
		wsConn = w.isWSConn()
	}
	hwMuted := false
	if w.isHwMute != nil {
		hwMuted = w.isHwMute()
	}
	swMuted := false
	if w.isSwMute != nil {
		swMuted = w.isSwMute()
	}
	vol := 45
	if w.audio != nil {
		w.audio.volMu.Lock()
		vol = w.audio.volPct
		w.audio.volMu.Unlock()
	}
	timers := []TimerView{}
	if w.timers != nil {
		timers = w.timers.List()
	}
	radioPlaying, radioStation := false, ""
	if w.radio != nil {
		radioPlaying, radioStation = w.radio.Status()
	}
	var costStats CostStats
	if w.costs != nil {
		costStats = w.costs.Stats()
	}
	geminiActive := (w.gemini != nil && w.gemini.IsActive()) || (w.voiceCascade != nil && w.voiceCascade.IsActive())
	prof := w.profile
	if prof.ID == "" {
		prof = profileXiaomiL09G()
	}
	var activeProv, activeModel string
	var ymAvailable, ymActive bool
	var ymTrack string
	var haConfigured, bridgeConfigured bool
	if w.cfg != nil {
		snap := w.cfg.Snapshot()
		activeProv = snap.Provider
		activeModel = snap.Model
		ymAvailable = w.ym != nil && strings.TrimSpace(snap.YandexMusicToken) != ""
		haConfigured = strings.TrimSpace(snap.HAURL) != ""
		bridgeConfigured = strings.TrimSpace(snap.BridgeURL) != "" ||
			strings.TrimSpace(snap.HueBLEMac) != "" ||
			strings.TrimSpace(snap.SurpBLEMac) != ""
	}
	stations := BuiltinRadioTitles()
	if w.radio != nil {
		stations = w.radio.AllTitles()
	}
	if w.ym != nil {
		ymActive = w.ym.IsActive()
		if tr, ok := w.ym.CurrentTrack(); ok && ymActive {
			if tr.Artist != "" && tr.Title != "" {
				ymTrack = tr.Artist + " — " + tr.Title
			} else {
				ymTrack = tr.Title
			}
		}
	}
	kwsReady := w.wake != nil && w.wake.Available()
	resp := map[string]any{
		"ok":                   true,
		"model":                prof.ID,
		"provider":             activeProv,
		"active_model":         activeModel,
		"ym_available":         ymAvailable,
		"ym_active":            ymActive,
		"ym_track":             ymTrack,
		"stations":             stations,
		"ha_configured":        haConfigured,
		"bridge_configured":    bridgeConfigured,
		"kws_ready":            kwsReady,
		"wake_phrases_catalog": PublicWakePhraseCatalog(),
		"device_name":          prof.Name,
		"device_short":         prof.ShortName,
		"mics_count":           prof.MicsCount,
		"power_watts":          prof.PowerWatts,
		"input_mode":           prof.InputMode,
		"led_mode":             prof.LEDMode,
		"audio_profile":        map[string]any{"vad_rms": prof.VADThresholdRMS, "wake_silence_rms": prof.WakeMinSilenceRMS, "wake_music_rms": prof.WakeMinMusicRMS},
		"version":              "0.2.3",
		"mode":           w.runMode,
		"uptime_sec":     int64(time.Since(w.startAt).Seconds()),
		"ram_free_mb":    readRAMFreeMB(),
		"data_free_mb":   readDataFreeMB("/data"),
		"volume":         vol,
		"led_state":      w.GetLEDState(),
		"mic_hw_muted":   hwMuted,
		"mic_muted":      swMuted,
		"ws_connected":   wsConn,
		"gemini_active":  geminiActive,
		"radio_playing":  radioPlaying,
		"radio_station":  radioStation,
		"cost_stats":     costStats,
		"timers":         timers,
		"pin_required":   w.cfg.HasPIN(),
		"authenticated":  auth,
	}
	if auth && csrf != "" {
		resp["csrf_token"] = csrf
	}
	writeJSON(rw, http.StatusOK, resp)
}

func (w *WebServer) handleLogin(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !isAllowedHost(r.Host) || !isSameOrigin(r) {
		writeJSON(rw, http.StatusForbidden, map[string]string{"error": "недопустимый Host/Origin"})
		return
	}
	w.mu.Lock()
	locked := time.Now().Before(w.lockUntil)
	w.mu.Unlock()
	if locked {
		writeJSON(rw, http.StatusTooManyRequests, map[string]string{"error": "слишком много попыток, подожди минуту"})
		return
	}
	var body struct {
		PIN string `json:"pin"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if !w.cfg.VerifyPIN(body.PIN) {
		w.mu.Lock()
		w.failCount++
		if w.failCount >= 5 {
			backoff := time.Duration(1<<min(w.failCount-5, 4)) * time.Minute
			w.lockUntil = time.Now().Add(backoff)
		}
		w.mu.Unlock()
		time.Sleep(300 * time.Millisecond)
		writeJSON(rw, http.StatusUnauthorized, map[string]string{"error": "неверный PIN"})
		return
	}
	w.mu.Lock()
	w.failCount = 0
	w.lockUntil = time.Time{}
	w.mu.Unlock()
	csrf := w.newSession(rw)
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "csrf_token": csrf})
}

func (w *WebServer) handleLogout(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if c, err := r.Cookie("takt_sid"); err == nil && c.Value != "" {
		w.mu.Lock()
		delete(w.sessions, c.Value)
		w.mu.Unlock()
	}
	http.SetCookie(rw, &http.Cookie{Name: "takt_sid", Value: "", Path: "/", HttpOnly: true, MaxAge: -1})
	writeJSON(rw, http.StatusOK, map[string]bool{"ok": true})
}

func (w *WebServer) handleSetPIN(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	var body struct {
		PIN        string `json:"pin"`
		CurrentPIN string `json:"current_pin"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if w.cfg.HasPIN() && !w.cfg.VerifyPIN(body.CurrentPIN) {
		writeJSON(rw, http.StatusUnauthorized, map[string]string{"error": "неверный текущий PIN"})
		return
	}
	if err := w.cfg.SetPIN(body.PIN); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.clearSessions()
	resp := map[string]any{"ok": true, "pin_required": w.cfg.HasPIN(), "csrf_token": w.newSession(rw)}
	writeJSON(rw, http.StatusOK, resp)
}

func (w *WebServer) handleVolume(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	var body struct {
		Set   *int `json:"set"`
		Delta *int `json:"delta"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	vol := 45
	if w.audio != nil {
		if body.Set != nil {
			vol = w.audio.SetVolume(*body.Set)
		} else if body.Delta != nil {
			vol = w.audio.AdjustVolume(*body.Delta)
		}
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "volume": vol})
}

func (w *WebServer) handleMic(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	var body struct {
		Muted bool `json:"muted"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if w.setSwMut != nil {
		w.setSwMut(body.Muted)
	}
	st := "idle"
	if body.Muted || (w.isHwMute != nil && w.isHwMute()) {
		st = "muted"
	}
	w.SetLEDState(st)
	if w.led != nil {
		w.led.SetState(st)
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "muted": body.Muted, "led_state": st})
}

var allowedLEDStates = map[string]bool{
	"idle": true, "listening": true, "thinking": true,
	"speaking": true, "music": true, "takt_lead": true, "muted": true,
}

func (w *WebServer) handleLED(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	var body struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if !allowedLEDStates[body.State] {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неизвестный режим LED"})
		return
	}
	w.SetLEDState(body.State)
	if w.led != nil {
		w.led.SetState(body.State)
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "state": body.State})
}

func (w *WebServer) handleTimers(rw http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if w.timers == nil {
			writeJSON(rw, http.StatusOK, []TimerView{})
			return
		}
		writeJSON(rw, http.StatusOK, w.timers.List())
	case http.MethodPost:
		if !w.requireWriteAuth(rw, r) {
			return
		}
		var body struct {
			Label       string `json:"label"`
			DurationSec int    `json:"duration_sec"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
			writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
			return
		}
		tv, err := w.timers.Add(body.Label, body.DurationSec)
		if err != nil {
			writeJSON(rw, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		PlayPhrase(w.audio, "timer")
		writeJSON(rw, http.StatusCreated, tv)
	default:
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (w *WebServer) handleTimerDelete(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/timers/")
	if id == "" || !w.timers.Delete(id) {
		writeJSON(rw, http.StatusNotFound, map[string]string{"error": "таймер не найден"})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]bool{"ok": true})
}

func (w *WebServer) handleConfig(rw http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !isAllowedHost(r.Host) {
			writeJSON(rw, http.StatusForbidden, map[string]string{"error": "недопустимый Host"})
			return
		}
		writeJSON(rw, http.StatusOK, w.cfg.Public())
	case http.MethodPost:
		if !w.requireWriteAuth(rw, r) {
			return
		}
		var patch ConfigPatch
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 65536)).Decode(&patch); err != nil {
			writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
			return
		}
		// Require PIN to alter sensitive key/proxy/token settings
		hasSensitive := (patch.APIKey != nil && *patch.APIKey != "") ||
			(patch.YandexMusicToken != nil && *patch.YandexMusicToken != "") ||
			(patch.HAToken != nil && *patch.HAToken != "") ||
			(patch.ChatGPTToken != nil && *patch.ChatGPTToken != "") ||
			(patch.ProxyURL != nil && *patch.ProxyURL != "")
		if !w.cfg.HasPIN() && hasSensitive {
			writeJSON(rw, http.StatusForbidden, map[string]string{"error": "сначала задай PIN для сохранения ключей, токенов и прокси"})
			return
		}
		if err := w.cfg.ApplyPatch(patch); err != nil {
			writeJSON(rw, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if patch.IdleLED != nil && w.led != nil {
			w.led.SetIdleLED(*patch.IdleLED)
		}
		if patch.MicSensitivity != nil {
			eff := w.cfg.Snapshot().EffectiveMicSensitivity()
			if w.wake != nil {
				w.wake.SetSensitivity(eff)
			}
			if w.gemini != nil {
				w.gemini.SetSensitivity(eff)
			}
		}
		if patch.WakePhrases != nil && w.wake != nil {
			w.wake.SetEnabledPhrases(w.cfg.Snapshot().WakePhrases)
		}
		writeJSON(rw, http.StatusOK, w.cfg.Public())
	default:
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (w *WebServer) handleRadio(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	if w.radio == nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "плеер недоступен"})
		return
	}
	var body struct {
		Action  string `json:"action"`
		Station string `json:"station"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if strings.EqualFold(body.Action, "stop") {
		w.radio.Stop()
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "playing": false})
		return
	}
	if strings.EqualFold(body.Action, "wave") {
		if w.ym == nil || strings.TrimSpace(w.cfg.Snapshot().YandexMusicToken) == "" {
			writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "токен Яндекс Музыки не задан"})
			return
		}
		ctxWave, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		title, err := w.ym.PlayQuery(ctxWave, "мою волну")
		if err != nil {
			writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "playing": true, "station": title, "source": "ym"})
		return
	}
	if strings.EqualFold(body.Action, "next") || strings.EqualFold(body.Action, "prev") {
		if w.ym != nil && w.ym.IsActive() {
			ctxStep, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			var title string
			var err error
			if strings.EqualFold(body.Action, "prev") {
				title, err = w.ym.PrevTrack(ctxStep)
			} else {
				title, err = w.ym.NextTrack(ctxStep)
			}
			if err != nil {
				writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "playing": true, "station": title, "source": "ym"})
			return
		}
		delta := 1
		if strings.EqualFold(body.Action, "prev") {
			delta = -1
		}
		title, err := w.radio.StepStation(delta)
		if err != nil {
			writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "playing": true, "station": title})
		return
	}
	title, err := w.radio.PlayStation(body.Station)
	if err != nil {
		writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "playing": true, "station": title})
}

func (w *WebServer) handleAsk(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	if w.cascade == nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "каскад LLM недоступен"})
		return
	}
	var body struct {
		Text   string `json:"text"`
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	q := strings.TrimSpace(body.Text)
	if q == "" {
		q = strings.TrimSpace(body.Prompt)
	}
	res, err := w.cascade.Ask(r.Context(), q)
	if err != nil {
		writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, res)
}

func (w *WebServer) handleTalk(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if strings.EqualFold(body.Action, "stop") {
		if w.gemini != nil {
			w.gemini.Stop()
		}
		if w.voiceCascade != nil {
			w.voiceCascade.Stop()
		}
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "active": false})
		return
	}
	if w.isHwMute != nil && w.isHwMute() {
		writeJSON(rw, http.StatusConflict, map[string]string{"error": "микрофон физически выключен тумблером"})
		return
	}
	prov := ""
	if w.cfg != nil {
		prov = w.cfg.Snapshot().Provider
	}
	if prov == "gemini_live" {
		if w.gemini == nil {
			writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "Gemini Live клиент доступен только в режиме standalone"})
			return
		}
		if err := w.gemini.Start(); err != nil {
			writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "active": true})
		return
	}
	if w.voiceCascade == nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "голосовой каскад доступен только в режиме standalone"})
		return
	}
	if w.wake == nil || !w.wake.Available() {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "голосовой пакет KWS (/data/ai-speaker/kws) не установлен — скачай takt-kws-ru-arm64.tar.gz или takt-kws-global-arm64.tar.gz из релиза GitHub (текстовый чат и Gemini Live работают и без KWS)"})
		return
	}
	if w.audio != nil {
		w.audio.PlayTick(true)
	}
	go w.voiceCascade.Start("")
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "active": true})
}

func (w *WebServer) handleSmartHue(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	if w.ble == nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "контроллер света недоступен"})
		return
	}
	var body struct {
		On    *bool  `json:"on"`
		Color string `json:"color"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if col := strings.TrimSpace(body.Color); col != "" {
		if err := w.ble.HueColor(col); err != nil {
			writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "on": true, "color": col})
		return
	}
	on := true
	if body.On != nil {
		on = *body.On
	}
	if err := w.ble.HuePower(on); err != nil {
		writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "on": on})
}

func (w *WebServer) handleSmartGarland(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	if w.ble == nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "контроллер гирлянды недоступен"})
		return
	}
	var body struct {
		On    *bool  `json:"on"`
		Color string `json:"color"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	if col := strings.TrimSpace(body.Color); col != "" {
		if err := w.ble.GarlandColor(col); err != nil {
			writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "on": true, "color": col})
		return
	}
	on := true
	if body.On != nil {
		on = *body.On
	}
	if err := w.ble.GarlandPower(on); err != nil {
		writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "on": on})
}

func (w *WebServer) handleSmartScene(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	var body struct {
		Scene string `json:"scene"`
		On    bool   `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	go runStudioScene(body.On, w.ha, w.ble, w.bridge)
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "scene": body.Scene, "on": body.On})
}

func (w *WebServer) handleSmartAmbilight(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	if w.ha == nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "Home Assistant не настроен"})
		return
	}
	var body struct {
		On         *bool  `json:"on"`
		Color      string `json:"color"`
		Brightness int    `json:"brightness"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	on := true
	if body.On != nil {
		on = *body.On
	}
	color, pct := getStudioAmbilightPrefs()
	if body.Color != "" {
		color = body.Color
	}
	if body.Brightness >= 1 && body.Brightness <= 100 {
		pct = body.Brightness
	}
	if on {
		setStudioAmbilightPrefs(color, pct)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	if err := setAmbilightExpert(ctx, w.ha, on, color, pct); err != nil {
		writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "on": on, "color": color, "brightness": pct})
}

func (w *WebServer) handleHAEntities(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !isAllowedHost(r.Host) {
		writeJSON(rw, http.StatusForbidden, map[string]string{"error": "недопустимый Host"})
		return
	}
	if w.ha == nil || w.cfg == nil || strings.TrimSpace(w.cfg.Snapshot().HAURL) == "" {
		writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "configured": false, "entities": []HAEntity{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	entities, err := w.ha.FetchEntities(ctx)
	if err != nil {
		writeJSON(rw, http.StatusOK, map[string]any{"ok": false, "configured": true, "entities": []HAEntity{}, "error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "configured": true, "entities": entities})
}

func (w *WebServer) handleHAAction(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	if w.ha == nil {
		writeJSON(rw, http.StatusServiceUnavailable, map[string]string{"error": "Home Assistant не настроен"})
		return
	}
	var body struct {
		EntityID   string `json:"entity_id"`
		Action     string `json:"action"`
		Brightness int    `json:"brightness"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	msg, err := w.ha.ControlEntity(ctx, body.EntityID, body.Action, body.Brightness)
	if err != nil {
		writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "message": msg, "entity_id": body.EntityID})
}

func (w *WebServer) handleSceneRun(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !w.requireWriteAuth(rw, r) {
		return
	}
	var body struct {
		ID string `json:"id"`
		On *bool  `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(rw, http.StatusBadRequest, map[string]string{"error": "неверный JSON"})
		return
	}
	on := true
	if body.On != nil {
		on = *body.On
	}
	snap := w.cfg.Snapshot()
	var found *CustomScene
	for i := range snap.CustomScenes {
		if snap.CustomScenes[i].ID == body.ID {
			sc := snap.CustomScenes[i]
			found = &sc
			break
		}
	}
	if found == nil {
		writeJSON(rw, http.StatusNotFound, map[string]string{"error": "сценарий не найден"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := ExecuteCustomScene(ctx, *found, on, w.ha, w.radio, w.audio); err != nil {
		writeJSON(rw, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{"ok": true, "id": found.ID, "name": found.Name, "on": on})
}

func readRAMFreeMB() int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				var kb int64
				for _, ch := range fields[1] {
					if ch >= '0' && ch <= '9' {
						kb = kb*10 + int64(ch-'0')
					}
				}
				return kb / 1024
			}
		}
	}
	return -1
}
