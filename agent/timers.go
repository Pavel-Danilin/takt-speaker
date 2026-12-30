package main

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// LocalTimer runs purely on the AS09A board (0 RUB waiting, works offline).
type LocalTimer struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	FireAt     int64  `json:"fire_at"`
	Duration   int    `json:"duration_sec"`
	Kind       string `json:"kind,omitempty"` // timer | alarm
	MusicQuery string `json:"music_query,omitempty"`
}

// TimerView is the API representation including remaining_sec.
type TimerView struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	FireAt       int64  `json:"fire_at"`
	DurationSec  int    `json:"duration_sec"`
	RemainingSec int64  `json:"remaining_sec"`
	Kind         string `json:"kind,omitempty"`
	MusicQuery   string `json:"music_query,omitempty"`
}

type TimerManager struct {
	mu     sync.Mutex
	path   string
	timers []LocalTimer
	onFire func(LocalTimer)
	stopCh chan struct{}
	nowFn  func() time.Time
}

func NewTimerManager(path string, onFire func(LocalTimer)) *TimerManager {
	m := &TimerManager{
		path:   path,
		onFire: onFire,
		stopCh: make(chan struct{}),
		nowFn:  time.Now,
	}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			var loaded []LocalTimer
			if json.Unmarshal(data, &loaded) == nil {
				now := m.nowFn().Unix()
				for _, t := range loaded {
					if t.FireAt > now {
						m.timers = append(m.timers, t)
					}
				}
			}
		}
	}
	return m
}

func (m *TimerManager) Start() {
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopCh:
				return
			case <-ticker.C:
				m.checkDue()
			}
		}
	}()
}

func (m *TimerManager) Close() {
	select {
	case <-m.stopCh:
	default:
		close(m.stopCh)
	}
}

func (m *TimerManager) checkDue() {
	now := m.nowFn().Unix()
	var fired []LocalTimer
	m.mu.Lock()
	var keep []LocalTimer
	for _, t := range m.timers {
		if t.FireAt <= now {
			fired = append(fired, t)
		} else {
			keep = append(keep, t)
		}
	}
	if len(fired) > 0 {
		m.timers = keep
		_ = m.saveLocked()
	}
	m.mu.Unlock()

	for _, t := range fired {
		if m.onFire != nil {
			m.onFire(t)
		}
	}
}

func (m *TimerManager) Add(label string, durationSec int) (TimerView, error) {
	if durationSec < 5 || durationSec > 86400 {
		return TimerView{}, errors.New("длительность должна быть от 5 до 86400 секунд")
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "Таймер"
	}
	if len([]rune(label)) > 60 {
		label = string([]rune(label)[:60])
	}
	idBytes := make([]byte, 4)
	_, _ = rand.Read(idBytes)
	now := m.nowFn().Unix()
	t := LocalTimer{
		ID:       hex.EncodeToString(idBytes),
		Label:    label,
		FireAt:   now + int64(durationSec),
		Duration: durationSec,
	}
	m.mu.Lock()
	m.timers = append(m.timers, t)
	_ = m.saveLocked()
	m.mu.Unlock()
	return TimerView{
		ID:           t.ID,
		Label:        t.Label,
		FireAt:       t.FireAt,
		DurationSec:  t.Duration,
		RemainingSec: int64(durationSec),
		Kind:         "timer",
	}, nil
}

// AddAlarm schedules a local alarm at HH:MM (today if future, else tomorrow) with optional music/radio query.
func (m *TimerManager) AddAlarm(hour, minute int, label, musicQuery string) (TimerView, error) {
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return TimerView{}, errors.New("некорректное время будильника")
	}
	now := m.nowFn()
	fire := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if !fire.After(now) {
		fire = fire.Add(24 * time.Hour)
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "Будильник"
	}
	idBytes := make([]byte, 4)
	_, _ = rand.Read(idBytes)
	dur := int(fire.Sub(now).Seconds())
	t := LocalTimer{
		ID:         hex.EncodeToString(idBytes),
		Label:      label,
		FireAt:     fire.Unix(),
		Duration:   dur,
		Kind:       "alarm",
		MusicQuery: strings.TrimSpace(musicQuery),
	}
	m.mu.Lock()
	// Deduplicate alarms at the exact same HH:MM
	var keep []LocalTimer
	for _, cur := range m.timers {
		if cur.Kind == "alarm" && cur.FireAt == t.FireAt {
			continue
		}
		keep = append(keep, cur)
	}
	m.timers = append(keep, t)
	_ = m.saveLocked()
	m.mu.Unlock()
	return TimerView{
		ID:           t.ID,
		Label:        t.Label,
		FireAt:       t.FireAt,
		DurationSec:  t.Duration,
		RemainingSec: int64(dur),
		Kind:         "alarm",
		MusicQuery:   t.MusicQuery,
	}, nil
}

func (m *TimerManager) CancelByLabel(label string) int {
	q := strings.ToLower(strings.TrimSpace(label))
	m.mu.Lock()
	defer m.mu.Unlock()
	if q == "" {
		n := len(m.timers)
		m.timers = nil
		_ = m.saveLocked()
		return n
	}
	var keep []LocalTimer
	removed := 0
	for _, t := range m.timers {
		if strings.Contains(strings.ToLower(t.Label), q) {
			removed++
			continue
		}
		keep = append(keep, t)
	}
	if removed > 0 {
		m.timers = keep
		_ = m.saveLocked()
	}
	return removed
}

func (m *TimerManager) Delete(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, t := range m.timers {
		if t.ID == id {
			m.timers = append(m.timers[:i], m.timers[i+1:]...)
			_ = m.saveLocked()
			return true
		}
	}
	return false
}

func (m *TimerManager) List() []TimerView {
	now := m.nowFn().Unix()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]TimerView, 0, len(m.timers))
	for _, t := range m.timers {
		rem := t.FireAt - now
		if rem < 0 {
			rem = 0
		}
		out = append(out, TimerView{
			ID:           t.ID,
			Label:        t.Label,
			FireAt:       t.FireAt,
			DurationSec:  t.Duration,
			RemainingSec: rem,
			Kind:         t.Kind,
			MusicQuery:   t.MusicQuery,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FireAt < out[j].FireAt })
	return out
}

func (m *TimerManager) saveLocked() error {
	if m.path == "" {
		return nil
	}
	return atomicWriteJSON(m.path, m.timers, 0o600)
}

// buildTimerChimePCM synthesizes a gentle A-major triad chime (24kHz mono s16le).
func buildTimerChimePCM() []byte {
	const sampleRate = 24000
	notes := []float64{440.0, 554.37, 659.25}
	noteSamples := int(sampleRate * 0.22)
	gapSamples := int(sampleRate * 0.04)
	total := len(notes)*(noteSamples+gapSamples) + int(sampleRate*0.18)
	buf := make([]byte, total*2)
	idx := 0
	for _, freq := range notes {
		for i := 0; i < noteSamples; i++ {
			t := float64(i) / sampleRate
			env := math.Min(1, t/0.015) * math.Exp(-t*5.5)
			val := int16(math.Sin(2*math.Pi*freq*t) * env * 12000)
			binary.LittleEndian.PutUint16(buf[idx*2:idx*2+2], uint16(val))
			idx++
		}
		idx += gapSamples
	}
	return buf
}
