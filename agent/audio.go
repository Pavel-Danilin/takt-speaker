package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	voicePrebufBytes   = 9600                // 200ms @ 24kHz 1ch s16le
	musicDuckSamples   = 48000 * 180 / 1000  // 180ms ramp
	alsaConfigFilePath = "/data/ai-speaker/asound.conf"
)

type voiceChunk struct {
	epoch uint64
	pcm   []byte
}

// AudioEngine handles PulseAudio or ALSA capture and dual playback (voice + ducked music).
type AudioEngine struct {
	backend string

	volMu  sync.Mutex
	volPct int

	voiceMu      sync.Mutex
	voiceCmd     *exec.Cmd
	voiceStdin   io.WriteCloser
	voiceCh      chan voiceChunk
	voiceEpoch   atomic.Uint64
	voiceLastAt  time.Time
	voicePrebuf  []byte
	voiceStarted bool

	musicMu    sync.Mutex
	musicCmd   *exec.Cmd
	musicStdin io.WriteCloser
	musicCh    chan []byte
	curGain    float64
	targetGain float64

	stopCh chan struct{}
}

func NewAudioEngine(initialVol int) *AudioEngine {
	return NewAudioEngineWithBackend(initialVol, "pulse")
}

func NewAudioEngineWithBackend(initialVol int, backend string) *AudioEngine {
	if initialVol < 5 || initialVol > 95 {
		initialVol = 45
	}
	if backend == "" {
		backend = "pulse"
	}
	a := &AudioEngine{
		backend:    backend,
		volPct:     initialVol,
		voiceCh:    make(chan voiceChunk, 256),
		musicCh:    make(chan []byte, 64),
		curGain:    1.0,
		targetGain: 1.0,
		stopCh:     make(chan struct{}),
	}
	a.initMixer()
	go a.voiceLoop()
	go a.musicLoop()
	return a
}

func (a *AudioEngine) applyALSAEnv(cmd *exec.Cmd) {
	if a.backend != "alsa" {
		return
	}
	if _, err := os.Stat("/data/ai-speaker/.asoundrc"); err == nil {
		// Use HOME/.asoundrc so stock /usr/share/alsa/alsa.conf stays intact (plug/hw/dmix definitions).
		cmd.Env = append(os.Environ(), "HOME=/data/ai-speaker")
	} else if _, err := os.Stat(alsaConfigFilePath); err == nil {
		cmd.Env = append(os.Environ(), "ALSA_CONFIG_PATH="+alsaConfigFilePath)
	}
}

func (a *AudioEngine) initMixer() {
	if a.backend == "alsa" {
		_ = exec.Command("amixer", "cset", "numid=4", "on").Run()         // SPK unmute
		_ = exec.Command("amixer", "cset", "name=Mute", "off,off").Run() // Global L09G soft mute off
		_ = exec.Command("amixer", "cset", "numid=5", "100").Run()       // Hardware Master Volume max; agent applies real PCM scaling
		_ = exec.Command("amixer", "cset", "numid=17", "4").Run()        // Loopback datain source = PDMIN for clean hw:AMLAUGESOUND,5 capture
		_ = exec.Command("amixer", "cset", "numid=18", "2").Run()        // Loopback tdmin lb source = TDMOUT_C for ch6/ch7 speaker AEC reference
	} else {
		_ = exec.Command("amixer", "cset", "name=SPK unmute", "on").Run()
		_ = exec.Command("amixer", "cset", "name=Master", "206").Run()
	}
	a.SetVolume(a.volPct)
}

func (a *AudioEngine) SetVolume(pct int) int {
	a.volMu.Lock()
	if pct < 5 {
		pct = 5
	} else if pct > 95 {
		pct = 95
	}
	a.volPct = pct
	a.volMu.Unlock()
	if a.backend == "alsa" {
		_ = exec.Command("amixer", "cset", "name=Master Volume", strconv.Itoa(pct)).Run()
		v := pct * 10
		_ = exec.Command("amixer", "cset", "name=Factory", fmt.Sprintf("%d,%d", v, v)).Run()
	} else {
		_ = exec.Command("pactl", "set-sink-volume", "master", fmt.Sprintf("%d%%", pct)).Run()
	}
	log.Printf("[audio] master volume=%d%% (backend=%s)", pct, a.backend)
	return pct
}

func (a *AudioEngine) Volume() int {
	a.volMu.Lock()
	defer a.volMu.Unlock()
	return a.volPct
}

func (a *AudioEngine) AdjustVolume(delta int) int {
	a.volMu.Lock()
	next := a.volPct + delta
	a.volMu.Unlock()
	return a.SetVolume(next)
}

func (a *AudioEngine) SetDuck(gain float64) {
	if gain < 0 {
		gain = 0
	} else if gain > 1 {
		gain = 1
	}
	a.musicMu.Lock()
	a.targetGain = gain
	a.musicMu.Unlock()
}

// convertALSA32ToMono16 extracts one S32_LE channel from a multi-channel capture frame,
// applies a 1-pole DC blocker (alpha=0.995), scales down by 2^shift, and emits 16-bit mono PCM.
func convertALSA32ToMono16(raw []byte, channels, pickCh, shift int, dcY, dcPrev *float64) []byte {
	stride := channels * 4
	if stride <= 0 || pickCh < 0 || pickCh >= channels || len(raw) < stride {
		return nil
	}
	frames := len(raw) / stride
	out := make([]byte, frames*2)
	scale := float64(int64(1) << shift)
	y := *dcY
	prev := *dcPrev
	for i := 0; i < frames; i++ {
		off := i*stride + pickCh*4
		x := float64(int32(binary.LittleEndian.Uint32(raw[off : off+4])))
		y = x - prev + 0.995*y
		prev = x
		v := int32(y / scale)
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(int16(v)))
	}
	*dcY = y
	*dcPrev = prev
	return out
}

type dcBlockState struct {
	y    float64
	prev float64
}

func (d *dcBlockState) step(x float64) float64 {
	y := x - d.prev + 0.995*d.y
	d.prev = x
	d.y = y
	return y
}

func clampS16(v float64) uint16 {
	if v > 32767 {
		return 0x7FFF
	}
	if v < -32768 {
		return 0x8000
	}
	return uint16(int16(int32(v)))
}

// convertALSA32To3Ch16 extracts hardware-synced (mic0=ch0, mic1=ch1, ref=avg(ch6,ch7)) from
// Global L09G's 8-channel S32_LE hw:AMLAUGESOUND,5 capture into 3-channel S16_LE PCM for NLMS AEC.
// micShift=15 and refShift=16 keep mic/ref ratio ~0.41 during pure music (no clipping, no false preDT).
func convertALSA32To3Ch16(raw []byte, micShift, refShift int, dc0, dc1, dcR *dcBlockState) []byte {
	const stride = 8 * 4
	if len(raw) < stride {
		return nil
	}
	frames := len(raw) / stride
	out := make([]byte, frames*6)
	micScale := float64(int64(1) << micShift)
	refScale := float64(int64(1) << refShift)
	for i := 0; i < frames; i++ {
		base := i * stride
		m0 := dc0.step(float64(int32(binary.LittleEndian.Uint32(raw[base : base+4]))))
		m1 := dc1.step(float64(int32(binary.LittleEndian.Uint32(raw[base+4 : base+8]))))
		r6 := float64(int32(binary.LittleEndian.Uint32(raw[base+24 : base+28])))
		r7 := float64(int32(binary.LittleEndian.Uint32(raw[base+28 : base+32])))
		ref := dcR.step((r6 + r7) * 0.5)
		off := i * 6
		binary.LittleEndian.PutUint16(out[off:off+2], clampS16(m0/micScale))
		binary.LittleEndian.PutUint16(out[off+2:off+4], clampS16(m1/micScale))
		binary.LittleEndian.PutUint16(out[off+4:off+6], clampS16(ref/refScale))
	}
	return out
}

func (a *AudioEngine) StartCapture(device string, channels int, onChunk func([]byte)) {
	if channels < 1 {
		channels = 1
	}
	alsaLB5 := a.backend == "alsa" && device == "hw:AMLAUGESOUND,5"
	chunkBytes := 1280 * channels // 40ms @ 16kHz s16le
	if alsaLB5 {
		chunkBytes = 640 * 8 * 4 // 40ms @ 16kHz 8ch S32_LE (clean PDM on ch0/ch1 + TDMOUT_C ref on ch6/ch7)
	}
	go func() {
		var dcY, dcPrev float64
		var dc0, dc1, dcR dcBlockState
		for {
			select {
			case <-a.stopCh:
				return
			default:
			}
			var cmd *exec.Cmd
			binName := "parecord"
			if a.backend == "alsa" {
				binName = "arecord"
				if alsaLB5 {
					cmd = exec.Command("arecord",
						"-D", device,
						"-f", "S32_LE",
						"-r", "16000",
						"-c", "8",
						"-t", "raw",
						"-q",
					)
				} else {
					cmd = exec.Command("arecord",
						"-D", device,
						"-f", "S16_LE",
						"-r", "16000",
						"-c", strconv.Itoa(channels),
						"-t", "raw",
						"-q",
					)
				}
				a.applyALSAEnv(cmd)
			} else {
				args := []string{
					"-d", device,
					"--rate=16000",
					"--channels=" + strconv.Itoa(channels),
					"--format=s16le",
					"--raw",
				}
				if channels == 3 {
					args = append(args, "--channel-map=aux0,aux1,aux2")
				}
				cmd = exec.Command("parecord", args...)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				log.Printf("[audio] %s pipe err: %v (retry 1s)", binName, err)
				time.Sleep(time.Second)
				continue
			}
			if err := cmd.Start(); err != nil {
				log.Printf("[audio] %s start err: %v (retry 1s)", binName, err)
				time.Sleep(time.Second)
				continue
			}
			if alsaLB5 {
				if channels == 3 {
					log.Printf("[audio] %s started (dev=%s S32_LE 8ch->3ch16 mic=ch0,1>>15 ref=ch6,7>>16 16kHz)", binName, device)
				} else {
					log.Printf("[audio] %s started (dev=%s S32_LE 8ch->mono16 shift=13 16kHz)", binName, device)
				}
			} else {
				log.Printf("[audio] %s started (dev=%s ch=%d 16kHz)", binName, device, channels)
			}
			buf := make([]byte, chunkBytes)
			for {
				_, err := io.ReadFull(stdout, buf)
				if err != nil {
					log.Printf("[audio] %s read ended: %v", binName, err)
					break
				}
				if alsaLB5 {
					if channels == 3 {
						onChunk(convertALSA32To3Ch16(buf, 15, 16, &dc0, &dc1, &dcR))
					} else {
						onChunk(convertALSA32ToMono16(buf, 8, 0, 13, &dcY, &dcPrev))
					}
				} else {
					cp := make([]byte, len(buf))
					copy(cp, buf)
					onChunk(cp)
				}
			}
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			select {
			case <-a.stopCh:
				return
			case <-time.After(time.Second):
			}
		}
	}()
}

func (a *AudioEngine) PushVoice(pcm []byte) {
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	chunk := voiceChunk{
		epoch: a.voiceEpoch.Load(),
		pcm:   cp,
	}
	select {
	case <-a.stopCh:
	case a.voiceCh <- chunk:
	}
}

func (a *AudioEngine) ClearVoice() {
	a.voiceEpoch.Add(1)
	for {
		select {
		case <-a.voiceCh:
		default:
			goto drained
		}
	}
drained:
	a.voiceMu.Lock()
	a.voiceStarted = false
	a.voicePrebuf = nil
	if a.voiceStdin != nil {
		_ = a.voiceStdin.Close()
		a.voiceStdin = nil
	}
	if a.voiceCmd != nil && a.voiceCmd.Process != nil {
		_ = a.voiceCmd.Process.Kill()
		_ = a.voiceCmd.Wait()
		a.voiceCmd = nil
	}
	a.voiceMu.Unlock()
}

func (a *AudioEngine) PushMusic(pcm []byte) {
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	select {
	case a.musicCh <- cp:
	default:
		select {
		case <-a.musicCh:
		default:
		}
		select {
		case a.musicCh <- cp:
		default:
		}
	}
}

// PushMusicBlocking applies backpressure instead of dropping PCM chunks when decoding faster than real time.
func (a *AudioEngine) PushMusicBlocking(ctx context.Context, pcm []byte) bool {
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	select {
	case <-ctx.Done():
		return false
	case <-a.stopCh:
		return false
	case a.musicCh <- cp:
		return true
	}
}

func (a *AudioEngine) ClearMusic() {
	for {
		select {
		case <-a.musicCh:
		default:
			goto drained
		}
	}
drained:
	a.musicMu.Lock()
	if a.musicStdin != nil {
		_ = a.musicStdin.Close()
		a.musicStdin = nil
	}
	if a.musicCmd != nil && a.musicCmd.Process != nil {
		_ = a.musicCmd.Process.Kill()
		_ = a.musicCmd.Wait()
		a.musicCmd = nil
	}
	a.musicMu.Unlock()
}

func (a *AudioEngine) ensureVoicePacat() (io.WriteCloser, error) {
	a.voiceMu.Lock()
	defer a.voiceMu.Unlock()
	if a.voiceStdin != nil {
		return a.voiceStdin, nil
	}
	var cmd *exec.Cmd
	if a.backend == "alsa" {
		cmd = exec.Command("aplay", "-D", "taktmix", "-f", "S16_LE", "-r", "24000", "-c", "1", "-t", "raw", "-q")
		a.applyALSAEnv(cmd)
	} else {
		cmd = exec.Command("pacat", "--playback", "--device=master", "--rate=24000", "--channels=1", "--format=s16le", "--latency-msec=120")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	a.voiceCmd = cmd
	a.voiceStdin = stdin
	return stdin, nil
}

func (a *AudioEngine) writeVoiceChunk(chunk voiceChunk) {
	if chunk.epoch != a.voiceEpoch.Load() {
		return
	}
	now := time.Now()
	a.voiceMu.Lock()
	if a.voiceStarted && !a.voiceLastAt.IsZero() && now.Sub(a.voiceLastAt) > 300*time.Millisecond {
		a.voiceStarted = false
		a.voicePrebuf = nil
	}
	a.voiceLastAt = now
	if !a.voiceStarted {
		a.voicePrebuf = append(a.voicePrebuf, chunk.pcm...)
		if len(a.voicePrebuf) < voicePrebufBytes {
			a.voiceMu.Unlock()
			return
		}
		toWrite := a.voicePrebuf
		a.voicePrebuf = nil
		a.voiceStarted = true
		a.voiceMu.Unlock()
		a.writeVoiceRaw(chunk.epoch, toWrite)
		return
	}
	a.voiceMu.Unlock()
	a.writeVoiceRaw(chunk.epoch, chunk.pcm)
}

func alsaVolumeGain(pct int) float64 {
	if pct <= 5 {
		return 0.005
	}
	if pct >= 100 {
		return 1.0
	}
	return math.Pow(float64(pct)/100.0, 1.8)
}

func scalePCM16(pcm []byte, gain float64) []byte {
	if gain >= 0.999 || len(pcm) < 2 {
		return pcm
	}
	out := make([]byte, len(pcm))
	n := len(pcm) - (len(pcm) % 2)
	for i := 0; i < n; i += 2 {
		s := int32(float64(int16(binary.LittleEndian.Uint16(pcm[i:i+2]))) * gain)
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(int16(s)))
	}
	return out
}

func (a *AudioEngine) writeVoiceRaw(epoch uint64, pcm []byte) {
	if epoch != a.voiceEpoch.Load() {
		return
	}
	if a.backend == "alsa" {
		pcm = scalePCM16(pcm, alsaVolumeGain(a.Volume()))
	}
	w, err := a.ensureVoicePacat()
	if err != nil {
		log.Printf("[audio] voice pacat start err: %v", err)
		return
	}
	if _, err := w.Write(pcm); err != nil {
		log.Printf("[audio] voice write err: %v", err)
		a.ClearVoice()
	}
}

func (a *AudioEngine) voiceLoop() {
	for {
		select {
		case <-a.stopCh:
			a.ClearVoice()
			return
		case chunk := <-a.voiceCh:
			a.writeVoiceChunk(chunk)
		case <-time.After(150 * time.Millisecond):
			a.voiceMu.Lock()
			if !a.voiceStarted && len(a.voicePrebuf) > 0 && time.Since(a.voiceLastAt) > 150*time.Millisecond {
				toWrite := a.voicePrebuf
				a.voicePrebuf = nil
				a.voiceStarted = true
				a.voiceMu.Unlock()
				a.writeVoiceRaw(a.voiceEpoch.Load(), toWrite)
			} else {
				a.voiceMu.Unlock()
			}
		}
	}
}

func (a *AudioEngine) ensureMusicPacat() (io.WriteCloser, error) {
	a.musicMu.Lock()
	defer a.musicMu.Unlock()
	if a.musicStdin != nil {
		return a.musicStdin, nil
	}
	var cmd *exec.Cmd
	if a.backend == "alsa" {
		cmd = exec.Command("aplay", "-D", "taktmix", "-f", "S16_LE", "-r", "48000", "-c", "2", "-t", "raw", "-q")
		a.applyALSAEnv(cmd)
	} else {
		cmd = exec.Command("pacat", "--playback", "--device=master", "--rate=48000", "--channels=2", "--format=s16le", "--latency-msec=250")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	a.musicCmd = cmd
	a.musicStdin = stdin
	return stdin, nil
}

func (a *AudioEngine) applyDucking(pcm []byte) []byte {
	a.musicMu.Lock()
	cur := a.curGain
	target := a.targetGain
	a.musicMu.Unlock()

	volGain := 1.0
	if a.backend == "alsa" {
		volGain = alsaVolumeGain(a.Volume())
	}
	if cur == 1.0 && target == 1.0 && volGain >= 0.999 {
		return pcm
	}
	step := 1.0 / float64(musicDuckSamples)
	out := make([]byte, len(pcm))
	n := len(pcm) - (len(pcm) % 4)
	for i := 0; i < n; i += 4 {
		if cur < target {
			cur += step
			if cur > target {
				cur = target
			}
		} else if cur > target {
			cur -= step
			if cur < target {
				cur = target
			}
		}
		eff := cur * volGain
		l := int16(binary.LittleEndian.Uint16(pcm[i : i+2]))
		r := int16(binary.LittleEndian.Uint16(pcm[i+2 : i+4]))
		ls := int32(float64(l) * eff)
		rs := int32(float64(r) * eff)
		if ls > 32767 {
			ls = 32767
		} else if ls < -32768 {
			ls = -32768
		}
		if rs > 32767 {
			rs = 32767
		} else if rs < -32768 {
			rs = -32768
		}
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(int16(ls)))
		binary.LittleEndian.PutUint16(out[i+2:i+4], uint16(int16(rs)))
	}

	a.musicMu.Lock()
	a.curGain = cur
	a.musicMu.Unlock()
	return out
}

func (a *AudioEngine) musicLoop() {
	for {
		select {
		case <-a.stopCh:
			a.ClearMusic()
			return
		case pcm := <-a.musicCh:
			scaled := a.applyDucking(pcm)
			w, err := a.ensureMusicPacat()
			if err != nil {
				log.Printf("[audio] music pacat start err: %v", err)
				continue
			}
			if _, err := w.Write(scaled); err != nil {
				log.Printf("[audio] music write err: %v", err)
				a.ClearMusic()
			}
		}
	}
}

// buildTickPCM creates a pleasant soft sine beep (920Hz up / 680Hz down, 35ms, Hann envelope)
// padded to 220ms @ 24kHz 1ch s16le so it immediately flushes voicePrebufBytes (9600 bytes).
func buildTickPCM(up bool) []byte {
	const sampleRate = 24000
	const totalSamples = sampleRate * 220 / 1000
	const toneSamples = sampleRate * 35 / 1000
	freq := 680.0
	if up {
		freq = 920.0
	}
	buf := make([]byte, totalSamples*2)
	for i := 0; i < toneSamples; i++ {
		u := float64(i) / float64(toneSamples)
		env := 0.5 * (1.0 - math.Cos(2.0*math.Pi*u))
		v := 0.11 * env * math.Sin(2.0*math.Pi*freq*float64(i)/sampleRate)
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(int16(v*32767.0)))
	}
	return buf
}

// buildLimitTickPCM creates a soft double sine beep (520Hz) for volume min/max limits.
func buildLimitTickPCM() []byte {
	const sampleRate = 24000
	const totalSamples = sampleRate * 220 / 1000
	const pulseSamples = sampleRate * 26 / 1000
	const gapSamples = sampleRate * 45 / 1000
	buf := make([]byte, totalSamples*2)
	for _, offset := range []int{0, pulseSamples + gapSamples} {
		for i := 0; i < pulseSamples; i++ {
			u := float64(i) / float64(pulseSamples)
			env := 0.5 * (1.0 - math.Cos(2.0*math.Pi*u))
			v := 0.11 * env * math.Sin(2.0*math.Pi*520.0*float64(i)/sampleRate)
			idx := (offset + i) * 2
			binary.LittleEndian.PutUint16(buf[idx:idx+2], uint16(int16(v*32767.0)))
		}
	}
	return buf
}

// PlayTick plays a soft confirmation click for volume +/- buttons.
func (a *AudioEngine) PlayTick(up bool) {
	a.PushVoice(buildTickPCM(up))
}

// PlayLimitTick plays a soft double-knock when hitting min (5%) or max (95%) volume.
func (a *AudioEngine) PlayLimitTick() {
	a.PushVoice(buildLimitTickPCM())
}

func (a *AudioEngine) Close() {
	close(a.stopCh)
	a.ClearVoice()
	a.ClearMusic()
}
