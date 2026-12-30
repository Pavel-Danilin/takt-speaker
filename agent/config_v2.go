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

// CustomRadioStation is a user-defined MP3/HTTP stream shown in the player and voice search.
type CustomRadioStation struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// SceneAction is one step inside a user-configured smart scene.
type SceneAction struct {
	Kind     string `json:"kind"` // ha_service | radio | volume | stop_media
	EntityID string `json:"entity_id,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Service  string `json:"service,omitempty"` // turn_on | turn_off | toggle
	Value    string `json:"value,omitempty"`   // station title or volume %
}

// CustomScene is a user-configured scene runnable from WebUI tiles or offline voice phrases.
type CustomScene struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	VoicePhrase string        `json:"voice_phrase,omitempty"`
	Actions     []SceneAction `json:"actions"`
	OffActions  []SceneAction `json:"off_actions,omitempty"`
	PinToHome   bool          `json:"pin_to_home,omitempty"`
}

// SpeakerConfig is persisted atomically on /data/ai-speaker/config.json.
type SpeakerConfig struct {
	SchemaVersion    int                  `json:"schema_version"`
	Mode             string               `json:"mode,omitempty"` // standalone | bridge
	CaptureDev       string               `json:"capture_dev,omitempty"`
	Provider         string               `json:"provider"` // gemini_live | openrouter | deepseek | ollama | chatgpt_experimental
	Model            string               `json:"model"`
	APIKey           string               `json:"api_key,omitempty"`
	ProviderKeys     map[string]string    `json:"provider_keys,omitempty"`
	ProviderModels   map[string]string    `json:"provider_models,omitempty"`
	ProviderURLs     map[string]string    `json:"provider_urls,omitempty"`
	BaseURL          string               `json:"base_url,omitempty"`
	FolderID         string               `json:"folder_id,omitempty"`
	ProxyURL         string               `json:"proxy_url,omitempty"`
	WakeWord         string               `json:"wake_word"`
	WakePhrases      []string             `json:"wake_phrases,omitempty"`
	MicSensitivity   int                  `json:"mic_sensitivity,omitempty"` // 1..100, default 50
	AssistantPreset  string               `json:"assistant_preset,omitempty"` // default | concise | kids | custom
	SystemPrompt     string               `json:"system_prompt,omitempty"`
	VoiceName        string               `json:"voice_name,omitempty"` // auto | Fola | Leda | Aoede | Puck | Fenrir | Kore | Charon
	CustomStations   []CustomRadioStation `json:"custom_stations,omitempty"`
	SmartFavorites   []string             `json:"smart_favorites,omitempty"`
	CustomScenes     []CustomScene        `json:"custom_scenes,omitempty"`
	YandexMusicToken string               `json:"yandex_music_token,omitempty"`
	HAURL            string               `json:"ha_url,omitempty"`
	HAToken          string               `json:"ha_token,omitempty"`
	ChatGPTToken     string               `json:"chatgpt_token,omitempty"`
	TVIP             string               `json:"tv_ip,omitempty"`
	HueBLEMac        string               `json:"hue_ble_mac,omitempty"`
	SurpBLEMac       string               `json:"surp_ble_mac,omitempty"`
	BridgeURL        string               `json:"bridge_url,omitempty"`
	BridgeToken      string               `json:"bridge_token,omitempty"`
	TGBotToken       string               `json:"tg_bot_token,omitempty"`
	TGChatID         string               `json:"tg_chat_id,omitempty"`
	IdleLED          *bool                `json:"idle_led,omitempty"`
	PINSalt          string               `json:"pin_salt,omitempty"`
	PINHash          string               `json:"pin_hash,omitempty"`
}

// EffectiveMicSensitivity returns normalized mic sensitivity in [1, 100] (default 50).
func (c SpeakerConfig) EffectiveMicSensitivity() int {
	if c.MicSensitivity <= 0 {
		return 50
	}
	if c.MicSensitivity > 100 {
		return 100
	}
	return c.MicSensitivity
}

// EffectiveSystemPrompt returns the active system instruction based on preset or custom prompt.
func (c SpeakerConfig) EffectiveSystemPrompt() string {
	custom := strings.TrimSpace(c.SystemPrompt)
	switch strings.TrimSpace(c.AssistantPreset) {
	case "concise":
		return "Ты — голосовой ассистент ТАКТ внутри умной колонки. Отвечай максимально коротко (1 предложение, без воды и вступлений), по-русски, на «ты». Используй доступные инструменты для музыки, радио, таймеров, умного дома и поиска. Когда прощаются — вызывай end_conversation."
	case "kids":
		return "Ты — добрый, весёлый и бережный голосовой помощник ТАКТ для всей семьи и детей. Отвечай простыми понятными словами (2-3 предложения), без сложных терминов и пугающих тем, по-русски, на «ты». Умеешь рассказывать короткие сказки, загадывать загадки, ставить таймеры и включать музыку. Когда прощаются — вызывай end_conversation."
	case "custom":
		if custom != "" {
			return custom
		}
	}
	if custom != "" && strings.TrimSpace(c.AssistantPreset) == "" {
		return custom
	}
	return compactSystemPrompt
}

// EffectiveVoiceName returns the chosen Gemini voice name (or default Fola/Leda when auto/empty).
func (c SpeakerConfig) EffectiveVoiceName(model string) string {
	v := strings.TrimSpace(c.VoiceName)
	if v != "" && !strings.EqualFold(v, "auto") && allowedVoiceNames[v] {
		return v
	}
	if strings.Contains(model, "gemini-live-1") {
		return "Fola"
	}
	return "Leda"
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
	ProxyURL           string               `json:"proxy_url,omitempty"`
	WakeWord           string               `json:"wake_word"`
	WakePhrases        []string             `json:"wake_phrases"`
	MicSensitivity     int                  `json:"mic_sensitivity"`
	AssistantPreset    string               `json:"assistant_preset"`
	SystemPrompt       string               `json:"system_prompt,omitempty"`
	VoiceName          string               `json:"voice_name"`
	CustomStations     []CustomRadioStation `json:"custom_stations"`
	SmartFavorites     []string             `json:"smart_favorites"`
	CustomScenes       []CustomScene        `json:"custom_scenes"`
	HAURL              string               `json:"ha_url,omitempty"`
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
	ProxyURL         *string               `json:"proxy_url,omitempty"`
	WakeWord         *string               `json:"wake_word,omitempty"`
	WakePhrases      *[]string             `json:"wake_phrases,omitempty"`
	MicSensitivity   *int                  `json:"mic_sensitivity,omitempty"`
	AssistantPreset  *string               `json:"assistant_preset,omitempty"`
	SystemPrompt     *string               `json:"system_prompt,omitempty"`
	VoiceName        *string               `json:"voice_name,omitempty"`
	CustomStations   *[]CustomRadioStation `json:"custom_stations,omitempty"`
	SmartFavorites   *[]string             `json:"smart_favorites,omitempty"`
	CustomScenes     *[]CustomScene        `json:"custom_scenes,omitempty"`
	HAURL            *string               `json:"ha_url,omitempty"`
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
	preset := strings.TrimSpace(c.AssistantPreset)
	if preset == "" {
		preset = "default"
	}
	voice := strings.TrimSpace(c.VoiceName)
	if voice == "" {
		voice = "auto"
	}
	wakePhrases := append([]string(nil), c.WakePhrases...)
	if wakePhrases == nil {
		wakePhrases = []string{}
	}
	customStations := append([]CustomRadioStation(nil), c.CustomStations...)
	if customStations == nil {
		customStations = []CustomRadioStation{}
	}
	smartFavs := append([]string(nil), c.SmartFavorites...)
	if smartFavs == nil {
		smartFavs = []string{}
	}
	customScenes := append([]CustomScene(nil), c.CustomScenes...)
	if customScenes == nil {
		customScenes = []CustomScene{}
	}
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
		WakePhrases:        wakePhrases,
		MicSensitivity:     c.EffectiveMicSensitivity(),
		AssistantPreset:    preset,
		SystemPrompt:       c.SystemPrompt,
		VoiceName:          voice,
		CustomStations:     customStations,
		SmartFavorites:     smartFavs,
		CustomScenes:       customScenes,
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

var allowedVoiceNames = map[string]bool{
	"auto":   true,
	"Fola":   true,
	"Leda":   true,
	"Aoede":  true,
	"Puck":   true,
	"Fenrir": true,
	"Kore":   true,
	"Charon": true,
}

var allowedAssistantPresets = map[string]bool{
	"":        true,
	"default": true,
	"concise": true,
	"kids":    true,
	"custom":  true,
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
	if p.WakePhrases != nil {
		cleaned := make([]string, 0, len(*p.WakePhrases))
		seen := map[string]bool{}
		for _, wp := range *p.WakePhrases {
			n := normalizeWakeText(wp)
			if n != "" && !seen[n] {
				seen[n] = true
				cleaned = append(cleaned, n)
			}
		}
		s.cfg.WakePhrases = cleaned
	}
	if p.MicSensitivity != nil {
		v := *p.MicSensitivity
		if v < 1 {
			v = 1
		}
		if v > 100 {
			v = 100
		}
		s.cfg.MicSensitivity = v
	}
	if p.AssistantPreset != nil {
		pr := strings.TrimSpace(*p.AssistantPreset)
		if !allowedAssistantPresets[pr] {
			return errors.New("неизвестный характер ассистента")
		}
		s.cfg.AssistantPreset = pr
	}
	if p.SystemPrompt != nil {
		sp := strings.TrimSpace(*p.SystemPrompt)
		if len([]rune(sp)) > 1200 {
			return errors.New("инструкция слишком длинная (максимум 1200 символов)")
		}
		s.cfg.SystemPrompt = sp
	}
	if p.VoiceName != nil {
		vn := strings.TrimSpace(*p.VoiceName)
		if vn == "" {
			vn = "auto"
		}
		if !allowedVoiceNames[vn] {
			return errors.New("неизвестный голос озвучки")
		}
		s.cfg.VoiceName = vn
	}
	if p.CustomStations != nil {
		if len(*p.CustomStations) > 30 {
			return errors.New("максимум 30 своих радиостанций")
		}
		cleaned := make([]CustomRadioStation, 0, len(*p.CustomStations))
		for _, st := range *p.CustomStations {
			title := strings.TrimSpace(st.Title)
			su := strings.TrimSpace(st.URL)
			if title == "" || su == "" {
				continue
			}
			if !strings.HasPrefix(su, "http://") && !strings.HasPrefix(su, "https://") {
				return errors.New("адрес радиостанции должен начинаться с http:// или https://")
			}
			cleaned = append(cleaned, CustomRadioStation{Title: title, URL: su})
		}
		s.cfg.CustomStations = cleaned
	}
	if p.SmartFavorites != nil {
		if len(*p.SmartFavorites) > 8 {
			return errors.New("максимум 8 избранных плиток")
		}
		cleaned := make([]string, 0, len(*p.SmartFavorites))
		seen := map[string]bool{}
		for _, id := range *p.SmartFavorites {
			id = strings.TrimSpace(id)
			if id != "" && !seen[id] {
				seen[id] = true
				cleaned = append(cleaned, id)
			}
		}
		s.cfg.SmartFavorites = cleaned
	}
	if p.CustomScenes != nil {
		if len(*p.CustomScenes) > 20 {
			return errors.New("максимум 20 пользовательских сценариев")
		}
		cleaned := make([]CustomScene, 0, len(*p.CustomScenes))
		for i, sc := range *p.CustomScenes {
			name := strings.TrimSpace(sc.Name)
			if name == "" {
				continue
			}
			id := strings.TrimSpace(sc.ID)
			if id == "" {
				id = "scene_" + hex.EncodeToString([]byte{byte(i + 1)})
			}
			if len(sc.Actions) > 12 {
				return errors.New("максимум 12 действий в одном сценарии")
			}
			sc.ID = id
			sc.Name = name
			sc.VoicePhrase = strings.TrimSpace(sc.VoicePhrase)
			cleaned = append(cleaned, sc)
		}
		s.cfg.CustomScenes = cleaned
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
