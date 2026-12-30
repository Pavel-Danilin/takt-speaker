package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultKWSDir           = "/data/ai-speaker/kws"
	defaultKWSPort          = 6006
	wakeDefaultWSAddr       = "127.0.0.1:6006"
	wakeCooldown            = 2500 * time.Millisecond
	wakeMusicAttemptGap     = 450 * time.Millisecond
	wakeMinSilenceThreshold = 220.0
	wakeMinMusicThreshold   = 230.0
	wakePreRollChunks       = 10 // 10 * 40ms = 400ms pre-roll
	wakeSilenceEnd          = 1200 * time.Millisecond
	wakeMusicSilenceEnd     = 800 * time.Millisecond
	wakeMaxUtterance        = 6 * time.Second
	wakeMusicMaxUtterance   = 3 * time.Second
	wakeFinalWait           = 650 * time.Millisecond
	wakeTailSilence         = 750 * time.Millisecond
	wakeTailMaxWait         = 2500 * time.Millisecond
)

// wakeThreshold computes an adaptive speech-trigger RMS threshold from the ambient floor.
func wakeThreshold(isMusic bool, floor float64) float64 {
	if isMusic {
		return math.Min(650.0, math.Max(wakeMinMusicThreshold, floor*1.35))
	}
	return math.Max(wakeMinSilenceThreshold, floor*2.0)
}

type wakeRule struct {
	canonical string
	variants  []string
}

var wakeRules = []wakeRule{
	{"окей гугл", []string{"окей гугл", "ок гугл", "окей гуг", "эй гугл", "ok google", "okay google"}},
	{"окей такт", []string{"окей такт", "ок такт", "окей такты", "слушай такт", "эй такт"}},
	{"шеф прием", []string{"шеф прием", "шеф на связи"}},
	{"маруся подвинься", []string{"маруся подвинься", "марусь подвинься", "маруся двинься"}},
	{"эй железяка", []string{"эй железяка", "железяка", "лизяка", "железка", "эй железняк", "железняк"}},
	{"слушай леда", []string{"слушай леда", "окей леда", "эй леда", "слушай лед"}},
}

func normalizeWakeText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "ё", "е")
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := true
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

type WakePhraseOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// PublicWakePhraseCatalog returns user-configurable wake phrases for WebUI.
func PublicWakePhraseCatalog() []WakePhraseOption {
	return []WakePhraseOption{
		{ID: "эй железяка", Label: "Эй, железяка"},
		{ID: "окей такт", Label: "Окей, Такт"},
		{ID: "шеф прием", Label: "Шеф, приём"},
		{ID: "слушай леда", Label: "Слушай, Леда"},
		{ID: "маруся подвинься", Label: "Маруся, подвинься"},
	}
}

// matchWakePhraseWithFilter checks recognized text restricting to enabled canonical IDs (empty = all).
func matchWakePhraseWithFilter(text string, enabled map[string]bool) (string, bool) {
	norm := normalizeWakeText(text)
	if norm == "" {
		return "", false
	}
	padded := " " + norm + " "
	for _, rule := range wakeRules {
		if len(enabled) > 0 && !enabled[rule.canonical] {
			continue
		}
		for _, v := range rule.variants {
			if strings.Contains(padded, " "+v+" ") {
				return rule.canonical, true
			}
		}
	}
	return "", false
}

// matchWakePhrase checks recognized Russian/English text against all enabled wake phrases.
func matchWakePhrase(text string) (string, bool) {
	return matchWakePhraseWithFilter(text, nil)
}

// pcm16ToFloat32LE converts s16le PCM bytes into normalized float32 LE samples in [-1, 1].
func pcm16ToFloat32LE(pcm []byte) []byte {
	n := len(pcm) / 2
	if n == 0 {
		return nil
	}
	out := make([]byte, n*4)
	for i := 0; i < n; i++ {
		s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
		f := float32(s) / 32768.0
		binary.LittleEndian.PutUint32(out[i*4:i*4+4], math.Float32bits(f))
	}
	return out
}

type wakeWSResponse struct {
	Text string `json:"text"`
}

func parseWakeWSJSON(data []byte) (string, bool) {
	var resp wakeWSResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", false
	}
	text := strings.TrimSpace(resp.Text)
	if text == "" {
		return "", false
	}
	return text, true
}

type wakeAudioChunk struct {
	pcm []byte
	rms float64
}

type wakeUtterance struct {
	mu            sync.Mutex
	conn          *websocket.Conn
	doneCh        chan struct{}
	matched       bool
	matchedPhrase string
	matchedAt     time.Time
	latestText    string
	fastFired     bool
}

// LocalWakeWord supervises sherpa-onnx-online-websocket-server (0 RUB, offline)
// and streams speech-gated PCM from the agent's shared PulseAudio capture chain.
// No direct ALSA lock and ~0% CPU in silence or during active Gemini dialogs.
type LocalWakeWord struct {
	dir            string
	wsAddr         string
	port           int
	isMuted        func() bool
	isBusy         func() bool
	isMusicPlaying func() bool
	onWake         func(phrase, tail string)

	serverReady atomic.Bool
	inCh        chan wakeAudioChunk

	mu                 sync.Mutex
	cmd                *exec.Cmd
	lastFire           time.Time
	lastAttempt        time.Time
	noiseFloor         float64
	noiseFloorInit     bool
	musicFloor         float64
	musicFloorInit     bool
	stopped            bool
	stopCh             chan struct{}
	preRoll            [][]byte
	cur                *wakeUtterance
	lastSpeechAt       time.Time
	utteranceStartedAt time.Time
	utteranceMusic     bool
	dialing            bool
	captureCh          chan wakeAudioChunk
	minSilenceRMS      float64
	minMusicRMS        float64
	musicMaxDur        time.Duration
	tailSilence        time.Duration
	sensitivity        int
	enabledPhrases     map[string]bool
}

func (l *LocalWakeWord) SetSensitivity(sens int) {
	if sens < 1 {
		sens = 1
	}
	if sens > 100 {
		sens = 100
	}
	l.mu.Lock()
	l.sensitivity = sens
	l.mu.Unlock()
}

func (l *LocalWakeWord) SetEnabledPhrases(phrases []string) {
	l.mu.Lock()
	if len(phrases) == 0 {
		l.enabledPhrases = nil
	} else {
		m := make(map[string]bool, len(phrases))
		for _, p := range phrases {
			if n := normalizeWakeText(p); n != "" {
				m[n] = true
			}
		}
		l.enabledPhrases = m
	}
	l.mu.Unlock()
}

func (l *LocalWakeWord) matchPhrase(text string) (string, bool) {
	l.mu.Lock()
	en := l.enabledPhrases
	l.mu.Unlock()
	return matchWakePhraseWithFilter(text, en)
}

func (l *LocalWakeWord) ApplyProfile(p DeviceProfile) {
	l.mu.Lock()
	if p.WakeMinSilenceRMS > 0 {
		l.minSilenceRMS = p.WakeMinSilenceRMS
	}
	if p.WakeMinMusicRMS > 0 {
		l.minMusicRMS = p.WakeMinMusicRMS
	}
	if p.WakeMusicMaxDur > 0 {
		l.musicMaxDur = p.WakeMusicMaxDur
	}
	if p.WakeTailSilence > 0 {
		l.tailSilence = p.WakeTailSilence
	}
	l.mu.Unlock()
}

func (l *LocalWakeWord) threshold(isMusic bool, floor float64) float64 {
	sens := l.sensitivity
	scale := 1.0
	if sens > 0 && sens != 50 {
		scale = math.Pow(2.0, float64(50-sens)/50.0)
	}
	if isMusic {
		minRMS := l.minMusicRMS
		if minRMS <= 0 {
			minRMS = wakeMinMusicThreshold
		}
		return math.Min(650.0*scale, math.Max(minRMS*scale, floor*1.35))
	}
	minRMS := l.minSilenceRMS
	if minRMS <= 0 {
		minRMS = wakeMinSilenceThreshold
	}
	return math.Max(minRMS*scale, floor*2.0*scale)
}

func NewLocalWakeWord(dir, wsAddr string, isMuted, isBusy, isMusicPlaying func() bool, onWake func(phrase, tail string)) *LocalWakeWord {
	if dir == "" {
		dir = defaultKWSDir
	}
	if wsAddr == "" {
		wsAddr = wakeDefaultWSAddr
	}
	port := defaultKWSPort
	if _, pStr, err := net.SplitHostPort(wsAddr); err == nil {
		var p int
		if _, err := fmt.Sscanf(pStr, "%d", &p); err == nil && p > 0 {
			port = p
		}
	}
	return &LocalWakeWord{
		dir:            dir,
		wsAddr:         wsAddr,
		port:           port,
		isMuted:        isMuted,
		isBusy:         isBusy,
		isMusicPlaying: isMusicPlaying,
		onWake:         onWake,
		inCh:           make(chan wakeAudioChunk, 64),
		stopCh:         make(chan struct{}),
	}
}

func (l *LocalWakeWord) Available() bool {
	needed := []string{
		filepath.Join(l.dir, "sherpa-onnx-online-websocket-server"),
		filepath.Join(l.dir, "libonnxruntime.so"),
		filepath.Join(l.dir, "model", "encoder.int8.onnx"),
		filepath.Join(l.dir, "model", "decoder.onnx"),
		filepath.Join(l.dir, "model", "joiner.int8.onnx"),
		filepath.Join(l.dir, "model", "tokens.txt"),
	}
	for _, p := range needed {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

func (l *LocalWakeWord) Start() {
	if !l.Available() {
		log.Printf("[wake] local sherpa-onnx-online-websocket-server files not found in %s (disabled)", l.dir)
		return
	}
	go l.feedLoop()
	go l.superviseLoop()
}

func (l *LocalWakeWord) Stop() {
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return
	}
	l.stopped = true
	l.serverReady.Store(false)
	close(l.stopCh)
	cur := l.cur
	l.cur = nil
	l.preRoll = nil
	cmd := l.cmd
	l.cmd = nil
	l.mu.Unlock()

	if cur != nil && cur.conn != nil {
		_ = cur.conn.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// Abort cancels any active utterance immediately (e.g. when mic mute is toggled).
func (l *LocalWakeWord) Abort() {
	l.abortUtterance()
}

func (l *LocalWakeWord) abortUtterance() {
	l.mu.Lock()
	cur := l.cur
	l.cur = nil
	l.preRoll = nil
	l.mu.Unlock()
	if cur != nil {
		cur.mu.Lock()
		cur.fastFired = true
		conn := cur.conn
		cur.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
	}
}

// FeedPCM16k accepts 16kHz mono s16le PCM chunks (non-blocking).
func (l *LocalWakeWord) FeedPCM16k(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	l.FeedPCM16kWithRMS(pcm, pcm16RMS(pcm))
}

// FeedPCM16kWithRMS enqueues boosted PCM paired with its pre-gain RMS for non-blocking WS streaming.
func (l *LocalWakeWord) FeedPCM16kWithRMS(pcm []byte, rms float64) {
	if len(pcm) == 0 || !l.serverReady.Load() {
		return
	}
	if l.isMuted != nil && l.isMuted() {
		l.abortUtterance()
		return
	}
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	item := wakeAudioChunk{pcm: cp, rms: rms}

	// If CaptureQuestion is active, route straight to it (bypassing wake-word state).
	l.mu.Lock()
	capCh := l.captureCh
	l.mu.Unlock()
	if capCh != nil {
		select {
		case capCh <- item:
		default:
		}
		return
	}
	if l.isBusy != nil && l.isBusy() {
		l.abortUtterance()
		return
	}
	select {
	case l.inCh <- item:
	default:
	}
}

func (l *LocalWakeWord) feedLoop() {
	for {
		select {
		case <-l.stopCh:
			return
		case item := <-l.inCh:
			l.processChunk(item.pcm, item.rms)
		}
	}
}

func (l *LocalWakeWord) processChunk(chunk []byte, rms float64) {
	if len(chunk) == 0 || !l.serverReady.Load() {
		return
	}
	if l.isMuted != nil && l.isMuted() {
		l.abortUtterance()
		return
	}
	if l.isBusy != nil && l.isBusy() {
		l.abortUtterance()
		return
	}

	now := time.Now()
	music := l.isMusicPlaying != nil && l.isMusicPlaying()

	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return
	}
	if l.cur == nil {
		if l.dialing {
			l.mu.Unlock()
			return
		}
		var floor float64
		if music {
			if !l.musicFloorInit {
				l.musicFloor = rms
				l.musicFloorInit = true
			}
			floor = l.musicFloor
		} else {
			if !l.noiseFloorInit {
				l.noiseFloor = rms
				l.noiseFloorInit = true
			}
			floor = l.noiseFloor
		}
		thresh := l.threshold(music, floor)
		// Update ambient noise floor ONLY on confirmed non-speech frames below threshold.
		if rms < thresh {
			if rms < floor {
				floor = floor*0.85 + rms*0.15
			} else {
				floor = floor*0.95 + rms*0.05
			}
			if music {
				l.musicFloor = floor
			} else {
				l.noiseFloor = floor
			}
		}
		l.preRoll = append(l.preRoll, chunk)
		if len(l.preRoll) > wakePreRollChunks {
			l.preRoll = l.preRoll[len(l.preRoll)-wakePreRollChunks:]
		}
		if rms < thresh || now.Sub(l.lastFire) < wakeCooldown {
			l.mu.Unlock()
			return
		}
		if music && now.Sub(l.lastAttempt) < wakeMusicAttemptGap {
			l.mu.Unlock()
			return
		}
		pre := make([]byte, 0, len(l.preRoll)*len(chunk))
		for _, c := range l.preRoll {
			pre = append(pre, c...)
		}
		l.preRoll = nil
		l.dialing = true
		l.lastAttempt = now
		wsAddr := l.wsAddr
		l.mu.Unlock()

		dialer := websocket.Dialer{HandshakeTimeout: 400 * time.Millisecond}
		conn, _, err := dialer.Dial("ws://"+wsAddr+"/", nil)
		if err != nil {
			log.Printf("[wake] ws dial %s err: %v", wsAddr, err)
			l.mu.Lock()
			l.dialing = false
			l.mu.Unlock()
			return
		}
		f32 := pcm16ToFloat32LE(pre)
		_ = conn.SetWriteDeadline(time.Now().Add(400 * time.Millisecond))
		if err := conn.WriteMessage(websocket.BinaryMessage, f32); err != nil {
			log.Printf("[wake] ws send pre-roll err: %v", err)
			_ = conn.Close()
			l.mu.Lock()
			l.dialing = false
			l.mu.Unlock()
			return
		}
		u := &wakeUtterance{
			conn:   conn,
			doneCh: make(chan struct{}),
		}
		l.mu.Lock()
		if l.stopped || (l.isMuted != nil && l.isMuted()) || (l.isBusy != nil && l.isBusy()) {
			l.dialing = false
			l.mu.Unlock()
			_ = conn.Close()
			return
		}
		l.cur = u
		l.lastSpeechAt = now
		l.utteranceStartedAt = now
		l.utteranceMusic = music
		l.dialing = false
		l.mu.Unlock()

		go l.readLoop(u)
		return
	}

	// Active utterance streaming
	u := l.cur
	thresh := l.threshold(l.utteranceMusic, l.noiseFloor)
	if l.utteranceMusic {
		thresh = l.threshold(true, l.musicFloor)
	}
	if rms >= thresh {
		l.lastSpeechAt = now
	}
	silenceLimit := wakeSilenceEnd
	maxDur := wakeMaxUtterance
	if l.utteranceMusic {
		silenceLimit = wakeMusicSilenceEnd
		maxDur = wakeMusicMaxUtterance
		if l.musicMaxDur > 0 {
			maxDur = l.musicMaxDur
		}
	}
	tailSil := wakeTailSilence
	if l.tailSilence > 0 {
		tailSil = l.tailSilence
	}
	u.mu.Lock()
	matched := u.matched
	matchedAt := u.matchedAt
	u.mu.Unlock()
	shouldFinish := now.Sub(l.lastSpeechAt) >= silenceLimit || now.Sub(l.utteranceStartedAt) >= maxDur
	if matched {
		shouldFinish = shouldFinish || now.Sub(l.lastSpeechAt) >= tailSil || now.Sub(matchedAt) >= wakeTailMaxWait
	}
	if shouldFinish {
		l.cur = nil
		l.mu.Unlock()
		go l.finishUtterance(u)
		return
	}
	l.mu.Unlock()

	f32 := pcm16ToFloat32LE(chunk)
	_ = u.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	if err := u.conn.WriteMessage(websocket.BinaryMessage, f32); err != nil {
		log.Printf("[wake] ws write err: %v", err)
		l.mu.Lock()
		if l.cur == u {
			l.cur = nil
		}
		l.mu.Unlock()
		_ = u.conn.Close()
	}
}

func (l *LocalWakeWord) finishUtterance(u *wakeUtterance) {
	_ = u.conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
	_ = u.conn.WriteMessage(websocket.TextMessage, []byte("Done"))
	timer := time.NewTimer(wakeFinalWait)
	defer timer.Stop()
	select {
	case <-u.doneCh:
	case <-timer.C:
	}
	_ = u.conn.Close()

	u.mu.Lock()
	fastFired := u.fastFired
	matchedPhrase := u.matchedPhrase
	raw := u.latestText
	u.mu.Unlock()
	if fastFired {
		return
	}
	if l.isMuted != nil && l.isMuted() {
		return
	}
	if matchedPhrase == "" {
		if p, ok := l.matchPhrase(raw); ok {
			matchedPhrase = p
		}
	}
	if matchedPhrase == "" {
		if n := len([]rune(strings.TrimSpace(raw))); n > 0 {
			log.Printf("[wake] no-match chars=%d", n)
		} else {
			log.Printf("[wake] empty-utt")
		}
		return
	}
	l.mu.Lock()
	if time.Since(l.lastFire) < wakeCooldown {
		l.mu.Unlock()
		return
	}
	l.lastFire = time.Now()
	l.mu.Unlock()

	tail := stripWakePhrase(raw)
	log.Printf("[wake] MATCH %q tail_len=%d raw_len=%d", matchedPhrase, len([]rune(tail)), len([]rune(raw)))
	if l.onWake != nil {
		go l.onWake(matchedPhrase, tail)
	}
}

func (l *LocalWakeWord) readLoop(u *wakeUtterance) {
	defer close(u.doneCh)
	for {
		_, data, err := u.conn.ReadMessage()
		if err != nil {
			l.mu.Lock()
			if l.cur == u {
				l.cur = nil
			}
			l.mu.Unlock()
			return
		}
		text, ok := parseWakeWSJSON(data)
		if !ok {
			continue
		}
		l.handleRecognizedText(text, u)
	}
}

func (l *LocalWakeWord) handleRecognizedText(text string, u *wakeUtterance) {
	// Always keep the latest recognized text on this utterance (including finals arriving after Done).
	u.mu.Lock()
	if u.fastFired {
		u.mu.Unlock()
		return
	}
	u.latestText = text
	alreadyMatched := u.matched
	phrase := u.matchedPhrase
	u.mu.Unlock()

	if (l.isMuted != nil && l.isMuted()) || (l.isBusy != nil && l.isBusy()) {
		return
	}
	l.mu.Lock()
	isCurrent := l.cur == u
	l.mu.Unlock()
	if !isCurrent {
		// Utterance is already finishing (waiting for Done final); let finishUtterance decide.
		return
	}

	if alreadyMatched {
		tail := stripWakePhrase(text)
		if _, ok := parseOfflineCommand(tail); ok {
			l.mu.Lock()
			if l.cur == u && time.Since(l.lastFire) >= wakeCooldown {
				l.lastFire = time.Now()
				l.cur = nil
				l.preRoll = nil
				l.mu.Unlock()
				u.mu.Lock()
				u.fastFired = true
				u.mu.Unlock()
				_ = u.conn.Close()
				log.Printf("[wake] MATCH FAST-CMD %q tail_len=%d raw_len=%d", phrase, len([]rune(tail)), len([]rune(text)))
				if l.onWake != nil {
					go l.onWake(phrase, tail)
				}
				return
			}
			l.mu.Unlock()
		}
		return
	}

	matchedPhrase, ok := l.matchPhrase(text)
	if !ok {
		return
	}
	tail := stripWakePhrase(text)
	if _, cmdOK := parseOfflineCommand(tail); cmdOK {
		l.mu.Lock()
		if l.cur == u && time.Since(l.lastFire) >= wakeCooldown {
			l.lastFire = time.Now()
			l.cur = nil
			l.preRoll = nil
			l.mu.Unlock()
			u.mu.Lock()
			u.fastFired = true
			u.matched = true
			u.matchedPhrase = matchedPhrase
			u.mu.Unlock()
			_ = u.conn.Close()
			log.Printf("[wake] MATCH FAST-CMD %q tail_len=%d raw_len=%d", matchedPhrase, len([]rune(tail)), len([]rune(text)))
			if l.onWake != nil {
				go l.onWake(matchedPhrase, tail)
			}
			return
		}
		l.mu.Unlock()
	}
	u.mu.Lock()
	u.matched = true
	u.matchedPhrase = matchedPhrase
	u.matchedAt = time.Now()
	u.mu.Unlock()
}

// CaptureQuestion records a single Russian spoken question through the local sherpa-onnx WS server (0 RUB).
func (l *LocalWakeWord) CaptureQuestion(ctx context.Context, maxDur time.Duration) (string, error) {
	if !l.serverReady.Load() {
		return "", fmt.Errorf("локальный распознаватель речи не готов")
	}
	if maxDur <= 0 {
		maxDur = 7 * time.Second
	}
	l.abortUtterance()

	ch := make(chan wakeAudioChunk, 48)
	l.mu.Lock()
	l.captureCh = ch
	wsAddr := l.wsAddr
	floor := l.noiseFloor
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		if l.captureCh == ch {
			l.captureCh = nil
		}
		l.mu.Unlock()
	}()

	dialer := websocket.Dialer{HandshakeTimeout: 600 * time.Millisecond}
	conn, _, err := dialer.DialContext(ctx, "ws://"+wsAddr+"/", nil)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	var textMu sync.Mutex
	latestText := ""
	hasText := false
	var lastTextAt time.Time
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if t, ok := parseWakeWSJSON(data); ok {
				textMu.Lock()
				if t != latestText {
					latestText = t
					lastTextAt = time.Now()
					hasText = true
				}
				textMu.Unlock()
			}
		}
	}()

	l.mu.Lock()
	thresh := l.threshold(false, floor)
	l.mu.Unlock()
	started := time.Now()
	lastSpeechAt := started
	timer := time.NewTimer(maxDur)
	defer timer.Stop()

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-timer.C:
			break loop
		case item := <-ch:
			now := time.Now()
			if item.rms >= thresh {
				lastSpeechAt = now
			}
			f32 := pcm16ToFloat32LE(item.pcm)
			_ = conn.SetWriteDeadline(now.Add(250 * time.Millisecond))
			if err := conn.WriteMessage(websocket.BinaryMessage, f32); err != nil {
				break loop
			}
			textMu.Lock()
			gotText := hasText
			txtAt := lastTextAt
			textMu.Unlock()
			// Only end early on silence once real words have been recognized (never on beep/music tail).
			if gotText && now.Sub(lastSpeechAt) >= 850*time.Millisecond && now.Sub(txtAt) >= 850*time.Millisecond {
				break loop
			}
		}
	}

	_ = conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
	_ = conn.WriteMessage(websocket.TextMessage, []byte("Done"))
	wait := time.NewTimer(450 * time.Millisecond)
	select {
	case <-doneCh:
	case <-wait.C:
	}
	wait.Stop()

	textMu.Lock()
	out := strings.TrimSpace(latestText)
	textMu.Unlock()
	return out, nil
}

func (l *LocalWakeWord) waitForPort(stopCh <-chan struct{}, procDone <-chan struct{}) bool {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return false
		case <-procDone:
			return false
		case <-ticker.C:
			c, err := net.DialTimeout("tcp", l.wsAddr, 250*time.Millisecond)
			if err == nil {
				_ = c.Close()
				return true
			}
		}
	}
}

func (l *LocalWakeWord) superviseLoop() {
	bin := filepath.Join(l.dir, "sherpa-onnx-online-websocket-server")
	modelDir := filepath.Join(l.dir, "model")
	args := []string{
		fmt.Sprintf("--port=%d", l.port),
		"--num-work-threads=1",
		"--num-io-threads=1",
		"--num-threads=1",
		"--max-batch-size=1",
		"--loop-interval-ms=20",
		"--log-file=/tmp/sherpa-ws.log",
		"--tokens=" + filepath.Join(modelDir, "tokens.txt"),
		"--encoder=" + filepath.Join(modelDir, "encoder.int8.onnx"),
		"--decoder=" + filepath.Join(modelDir, "decoder.onnx"),
		"--joiner=" + filepath.Join(modelDir, "joiner.int8.onnx"),
		"--decoding-method=greedy_search",
	}
	nicePath, niceErr := exec.LookPath("nice")
	for {
		select {
		case <-l.stopCh:
			return
		default:
		}
		l.serverReady.Store(false)
		var cmd *exec.Cmd
		if niceErr == nil {
			niceArgs := append([]string{"-n", "10", bin}, args...)
			cmd = exec.Command(nicePath, niceArgs...)
		} else {
			cmd = exec.Command(bin, args...)
		}
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+l.dir)
		// Keep stderr silent to avoid glibc version-info noise from prebuilt libs; server logs go to /tmp/sherpa-ws.log.
		cmd.Stderr = nil
		cmd.Stdout = nil
		if err := cmd.Start(); err != nil {
			log.Printf("[wake] start sherpa-onnx-online-websocket-server err: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}
		l.mu.Lock()
		if l.stopped {
			l.mu.Unlock()
			_ = cmd.Process.Kill()
			return
		}
		l.cmd = cmd
		l.mu.Unlock()

		procDone := make(chan struct{})
		go func(c *exec.Cmd) {
			_ = c.Wait()
			close(procDone)
		}(cmd)

		if l.waitForPort(l.stopCh, procDone) {
			l.serverReady.Store(true)
			log.Printf("[wake] local sherpa-onnx-ws ready on ws://%s (6 phrases, adaptive gate, threads=1, nice=%v)", l.wsAddr, niceErr == nil)
		}

		<-procDone
		l.serverReady.Store(false)
		l.abortUtterance()

		l.mu.Lock()
		stopped := l.stopped
		if l.cmd == cmd {
			l.cmd = nil
		}
		l.mu.Unlock()
		if stopped {
			return
		}
		log.Printf("[wake] sherpa-onnx-ws exited; restarting in 3s")
		time.Sleep(3 * time.Second)
	}
}
