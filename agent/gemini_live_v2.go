package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Ultra-compact system prompt to keep Gemini Live input cost minimal (target <= 0.50 RUB/dialog).
const compactSystemPrompt = "Ты — женский голосовой ассистент ТАКТ внутри колонки Xiaomi (Москва). Говори о себе в женском роде, коротко (1-3 предложения), по-русски, на «ты». Используй инструменты: музыка (лайк, плейлист, следующий/предыдущий трек), радио, громкость, таймеры, будильники, умный дом, время, Google Search. После выполнения действия подтверждай один раз. Когда прощаются — вызывай end_conversation."

// GeminiLiveConfig tunes aggressiveness of cost saving.
const (
	geminiCompressTrigger = 4000
	geminiCompressTarget  = 2000
	geminiResumeTTL       = 5 * time.Minute
	geminiIdleTimeout     = 8 * time.Second
	geminiMusicIdle       = 3 * time.Second
	geminiVADThresholdRMS = 380.0
	geminiMicGain         = 1.5
	geminiVoiceTailGuard  = 400 * time.Millisecond // room reverb + pacat drain guard after TTS audio
)

type GeminiLiveClient struct {
	getCfg func() SpeakerConfig
	audio  *AudioEngine
	led    *LEDController
	timers *TimerManager
	radio  *RadioPlayer
	ym     *YandexMusicNative
	ha     *SmartHomeClient
	ble    *BLELightController
	bridge *BridgeClient
	costs  *CostTracker
	setLED func(string)

	mu            sync.Mutex
	active        atomic.Bool
	starting      atomic.Bool
	ready         atomic.Bool
	conn          *websocket.Conn
	cancel        context.CancelFunc
	resumeHandle    string
	resumeAt        time.Time
	lastModel       string
	lastActivity    time.Time
	inAudioTok    int
	inTextTok     int
	outAudioTok   int
	outTextTok    int
	dialogStarted   time.Time
	closeAfterTrn   bool
	voiceDrainUntil time.Time
	echoPeakRMS     float64
	micFrames       int
	micPeakRMS      float64
	bargeInFrames   int
	vadThresholdRMS float64
	sensitivity     int
	pendingText     string
}

func (g *GeminiLiveClient) SetVADThreshold(rms float64) {
	if rms <= 0 {
		return
	}
	g.mu.Lock()
	g.vadThresholdRMS = rms
	g.mu.Unlock()
}

func (g *GeminiLiveClient) SetSensitivity(sens int) {
	if sens < 1 {
		sens = 1
	}
	if sens > 100 {
		sens = 100
	}
	g.mu.Lock()
	g.sensitivity = sens
	g.mu.Unlock()
}

func (g *GeminiLiveClient) vadThreshold() float64 {
	g.mu.Lock()
	v := g.vadThresholdRMS
	sens := g.sensitivity
	g.mu.Unlock()
	if v <= 0 {
		v = geminiVADThresholdRMS
	}
	if sens > 0 && sens != 50 {
		v *= math.Pow(2.0, float64(50-sens)/50.0)
	}
	return v
}

func NewGeminiLiveClient(
	getCfg func() SpeakerConfig,
	audio *AudioEngine,
	led *LEDController,
	timers *TimerManager,
	radio *RadioPlayer,
	ym *YandexMusicNative,
	ha *SmartHomeClient,
	costs *CostTracker,
	setLED func(string),
) *GeminiLiveClient {
	return &GeminiLiveClient{
		getCfg: getCfg,
		audio:  audio,
		led:    led,
		timers: timers,
		radio:  radio,
		ym:     ym,
		ha:     ha,
		costs:  costs,
		setLED: setLED,
	}
}

func (g *GeminiLiveClient) IsActive() bool {
	return g.active.Load()
}

func buildGeminiSetupPayload(model, voice, resumeHandle string) map[string]any {
	return buildGeminiSetupPayloadWithPrompt(model, voice, resumeHandle, compactSystemPrompt)
}

func buildGeminiSetupPayloadWithPrompt(model, voice, resumeHandle, sysPrompt string) map[string]any {
	isLive1 := strings.Contains(model, "gemini-live-1")
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}
	if voice == "" {
		if isLive1 {
			voice = "Fola"
		} else {
			voice = "Leda"
		}
	}
	if strings.TrimSpace(sysPrompt) == "" {
		sysPrompt = compactSystemPrompt
	}
	genCfg := map[string]any{
		"responseModalities": []string{"AUDIO"},
		"speechConfig": map[string]any{
			"voiceConfig": map[string]any{
				"prebuiltVoiceConfig": map[string]any{"voiceName": voice},
			},
		},
	}
	if isLive1 {
		// BidiGenerateContent v1beta requires UPPERCASE thinkingLevel.
		genCfg["thinkingConfig"] = map[string]any{"thinkingLevel": "MINIMAL"}
	}
	setup := map[string]any{
		"model":            model,
		"generationConfig": genCfg,
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": sysPrompt}},
		},
		"contextWindowCompression": map[string]any{
			"triggerTokens": geminiCompressTrigger,
			"slidingWindow": map[string]any{"targetTokens": geminiCompressTarget},
		},
		"tools": []map[string]any{
			{"googleSearch": map[string]any{}},
			{
				"functionDeclarations": []map[string]any{
					{"name": "play_radio", "description": "Включает российское интернет-радио", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"station": map[string]any{"type": "STRING"}}}},
					{"name": "play_music", "description": "Яндекс Музыка по запросу или 'моя волна'", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"query": map[string]any{"type": "STRING"}}, "required": []string{"query"}}},
					{"name": "next_track", "description": "Следующий трек Яндекс Музыки или радиостанция", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
					{"name": "prev_track", "description": "Предыдущий трек Яндекс Музыки или радиостанция", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
					{"name": "like_track", "description": "Поставить лайк текущему треку в Яндекс Музыке", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
					{"name": "add_to_playlist", "description": "Добавить текущий трек в плейлист Яндекс Музыки по названию", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"playlist_name": map[string]any{"type": "STRING"}}, "required": []string{"playlist_name"}}},
					{"name": "control_music", "description": "Управление музыкой/радио: stop", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"action": map[string]any{"type": "STRING", "enum": []string{"stop"}}}, "required": []string{"action"}}},
					{"name": "set_volume", "description": "Громкость percent или delta", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"percent": map[string]any{"type": "INTEGER"}, "delta": map[string]any{"type": "INTEGER"}}}},
					{"name": "set_timer", "description": "Локальный таймер (сек)", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"seconds": map[string]any{"type": "INTEGER"}, "label": map[string]any{"type": "STRING"}}, "required": []string{"seconds"}}},
					{"name": "set_alarm", "description": "Локальный будильник HH:MM", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"hour": map[string]any{"type": "INTEGER"}, "minute": map[string]any{"type": "INTEGER"}, "label": map[string]any{"type": "STRING"}, "music_query": map[string]any{"type": "STRING"}}, "required": []string{"hour", "minute"}}},
					{"name": "manage_timers", "description": "Список или отмена таймеров", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"action": map[string]any{"type": "STRING", "enum": []string{"list", "cancel"}}, "label": map[string]any{"type": "STRING"}}, "required": []string{"action"}}},
					{"name": "get_current_time", "description": "Точное московское время", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
					{"name": "list_smart_home", "description": "Список устройств и сцен Home Assistant (вызывай перед smart_home_action, чтобы знать точный entity_id)", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
					{"name": "smart_home_action", "description": "Команда Home Assistant (domain: media_player/light/switch/scene/climate/vacuum, service: turn_on/turn_off/media_pause/media_play/volume_set; для Ambilight/света можно передать color и brightness_pct)", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"domain": map[string]any{"type": "STRING"}, "service": map[string]any{"type": "STRING"}, "entity_id": map[string]any{"type": "STRING"}, "color": map[string]any{"type": "STRING", "enum": []string{"red", "blue", "green", "purple", "yellow", "white"}}, "brightness_pct": map[string]any{"type": "INTEGER"}}, "required": []string{"domain", "service"}}},
					{"name": "control_ble_light", "description": "Управление лампой Philips Hue (lamp) или гирляндой (garland): вкл/выкл/цвет", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"device": map[string]any{"type": "STRING", "enum": []string{"lamp", "garland"}}, "action": map[string]any{"type": "STRING", "enum": []string{"on", "off", "color"}}, "color": map[string]any{"type": "STRING", "enum": []string{"red", "blue", "green", "purple", "yellow", "white"}}}, "required": []string{"device", "action"}}},
					{"name": "studio_scene", "description": "Режим съёмки (on: лампа синяя, гирлянда тёплая, ТВ с Бураном и оранжевым Ambilight; off: выключить всё)", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{"action": map[string]any{"type": "STRING", "enum": []string{"on", "off"}}}, "required": []string{"action"}}},
					{"name": "share_current_track", "description": "Отправить текущий трек Яндекс Музыки владельцу в Telegram", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
					{"name": "get_director_status", "description": "Сводка дел студии ТАКТ от Главного Директора (вызывай на вопросы «как дела у директора», «как дела по студии», «какие дела» и озвучивай бодро по-человечески, следуя стилю из ответа)", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
					{"name": "end_conversation", "description": "Завершить диалог", "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
				},
			},
		},
	}
	if resumeHandle != "" {
		setup["sessionResumption"] = map[string]any{"handle": resumeHandle}
	}
	return map[string]any{"setup": setup}
}

func (g *GeminiLiveClient) Start() error {
	return g.StartWithText("")
}

func (g *GeminiLiveClient) StartWithText(initialText string) error {
	if g.active.Load() || !g.starting.CompareAndSwap(false, true) {
		return nil
	}
	defer g.starting.Store(false)
	cfg := g.getCfg()
	apiKey := cfg.KeyForProvider("gemini_live")
	if apiKey == "" {
		return errors.New("API-ключ Gemini не задан в панели")
	}
	model := cfg.Model
	if model == "" || !strings.Contains(strings.ToLower(model), "live") {
		model = "gemini-live-1"
	}
	u := fmt.Sprintf("wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent?key=%s", url.QueryEscape(apiKey))

	// Instant UX feedback BEFORE network dial (which may take 1-3s via proxy):
	// duck music and light blue ring immediately so the user knows the speaker heard them.
	if g.audio != nil {
		g.audio.SetDuck(0.05)
	}
	if g.setLED != nil {
		g.setLED("listening")
	}
	if g.led != nil {
		g.led.SetState("listening")
	}

	dialer := websocket.Dialer{
		NetDialContext:   NewSplitRoutingDialer(cfg.ProxyURL),
		HandshakeTimeout: 3500 * time.Millisecond,
	}
	var conn *websocket.Conn
	var resp *http.Response
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		conn, resp, err = dialer.Dial(u, http.Header{})
		if err == nil {
			break
		}
		if resp != nil && resp.Body != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
			_ = resp.Body.Close()
			if g.audio != nil {
				g.audio.SetDuck(1.0)
			}
			return fmt.Errorf("HTTP %d: %s (%v)", resp.StatusCode, strings.TrimSpace(string(body)), err)
		}
		if attempt == 0 {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if err != nil {
		if g.audio != nil {
			g.audio.SetDuck(1.0)
		}
		return err
	}

	g.mu.Lock()
	handle := ""
	if g.lastModel == model && g.resumeHandle != "" && time.Since(g.resumeAt) < geminiResumeTTL {
		handle = g.resumeHandle
	} else {
		g.resumeHandle = ""
	}
	g.lastModel = model
	ctx, cancel := context.WithCancel(context.Background())
	g.conn = conn
	g.cancel = cancel
	g.lastActivity = time.Now()
	g.dialogStarted = time.Now()
	g.inAudioTok, g.inTextTok, g.outAudioTok, g.outTextTok = 0, 0, 0, 0
	g.closeAfterTrn = false
	g.voiceDrainUntil = time.Time{}
	g.echoPeakRMS = 0
	g.micFrames = 0
	g.micPeakRMS = 0
	g.pendingText = strings.TrimSpace(initialText)
	g.ready.Store(false)
	g.active.Store(true)
	g.mu.Unlock()

	voice := cfg.EffectiveVoiceName(model)
	sysPrompt := cfg.EffectiveSystemPrompt()
	if err := conn.WriteJSON(buildGeminiSetupPayloadWithPrompt(model, voice, handle, sysPrompt)); err != nil {
		g.Stop()
		return err
	}
	if g.audio != nil {
		g.audio.SetDuck(0.05)
	}
	if g.setLED != nil {
		g.setLED("listening")
	}
	if g.led != nil {
		g.led.SetState("listening")
	}
	log.Printf("[gemini] live session started (model=%s resumed=%v)", model, handle != "")

	go g.readLoop(ctx, conn, model)
	go g.idleWatch(ctx)
	return nil
}

func (g *GeminiLiveClient) Stop() {
	g.mu.Lock()
	if !g.active.Load() && g.conn == nil {
		g.mu.Unlock()
		return
	}
	g.active.Store(false)
	g.ready.Store(false)
	g.voiceDrainUntil = time.Time{}
	g.echoPeakRMS = 0
	micFrames, micPeak := g.micFrames, g.micPeakRMS
	g.micFrames = 0
	g.micPeakRMS = 0
	conn := g.conn
	cancel := g.cancel
	g.conn = nil
	g.cancel = nil
	inA, inT, outA, outT := g.inAudioTok, g.inTextTok, g.outAudioTok, g.outTextTok
	started := g.dialogStarted
	g.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.Close()
	}
	if g.audio != nil {
		g.audio.SetDuck(1.0)
	}
	if g.setLED != nil {
		g.setLED("idle")
	}
	if g.led != nil {
		g.led.SetState("idle")
	}
	if micFrames > 0 {
		log.Printf("[gemini] mic stats frames=%d peakRMS=%.0f", micFrames, micPeak)
	}
	if g.costs != nil && (inA+inT+outA+outT) > 0 {
		e := g.costs.Record(CostEntry{
			Provider:    "gemini_live",
			Model:       g.getCfg().Model,
			InAudioTok:  inA,
			InTextTok:   inT,
			OutAudioTok: outA,
			OutTextTok:  outT,
			LatencyMS:   time.Since(started).Milliseconds(),
			Note:        "voice_live",
		})
		log.Printf("[gemini] dialog cost=%.4f RUB (inA=%d inT=%d outA=%d)", e.RUB, inA, inT, outA)
	}
}

func pcm16RMS(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2])))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

// buildListenBeepPCM generates 220ms @ 24kHz 1ch s16le (90ms soft 880Hz sine + 130ms silence)
// so it immediately flushes audio.go voicePrebufBytes (9600 bytes).
func buildListenBeepPCM() []byte {
	const sampleRate = 24000
	const totalSamples = sampleRate * 220 / 1000 // 5280 samples = 10560 bytes
	const toneSamples = sampleRate * 90 / 1000   // 2160 samples
	const fadeSamples = sampleRate * 10 / 1000   // 240 samples
	buf := make([]byte, totalSamples*2)
	for i := 0; i < toneSamples; i++ {
		env := 1.0
		if i < fadeSamples {
			env = float64(i) / float64(fadeSamples)
		} else if i > toneSamples-fadeSamples {
			env = float64(toneSamples-i) / float64(fadeSamples)
		}
		v := 0.18 * env * math.Sin(2*math.Pi*880.0*float64(i)/sampleRate)
		s := int16(v * 32767.0)
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(s))
	}
	return buf
}

// advanceVoiceDrain estimates when queued 24kHz 1ch s16le TTS audio (48 bytes/ms) finishes playing.
func advanceVoiceDrain(now, current time.Time, pcmBytes int) time.Time {
	dur := time.Duration(pcmBytes/48) * time.Millisecond
	if dur < 20*time.Millisecond {
		dur = 20 * time.Millisecond
	}
	base := current
	if now.After(base) {
		base = now.Add(220 * time.Millisecond) // voicePrebufBytes (200ms) + pacat latency
	}
	return base.Add(dur)
}

// applyMicGain scales s16le PCM samples with clamping to [-32768, 32767].
func applyMicGain(pcm []byte, gain float64) []byte {
	if gain == 1.0 || len(pcm) < 2 {
		return pcm
	}
	out := make([]byte, len(pcm))
	for i := 0; i+1 < len(pcm); i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i:i+2]))) * gain
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(int16(s)))
	}
	return out
}

func (g *GeminiLiveClient) SendMicPCM16k(pcm []byte) {
	g.sendMicInternal(pcm, false, false, AECStats{})
}

// SendMicPCM16kSpeex feeds 16kHz mono PCM already processed by factory speex_preprocess
// (speex_aec -60 dB + athena 2-mic beamformer + AGC 12100). Avoids double gain and enables barge-in.
func (g *GeminiLiveClient) SendMicPCM16kSpeex(pcm []byte) {
	g.sendMicInternal(pcm, false, true, AECStats{})
}

// SendMicPCM16kWithAEC feeds echo-cancelled 16kHz mono PCM and allows voice barge-in
// when the on-board EchoCanceller detects sustained near-end double-talk.
func (g *GeminiLiveClient) SendMicPCM16kWithAEC(pcm []byte, st AECStats) {
	g.sendMicInternal(pcm, true, false, st)
}

func (g *GeminiLiveClient) sendMicInternal(pcm []byte, aecEnabled, speexMode bool, st AECStats) {
	if !g.active.Load() || !g.ready.Load() || len(pcm) == 0 {
		return
	}
	rawRMS := pcm16RMS(pcm)
	now := time.Now()
	g.mu.Lock()
	speaking := !g.voiceDrainUntil.IsZero() && now.Before(g.voiceDrainUntil.Add(geminiVoiceTailGuard))
	if speaking {
		if rawRMS > g.echoPeakRMS {
			g.echoPeakRMS = rawRMS
		}
		// shortcut: disable live AEC barge-in during Ep.2 shoot so loud playback/room reverb never self-interrupts speech; re-tune with subband/WebRTC AEC in v0.4.
		bargeIn := false
		if bargeIn {
			g.bargeInFrames++
			if g.bargeInFrames >= 2 {
				// Confirmed user voice barge-in over speaker output!
				g.bargeInFrames = 0
				g.voiceDrainUntil = time.Time{}
				g.lastActivity = now
				g.mu.Unlock()
				if g.audio != nil {
					g.audio.ClearVoice()
				}
				if speexMode {
					log.Printf("[gemini] SPEEX BARGE-IN triggered (rawRMS=%.0f)", rawRMS)
				} else {
					log.Printf("[gemini] AEC BARGE-IN triggered (outRMS=%.0f refRMS=%.0f micRMS=%.0f)", st.OutRMS, st.RefRMS, st.MicRMS)
				}
				g.forwardPCMWithGain(pcm, now, 1.0)
				return
			}
		} else {
			g.bargeInFrames = 0
		}
		g.mu.Unlock()
		return
	}
	g.bargeInFrames = 0
	g.mu.Unlock()
	gain := geminiMicGain
	if aecEnabled || speexMode {
		gain = 1.0
	}
	g.forwardPCMWithGain(pcm, now, gain)
}

func (g *GeminiLiveClient) forwardPCM(pcm []byte, now time.Time) {
	g.forwardPCMWithGain(pcm, now, geminiMicGain)
}

func (g *GeminiLiveClient) forwardPCMWithGain(pcm []byte, now time.Time, gain float64) {
	amplified := pcm
	if gain != 1.0 {
		amplified = applyMicGain(pcm, gain)
	}
	rms := pcm16RMS(amplified)
	g.mu.Lock()
	g.micFrames++
	if rms > g.micPeakRMS {
		g.micPeakRMS = rms
	}
	g.mu.Unlock()
	// Ignore low ambient fan/ducked-music hum when resetting the session idle timer.
	idleResetRMS := math.Max(g.vadThreshold(), 600.0)
	if g.radio != nil {
		if playing, _ := g.radio.Status(); playing {
			idleResetRMS = math.Max(idleResetRMS, 750.0)
		}
	}
	if rms >= idleResetRMS {
		g.mu.Lock()
		g.lastActivity = now
		g.mu.Unlock()
	}
	msg := map[string]any{
		"realtimeInput": map[string]any{
			"audio": map[string]any{
				"mimeType": "audio/pcm;rate=16000",
				"data":     base64.StdEncoding.EncodeToString(amplified),
			},
		},
	}
	g.mu.Lock()
	c := g.conn
	if c != nil {
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = c.WriteJSON(msg)
	}
	g.mu.Unlock()
}

func (g *GeminiLiveClient) idleWatch(ctx context.Context) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			limit := geminiIdleTimeout
			if g.radio != nil {
				if playing, _ := g.radio.Status(); playing {
					limit = geminiMusicIdle
				}
			}
			g.mu.Lock()
			speaking := !g.voiceDrainUntil.IsZero() && time.Now().Before(g.voiceDrainUntil.Add(geminiVoiceTailGuard))
			if speaking {
				g.lastActivity = time.Now()
			}
			idle := time.Since(g.lastActivity)
			g.mu.Unlock()
			if idle > limit {
				log.Printf("[gemini] idle timeout (%v) -> closing to save tokens", idle.Round(time.Millisecond))
				g.Stop()
				return
			}
		}
	}
}

func (g *GeminiLiveClient) readLoop(ctx context.Context, conn *websocket.Conn, model string) {
	defer g.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() == nil {
				var ce *websocket.CloseError
				if errors.As(err, &ce) {
					log.Printf("[gemini] ws closed code=%d text=%q", ce.Code, ce.Text)
				} else {
					log.Printf("[gemini] read err: %v", err)
				}
			}
			return
		}
		var msg map[string]any
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if _, ok := msg["setupComplete"]; ok {
			g.ready.Store(true)
			beep := buildListenBeepPCM()
			now := time.Now()
			g.mu.Lock()
			g.lastActivity = now
			g.voiceDrainUntil = advanceVoiceDrain(now, g.voiceDrainUntil, len(beep))
			pending := g.pendingText
			g.pendingText = ""
			g.mu.Unlock()
			log.Printf("[gemini] setupComplete — listening")
			if g.audio != nil {
				g.audio.PushVoice(beep)
			}
			if pending != "" {
				req := map[string]any{
					"clientContent": map[string]any{
						"turns": []map[string]any{
							{
								"role":  "user",
								"parts": []map[string]any{{"text": pending}},
							},
						},
						"turnComplete": true,
					},
				}
				g.mu.Lock()
				c := g.conn
				if c != nil {
					_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
					_ = c.WriteJSON(req)
				}
				g.mu.Unlock()
				log.Printf("[gemini] sent wake tail_len=%d", len([]rune(pending)))
			}
		}
		if sru, ok := msg["sessionResumptionUpdate"].(map[string]any); ok {
			if h, ok := sru["newHandle"].(string); ok && h != "" {
				g.mu.Lock()
				g.resumeHandle = h
				g.resumeAt = time.Now()
				g.mu.Unlock()
			}
		}
		if um, ok := msg["usageMetadata"].(map[string]any); ok {
			g.accumulateUsage(um)
		}
		if sc, ok := msg["serverContent"].(map[string]any); ok {
			g.mu.Lock()
			g.lastActivity = time.Now()
			g.mu.Unlock()
			if inter, _ := sc["interrupted"].(bool); inter {
				g.mu.Lock()
				g.voiceDrainUntil = time.Time{}
				g.mu.Unlock()
				if g.audio != nil {
					g.audio.ClearVoice()
				}
			}
			if mt, ok := sc["modelTurn"].(map[string]any); ok {
				if parts, ok := mt["parts"].([]any); ok {
					for _, p := range parts {
						pm, _ := p.(map[string]any)
						if inline, ok := pm["inlineData"].(map[string]any); ok {
							if b64, ok := inline["data"].(string); ok {
								if pcm, err := base64.StdEncoding.DecodeString(b64); err == nil && g.audio != nil {
									g.audio.PushVoice(pcm)
									now := time.Now()
									g.mu.Lock()
									g.lastActivity = now
									g.voiceDrainUntil = advanceVoiceDrain(now, g.voiceDrainUntil, len(pcm))
									g.mu.Unlock()
									if g.setLED != nil {
										g.setLED("speaking")
									}
									if g.led != nil {
										g.led.SetState("speaking")
									}
								}
							}
						}
					}
				}
			}
			if done, _ := sc["turnComplete"].(bool); done {
				g.mu.Lock()
				shouldClose := g.closeAfterTrn
				peak := g.echoPeakRMS
				g.echoPeakRMS = 0
				g.mu.Unlock()
				if peak > 0 {
					log.Printf("[gemini] turn complete (gated echo peak RMS=%.0f)", peak)
				}
				if shouldClose {
					time.Sleep(350 * time.Millisecond)
					return
				}
				if g.setLED != nil {
					g.setLED("listening")
				}
				if g.led != nil {
					g.led.SetState("listening")
				}
			}
		}
		if tc, ok := msg["toolCall"].(map[string]any); ok {
			g.mu.Lock()
			g.lastActivity = time.Now()
			g.mu.Unlock()
			g.handleToolCall(ctx, conn, tc)
		}
	}
}

func (g *GeminiLiveClient) accumulateUsage(um map[string]any) {
	split := func(key string) (audio, text int) {
		arr, _ := um[key].([]any)
		for _, item := range arr {
			m, _ := item.(map[string]any)
			cnt := int(numFloat(m["tokenCount"]))
			if strings.Contains(strings.ToUpper(fmt.Sprint(m["modality"])), "TEXT") {
				text += cnt
			} else {
				audio += cnt
			}
		}
		return audio, text
	}
	ia, it := split("promptTokensDetails")
	oa, ot := split("responseTokensDetails")
	g.mu.Lock()
	g.inAudioTok += ia
	g.inTextTok += it
	g.outAudioTok += oa
	g.outTextTok += ot
	g.mu.Unlock()
}

func numFloat(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return 0
}

func (g *GeminiLiveClient) handleToolCall(ctx context.Context, conn *websocket.Conn, tc map[string]any) {
	calls, _ := tc["functionCalls"].([]any)
	responses := make([]map[string]any, 0, len(calls))
	closeAfter := false
	for _, rawCall := range calls {
		cm, _ := rawCall.(map[string]any)
		name := fmt.Sprint(cm["name"])
		id := fmt.Sprint(cm["id"])
		args, _ := cm["args"].(map[string]any)
		result := g.execTool(ctx, name, args)
		switch name {
		case "set_timer", "set_alarm", "play_radio", "play_music", "control_music", "set_volume", "smart_home_action", "control_ble_light", "studio_scene", "share_current_track", "end_conversation":
			closeAfter = true
		}
		responses = append(responses, map[string]any{
			"id":       id,
			"name":     name,
			"response": map[string]any{"result": result},
		})
	}
	g.mu.Lock()
	if closeAfter {
		g.closeAfterTrn = true
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = conn.WriteJSON(map[string]any{"toolResponse": map[string]any{"functionResponses": responses}})
	g.mu.Unlock()
}

func (g *GeminiLiveClient) execTool(ctx context.Context, name string, args map[string]any) string {
	switch name {
	case "get_current_time":
		return time.Now().Format("Monday, 02 Jan 2006 15:04 MSK")
	case "set_volume":
		if p, ok := args["percent"].(float64); ok && g.audio != nil {
			v := g.audio.SetVolume(int(p))
			return fmt.Sprintf("Громкость %d%%", v)
		}
		if d, ok := args["delta"].(float64); ok && g.audio != nil {
			v := g.audio.AdjustVolume(int(d))
			return fmt.Sprintf("Громкость %d%%", v)
		}
		return "OK"
	case "play_radio":
		st := fmt.Sprint(args["station"])
		if st == "<nil>" {
			st = ""
		}
		if g.radio == nil {
			return "Радио недоступно"
		}
		title, err := g.radio.PlayStation(st)
		if err != nil {
			return "Ошибка радио: " + err.Error()
		}
		return "Включено радио " + title
	case "play_music":
		q := fmt.Sprint(args["query"])
		if g.ym == nil {
			return "Яндекс Музыка недоступна"
		}
		title, err := g.ym.PlayQuery(ctx, q)
		if err != nil {
			return "Ошибка музыки: " + err.Error()
		}
		return "Включила " + title
	case "control_music":
		if g.radio != nil {
			g.radio.Stop()
		}
		return "Остановила музыку"
	case "next_track":
		if g.ym != nil && g.ym.IsActive() {
			title, err := g.ym.NextTrack(ctx)
			if err != nil {
				return "Ошибка переключения: " + err.Error()
			}
			return "Включаю следующий трек: " + title
		}
		if g.radio != nil {
			title, err := g.radio.StepStation(1)
			if err != nil {
				return "Ошибка радио: " + err.Error()
			}
			return "Переключила на " + title
		}
		return "Музыка не запущена"
	case "prev_track":
		if g.ym != nil && g.ym.IsActive() {
			title, err := g.ym.PrevTrack(ctx)
			if err != nil {
				return "Ошибка переключения: " + err.Error()
			}
			return "Включаю предыдущий трек: " + title
		}
		if g.radio != nil {
			title, err := g.radio.StepStation(-1)
			if err != nil {
				return "Ошибка радио: " + err.Error()
			}
			return "Переключила на " + title
		}
		return "Музыка не запущена"
	case "like_track":
		if g.ym == nil {
			return "Яндекс Музыка недоступна"
		}
		title, err := g.ym.LikeCurrentTrack(ctx)
		if err != nil {
			return "Не удалось поставить лайк: " + err.Error()
		}
		return "Поставила лайк треку «" + title + "»"
	case "add_to_playlist":
		if g.ym == nil {
			return "Яндекс Музыка недоступна"
		}
		pl := strings.TrimSpace(fmt.Sprint(args["playlist_name"]))
		if pl == "" || pl == "<nil>" {
			return "Не указано название плейлиста"
		}
		res, err := g.ym.AddCurrentToPlaylist(ctx, pl)
		if err != nil {
			return "Не удалось добавить в плейлист: " + err.Error()
		}
		return res
	case "set_timer":
		sec := int(numFloat(args["seconds"]))
		label := fmt.Sprint(args["label"])
		if label == "<nil>" {
			label = "Таймер"
		}
		if g.timers == nil {
			return "Таймеры недоступны"
		}
		tv, err := g.timers.Add(label, sec)
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("Таймер «%s» поставлен на %d сек", tv.Label, tv.DurationSec)
	case "set_alarm":
		h := int(numFloat(args["hour"]))
		m := int(numFloat(args["minute"]))
		label := fmt.Sprint(args["label"])
		if label == "<nil>" {
			label = "Будильник"
		}
		mq := fmt.Sprint(args["music_query"])
		if mq == "<nil>" {
			mq = ""
		}
		tv, err := g.timers.AddAlarm(h, m, label, mq)
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("Будильник «%s» на %02d:%02d установлен", tv.Label, h, m)
	case "manage_timers":
		act := fmt.Sprint(args["action"])
		if act == "cancel" {
			lbl := fmt.Sprint(args["label"])
			if lbl == "<nil>" {
				lbl = ""
			}
			n := g.timers.CancelByLabel(lbl)
			return fmt.Sprintf("Отменено: %d", n)
		}
		list := g.timers.List()
		if len(list) == 0 {
			return "Активных таймеров нет"
		}
		var parts []string
		for _, t := range list {
			parts = append(parts, fmt.Sprintf("%s (%d с)", t.Label, t.RemainingSec))
		}
		return strings.Join(parts, ", ")
	case "list_smart_home":
		if g.ha == nil {
			return "Home Assistant не настроен"
		}
		out, err := g.ha.ListEntities(ctx)
		if err != nil {
			log.Printf("[ha] list_smart_home err: %v", err)
			return "Ошибка HA: " + err.Error()
		}
		log.Printf("[ha] list_smart_home ok (%d bytes)", len(out))
		return out
	case "smart_home_action":
		if g.ha == nil {
			return "Home Assistant не настроен"
		}
		dom := fmt.Sprint(args["domain"])
		svc := fmt.Sprint(args["service"])
		eid := fmt.Sprint(args["entity_id"])
		if eid == "<nil>" {
			eid = ""
		}
		var extra map[string]any
		if col, ok := args["color"].(string); ok && strings.TrimSpace(col) != "" {
			if r, gr, bl, okRGB := namedRGB(col); okRGB {
				extra = map[string]any{"rgb_color": []int{int(r), int(gr), int(bl)}}
			}
		}
		if bp, ok := args["brightness_pct"].(float64); ok && bp > 0 {
			if extra == nil {
				extra = map[string]any{}
			}
			extra["brightness_pct"] = int(bp)
		}
		out, err := g.ha.CallService(ctx, dom, svc, eid, extra)
		if err != nil {
			log.Printf("[ha] smart_home_action %s.%s (%s) err: %v", dom, svc, eid, err)
			return "Ошибка HA: " + err.Error()
		}
		log.Printf("[ha] smart_home_action %s.%s (%s) ok: %s", dom, svc, eid, out)
		return out
	case "control_ble_light":
		if g.ble == nil {
			return "Лампа и гирлянда не настроены"
		}
		dev := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["device"])))
		act := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["action"])))
		col := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["color"])))
		if col == "<nil>" {
			col = ""
		}
		var err error
		switch dev {
		case "garland":
			if act == "off" {
				err = g.ble.GarlandPower(false)
			} else if act == "color" && col != "" {
				err = g.ble.GarlandColor(col)
			} else {
				err = g.ble.GarlandPower(true)
			}
		default:
			if act == "off" {
				err = g.ble.HuePower(false)
			} else if act == "color" && col != "" {
				err = g.ble.HueColor(col)
			} else {
				err = g.ble.HuePower(true)
			}
		}
		if err != nil {
			log.Printf("[ble] control_ble_light %s/%s/%s err: %v", dev, act, col, err)
			return "Ошибка света: " + err.Error()
		}
		log.Printf("[ble] control_ble_light %s/%s/%s ok", dev, act, col)
		return "Готово"
	case "studio_scene":
		act := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["action"])))
		on := act != "off"
		go runStudioScene(on, g.ha, g.ble, g.bridge)
		if on {
			return "Включаю режим съёмки: лампа, гирлянда, телевизор с Бураном и подсветка"
		}
		return "Выключаю режим съёмки"
	case "share_current_track":
		if g.bridge == nil || g.ym == nil {
			return "Telegram сейчас не настроен"
		}
		tr, ok := g.ym.CurrentTrack()
		if !ok {
			return "Сейчас не играет трек Яндекс Музыки"
		}
		msg, err := g.bridge.ShareTrack(ctx, tr.Title, tr.Artist, tr.TrackURL())
		if err != nil {
			log.Printf("[bridge] share_current_track err: %v", err)
			return "Не удалось отправить трек: " + err.Error()
		}
		log.Printf("[bridge] share_current_track ok: %s", msg)
		return msg
	case "get_director_status":
		if g.bridge == nil {
			return "Связь с директором не настроена"
		}
		sum, err := g.bridge.DirectorSummary(ctx)
		if err != nil {
			log.Printf("[bridge] get_director_status err: %v", err)
			return "Директор сейчас недоступен: " + err.Error()
		}
		log.Printf("[bridge] get_director_status ok (%d bytes)", len(sum))
		return sum
	case "end_conversation":
		return "До связи"
	default:
		return "Неизвестная команда"
	}
}
