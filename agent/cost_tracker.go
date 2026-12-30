package main

import (
	"bufio"
	"encoding/json"
	"os"
	"sort"
	"sync"
	"time"
)

// Gemini Live API Paid Tier pricing (USD per 1M tokens)
const (
	priceGeminiAudioInPerM  = 3.0
	priceGeminiTextInPerM   = 0.5
	priceGeminiAudioOutPerM = 12.0
	priceGeminiTextOutPerM  = 2.0
	defaultUSDRUBRate       = 95.0
)

type CostEntry struct {
	TS           string  `json:"ts"`
	Provider     string  `json:"provider"`
	Model        string  `json:"model"`
	PromptTokens int     `json:"prompt_tokens"`
	OutputTokens int     `json:"output_tokens"`
	InAudioTok   int     `json:"in_audio_tokens"`
	InTextTok    int     `json:"in_text_tokens"`
	OutAudioTok  int     `json:"out_audio_tokens"`
	OutTextTok   int     `json:"out_text_tokens"`
	USD          float64 `json:"usd"`
	RUB          float64 `json:"rub"`
	LatencyMS    int64   `json:"latency_ms,omitempty"`
	Note         string  `json:"note,omitempty"`
}

type ModelCostSummary struct {
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	Dialogs   int     `json:"dialogs"`
	TotalSec  float64 `json:"total_sec"`
	TotalRUB  float64 `json:"total_rub"`
	AvgRUB    float64 `json:"avg_rub"`
	RUBPerMin float64 `json:"rub_per_min"`
}

type CostStats struct {
	Dialogs     int                `json:"dialogs"`
	TotalSec    float64            `json:"total_sec"`
	TotalUSD    float64            `json:"total_usd"`
	TotalRUB    float64            `json:"total_rub"`
	AvgRUB      float64            `json:"avg_rub"`
	ByModel     []ModelCostSummary `json:"by_model"`
	LastDialogs []CostEntry        `json:"last_dialogs"`
}

// CostTracker logs per-dialog costs to RAM (/tmp/takt_costs.jsonl) to avoid flash wear.
type CostTracker struct {
	mu      sync.Mutex
	logPath string
	rubRate float64
	entries []CostEntry
	byModel map[string]*ModelCostSummary
	totSec  float64
	totUSD  float64
	totRUB  float64
	dialogs int
}

func NewCostTracker(logPath string, rubRate float64) *CostTracker {
	if rubRate <= 0 {
		rubRate = defaultUSDRUBRate
	}
	c := &CostTracker{
		logPath: logPath,
		rubRate: rubRate,
		entries: make([]CostEntry, 0, 20),
		byModel: make(map[string]*ModelCostSummary),
	}
	if logPath != "" {
		c.loadExistingLocked()
	}
	return c
}

func (c *CostTracker) addLocked(e CostEntry) {
	c.dialogs++
	c.totUSD += e.USD
	c.totRUB += e.RUB
	sec := float64(e.LatencyMS) / 1000.0
	if sec < 0 {
		sec = 0
	}
	c.totSec += sec
	key := e.Provider + "|" + e.Model
	ms, ok := c.byModel[key]
	if !ok {
		ms = &ModelCostSummary{Provider: e.Provider, Model: e.Model}
		c.byModel[key] = ms
	}
	ms.Dialogs++
	ms.TotalSec += sec
	ms.TotalRUB += e.RUB
	c.entries = append(c.entries, e)
	if len(c.entries) > 20 {
		c.entries = c.entries[len(c.entries)-20:]
	}
}

func (c *CostTracker) loadExistingLocked() {
	f, err := os.Open(c.logPath)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e CostEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil && (e.Model != "" || e.Provider != "") {
			c.addLocked(e)
		}
	}
}

func (c *CostTracker) CalcCost(provider string, inAudio, inText, outAudio, outText int) (usd, rub float64) {
	switch provider {
	case "gemini_live":
		usd = (float64(inAudio)*priceGeminiAudioInPerM +
			float64(inText)*priceGeminiTextInPerM +
			float64(outAudio)*priceGeminiAudioOutPerM +
			float64(outText)*priceGeminiTextOutPerM) / 1_000_000.0
	case "deepseek":
		usd = (float64(inText)*0.27 + float64(outText)*1.10) / 1_000_000.0
	case "ollama", "chatgpt_experimental":
		usd = 0
	default:
		// OpenRouter free models or unknown default to 0 until user configures paid rate
		usd = 0
	}
	return usd, usd * c.rubRate
}

func (c *CostTracker) Record(e CostEntry) CostEntry {
	if e.TS == "" {
		e.TS = time.Now().Format(time.RFC3339)
	}
	if e.USD == 0 && e.RUB == 0 {
		e.USD, e.RUB = c.CalcCost(e.Provider, e.InAudioTok, e.InTextTok, e.OutAudioTok, e.OutTextTok)
	}
	if e.PromptTokens == 0 {
		e.PromptTokens = e.InAudioTok + e.InTextTok
	}
	if e.OutputTokens == 0 {
		e.OutputTokens = e.OutAudioTok + e.OutTextTok
	}

	c.mu.Lock()
	c.addLocked(e)
	path := c.logPath
	c.mu.Unlock()

	if path != "" {
		if b, err := json.Marshal(e); err == nil {
			if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = f.Write(append(b, '\n'))
				_ = f.Close()
			}
		}
	}
	return e
}

func (c *CostTracker) Stats() CostStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	avg := 0.0
	if c.dialogs > 0 {
		avg = c.totRUB / float64(c.dialogs)
	}
	byMod := make([]ModelCostSummary, 0, len(c.byModel))
	for _, ms := range c.byModel {
		row := *ms
		if row.Dialogs > 0 {
			row.AvgRUB = row.TotalRUB / float64(row.Dialogs)
		}
		if row.TotalSec > 0 {
			row.RUBPerMin = row.TotalRUB / (row.TotalSec / 60.0)
		}
		byMod = append(byMod, row)
	}
	sort.Slice(byMod, func(i, j int) bool {
		if byMod[i].Dialogs != byMod[j].Dialogs {
			return byMod[i].Dialogs > byMod[j].Dialogs
		}
		return byMod[i].Model < byMod[j].Model
	})
	cp := make([]CostEntry, len(c.entries))
	copy(cp, c.entries)
	return CostStats{
		Dialogs:     c.dialogs,
		TotalSec:    c.totSec,
		TotalUSD:    c.totUSD,
		TotalRUB:    c.totRUB,
		AvgRUB:      avg,
		ByModel:     byMod,
		LastDialogs: cp,
	}
}
