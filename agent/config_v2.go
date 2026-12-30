package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const currentConfigSchema = 2

// SpeakerConfig is persisted atomically on /data/ai-speaker/config.json.
type SpeakerConfig struct {
	SchemaVersion    int    `json:"schema_version"`
	Mode             string `json:"mode,omitempty"` // standalone | bridge
	CaptureDev       string `json:"capture_dev,omitempty"`
	Provider         string            `json:"provider"` // gemini_live | openrouter | deepseek | ollama | chatgpt_experimental
	Model            string            `json:"model"`
	APIKey           string            `json:"api_key,omitempty"`
	ProviderKeys     map[string]string `json:"provider_keys,omitempty"`
	ProviderModels   map[string]string `json:"provider_models,omitempty"`
	ProviderURLs     map[string]string `json:"provider_urls,omitempty"`
	BaseURL          string            `json:"base_url,omitempty"`
	FolderID         string `json:"folder_id,omitempty"`
	ProxyURL         string `json:"proxy_url,omitempty"`
	WakeWord         string `json:"wake_word"`
	YandexMusicToken string `json:"yandex_music_token,omitempty"`
	HAURL            string `json:"ha_url,omitempty"`
	HAToken          string `json:"ha_token,omitempty"`
	ChatGPTToken     string `json:"chatgpt_token,omitempty"`
	TVIP             string `json:"tv_ip,omitempty"`
	HueBLEMac        string `json:"hue_ble_mac,omitempty"`
	SurpBLEMac       string `json:"surp_ble_mac,omitempty"`
	BridgeURL        string `json:"bridge_url,omitempty"`
	BridgeToken      string `json:"bridge_token,omitempty"`
	TGBotToken       string `json:"tg_bot_token,omitempty"`
	TGChatID         string `json:"tg_chat_id,omitempty"`
	IdleLED          *bool  `json:"idle_led,omitempty"`
	PINSalt          string `json:"pin_salt,omitempty"`
	PINHash          string `json:"pin_hash,omitempty"`
}

func (c SpeakerConfig) IdleLEDEnabled() bool {
	return c.IdleLED == nil || *c.IdleLED
}

// KeyForProvider returns the stored API key for a specific provider (sharing gemini_live/gemini_free).
func (c SpeakerConfig) KeyForProvider(prov string) string {
	prov = strings.TrimSpace(prov)
	if prov == "" {
		prov = c.Provider
	}
	if len(c.ProviderKeys) > 0 {
		if k := strings.TrimSpace(c.ProviderKeys[prov]); k != "" {
			return k
		}
		if prov == "gemini_live" || prov == "gemini_free" {
			if k := strings.TrimSpace(c.ProviderKeys["gemini_live"]); k != "" {
				return k
			}
			if k := strings.TrimSpace(c.ProviderKeys["gemini_free"]); k != "" {
				return k
			}
		}
	}
	if c.Provider == prov || len(c.ProviderKeys) == 0 {
		return strings.TrimSpace(c.APIKey)
	}
	if (prov == "gemini_live" || prov == "gemini_free") && (c.Provider == "gemini_live" || c.Provider == "gemini_free") {
		return strings.TrimSpace(c.APIKey)
	}
	return ""
}

// PublicConfig is returned by GET /api/config — never contains raw API keys or PIN hashes.
type PublicConfig struct {
	SchemaVersion      int    `json:"schema_version"`
	Mode               string `json:"mode"`
	CaptureDev         string `json:"capture_dev"`
	Provider           string `json:"provider"`
	Model              string `json:"model"`
	HasAPIKey          bool              `json:"has_api_key"`
	APIKeyMasked       string            `json:"api_key_masked,omitempty"`
	ProviderHasKey     map[string]bool   `json:"provider_has_key,omitempty"`
	ProviderKeyMasked  map[string]string `json:"provider_key_masked,omitempty"`
	ProviderModels     map[string]string `json:"provider_models,omitempty"`
	ProviderURLs       map[string]string `json:"provider_urls,omitempty"`
	HasYandexToken     bool              `json:"has_yandex_token"`
	YandexTokenMasked  string `json:"yandex_token_masked,omitempty"`
	HasHAToken         bool   `json:"has_ha_token"`
	HATokenMasked      string `json:"ha_token_masked,omitempty"`
	HasChatGPTToken    bool   `json:"has_chatgpt_token"`
	ChatGPTTokenMasked string `json:"chatgpt_token_masked,omitempty"`
	BaseURL            string `json:"base_url,omitempty"`
	FolderID           string `json:"folder_id,omitempty"`
	ProxyURL           string `json:"proxy_url,omitempty"`
	WakeWord           string `json:"wake_word"`
	HAURL              string `json:"ha_url,omitempty"`
	TVIP               string `json:"tv_ip,omitempty"`
	HueBLEMac          string `json:"hue_ble_mac,omitempty"`
	SurpBLEMac         string `json:"surp_ble_mac,omitempty"`
	BridgeURL          string `json:"bridge_url,omitempty"`
	HasBridgeToken     bool   `json:"has_bridge_token"`
	BridgeTokenMasked  string `json:"bridge_token_masked,omitempty"`
	HasTGBotToken      bool   `json:"has_tg_bot_token"`
	TGBotTokenMasked   string `json:"tg_bot_token_masked,omitempty"`
	TGChatID           string `json:"tg_chat_id,omitempty"`
	IdleLED            bool   `json:"idle_led"`
	PINRequired        bool   `json:"pin_required"`
}

// ConfigPatch represents writable fields from POST /api/config.
type ConfigPatch struct {
	Mode             *string `json:"mode,omitempty"`
	CaptureDev       *string `json:"capture_dev,omitempty"`
	Provider         *string `json:"provider,omitempty"`
	Model            *string `json:"model,omitempty"`
	APIKey           *string `json:"api_key,omitempty"`
	YandexMusicToken *string `json:"yandex_music_token,omitempty"`
	HAToken          *string `json:"ha_token,omitempty"`
	ChatGPTToken     *string `json:"chatgpt_token,omitempty"`
	BaseURL          *string `json:"base_url,omitempty"`
	FolderID         *string `json:"folder_id,omitempty"`
	ProxyURL         *string `json:"proxy_url,omitempty"`
	WakeWord         *string `json:"wake_word,omitempty"`
	HAURL            *string `json:"ha_url,omitempty"`
	TVIP             *string `json:"tv_ip,omitempty"`
	HueBLEMac        *string `json:"hue_ble_mac,omitempty"`
	SurpBLEMac       *string `json:"surp_ble_mac,omitempty"`
	BridgeURL        *string `json:"bridge_url,omitempty"`
	BridgeToken      *string `json:"bridge_token,omitempty"`
	TGBotToken       *string `json:"tg_bot_token,omitempty"`
	TGChatID         *string `json:"tg_chat_id,omitempty"`
	IdleLED          *bool   `json:"idle_led,omitempty"`
}

type ConfigStore struct {
	mu   sync.RWMutex
	path string
	cfg  SpeakerConfig
}

func defaultSpeakerConfig() SpeakerConfig {
	return SpeakerConfig{
		SchemaVersion: currentConfigSchema,
		Mode:          "standalone",
		CaptureDev:    "call_src",
		Provider:      "gemini_live",
		Model:         "gemini-4-live",
		WakeWord:      "такты",
		TVIP:          "",
	}
}

func maskProxyURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	if _, hasPass := u.User.Password(); !hasPass {
		return s
	}
	return u.Scheme + "://" + u.User.Username() + ":••••@" + u.Host + u.RequestURI()
}

func effectiveSecretFile(cfgVal, cfgPath, filename string) string {
	if p := strings.TrimSpace(cfgVal); p != "" {
		return p
	}
	if cfgPath == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(cfgPath), filename))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *ConfigStore) Snapshot() SpeakerConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.cfg
	c.ProxyURL = effectiveSecretFile(c.ProxyURL, s.path, "proxy.url")
	c.YandexMusicToken = effectiveSecretFile(c.YandexMusicToken, s.path, "yandex_music.token")
	return c
}

func NewConfigStore(path string) (*ConfigStore, error) {
	s := &ConfigStore{
		path: path,
		cfg:  defaultSpeakerConfig(),
	}
	if path == "" {
		return s, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, err
	}
	var loaded SpeakerConfig
	if err := json.Unmarshal(data, &loaded); err != nil {
		return s, err
	}
	if loaded.SchemaVersion < currentConfigSchema {
		loaded.SchemaVersion = currentConfigSchema
	}
	if loaded.Provider == "" {
		loaded.Provider = "gemini_live"
	}
	if loaded.Model == "" {
		loaded.Model = "gemini-4-live"
	}
	if loaded.Mode == "" {
		loaded.Mode = "standalone"
	}
	if loaded.CaptureDev == "" {
		loaded.CaptureDev = "speex"
	}
	if loaded.WakeWord == "" {
		loaded.WakeWord = "такты"
	}
	if loaded.ProviderKeys == nil {
		loaded.ProviderKeys = map[string]string{}
	}
	if loaded.ProviderModels == nil {
		loaded.ProviderModels = map[string]string{}
	}
	if loaded.ProviderURLs == nil {
		loaded.ProviderURLs = map[string]string{}
	}
	// Migrate legacy single api_key under the currently active provider.
	if k := strings.TrimSpace(loaded.APIKey); k != "" && loaded.ProviderKeys[loaded.Provider] == "" {
		loaded.ProviderKeys[loaded.Provider] = k
		if loaded.Provider == "gemini_live" || loaded.Provider == "gemini_free" {
			loaded.ProviderKeys["gemini_live"] = k
			loaded.ProviderKeys["gemini_free"] = k
		}
	}
	if loaded.Model != "" && loaded.ProviderModels[loaded.Provider] == "" {
		loaded.ProviderModels[loaded.Provider] = loaded.Model
	}
	if loaded.BaseURL != "" && loaded.ProviderURLs[loaded.Provider] == "" {
		loaded.ProviderURLs[loaded.Provider] = loaded.BaseURL
	}
	s.cfg = loaded
	return s, nil
}

func maskSecret(secret string) string {
	s := strings.TrimSpace(secret)
	if s == "" {
		return ""
	}
	if len(s) <= 6 {
		return "••••"
	}
	return s[:3] + "••••" + s[len(s)-3:]
}

func (s *ConfigStore) Public() PublicConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.cfg
	ymTok := effectiveSecretFile(c.YandexMusicToken, s.path, "yandex_music.token")
	provHasKey := make(map[string]bool, len(allowedProviders))
	provKeyMasked := make(map[string]string, len(allowedProviders))
	provModels := make(map[string]string, len(c.ProviderModels))
	provURLs := make(map[string]string, len(c.ProviderURLs))
	for k, v := range c.ProviderModels {
		provModels[k] = v
	}
	for k, v := range c.ProviderURLs {
		provURLs[k] = v
	}
	for prov := range allowedProviders {
		key := c.KeyForProvider(prov)
		provHasKey[prov] = key != ""
		if key != "" {
			provKeyMasked[prov] = maskSecret(key)
		}
	}
	activeKey := c.KeyForProvider(c.Provider)
	return PublicConfig{
		SchemaVersion:      c.SchemaVersion,
		Mode:               c.Mode,
		CaptureDev:         c.CaptureDev,
		Provider:           c.Provider,
		Model:              c.Model,
		HasAPIKey:          activeKey != "",
		APIKeyMasked:       maskSecret(activeKey),
		ProviderHasKey:     provHasKey,
		ProviderKeyMasked:  provKeyMasked,
		ProviderModels:     provModels,
		ProviderURLs:       provURLs,
		HasYandexToken:     ymTok != "",
		YandexTokenMasked:  maskSecret(ymTok),
		HasHAToken:         strings.TrimSpace(c.HAToken) != "",
		HATokenMasked:      maskSecret(c.HAToken),
		HasChatGPTToken:    strings.TrimSpace(c.ChatGPTToken) != "",
		ChatGPTTokenMasked: maskSecret(c.ChatGPTToken),
		BaseURL:            c.BaseURL,
		FolderID:           c.FolderID,
		ProxyURL:           maskProxyURL(effectiveSecretFile(c.ProxyURL, s.path, "proxy.url")),
		WakeWord:           c.WakeWord,
		HAURL:              c.HAURL,
		TVIP:               c.TVIP,
		HueBLEMac:          c.HueBLEMac,
		SurpBLEMac:         c.SurpBLEMac,
		BridgeURL:          c.BridgeURL,
		HasBridgeToken:     strings.TrimSpace(c.BridgeToken) != "",
		BridgeTokenMasked:  maskSecret(c.BridgeToken),
		HasTGBotToken:      strings.TrimSpace(c.TGBotToken) != "",
		TGBotTokenMasked:   maskSecret(c.TGBotToken),
		TGChatID:           c.TGChatID,
		IdleLED:            c.IdleLEDEnabled(),
		PINRequired:        c.PINHash != "" && c.PINSalt != "",
	}
}

func (s *ConfigStore) HasPIN() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.PINHash != "" && s.cfg.PINSalt != ""
}

func hashPIN(saltHex, pin string) string {
	sum := sha256.Sum256([]byte(saltHex + ":" + pin))
	return hex.EncodeToString(sum[:])
}

func (s *ConfigStore) SetPIN(pin string) error {
	pin = strings.TrimSpace(pin)
	if pin != "" && (len(pin) < 4 || len(pin) > 8) {
		return errors.New("PIN должен быть от 4 до 8 символов")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if pin == "" {
		s.cfg.PINSalt = ""
		s.cfg.PINHash = ""
	} else {
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return err
		}
		s.cfg.PINSalt = hex.EncodeToString(salt)
		s.cfg.PINHash = hashPIN(s.cfg.PINSalt, pin)
	}
	return s.saveLocked()
}

func (s *ConfigStore) VerifyPIN(pin string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cfg.PINHash == "" || s.cfg.PINSalt == "" {
		return true
	}
	got := hashPIN(s.cfg.PINSalt, strings.TrimSpace(pin))
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.PINHash)) == 1
}

var allowedProviders = map[string]bool{
	"gemini_live":          true,
	"gemini_free":          true,
	"openrouter":           true,
	"deepseek":             true,
	"ollama":               true,
	"yandex_ai":            true,
	"gigachat":             true,
	"chatgpt_experimental": true,
}

func (s *ConfigStore) ApplyPatch(p ConfigPatch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.Mode != nil && (*p.Mode == "standalone" || *p.Mode == "bridge") {
		s.cfg.Mode = *p.Mode
	}
	if p.CaptureDev != nil && strings.TrimSpace(*p.CaptureDev) != "" {
		s.cfg.CaptureDev = strings.TrimSpace(*p.CaptureDev)
	}
	if s.cfg.ProviderKeys == nil {
		s.cfg.ProviderKeys = map[string]string{}
	}
	if s.cfg.ProviderModels == nil {
		s.cfg.ProviderModels = map[string]string{}
	}
	if s.cfg.ProviderURLs == nil {
		s.cfg.ProviderURLs = map[string]string{}
	}
	if p.Provider != nil && *p.Provider != "" {
		if !allowedProviders[*p.Provider] {
			return errors.New("неизвестный провайдер")
		}
		s.cfg.Provider = *p.Provider
	}
	if p.Model != nil {
		m := strings.TrimSpace(*p.Model)
		s.cfg.Model = m
		if m != "" {
			s.cfg.ProviderModels[s.cfg.Provider] = m
		}
	} else if savedM := strings.TrimSpace(s.cfg.ProviderModels[s.cfg.Provider]); savedM != "" && p.Provider != nil {
		s.cfg.Model = savedM
	}
	if p.APIKey != nil {
		k := strings.TrimSpace(*p.APIKey)
		// Never overwrite saved key with empty or masked placeholder
		if k != "" && !strings.Contains(k, "••••") {
			s.cfg.APIKey = k
			s.cfg.ProviderKeys[s.cfg.Provider] = k
			if s.cfg.Provider == "gemini_live" || s.cfg.Provider == "gemini_free" {
				s.cfg.ProviderKeys["gemini_live"] = k
				s.cfg.ProviderKeys["gemini_free"] = k
			}
		}
	} else if p.Provider != nil {
		s.cfg.APIKey = s.cfg.KeyForProvider(s.cfg.Provider)
	}
	if p.YandexMusicToken != nil {
		k := strings.TrimSpace(*p.YandexMusicToken)
		if k != "" && !strings.Contains(k, "••••") {
			s.cfg.YandexMusicToken = k
		}
	}
	if p.HAToken != nil {
		k := strings.TrimSpace(*p.HAToken)
		if k != "" && !strings.Contains(k, "••••") {
			s.cfg.HAToken = k
		}
	}
	if p.ChatGPTToken != nil {
		k := strings.TrimSpace(*p.ChatGPTToken)
		if k != "" && !strings.Contains(k, "••••") {
			s.cfg.ChatGPTToken = k
		}
	}
	if p.BaseURL != nil {
		u := strings.TrimSpace(*p.BaseURL)
		s.cfg.BaseURL = u
		s.cfg.ProviderURLs[s.cfg.Provider] = u
	} else if p.Provider != nil {
		if savedU, ok := s.cfg.ProviderURLs[s.cfg.Provider]; ok {
			s.cfg.BaseURL = savedU
		} else {
			s.cfg.BaseURL = ""
		}
	}
	if p.FolderID != nil {
		s.cfg.FolderID = strings.TrimSpace(*p.FolderID)
	}
	if p.ProxyURL != nil {
		val := strings.TrimSpace(*p.ProxyURL)
		if !strings.Contains(val, "••••") {
			s.cfg.ProxyURL = val
		}
	}
	if p.WakeWord != nil && strings.TrimSpace(*p.WakeWord) != "" {
		s.cfg.WakeWord = strings.TrimSpace(*p.WakeWord)
	}
	if p.HAURL != nil {
		s.cfg.HAURL = strings.TrimSpace(*p.HAURL)
	}
	if p.TVIP != nil {
		s.cfg.TVIP = strings.TrimSpace(*p.TVIP)
	}
	if p.HueBLEMac != nil {
		s.cfg.HueBLEMac = strings.TrimSpace(*p.HueBLEMac)
	}
	if p.SurpBLEMac != nil {
		s.cfg.SurpBLEMac = strings.TrimSpace(*p.SurpBLEMac)
	}
	if p.BridgeURL != nil {
		s.cfg.BridgeURL = strings.TrimSpace(*p.BridgeURL)
	}
	if p.BridgeToken != nil {
		k := strings.TrimSpace(*p.BridgeToken)
		if k != "" && !strings.Contains(k, "••••") {
			s.cfg.BridgeToken = k
		}
	}
	if p.TGBotToken != nil {
		k := strings.TrimSpace(*p.TGBotToken)
		if k != "" && !strings.Contains(k, "••••") {
			s.cfg.TGBotToken = k
		}
	}
	if p.TGChatID != nil {
		s.cfg.TGChatID = strings.TrimSpace(*p.TGChatID)
	}
	if p.IdleLED != nil {
		v := *p.IdleLED
		s.cfg.IdleLED = &v
	}
	s.cfg.SchemaVersion = currentConfigSchema
	return s.saveLocked()
}

func (s *ConfigStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	return atomicWriteJSON(s.path, s.cfg, 0o600)
}

func atomicWriteJSON(path string, v any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
