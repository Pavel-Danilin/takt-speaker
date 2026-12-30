package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	renderPattern("takt_lead", 0.5, true, &buf)
	if buf[0] == 0 && buf[4] == 0 {
		t.Fatalf("expected non-zero RGB channels in takt_lead")
	}
	renderPattern("muted", 0.0, true, &buf)
	if buf[0] != 48 || buf[1] != 4 || buf[2] != 4 {
		t.Fatalf("unexpected muted RGB: %v", buf[:3])
	}
	renderPattern("idle", 0.0, true, &buf)
	vMid := buf[0]
	renderPattern("idle", math.Pi/(2*0.85), true, &buf)
	vPeak := buf[0]
	if vMid == 0 || vPeak <= vMid {
		t.Fatalf("expected noticeable idle breathing peak > mid (mid=%d peak=%d)", vMid, vPeak)
	}
	renderPattern("idle", 0.0, false, &buf)
	if buf[0] != 0 || buf[1] != 0 || buf[2] != 0 {
		t.Fatalf("expected black ring in bedroom mode (idleLED=false), got %v", buf[:3])
	}
}

func TestPushMusicBlockingBackpressure(t *testing.T) {
	a := &AudioEngine{
		musicCh: make(chan []byte, 2),
		stopCh:  make(chan struct{}),
	}
	if !a.PushMusicBlocking(context.Background(), []byte{1, 2, 3, 4}) {
		t.Fatalf("expected first chunk accepted")
	}
	if !a.PushMusicBlocking(context.Background(), []byte{5, 6, 7, 8}) {
		t.Fatalf("expected second chunk accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if a.PushMusicBlocking(ctx, []byte{9, 10, 11, 12}) {
		t.Fatalf("expected backpressure timeout without dropping queued chunks")
	}
	first := <-a.musicCh
	if !bytes.Equal(first, []byte{1, 2, 3, 4}) {
		t.Fatalf("first chunk was dropped/corrupted: %v", first)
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

func TestConfigStoreMaskingAndPIN(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cs, err := NewConfigStore(path)
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	secret := "AIzaSySecretKey123456"
	prov := "openrouter"
	if err := cs.ApplyPatch(ConfigPatch{Provider: &prov, APIKey: &secret}); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	pub := cs.Public()
	if pub.Provider != "openrouter" || !pub.HasAPIKey || strings.Contains(pub.APIKeyMasked, "SecretKey") {
		t.Fatalf("unexpected public config: %+v", pub)
	}
	// Reload from disk and verify masked write does not erase saved key
	cs2, err := NewConfigStore(path)
	if err != nil {
		t.Fatalf("reload ConfigStore: %v", err)
	}
	masked := pub.APIKeyMasked
	if err := cs2.ApplyPatch(ConfigPatch{APIKey: &masked}); err != nil {
		t.Fatalf("masked patch: %v", err)
	}
	if cs2.cfg.APIKey != secret {
		t.Fatalf("masked patch overwrote API key!")
	}
	if err := cs2.SetPIN("2468"); err != nil {
		t.Fatalf("SetPIN: %v", err)
	}
	if !cs2.VerifyPIN("2468") || cs2.VerifyPIN("0000") {
		t.Fatalf("PIN verification failed")
	}
}

func TestTimerManagerLifecycle(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	var fired []LocalTimer
	tm := NewTimerManager(filepath.Join(dir, "timers.json"), func(lt LocalTimer) {
		fired = append(fired, lt)
	})
	tm.nowFn = func() time.Time { return now }

	tv, err := tm.Add("Чай", 10)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if len(tm.List()) != 1 || tv.RemainingSec != 10 {
		t.Fatalf("unexpected list: %+v", tm.List())
	}
	now = now.Add(11 * time.Second)
	tm.checkDue()
	if len(fired) != 1 || fired[0].Label != "Чай" {
		t.Fatalf("expected timer to fire, got %+v", fired)
	}
	if len(tm.List()) != 0 {
		t.Fatalf("expected empty list after firing")
	}
	tv2, _ := tm.Add("Удалить", 30)
	if !tm.Delete(tv2.ID) || len(tm.List()) != 0 {
		t.Fatalf("Delete failed")
	}
}

func TestSplitRoutingBypass(t *testing.T) {
	if !ShouldBypassProxy("192.168.1.50:1926") {
		t.Fatalf("LAN TV must bypass proxy")
	}
	if !ShouldBypassProxy("api.music.yandex.net:443") {
		t.Fatalf("Yandex Music must bypass proxy")
	}
	if !ShouldBypassProxy("retroserver.streamr.ru:8043") {
		t.Fatalf("Russian radio (.ru) must bypass proxy")
	}
	if ShouldBypassProxy("generativelanguage.googleapis.com:443") {
		t.Fatalf("Gemini must use proxy when configured")
	}
	if ShouldBypassProxy("openrouter.ai:443") {
		t.Fatalf("OpenRouter must use proxy when configured")
	}
}

func TestWebServerPINAndCSRF(t *testing.T) {
	cs, _ := NewConfigStore(filepath.Join(t.TempDir(), "cfg.json"))
	_ = cs.SetPIN("1357")
	tm := NewTimerManager(filepath.Join(t.TempDir(), "t.json"), nil)
	var swMuted bool
	ws := NewWebServer(cs, tm, nil, nil, func() bool { return true }, func() bool { return false }, func() bool { return swMuted }, func(m bool) { swMuted = m })
	h := ws.Handler()

	// Unauthenticated POST must be 401
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/led", bytes.NewBufferString(`{"state":"listening"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rr.Code)
	}

	// DNS-rebinding Host must be rejected
	reqBadHost := httptest.NewRequest(http.MethodGet, "http://evil.attacker.com/api/status", nil)
	rrBadHost := httptest.NewRecorder()
	h.ServeHTTP(rrBadHost, reqBadHost)
	if rrBadHost.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad Host, got %d", rrBadHost.Code)
	}

	// Login with valid PIN
	loginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/login", bytes.NewBufferString(`{"pin":"1357"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRR := httptest.NewRecorder()
	h.ServeHTTP(loginRR, loginReq)
	if loginRR.Code != http.StatusOK {
		t.Fatalf("expected 200 login, got %d", loginRR.Code)
	}
	var loginBody struct {
		CSRF string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginRR.Body.Bytes(), &loginBody)
	cookie := loginRR.Result().Cookies()[0]

	// Missing CSRF must be 403
	reqNoCSRF := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/led", bytes.NewBufferString(`{"state":"listening"}`))
	reqNoCSRF.Header.Set("Content-Type", "application/json")
	reqNoCSRF.AddCookie(cookie)
	rrNoCSRF := httptest.NewRecorder()
	h.ServeHTTP(rrNoCSRF, reqNoCSRF)
	if rrNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF, got %d", rrNoCSRF.Code)
	}

	// Valid cookie + CSRF must succeed on /api/led and /api/mic
	reqOK := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/led", bytes.NewBufferString(`{"state":"listening"}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.AddCookie(cookie)
	reqOK.Header.Set("X-CSRF-Token", loginBody.CSRF)
	rrOK := httptest.NewRecorder()
	h.ServeHTTP(rrOK, reqOK)
	if rrOK.Code != http.StatusOK || ws.GetLEDState() != "listening" {
		t.Fatalf("expected 200 listening, got code=%d state=%s", rrOK.Code, ws.GetLEDState())
	}

	reqMic := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/mic", bytes.NewBufferString(`{"muted":true}`))
	reqMic.Header.Set("Content-Type", "application/json")
	reqMic.AddCookie(cookie)
	reqMic.Header.Set("X-CSRF-Token", loginBody.CSRF)
	rrMic := httptest.NewRecorder()
	h.ServeHTTP(rrMic, reqMic)
	if rrMic.Code != http.StatusOK || !swMuted {
		t.Fatalf("expected 200 muted=true, got code=%d swMuted=%v", rrMic.Code, swMuted)
	}

	// Changing PIN without current_pin must be 401
	reqPin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/auth/pin", bytes.NewBufferString(`{"pin":"9999"}`))
	reqPin.Header.Set("Content-Type", "application/json")
	reqPin.AddCookie(cookie)
	reqPin.Header.Set("X-CSRF-Token", loginBody.CSRF)
	rrPin := httptest.NewRecorder()
	h.ServeHTTP(rrPin, reqPin)
	if rrPin.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without current_pin, got %d", rrPin.Code)
	}
}


func TestMicMuteHelpersPR1(t *testing.T) {
	if !shouldSendMic(false, false) {
		t.Fatalf("expected send when unmuted")
	}
	if shouldSendMic(true, false) || shouldSendMic(false, true) || shouldSendMic(true, true) {
		t.Fatalf("expected mic blocked when hw or sw muted")
	}
	if got := resolveLEDState("idle", true, false); got != "muted" {
		t.Fatalf("expected idle clamped to muted, got %s", got)
	}
	if got := resolveLEDState("takt_lead", true, false); got != "takt_lead" {
		t.Fatalf("expected takt_lead alert preserved, got %s", got)
	}
	if got := resolveLEDState("error", false, true); got != "error" {
		t.Fatalf("expected error alert preserved, got %s", got)
	}
}

func TestCostTrackerAndGeminiPayload(t *testing.T) {
	ct := NewCostTracker(filepath.Join(t.TempDir(), "costs.jsonl"), 95.0)
	e := ct.Record(CostEntry{
		Provider:    "gemini_live",
		Model:       "gemini-4-live",
		InAudioTok:  1000,
		InTextTok:   400,
		OutAudioTok: 200,
	})
	// (0.003 + 0.0002 + 0.0024) = 0.0056 USD * 95 = 0.532 RUB
	if e.RUB < 0.52 || e.RUB > 0.55 {
		t.Fatalf("unexpected gemini cost RUB: %v", e.RUB)
	}
	ct.Record(CostEntry{Provider: "ollama", Model: "llama3.2:3b", InTextTok: 500, OutTextTok: 200})
	stats := ct.Stats()
	if stats.Dialogs != 2 || stats.AvgRUB <= 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	payload := buildGeminiSetupPayload("gemini-4-live", "Leda", "h123")
	setup := payload["setup"].(map[string]any)
	cwc := setup["contextWindowCompression"].(map[string]any)
	if cwc["triggerTokens"] != geminiCompressTrigger {
		t.Fatalf("expected compression trigger %d", geminiCompressTrigger)
	}
	if _, ok := setup["sessionResumption"]; !ok {
		t.Fatalf("expected sessionResumption handle")
	}

	pLive1 := buildGeminiSetupPayload("gemini-live-1", "", "")
	sLive1 := pLive1["setup"].(map[string]any)
	gcLive1 := sLive1["generationConfig"].(map[string]any)
	tcLive1 := gcLive1["thinkingConfig"].(map[string]any)
	if tcLive1["thinkingLevel"] != "MINIMAL" {
		t.Fatalf("expected thinkingLevel MINIMAL for gemini-live-1, got %v", tcLive1["thinkingLevel"])
	}
	vcLive1 := gcLive1["speechConfig"].(map[string]any)["voiceConfig"].(map[string]any)["prebuiltVoiceConfig"].(map[string]any)
	if vcLive1["voiceName"] != "Fola" {
		t.Fatalf("expected default voice Fola for gemini-live-1, got %v", vcLive1["voiceName"])
	}
}

func TestRadioAndAlarmAndResample(t *testing.T) {
	st, ok := ResolveRURadio("европа")
	if !ok || !strings.Contains(st.Title, "Европа") {
		t.Fatalf("expected Europa Plus, got %+v %v", st, ok)
	}
	// 4 frames @ 44.1kHz -> ~4 frames @ 48kHz
	in := make([]byte, 4*441)
	out := resampleStereoTo48k(in, 44100)
	if len(out) < len(in) || len(out)%4 != 0 {
		t.Fatalf("unexpected resampled length: in=%d out=%d", len(in), len(out))
	}

	tm := NewTimerManager(filepath.Join(t.TempDir(), "t.json"), nil)
	tv, err := tm.AddAlarm(23, 59, "Подъём", "Европа Плюс")
	if err != nil || tv.Kind != "alarm" || tv.MusicQuery != "Европа Плюс" {
		t.Fatalf("AddAlarm failed: %+v err=%v", tv, err)
	}
	if n := tm.CancelByLabel("подъём"); n != 1 {
		t.Fatalf("CancelByLabel expected 1, got %d", n)
	}
}

func TestCascadeLLMAndSmartHomeMocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Привет из Ollama!"}}],"usage":{"prompt_tokens":12,"completion_tokens":6}}`))
		case "/backend-api/codex/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"Привет из ChatGPT!\"}\n\ndata: [DONE]\n\n"))
		case "/api/services/light/turn_on":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := SpeakerConfig{Provider: "ollama", BaseURL: srv.URL, HAURL: srv.URL, HAToken: "tok"}
	ct := NewCostTracker("", 95.0)
	cl := NewCascadeLLM(func() SpeakerConfig { return cfg }, ct)
	res, err := cl.Ask(t.Context(), "тест")
	if err != nil || res.Reply != "Привет из Ollama!" || res.RUB != 0 {
		t.Fatalf("ollama mock failed: %+v err=%v", res, err)
	}

	cfg.Provider = "chatgpt_experimental"
	cfg.BaseURL = srv.URL + "/backend-api/codex/responses"
	cfg.ChatGPTToken = "eyJ.test.tok"
	res2, err := cl.Ask(t.Context(), "тест")
	if err != nil || res2.Reply != "Привет из ChatGPT!" {
		t.Fatalf("chatgpt mock failed: %+v err=%v", res2, err)
	}

	sh := NewSmartHomeClient(func() SpeakerConfig { return cfg })
	out, err := sh.CallService(t.Context(), "light", "turn_on", "light.bloom", nil)
	if err != nil || !strings.Contains(out, "light.turn_on") {
		t.Fatalf("smart home mock failed: %q err=%v", out, err)
	}
}

func TestDecidePlayPauseAction(t *testing.T) {
	if got := decidePlayPauseAction(150*time.Millisecond, false, false); got != "music_start" {
		t.Fatalf("expected music_start, got %s", got)
	}
	if got := decidePlayPauseAction(150*time.Millisecond, false, true); got != "voice_stop" {
		t.Fatalf("expected voice_stop, got %s", got)
	}
	if got := decidePlayPauseAction(700*time.Millisecond, false, true); got != "voice_stop" {
		t.Fatalf("expected voice_stop on long press during voice, got %s", got)
	}
	if got := decidePlayPauseAction(150*time.Millisecond, true, false); got != "radio_stop" {
		t.Fatalf("expected radio_stop, got %s", got)
	}
	if got := decidePlayPauseAction(800*time.Millisecond, true, false); got != "voice_start" {
		t.Fatalf("expected voice_start on long press during music, got %s", got)
	}
	if got := decidePlayPauseAction(700*time.Millisecond, false, false); got != "voice_start" {
		t.Fatalf("expected voice_start on long press in silence, got %s", got)
	}
}

func TestDecodeEmbeddedPhrases(t *testing.T) {
	names := []string{"wave", "radio", "stopped", "timer", "alarm", "alarm_wave", "done", "error"}
	for _, name := range names {
		pcm, err := decodePhrasePCM24k(name)
		if err != nil {
			t.Fatalf("decodePhrasePCM24k(%q) err: %v", name, err)
		}
		if len(pcm) < voicePrebufBytes || len(pcm)%2 != 0 {
			t.Fatalf("phrase %q invalid len=%d", name, len(pcm))
		}
		nonZero := false
		for _, b := range pcm {
			if b != 0 {
				nonZero = true
				break
			}
		}
		if !nonZero {
			t.Fatalf("phrase %q decoded to silence", name)
		}
	}
}

func TestBuildListenBeepPCM(t *testing.T) {
	pcm := buildListenBeepPCM()
	if len(pcm) < voicePrebufBytes {
		t.Fatalf("beep PCM length %d < voicePrebufBytes %d", len(pcm), voicePrebufBytes)
	}
	if len(pcm)%2 != 0 {
		t.Fatalf("beep PCM length %d must be even", len(pcm))
	}
}

func TestProxyURLMaskingAndFallbackFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	proxyPath := filepath.Join(dir, "proxy.url")
	raw := "http://takt:superSecretPass123@188.208.103.106:18080"
	if err := os.WriteFile(proxyPath, []byte(raw+"\n"), 0o600); err != nil {
		t.Fatalf("write proxy.url: %v", err)
	}
	cs, err := NewConfigStore(cfgPath)
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	if got := cs.Snapshot().ProxyURL; got != raw {
		t.Fatalf("Snapshot().ProxyURL = %q, want %q", got, raw)
	}
	pub := cs.Public().ProxyURL
	if !strings.Contains(pub, "••••") || strings.Contains(pub, "superSecretPass123") {
		t.Fatalf("Public().ProxyURL not properly masked: %q", pub)
	}
	masked := pub
	if err := cs.ApplyPatch(ConfigPatch{ProxyURL: &masked}); err != nil {
		t.Fatalf("ApplyPatch masked: %v", err)
	}
	if got := cs.Snapshot().ProxyURL; got != raw {
		t.Fatalf("masked ApplyPatch overwrote proxy.url fallback: %q", got)
	}
}

func TestAdvanceVoiceDrain(t *testing.T) {
	now := time.Unix(1000, 0)
	first := advanceVoiceDrain(now, time.Time{}, 4800) // 100ms @ 24kHz
	wantFirst := now.Add(320 * time.Millisecond)      // 220ms prebuf + 100ms
	if !first.Equal(wantFirst) {
		t.Fatalf("first drain = %v, want %v", first, wantFirst)
	}
	second := advanceVoiceDrain(now.Add(10*time.Millisecond), first, 4800)
	wantSecond := first.Add(100 * time.Millisecond)
	if !second.Equal(wantSecond) {
		t.Fatalf("second drain = %v, want %v", second, wantSecond)
	}
}

func TestConvertALSA32ToMono16DCBlock(t *testing.T) {
	const frames = 2000
	const chs = 8
	raw := make([]byte, frames*chs*4)
	const dc = int32(8000000)
	for i := 0; i < frames; i++ {
		// DC offset + 1kHz sine wave of amplitude 4,000,000 (~488 after >>13)
		sig := dc + int32(4000000.0*math.Sin(2*math.Pi*1000*float64(i)/16000.0))
		binary.LittleEndian.PutUint32(raw[i*chs*4:i*chs*4+4], uint32(sig))
	}
	var y, prev float64
	out := convertALSA32ToMono16(raw, chs, 0, 13, &y, &prev)
	if len(out) != frames*2 {
		t.Fatalf("expected %d bytes, got %d", frames*2, len(out))
	}
	// Check tail (after DC filter settles) has near-zero mean and strong AC RMS
	var sum, sq float64
	n := 0
	for i := 1000; i < frames; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(out[i*2 : i*2+2])))
		sum += v
		sq += v * v
		n++
	}
	mean := sum / float64(n)
	rms := math.Sqrt(sq / float64(n))
	if math.Abs(mean) > 25 {
		t.Fatalf("DC offset not removed: mean=%.1f", mean)
	}
	if rms < 250 || rms > 500 {
		t.Fatalf("unexpected AC RMS: %.1f (want ~345)", rms)
	}
}

func TestAWSpreadOrderAndTalkCascade(t *testing.T) {
	seen := map[int]bool{}
	for _, idx := range awSpreadOrder {
		if idx < 0 || idx >= ledCount || seen[idx] {
			t.Fatalf("invalid/duplicate awSpreadOrder index: %d", idx)
		}
		seen[idx] = true
	}
	if len(seen) != ledCount {
		t.Fatalf("expected %d unique LED indices, got %d", ledCount, len(seen))
	}
	dir := t.TempDir()
	cs, err := NewConfigStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	prov := "ollama"
	if err := cs.ApplyPatch(ConfigPatch{Provider: &prov}); err != nil {
		t.Fatalf("ApplyPatch: %v", err)
	}
	srv := NewWebServer(cs, nil, nil, nil, nil, nil, nil, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", srv.handleStatus)
	mux.HandleFunc("/api/talk", srv.handleTalk)
	sw := httptest.NewRecorder()
	sreq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	sreq.Host = "127.0.0.1:8080"
	mux.ServeHTTP(sw, sreq)
	var st struct {
		CSRF string `json:"csrf_token"`
	}
	_ = json.Unmarshal(sw.Body.Bytes(), &st)
	req := httptest.NewRequest(http.MethodPost, "/api/talk", strings.NewReader(`{"action":"start"}`))
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", st.CSRF)
	for _, c := range sw.Result().Cookies() {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	// Must return 503 for voiceCascade (NOT "Gemini Live клиент") when provider is ollama
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "каскад") {
		t.Fatalf("expected 503 voiceCascade message for ollama, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestBuiltinRadioTitlesAndWaveRoute(t *testing.T) {
	titles := BuiltinRadioTitles()
	if len(titles) < 5 || titles[0] != "Европа Плюс" {
		t.Fatalf("unexpected BuiltinRadioTitles: %v", titles)
	}
	dir := t.TempDir()
	cs, err := NewConfigStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	srv := NewWebServer(cs, nil, nil, nil, nil, nil, nil, nil)
	srv.radio = NewRadioPlayer(nil, nil)
	srv.ym = NewYandexMusicNative(cs.Snapshot, srv.radio)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", srv.handleStatus)
	mux.HandleFunc("/api/radio", srv.handleRadio)
	// Establish session cookie + CSRF token
	sw := httptest.NewRecorder()
	sreq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	sreq.Host = "127.0.0.1:8080"
	mux.ServeHTTP(sw, sreq)
	var st struct {
		CSRF string `json:"csrf_token"`
	}
	_ = json.Unmarshal(sw.Body.Bytes(), &st)
	req := httptest.NewRequest(http.MethodPost, "/api/radio", strings.NewReader(`{"action":"wave"}`))
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", st.CSRF)
	for _, c := range sw.Result().Cookies() {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when YM token missing for wave, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestALSAVolumeScalingAndGlobalPlayPause(t *testing.T) {
	if got := mapKeyCode(139); got != "playpause" {
		t.Fatalf("expected mapKeyCode(139)==playpause, got %q", got)
	}
	if got := mapKeyCode(164); got != "playpause" {
		t.Fatalf("expected mapKeyCode(164)==playpause, got %q", got)
	}
	g5 := alsaVolumeGain(5)
	g45 := alsaVolumeGain(45)
	g95 := alsaVolumeGain(95)
	if !(g5 > 0 && g5 < 0.02 && g45 > 0.15 && g45 < 0.35 && g95 > 0.8 && g95 < 1.0) {
		t.Fatalf("unexpected alsaVolumeGain curve: 5%%=%v 45%%=%v 95%%=%v", g5, g45, g95)
	}
	in := make([]byte, 4)
	pos, neg := int16(20000), int16(-20000)
	binary.LittleEndian.PutUint16(in[0:2], uint16(pos))
	binary.LittleEndian.PutUint16(in[2:4], uint16(neg))
	out := scalePCM16(in, g45)
	gotPos := int16(binary.LittleEndian.Uint16(out[0:2]))
	gotNeg := int16(binary.LittleEndian.Uint16(out[2:4]))
	if gotPos >= pos || gotPos <= 0 || gotNeg <= neg || gotNeg >= 0 {
		t.Fatalf("scalePCM16(45%%) unexpected: [%d, %d]", gotPos, gotNeg)
	}
	clamped := scalePCM16(in, 0.9999)
	if !bytes.Equal(clamped, in) {
		t.Fatalf("expected passthrough at gain ~1.0")
	}
}

func TestMicGainAndTickPCM(t *testing.T) {
	in := make([]byte, 4)
	pos, neg := int16(20000), int16(-20000)
	binary.LittleEndian.PutUint16(in[0:2], uint16(pos))
	binary.LittleEndian.PutUint16(in[2:4], uint16(neg))
	out := applyMicGain(in, 2.2)
	hi := int16(binary.LittleEndian.Uint16(out[0:2]))
	lo := int16(binary.LittleEndian.Uint16(out[2:4]))
	if hi != 32767 || lo != -32768 {
		t.Fatalf("expected clamp [32767, -32768], got [%d, %d]", hi, lo)
	}
	for _, up := range []bool{true, false} {
		tick := buildTickPCM(up)
		if len(tick) < voicePrebufBytes || len(tick)%2 != 0 {
			t.Fatalf("tick up=%v invalid len=%d", up, len(tick))
		}
	}
}

func TestCostTrackerByModelAndReload(t *testing.T) {
	p := filepath.Join(t.TempDir(), "costs.jsonl")
	ct := NewCostTracker(p, 95.0)
	ct.Record(CostEntry{Provider: "gemini_live", Model: "gemini-4-live", InAudioTok: 1000, LatencyMS: 60000})
	ct.Record(CostEntry{Provider: "gemini_live", Model: "gemini-live-1", InAudioTok: 500, LatencyMS: 30000})

	ct2 := NewCostTracker(p, 95.0)
	st := ct2.Stats()
	if st.Dialogs != 2 || len(st.ByModel) != 2 {
		t.Fatalf("reload stats unexpected: %+v", st)
	}
	if st.TotalSec < 89.9 || st.TotalSec > 90.1 {
		t.Fatalf("expected TotalSec=90, got %f", st.TotalSec)
	}
	foundG4 := false
	for _, row := range st.ByModel {
		if row.Model == "gemini-4-live" && row.RUBPerMin > 0 {
			foundG4 = true
		}
	}
	if !foundG4 {
		t.Fatalf("expected gemini-4-live RUBPerMin > 0: %+v", st.ByModel)
	}
}

func TestLimitTickVolumeRingAndYandexFallback(t *testing.T) {
	lt := buildLimitTickPCM()
	if len(lt) < voicePrebufBytes || len(lt)%2 != 0 {
		t.Fatalf("limit tick invalid len=%d", len(lt))
	}
	nonZero := false
	for _, b := range lt {
		if b != 0 {
			nonZero = true
			break
		}
	}
	if !nonZero {
		t.Fatalf("limit tick PCM must be non-zero")
	}
	tickUp := buildTickPCM(true)
	tickDown := buildTickPCM(false)
	if len(tickUp) != 24000*220/1000*2 || len(tickDown) != 24000*220/1000*2 {
		t.Fatalf("expected 220ms tick PCM, got up=%d down=%d", len(tickUp), len(tickDown))
	}
	var buf [ledBufBytes]byte
	for _, v := range []int{5, 50, 95} {
		applyVolumeRing("volup", v, false, time.Now(), &buf)
		applyVolumeRing("voldown", v, true, time.Now(), &buf)
	}
	dir := t.TempDir()
	ymTok := "y0_secret_yandex_token_12345"
	if err := os.WriteFile(filepath.Join(dir, "yandex_music.token"), []byte(ymTok+"\n"), 0o600); err != nil {
		t.Fatalf("write yandex_music.token: %v", err)
	}
	cs, err := NewConfigStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	if !cs.Public().IdleLED {
		t.Fatalf("expected IdleLED default true")
	}
	idleOff := false
	if err := cs.ApplyPatch(ConfigPatch{IdleLED: &idleOff}); err != nil {
		t.Fatalf("ApplyPatch IdleLED=false: %v", err)
	}
	if cs.Public().IdleLED {
		t.Fatalf("expected IdleLED=false after patch")
	}
	csReload, err := NewConfigStore(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("reload ConfigStore: %v", err)
	}
	if csReload.Public().IdleLED {
		t.Fatalf("expected IdleLED=false persisted across reload")
	}
	if got := cs.Snapshot().YandexMusicToken; got != ymTok {
		t.Fatalf("expected fallback yandex token %q, got %q", ymTok, got)
	}
	pub := cs.Public()
	if !pub.HasYandexToken || strings.Contains(pub.YandexTokenMasked, "secret_yandex") {
		t.Fatalf("yandex token not properly masked in Public(): %+v", pub)
	}
}

func TestGeminiEchoGateKeepsGated(t *testing.T) {
	makePCM := func(amp int16) []byte {
		b := make([]byte, 1280) // 40ms @ 16kHz mono s16le
		for i := 0; i < len(b); i += 2 {
			binary.LittleEndian.PutUint16(b[i:i+2], uint16(amp))
		}
		return b
	}
	drain := time.Now().Add(2 * time.Second)
	g := &GeminiLiveClient{voiceDrainUntil: drain}
	g.active.Store(true)
	g.ready.Store(true)

	// Even loud speaker echo (e.g. 3458 RMS) must stay gated while speaking
	g.SendMicPCM16k(makePCM(3458))
	g.SendMicPCM16k(makePCM(3458))
	if !g.voiceDrainUntil.Equal(drain) {
		t.Fatalf("echo gate must keep voiceDrainUntil intact while speaking")
	}
	if g.echoPeakRMS < 3400 {
		t.Fatalf("expected echoPeakRMS recorded, got %f", g.echoPeakRMS)
	}
}

func TestYandexMusicQueueLikePlaylist(t *testing.T) {
	var likedIDs, playlistDiff, createdTitle string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/account/status":
			_, _ = w.Write([]byte(`{"result":{"account":{"uid":42}}}`))
		case "/rotor/station/user:onyourwave/tracks":
			_, _ = w.Write([]byte(`{"result":{"sequence":[{"track":{"id":"101","title":"Трек 1","artists":[{"name":"Арт 1"}]}},{"track":{"id":"102","title":"Трек 2","artists":[{"name":"Арт 2"}]}}]}}`))
		case "/users/42/likes/tracks/add-multiple":
			_ = r.ParseForm()
			likedIDs = r.Form.Get("track-ids")
			_, _ = w.Write([]byte(`{"result":"ok"}`))
		case "/users/42/playlists/list":
			_, _ = w.Write([]byte(`{"result":[]}`))
		case "/users/42/playlists/create":
			_ = r.ParseForm()
			createdTitle = r.Form.Get("title")
			_, _ = w.Write([]byte(`{"result":{"kind":7,"title":"Новогодний","revision":1}}`))
		case "/users/42/playlists/7/change-relative":
			_ = r.ParseForm()
			playlistDiff = r.Form.Get("diff")
			_, _ = w.Write([]byte(`{"result":{"kind":7,"revision":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ym := NewYandexMusicNative(func() SpeakerConfig { return SpeakerConfig{YandexMusicToken: "y0_test"} }, nil)
	ym.apiBase = srv.URL
	tracks, err := ym.fetchWaveTracks(t.Context())
	if err != nil || len(tracks) != 2 || tracks[0].ID != "101" {
		t.Fatalf("fetchWaveTracks unexpected: %+v err=%v", tracks, err)
	}
	ym.queue = tracks
	ym.idx = 0
	ym.wave = true
	if tr, ok := ym.CurrentTrack(); !ok || tr.TrackURL() != "https://music.yandex.ru/track/101" {
		t.Fatalf("CurrentTrack URL unexpected: %+v ok=%v", tr, ok)
	}
	title, err := ym.LikeCurrentTrack(t.Context())
	if err != nil || title != "Трек 1" || likedIDs != "101" {
		t.Fatalf("LikeCurrentTrack failed: title=%q liked=%q err=%v", title, likedIDs, err)
	}
	msg, err := ym.AddCurrentToPlaylist(t.Context(), "Новогодний")
	if err != nil || createdTitle != "Новогодний" || !strings.Contains(playlistDiff, `"101"`) || !strings.Contains(msg, "Новогодний") {
		t.Fatalf("AddCurrentToPlaylist failed: msg=%q created=%q diff=%q err=%v", msg, createdTitle, playlistDiff, err)
	}
}

func TestMatchWakePhrase(t *testing.T) {
	cases := map[string]string{
		"1: Окей Гугл, какая погода":  "окей гугл",
		"ok google":                    "окей гугл",
		"Окей, такт!":                  "окей такт",
		"Шеф, приём":                   "шеф прием",
		"ну всё маруся подвинься давай": "маруся подвинься",
		"эй, железяка":                 "эй железяка",
		"слушай леда включи музыку":    "слушай леда",
	}
	for in, want := range cases {
		got, ok := matchWakePhrase(in)
		if !ok || got != want {
			t.Fatalf("matchWakePhrase(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	for _, neg := range []string{"", "привет как дела", "контактная информация", "бледный цвет"} {
		if got, ok := matchWakePhrase(neg); ok {
			t.Fatalf("matchWakePhrase(%q) should not match, got %q", neg, got)
		}
	}
}
