package main

import (
	"encoding/binary"
	"math"
	"sync"
)

// AECStats reports per-chunk acoustic echo cancellation telemetry.
type AECStats struct {
	MicRMS     float64
	RefRMS     float64
	OutRMS     float64
	ERLEdB     float64
	DoubleTalk bool
}

// EchoCanceller is a lightweight pure-Go Normalized LMS (NLMS) acoustic echo canceller
// designed for Xiaomi AS09A 3-channel hardware-synced capture (mic1, mic2, loopback_ref @ 16 kHz s16le).
// It runs universally before BOTH wake-word/STT and Gemini Live, working with every AI provider.
type EchoCanceller struct {
	mu          sync.Mutex
	delaySamples int
	taps        int
	muStep      float64
	eps         float64

	delayBuf []float64
	delayIdx int
	hist     []float64
	histIdx  int
	weights  []float64
	dcPrevX  float64
	dcPrevY  float64
}

// NewEchoCanceller creates an NLMS AEC tuned for 16 kHz s16le audio.
// delaySamples defaults to 640 (40 ms, matching AS09A's measured acoustic path).
// taps defaults to 256 (16 ms adaptive tail) — fast enough for Amlogic A113X CPU.
func NewEchoCanceller(delaySamples, taps int) *EchoCanceller {
	if delaySamples < 0 {
		delaySamples = 0
	}
	if taps <= 0 {
		taps = 256
	}
	return &EchoCanceller{
		delaySamples: delaySamples,
		taps:         taps,
		muStep:       0.28,
		eps:          3e-3,
		delayBuf:     make([]float64, delaySamples+1),
		hist:         make([]float64, taps),
		weights:      make([]float64, taps),
	}
}

// Reset clears adaptive filter weights and delay line.
func (e *EchoCanceller) Reset() {
	e.mu.Lock()
	clear(e.delayBuf)
	clear(e.hist)
	clear(e.weights)
	e.delayIdx = 0
	e.histIdx = 0
	e.dcPrevX = 0
	e.dcPrevY = 0
	e.mu.Unlock()
}

// AmplifyPCM16 scales s16le mono PCM by gain with hard clamping to [-32768, 32767].
func AmplifyPCM16(pcm []byte, gain float64) []byte {
	if len(pcm) < 2 || gain == 1.0 {
		return pcm
	}
	out := make([]byte, len(pcm))
	n := len(pcm) / 2
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:i*2+2]))) * gain
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(int16(s)))
	}
	return out
}

// Process3Ch processes interleaved 3-channel 16 kHz s16le PCM (mic1, mic2, loopback_ref)
// and returns echo-cancelled mono 16 kHz s16le PCM plus telemetry.
func (e *EchoCanceller) Process3Ch(pcm3ch []byte) ([]byte, AECStats) {
	frames := len(pcm3ch) / 6
	if frames == 0 {
		return nil, AECStats{}
	}
	micArr := make([]float64, frames)
	refArr := make([]float64, frames)
	var micSq float64

	e.mu.Lock()
	dcPrevX := e.dcPrevX
	dcPrevY := e.dcPrevY
	for i := 0; i < frames; i++ {
		off := i * 6
		m0 := float64(int16(binary.LittleEndian.Uint16(pcm3ch[off : off+2])))
		m1 := float64(int16(binary.LittleEndian.Uint16(pcm3ch[off+2 : off+4])))
		ref := float64(int16(binary.LittleEndian.Uint16(pcm3ch[off+4 : off+6])))
		rawMic := (m0 + m1) * 0.5
		// 1-pole DC blocker before RMS and NLMS.
		mic := rawMic - dcPrevX + 0.995*dcPrevY
		dcPrevX = rawMic
		dcPrevY = mic
		micArr[i] = mic
		refArr[i] = ref
		micSq += mic * mic
	}
	e.dcPrevX = dcPrevX
	e.dcPrevY = dcPrevY

	// Extract delayed reference samples first so refRMS matches the acoustic path.
	dlen := len(e.delayBuf)
	dRefArr := make([]float64, frames)
	var refSq float64
	dIdx := e.delayIdx
	for i := 0; i < frames; i++ {
		var dRef float64
		if dlen <= 1 {
			dRef = refArr[i]
		} else {
			e.delayBuf[dIdx] = refArr[i]
			dIdx++
			if dIdx >= dlen {
				dIdx = 0
			}
			dRef = e.delayBuf[dIdx]
		}
		dRefArr[i] = dRef
		refSq += dRef * dRef
	}
	e.delayIdx = dIdx

	micRMS := math.Sqrt(micSq / float64(frames))
	refRMS := math.Sqrt(refSq / float64(frames))

	// Pre-NLMS double-talk heuristic: freeze adaptation only when near-end speech clearly
	// exceeds high-volume speaker coupling (Global L09G at 67% reaches mic/ref ~ 1.25).
	preDT := refRMS >= 120 && micRMS > 260 && micRMS > refRMS*1.45
	adapt := refRMS >= 80 && !preDT

	taps := e.taps
	hist := e.hist
	w := e.weights
	hIdx := e.histIdx

	out := make([]byte, frames*2)
	var errSq float64
	for i := 0; i < frames; i++ {
		// Scale to [-1, 1] for numerically stable NLMS.
		x := dRefArr[i] / 32768.0
		d := micArr[i] / 32768.0

		hist[hIdx] = x
		var y, norm float64
		idx := hIdx
		for k := 0; k < taps; k++ {
			xk := hist[idx]
			y += w[k] * xk
			norm += xk * xk
			idx--
			if idx < 0 {
				idx = taps - 1
			}
		}
		errVal := d - y
		if adapt {
			step := e.muStep * errVal / (norm + e.eps)
			idx = hIdx
			for k := 0; k < taps; k++ {
				w[k] = w[k]*0.9999 + step*hist[idx]
				idx--
				if idx < 0 {
					idx = taps - 1
				}
			}
		}
		hIdx++
		if hIdx >= taps {
			hIdx = 0
		}

		sample := errVal * 32768.0
		if sample > 32767 {
			sample = 32767
		} else if sample < -32768 {
			sample = -32768
		}
		errSq += sample * sample
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(int16(sample)))
	}
	e.histIdx = hIdx

	outRMS := math.Sqrt(errSq / float64(frames))
	// Divergence guard: if NLMS temporarily overshoots above mic input on a transient,
	// damp weights and output raw mic so false spikes never trigger barge-in stutter.
	if refRMS >= 80 && !preDT && outRMS > micRMS*1.25 && outRMS > 180 {
		for k := 0; k < taps; k++ {
			w[k] *= 0.5
		}
		var rawSq float64
		for i := 0; i < frames; i++ {
			s := micArr[i]
			if s > 32767 {
				s = 32767
			} else if s < -32768 {
				s = -32768
			}
			rawSq += s * s
			binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(int16(s)))
		}
		outRMS = math.Sqrt(rawSq / float64(frames))
	}
	e.mu.Unlock()
	erle := 0.0
	if micRMS > 1 && refRMS >= 80 && !preDT {
		denom := outRMS
		if denom < 0.5 {
			denom = 0.5
		}
		erle = 20.0 * math.Log10(micRMS/denom)
	}
	// Double-talk is only meaningful when the loudspeaker is actually active (refRMS >= 120).
	doubleTalk := refRMS >= 120 && (preDT || (outRMS > 140 && outRMS > refRMS*0.10))
	return out, AECStats{
		MicRMS:     micRMS,
		RefRMS:     refRMS,
		OutRMS:     outRMS,
		ERLEdB:     erle,
		DoubleTalk: doubleTalk,
	}
}
