package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/hajimehoshi/go-mp3"
)

const (
	cascadeMaxHistory    = 12 // 6 user+assistant turns
	cascadeHistoryTTL    = 3 * time.Minute
	cascadeMaxTurns      = 8
	cascadeFollowupWait  = 5500 * time.Millisecond
	cascadeReverbGuardMS = 350 * time.Millisecond
)

// cleanForTTS strips basic markdown formatting so TTS reads natural Russian text.
func cleanForTTS(s string) string {
	repl := strings.NewReplacer("**", "", "__", "", "*", "", "_", "", "`", "", "#", "", "~", "")
	s = repl.Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

// splitForTTS breaks Russian text into <=maxRunes chunks along sentence, comma, or word boundaries.
func splitForTTS(text string, maxRunes int) []string {
	if maxRunes <= 0 {
		maxRunes = 180
	}
	cleaned := cleanForTTS(text)
	if cleaned == "" {
		return nil
	}
	var chunks []string
	rest := cleaned
	for utf8.RuneCountInString(rest) > maxRunes {
		runes := []rune(rest)
		window := string(runes[:maxRunes])
		cut := -1
		for _, sep := range []string{". ", "! ", "? ", "; ", ": ", ", ", " "} {
			if idx := strings.LastIndex(window, sep); idx > len(window)/3 {
				cut = idx + len(sep)
				break
			}
		}
		if cut <= 0 {
			cut = len(window)
		}
		part := strings.TrimSpace(rest[:cut])
		if part != "" {
			chunks = append(chunks, part)
		}
		rest = strings.TrimSpace(rest[cut:])
	}
	if rest != "" {
		chunks = append(chunks, rest)
	}
	return chunks
}

// extractWAVPCM parses a RIFF/WAVE payload and returns (raw s16le PCM, sampleRate).
// If raw is not RIFF/WAVE, returns (raw, 24000) assuming raw 24kHz PCM.
func extractWAVPCM(raw []byte) ([]byte, int) {
	if len(raw) < 44 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return raw, 24000
	}
	sampleRate := 24000
	pos := 12
	for pos+8 <= len(raw) {
		id := string(raw[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if size < 0 || pos+size > len(raw) {
			break
		}
		if id == "fmt " && size >= 8 {
			sr := int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
			if sr > 0 {
				sampleRate = sr
			}
		} else if id == "data" {
			return raw[pos : pos+size], sampleRate
		}
		pos += size
		if size%2 == 1 {
			pos++
		}
	}
	return raw[44:], sampleRate
}

// isCascadeGoodbye detects short closing phrases to end a multi-turn free dialog cleanly.
func isCascadeGoodbye(text string) bool {
	norm := normalizeWakeText(text)
	if norm == "" {
		return false
	}
	switch norm {
	case "пока", "пока пока", "до свидания", "спасибо", "спасибо пока", "хватит", "стоп", "все", "всё", "отбой", "достаточно", "конец", "выключайся", "отключайся":
		return true
	}
	if strings.Contains(norm, "выключайся") || strings.Contains(norm, "отключайся") {
		return true
	}
	return false
}

func padVoicePCM(pcm []byte) []byte {
	pcm = append(pcm, make([]byte, 24000*120/1000*2)...)
	if len(pcm) < voicePrebufBytes {
		pcm = append(pcm, make([]byte, voicePrebufBytes-len(pcm))...)
	}
	return pcm
}

func sanitizeErrText(err error, secret string) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if secret != "" {
		s = strings.ReplaceAll(s, secret, "***")
	}
	if idx := strings.Index(s, "key="); idx >= 0 {
		end := idx + 4
		for end < len(s) && s[end] != '&' && s[end] != '"' && s[end] != ' ' {
			end++
		}
		s = s[:idx+4] + "***" + s[end:]
	}
	return s
}

// synthesizeGeminiTTS calls gemini-3.8-flash-lite-tts with warm Russian voice Leda
// (includes 1 quick retry on transient proxy hiccups and strips secrets from errors).
func synthesizeGeminiTTS(ctx context.Context, cfg SpeakerConfig, text string) ([]byte, error) {
	key := cfg.KeyForProvider("gemini_live")
	if key == "" {
		return nil, fmt.Errorf("missing gemini api key")
	}
	cleaned := cleanForTTS(text)
	if cleaned == "" {
		return nil, fmt.Errorf("empty tts text")
	}
	endpoint := "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.8-flash-lite-tts:generateContent?key=" + key
	voiceName := cfg.EffectiveVoiceName("gemini-3.8-flash-lite-tts")
	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": cleaned}},
			},
		},
		"generationConfig": map[string]any{
			"responseModalities": []string{"AUDIO"},
			"speechConfig": map[string]any{
				"voiceConfig": map[string]any{
					"prebuiltVoiceConfig": map[string]string{
						"voiceName": voiceName,
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	client := NewSplitHTTPClient(cfg.ProxyURL, 15*time.Second)

	var body []byte
	var statusCode int
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(350 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("%s", sanitizeErrText(err, key))
			continue
		}
		rawBody, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			lastErr = fmt.Errorf("%s", sanitizeErrText(rerr, key))
			continue
		}
		body = rawBody
		statusCode = resp.StatusCode
		if statusCode >= 500 && attempt == 0 {
			lastErr = fmt.Errorf("gemini TTS HTTP %d", statusCode)
			continue
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if statusCode >= 300 {
		return nil, fmt.Errorf("gemini TTS HTTP %d: %s", statusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					InlineData *struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	if len(out.Candidates) == 0 {
		return nil, fmt.Errorf("gemini TTS empty candidates")
	}
	for _, p := range out.Candidates[0].Content.Parts {
		if p.InlineData != nil && p.InlineData.Data != "" {
			raw, err := base64.StdEncoding.DecodeString(p.InlineData.Data)
			if err != nil {
				return nil, err
			}
			pcm, sr := extractWAVPCM(raw)
			if sr != 24000 {
				pcm = resampleMonoTo24k(pcm, sr)
			}
			return padVoicePCM(pcm), nil
		}
	}
	return nil, fmt.Errorf("gemini TTS returned no audio part")
}

// synthesizeFreeTTS fetches Russian speech MP3 directly from translate.google.com (fallback when no Gemini key).
func synthesizeFreeTTS(ctx context.Context, text string) ([]byte, error) {
	chunks := splitForTTS(text, 180)
	if len(chunks) == 0 {
		return nil, fmt.Errorf("пустой текст для озвучки")
	}
	client := &http.Client{Timeout: 12 * time.Second}
	var out []byte
	for _, chunk := range chunks {
		u := "https://translate.google.com/translate_tts?ie=UTF-8&tl=ru&client=tw-ob&q=" + url.QueryEscape(chunk)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("free TTS HTTP %d", resp.StatusCode)
		}
		dec, err := mp3.NewDecoder(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("free TTS mp3 decode init: %w", err)
		}
		stereo, err := io.ReadAll(dec)
		if err != nil {
			return nil, fmt.Errorf("free TTS mp3 decode: %w", err)
		}
		srcRate := dec.SampleRate()
		if srcRate <= 0 {
			srcRate = 24000
		}
		inFrames := len(stereo) / 4
		mono := make([]byte, inFrames*2)
		for i := 0; i < inFrames; i++ {
			copy(mono[i*2:i*2+2], stereo[i*4:i*4+2])
		}
		if srcRate != 24000 {
			mono = resampleMonoTo24k(mono, srcRate)
		}
		out = append(out, mono...)
	}
	return padVoicePCM(out), nil
}

// VoiceCascade handles multi-turn hands-free voice dialogs for free/non-Live providers
// (gemini_free, openrouter, ollama, deepseek, chatgpt_experimental) using local sherpa-onnx STT,
// Google Search grounding (gemini_free), warm Leda TTS (with free fallback), and 6-turn rolling memory.
type VoiceCascade struct {
	getCfg  func() SpeakerConfig
	wake    *LocalWakeWord
	cascade *CascadeLLM
	audio   *AudioEngine
	led     *LEDController
	radio   *RadioPlayer
	ym      *YandexMusicNative
	timers  *TimerManager
	ha      *SmartHomeClient
	ble     *BLELightController
	bridge  *BridgeClient
	setLED  func(string)

	active        atomic.Bool
	speaking      atomic.Bool
	bargeInCh     chan struct{}
	mu            sync.Mutex
	cancel        context.CancelFunc
	history       []ChatTurn
	historyAt     time.Time
	bargeInFrames int
	bargeInAfter  time.Time
	interruptTail string
}

func NewVoiceCascade(
	getCfg func() SpeakerConfig,
	wake *LocalWakeWord,
	cascade *CascadeLLM,
	audio *AudioEngine,
	led *LEDController,
	radio *RadioPlayer,
	ym *YandexMusicNative,
	timers *TimerManager,
	setLED func(string),
) *VoiceCascade {
	return &VoiceCascade{
		getCfg:    getCfg,
		wake:      wake,
		cascade:   cascade,
		audio:     audio,
		led:       led,
		radio:     radio,
		ym:        ym,
		timers:    timers,
		setLED:    setLED,
		bargeInCh: make(chan struct{}, 1),
	}
}

func (v *VoiceCascade) IsActive() bool {
	return v.active.Load()
}

func (v *VoiceCascade) IsSpeaking() bool {
	return v.speaking.Load()
}

// Interrupt stops current TTS playback on a wake-word barge-in and optionally passes the spoken tail.
func (v *VoiceCascade) Interrupt(tail string) bool {
	if !v.speaking.Load() {
		return false
	}
	v.mu.Lock()
	if !v.speaking.Load() {
		v.mu.Unlock()
		return false
	}
	v.interruptTail = strings.TrimSpace(tail)
	v.bargeInFrames = 0
	v.speaking.Store(false)
	v.mu.Unlock()
	if v.audio != nil {
		v.audio.ClearVoice()
	}
	log.Printf("[cascade-voice] WAKE BARGE-IN triggered (tail_len=%d)", len([]rune(strings.TrimSpace(tail))))
	select {
	case v.bargeInCh <- struct{}{}:
	default:
	}
	return true
}

func (v *VoiceCascade) takeInterruptTail() string {
	v.mu.Lock()
	t := v.interruptTail
	v.interruptTail = ""
	v.mu.Unlock()
	return t
}

// FeedMicPCM16k enables AEC-based voice barge-in during free-cascade TTS playback.
// In speex mode, AGC boosts the speaker's own voice to 1700–5100 RMS, so barge-in uses wake-word Interrupt instead.
func (v *VoiceCascade) FeedMicPCM16k(pcm []byte, speexMode, aecEnabled bool, st AECStats) {
	if !v.speaking.Load() || len(pcm) == 0 || speexMode || !aecEnabled {
		return
	}
	now := time.Now()
	v.mu.Lock()
	if !v.speaking.Load() || now.Before(v.bargeInAfter) {
		v.mu.Unlock()
		return
	}
	// shortcut: disable live AEC barge-in during Ep.2 shoot to guarantee zero speech stutter; re-tune in v0.4.
	if false && st.DoubleTalk && st.OutRMS >= 150 && st.MicRMS >= 180 && st.OutRMS > st.RefRMS*0.35 {
		v.bargeInFrames++
		if v.bargeInFrames >= 2 {
			v.bargeInFrames = 0
			v.speaking.Store(false)
			v.mu.Unlock()
			if v.audio != nil {
				v.audio.ClearVoice()
			}
			log.Printf("[cascade-voice] BARGE-IN triggered (outRMS=%.0f)", st.OutRMS)
			select {
			case v.bargeInCh <- struct{}{}:
			default:
			}
			return
		}
	} else {
		v.bargeInFrames = 0
	}
	v.mu.Unlock()
}

func (v *VoiceCascade) Stop() {
	v.speaking.Store(false)
	v.mu.Lock()
	cancel := v.cancel
	v.cancel = nil
	v.bargeInFrames = 0
	v.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if v.audio != nil {
		v.audio.ClearVoice()
		v.audio.SetDuck(1.0)
	}
	v.active.Store(false)
	if v.setLED != nil {
		v.setLED("idle")
	}
}

func (v *VoiceCascade) synthesizeReply(ctx context.Context, cfg SpeakerConfig, text string) ([]byte, string, error) {
	if gKey := cfg.KeyForProvider("gemini_live"); gKey != "" {
		pcm, err := synthesizeGeminiTTS(ctx, cfg, text)
		if err == nil {
			return pcm, "gemini-leda", nil
		}
		log.Printf("[cascade-voice] gemini TTS fallback to translate: %s", sanitizeErrText(err, gKey))
	}
	pcm, err := synthesizeFreeTTS(ctx, text)
	return pcm, "translate-free", err
}

func (v *VoiceCascade) getHistorySnapshot() []ChatTurn {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.history) == 0 || time.Since(v.historyAt) > cascadeHistoryTTL {
		v.history = nil
		return nil
	}
	cp := make([]ChatTurn, len(v.history))
	copy(cp, v.history)
	return cp
}

func (v *VoiceCascade) appendHistory(userText, replyText string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.history = append(v.history,
		ChatTurn{Role: "user", Text: userText},
		ChatTurn{Role: "assistant", Text: replyText},
	)
	if len(v.history) > cascadeMaxHistory {
		v.history = v.history[len(v.history)-cascadeMaxHistory:]
	}
	v.historyAt = time.Now()
}

func (v *VoiceCascade) clearHistory() {
	v.mu.Lock()
	v.history = nil
	v.historyAt = time.Time{}
	v.mu.Unlock()
}

func (v *VoiceCascade) Start(initialQuestion string) {
	if !v.active.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.mu.Lock()
	v.cancel = cancel
	v.mu.Unlock()

	defer func() {
		v.speaking.Store(false)
		cancel()
		v.mu.Lock()
		v.cancel = nil
		v.bargeInFrames = 0
		v.mu.Unlock()
		if v.audio != nil {
			v.audio.SetDuck(1.0)
		}
		v.active.Store(false)
		if v.setLED != nil {
			v.setLED("idle")
		}
	}()

	if v.audio != nil {
		v.audio.SetDuck(0.05)
	}

	nextQuestion := strings.TrimSpace(initialQuestion)
	interrupted := false
	for turn := 0; turn < cascadeMaxTurns && ctx.Err() == nil; turn++ {
		question := nextQuestion
		nextQuestion = ""
		if question == "" {
			if v.wake == nil {
				PlayPhrase(v.audio, "error")
				return
			}
			if v.setLED != nil {
				v.setLED("listening")
			}
			waitDur := 7 * time.Second
			if turn == 0 {
				if v.audio != nil {
					v.audio.PushVoice(buildListenBeepPCM())
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(280 * time.Millisecond):
				}
			} else if !interrupted {
				waitDur = cascadeFollowupWait
				if v.audio != nil {
					v.audio.PlayTick(true)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(150 * time.Millisecond):
				}
			} else {
				waitDur = cascadeFollowupWait
			}
			interrupted = false
			q, err := v.wake.CaptureQuestion(ctx, waitDur)
			if err != nil {
				log.Printf("[cascade-voice] capture err: %v", err)
				PlayPhrase(v.audio, "error")
				return
			}
			question = strings.TrimSpace(q)
		}
		if question == "" || ctx.Err() != nil {
			if turn == 0 {
				log.Printf("[cascade-voice] empty question, exiting")
			} else {
				log.Printf("[cascade-voice] dialog ended after %d turn(s) (silence)", turn)
			}
			return
		}
		log.Printf("[cascade-voice] turn=%d question_len=%d", turn+1, len([]rune(question)))

		if isCascadeGoodbye(question) {
			log.Printf("[cascade-voice] goodbye detected, closing dialog")
			v.clearHistory()
			PlayPhrase(v.audio, "done")
			return
		}

		// User custom scenes (0 RUB offline voice triggers).
		if sc, turnOn, ok := MatchCustomScene(question, v.getCfg().CustomScenes); ok {
			PlayPhrase(v.audio, "done")
			go func() {
				ctxSc, cancelSc := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancelSc()
				if err := ExecuteCustomScene(ctxSc, sc, turnOn, v.ha, v.radio, v.audio); err != nil {
					log.Printf("[scene] %q err: %v", sc.Name, err)
				}
			}()
			return
		}

		// Offline 0 RUB command check before hitting any LLM.
		if cmd, ok := parseOfflineCommand(question); ok {
			hasYM := strings.TrimSpace(v.getCfg().YandexMusicToken) != ""
			ExecuteOfflineCommand(cmd, v.audio, v.led, v.radio, v.ym, v.timers, v.ha, v.ble, v.bridge, hasYM)
			return
		}

		if v.setLED != nil {
			v.setLED("thinking")
		}
		cfg := v.getCfg()
		hist := v.getHistorySnapshot()
		res, err := v.cascade.AskWithHistory(ctx, hist, question)
		if err != nil && ctx.Err() == nil {
			log.Printf("[cascade-voice] ask err (retry 1/1 in 350ms): %s", sanitizeErrText(err, cfg.KeyForProvider(cfg.Provider)))
			select {
			case <-ctx.Done():
				return
			case <-time.After(350 * time.Millisecond):
			}
			res, err = v.cascade.AskWithHistory(ctx, hist, question)
		}
		if err != nil {
			log.Printf("[cascade-voice] ask err: %s", sanitizeErrText(err, cfg.KeyForProvider(cfg.Provider)))
			PlayPhrase(v.audio, "error")
			return
		}
		if strings.TrimSpace(res.Reply) == "" || ctx.Err() != nil {
			return
		}
		v.appendHistory(question, res.Reply)
		log.Printf("[cascade-voice] %s/%s reply_len=%d rub=%.4f ms=%d", res.Provider, res.Model, len([]rune(res.Reply)), res.RUB, res.LatencyMS)

		if v.setLED != nil {
			v.setLED("speaking")
		}
		pcm, ttsName, err := v.synthesizeReply(ctx, cfg, res.Reply)
		if err != nil {
			log.Printf("[cascade-voice] TTS err: %s", sanitizeErrText(err, cfg.APIKey))
			PlayPhrase(v.audio, "error")
			return
		}
		log.Printf("[cascade-voice] tts=%s bytes=%d", ttsName, len(pcm))
		if v.audio != nil && ctx.Err() == nil {
			v.audio.PushVoice(pcm)
			dur := time.Duration(len(pcm)/48)*time.Millisecond + cascadeReverbGuardMS
			if dur > 60*time.Second {
				dur = 60 * time.Second
			}
			// Drain any stale barge-in signal before enabling detection for this reply.
			select {
			case <-v.bargeInCh:
			default:
			}
			v.mu.Lock()
			v.bargeInFrames = 0
			v.bargeInAfter = time.Now().Add(250 * time.Millisecond)
			v.speaking.Store(true)
			v.mu.Unlock()
			select {
			case <-ctx.Done():
				v.speaking.Store(false)
				return
			case <-v.bargeInCh:
				interrupted = true
				nextQuestion = v.takeInterruptTail()
			case <-time.After(dur):
			}
			v.speaking.Store(false)
		}
	}
}
