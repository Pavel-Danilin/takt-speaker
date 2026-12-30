package main

import (
	"bytes"
	"embed"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"sync"

	"github.com/hajimehoshi/go-mp3"
)

//go:embed phrases/*.mp3
var phrasesFS embed.FS

var phrasePCMCache sync.Map // name -> []byte (24kHz mono s16le)

// decodePhrasePCM24k reads an embedded MP3 phrase, converts go-mp3 stereo output
// to 24kHz mono s16le, pads silence up to voicePrebufBytes + 120ms tail, and caches it.
func decodePhrasePCM24k(name string) ([]byte, error) {
	if cached, ok := phrasePCMCache.Load(name); ok {
		return cached.([]byte), nil
	}
	raw, err := phrasesFS.ReadFile("phrases/" + name + ".mp3")
	if err != nil {
		return nil, fmt.Errorf("phrase %q not found: %w", name, err)
	}
	dec, err := mp3.NewDecoder(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("phrase %q mp3 init: %w", name, err)
	}
	stereo, err := io.ReadAll(dec)
	if err != nil {
		return nil, fmt.Errorf("phrase %q mp3 decode: %w", name, err)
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
	// 120ms tail @ 24kHz mono s16le (5760 bytes), and at least voicePrebufBytes so it flushes immediately
	tailBytes := 24000 * 120 / 1000 * 2
	mono = append(mono, make([]byte, tailBytes)...)
	if len(mono) < voicePrebufBytes {
		mono = append(mono, make([]byte, voicePrebufBytes-len(mono))...)
	}
	phrasePCMCache.Store(name, mono)
	return mono, nil
}

func resampleMonoTo24k(in []byte, srcRate int) []byte {
	if srcRate == 24000 || srcRate <= 0 {
		return in
	}
	inSamples := len(in) / 2
	if inSamples == 0 {
		return nil
	}
	outSamples := int(float64(inSamples) * 24000.0 / float64(srcRate))
	if outSamples <= 0 {
		return nil
	}
	out := make([]byte, outSamples*2)
	ratio := float64(srcRate) / 24000.0
	for i := 0; i < outSamples; i++ {
		pos := float64(i) * ratio
		idx := int(pos)
		if idx >= inSamples-1 {
			copy(out[i*2:i*2+2], in[(inSamples-1)*2:(inSamples-1)*2+2])
			continue
		}
		frac := pos - float64(idx)
		s0 := float64(int16(binary.LittleEndian.Uint16(in[idx*2 : idx*2+2])))
		s1 := float64(int16(binary.LittleEndian.Uint16(in[(idx+1)*2 : (idx+1)*2+2])))
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(int16(s0+(s1-s0)*frac)))
	}
	return out
}

// PlayPhrase plays a local embedded voice confirmation without internet or LLM (0 RUB).
func PlayPhrase(audio *AudioEngine, name string) bool {
	if audio == nil {
		return false
	}
	pcm, err := decodePhrasePCM24k(name)
	if err != nil {
		log.Printf("[phrases] play %q err: %v", name, err)
		return false
	}
	audio.PushVoice(pcm)
	return true
}
