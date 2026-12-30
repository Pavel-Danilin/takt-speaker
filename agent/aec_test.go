package main

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestEchoCancellerReducesDelayedEcho(t *testing.T) {
	const delay = 40 // synthetic 40-sample acoustic delay
	aec := NewEchoCanceller(delay, 64)

	// Build 1.5s of pseudo-noise far-end reference + delayed attenuated echo + small room reflection.
	const frames = 640
	var seed uint32 = 123456789
	nextNoise := func() float64 {
		seed = seed*1664525 + 1013904223
		return (float64(int32(seed>>8)&0xFFFF)/32768.0 - 1.0) * 12000.0
	}

	refHist := make([]float64, 4096)
	pos := 0
	var lastStats AECStats
	for blk := 0; blk < 35; blk++ {
		pcm := make([]byte, frames*6)
		for i := 0; i < frames; i++ {
			ref := nextNoise()
			refHist[pos] = ref
			d1 := refHist[(pos-delay+len(refHist))%len(refHist)]
			d2 := refHist[(pos-delay-5+len(refHist))%len(refHist)]
			echo := d1*0.6 + d2*0.2
			pos = (pos + 1) % len(refHist)

			binary.LittleEndian.PutUint16(pcm[i*6:i*6+2], uint16(int16(echo)))
			binary.LittleEndian.PutUint16(pcm[i*6+2:i*6+4], uint16(int16(echo)))
			binary.LittleEndian.PutUint16(pcm[i*6+4:i*6+6], uint16(int16(ref)))
		}
		_, lastStats = aec.Process3Ch(pcm)
	}
	if lastStats.ERLEdB < 15.0 {
		t.Fatalf("expected ERLE >= 15 dB, got %.2f dB (mic=%.0f ref=%.0f out=%.0f)", lastStats.ERLEdB, lastStats.MicRMS, lastStats.RefRMS, lastStats.OutRMS)
	}
}

func TestEchoCancellerPreservesDoubleTalk(t *testing.T) {
	aec := NewEchoCanceller(16, 64)
	const frames = 640
	pcm := make([]byte, frames*6)
	for i := 0; i < frames; i++ {
		ref := math.Sin(float64(i)*0.1) * 500.0
		user := math.Sin(float64(i)*0.27) * 5000.0
		binary.LittleEndian.PutUint16(pcm[i*6:i*6+2], uint16(int16(user+ref*0.2)))
		binary.LittleEndian.PutUint16(pcm[i*6+2:i*6+4], uint16(int16(user+ref*0.2)))
		binary.LittleEndian.PutUint16(pcm[i*6+4:i*6+6], uint16(int16(ref)))
	}
	_, st := aec.Process3Ch(pcm)
	if !st.DoubleTalk {
		t.Fatalf("expected double-talk detection, got stats=%+v", st)
	}
	if st.OutRMS < 2000 {
		t.Fatalf("expected user speech preserved (OutRMS >= 2000), got %.1f", st.OutRMS)
	}
}

func TestEchoCancellerDetectsRealHardwareDoubleTalk(t *testing.T) {
	const delay = 40
	aec := NewEchoCanceller(delay, 64)
	const frames = 640
	var seed uint32 = 987654321
	nextNoise := func() float64 {
		seed = seed*1664525 + 1013904223
		return (float64(int32(seed>>8)&0xFFFF)/32768.0 - 1.0) * 8660.0 // RMS ~ 5000
	}

	refHist := make([]float64, 4096)
	pos := 0
	// Converge on pure echo matching Xiaomi L09G coupling (mic ≈ 0.10 * ref).
	for blk := 0; blk < 30; blk++ {
		pcm := make([]byte, frames*6)
		for i := 0; i < frames; i++ {
			ref := nextNoise()
			refHist[pos] = ref
			echo := refHist[(pos-delay+len(refHist))%len(refHist)] * 0.10
			pos = (pos + 1) % len(refHist)
			binary.LittleEndian.PutUint16(pcm[i*6:i*6+2], uint16(int16(echo)))
			binary.LittleEndian.PutUint16(pcm[i*6+2:i*6+4], uint16(int16(echo)))
			binary.LittleEndian.PutUint16(pcm[i*6+4:i*6+6], uint16(int16(ref)))
		}
		aec.Process3Ch(pcm)
	}

	// Inject near-end user speech with RMS ~ 650 (peak ~ 920) over loud playback (ref RMS ~ 5000).
	pcm := make([]byte, frames*6)
	for i := 0; i < frames; i++ {
		ref := nextNoise()
		refHist[pos] = ref
		echo := refHist[(pos-delay+len(refHist))%len(refHist)] * 0.10
		pos = (pos + 1) % len(refHist)
		user := math.Sin(float64(i)*0.27) * 920.0
		binary.LittleEndian.PutUint16(pcm[i*6:i*6+2], uint16(int16(echo+user)))
		binary.LittleEndian.PutUint16(pcm[i*6+2:i*6+4], uint16(int16(echo+user)))
		binary.LittleEndian.PutUint16(pcm[i*6+4:i*6+6], uint16(int16(ref)))
	}
	_, st := aec.Process3Ch(pcm)
	if !st.DoubleTalk {
		t.Fatalf("expected hardware double-talk detection, got stats=%+v", st)
	}
	if st.OutRMS < 400 {
		t.Fatalf("expected user speech preserved (OutRMS >= 400), got %.1f (stats=%+v)", st.OutRMS, st)
	}
}

func TestEchoCancellerNoDoubleTalkInSilence(t *testing.T) {
	aec := NewEchoCanceller(16, 64)
	const frames = 640
	pcm := make([]byte, frames*6)
	for i := 0; i < frames; i++ {
		user := math.Sin(float64(i)*0.27) * 400.0
		binary.LittleEndian.PutUint16(pcm[i*6:i*6+2], uint16(int16(user)))
		binary.LittleEndian.PutUint16(pcm[i*6+2:i*6+4], uint16(int16(user)))
		binary.LittleEndian.PutUint16(pcm[i*6+4:i*6+6], 0)
	}
	_, st := aec.Process3Ch(pcm)
	if st.DoubleTalk {
		t.Fatalf("expected DoubleTalk=false when ref=0, got stats=%+v", st)
	}
	if st.OutRMS < 200 {
		t.Fatalf("expected speech preserved in silence, got OutRMS=%.1f", st.OutRMS)
	}
}

func TestAmplifyPCM16(t *testing.T) {
	in := make([]byte, 4)
	s0, s1 := int16(250), int16(-5000)
	binary.LittleEndian.PutUint16(in[0:2], uint16(s0))
	binary.LittleEndian.PutUint16(in[2:4], uint16(s1))
	out := AmplifyPCM16(in, 10.0)
	got0 := int16(binary.LittleEndian.Uint16(out[0:2]))
	got1 := int16(binary.LittleEndian.Uint16(out[2:4]))
	if got0 != 2500 || got1 != -32768 {
		t.Fatalf("AmplifyPCM16 got (%d, %d), want (2500, -32768)", got0, got1)
	}
}

func TestConvertALSA32To3Ch16AndGlobalAEC(t *testing.T) {
	// Simulate Global L09G hw:AMLAUGESOUND,5 8ch S32_LE capture:
	// ch0/ch1 = delayed echo + DC offset; ch2..ch5 = -1; ch6/ch7 = speaker ref.
	const delay = 50
	const frames = 640
	aec := NewEchoCanceller(32, 512)
	var dc0, dc1, dcR dcBlockState
	var seed uint32 = 424242
	nextNoise := func() float64 {
		seed = seed*1664525 + 1013904223
		return (float64(int32(seed>>8)&0xFFFF)/32768.0 - 1.0)
	}
	refHist := make([]float64, 4096)
	pos := 0
	var lastStats AECStats
	for blk := 0; blk < 25; blk++ {
		raw := make([]byte, frames*8*4)
		for i := 0; i < frames; i++ {
			ref := nextNoise() * 3.0e8 // ~4500 after >>16
			refHist[pos] = ref
			echo := refHist[(pos-delay+len(refHist))%len(refHist)] * 0.22 // ~2000 after >>15
			pos = (pos + 1) % len(refHist)

			base := i * 32
			binary.LittleEndian.PutUint32(raw[base:base+4], uint32(int32(echo+1.5e7)))
			binary.LittleEndian.PutUint32(raw[base+4:base+8], uint32(int32(echo-1.2e7)))
			for c := 2; c <= 5; c++ {
				binary.LittleEndian.PutUint32(raw[base+c*4:base+c*4+4], 0xFFFFFFFF)
			}
			binary.LittleEndian.PutUint32(raw[base+24:base+28], uint32(int32(ref)))
			binary.LittleEndian.PutUint32(raw[base+28:base+32], uint32(int32(ref)))
		}
		pcm3 := convertALSA32To3Ch16(raw, 15, 16, &dc0, &dc1, &dcR)
		_, lastStats = aec.Process3Ch(pcm3)
	}
	if lastStats.ERLEdB < 15.0 {
		t.Fatalf("Global L09G 8ch->3ch AEC ERLE = %.2f dB, want >= 15 dB (stats=%+v)", lastStats.ERLEdB, lastStats)
	}
}
