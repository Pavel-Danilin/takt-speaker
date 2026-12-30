package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// HAEntity is a compact view of a controllable Home Assistant entity for WebUI.
type HAEntity struct {
	EntityID   string `json:"entity_id"`
	Domain     string `json:"domain"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Brightness int    `json:"brightness,omitempty"` // 0..100 for lights
}

// SmartHomeClient calls Home Assistant REST API (/api/services/<domain>/<service>).
type SmartHomeClient struct {
	getCfg func() SpeakerConfig
}

func NewSmartHomeClient(getCfg func() SpeakerConfig) *SmartHomeClient {
	return &SmartHomeClient{getCfg: getCfg}
}

func (s *SmartHomeClient) CallService(ctx context.Context, domain, service, entityID string, extra map[string]any) (string, error) {
	cfg := s.getCfg()
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.HAURL), "/")
	if baseURL == "" {
		return "", errors.New("Home Assistant URL не настроен в панели")
	}
	domain = strings.TrimSpace(domain)
	service = strings.TrimSpace(service)
	if domain == "" || service == "" {
		return "", errors.New("нужны domain и service")
	}
	payload := map[string]any{}
	for k, v := range extra {
		payload[k] = v
	}
	if strings.TrimSpace(entityID) != "" {
		payload["entity_id"] = strings.TrimSpace(entityID)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/api/services/%s/%s", baseURL, domain, service)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(cfg.HAToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := NewSplitHTTPClient(cfg.ProxyURL, 8*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("HA HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return fmt.Sprintf("Выполнено: %s.%s", domain, service), nil
}

// ListEntities returns a compact list of controllable Home Assistant entities.
func (s *SmartHomeClient) ListEntities(ctx context.Context) (string, error) {
	cfg := s.getCfg()
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.HAURL), "/")
	if baseURL == "" {
		return "", errors.New("Home Assistant URL не настроен в панели")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/states", nil)
	if err != nil {
		return "", err
	}
	if tok := strings.TrimSpace(cfg.HAToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := NewSplitHTTPClient(cfg.ProxyURL, 8*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("HA HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var states []struct {
		EntityID   string         `json:"entity_id"`
		State      string         `json:"state"`
		Attributes map[string]any `json:"attributes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&states); err != nil {
		return "", err
	}
	allowed := map[string]bool{
		"media_player": true,
		"light":        true,
		"switch":       true,
		"climate":      true,
		"vacuum":       true,
		"scene":        true,
		"script":       true,
		"remote":       true,
	}
	var lines []string
	for _, st := range states {
		dom, _, ok := strings.Cut(st.EntityID, ".")
		if !ok || !allowed[dom] {
			continue
		}
		name := ""
		if fn, ok := st.Attributes["friendly_name"].(string); ok && fn != "" {
			name = " (" + fn + ")"
		}
		lines = append(lines, fmt.Sprintf("%s%s: %s", st.EntityID, name, st.State))
		if len(lines) >= 40 {
			break
		}
	}
	if len(lines) == 0 {
		return "Управляемых устройств Home Assistant пока нет", nil
	}
	return strings.Join(lines, "\n"), nil
}

// FindEntity finds the first entity_id matching domain and optional substring in entity_id.
func (s *SmartHomeClient) FindEntity(ctx context.Context, domain, contains string) (string, error) {
	cfg := s.getCfg()
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.HAURL), "/")
	if baseURL == "" {
		return "", errors.New("Home Assistant URL не настроен в панели")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/states", nil)
	if err != nil {
		return "", err
	}
	if tok := strings.TrimSpace(cfg.HAToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := NewSplitHTTPClient(cfg.ProxyURL, 6*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return "", fmt.Errorf("HA HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var states []struct {
		EntityID string `json:"entity_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&states); err != nil {
		return "", err
	}
	prefix := strings.ToLower(strings.TrimSpace(domain)) + "."
	needle := strings.ToLower(strings.TrimSpace(contains))
	for _, st := range states {
		id := strings.ToLower(st.EntityID)
		if !strings.HasPrefix(id, prefix) {
			continue
		}
		if needle == "" || strings.Contains(id, needle) {
			return st.EntityID, nil
		}
	}
	return "", fmt.Errorf("не найдено устройство %s (%s)", domain, contains)
}

var controllableHADomains = map[string]bool{
	"light":        true,
	"switch":       true,
	"scene":        true,
	"script":       true,
	"media_player": true,
	"climate":      true,
	"vacuum":       true,
	"fan":          true,
	"cover":        true,
}

// FetchEntities returns structured controllable entities from Home Assistant for WebUI.
func (s *SmartHomeClient) FetchEntities(ctx context.Context) ([]HAEntity, error) {
	cfg := s.getCfg()
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.HAURL), "/")
	if baseURL == "" {
		return nil, errors.New("адрес Home Assistant не задан")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/states", nil)
	if err != nil {
		return nil, err
	}
	if tok := strings.TrimSpace(cfg.HAToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := NewSplitHTTPClient(cfg.ProxyURL, 8*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HA HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var states []struct {
		EntityID   string         `json:"entity_id"`
		State      string         `json:"state"`
		Attributes map[string]any `json:"attributes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&states); err != nil {
		return nil, err
	}
	out := make([]HAEntity, 0, 32)
	for _, st := range states {
		dom, slug, ok := strings.Cut(st.EntityID, ".")
		if !ok || !controllableHADomains[dom] {
			continue
		}
		name := slug
		if fn, ok := st.Attributes["friendly_name"].(string); ok && strings.TrimSpace(fn) != "" {
			name = strings.TrimSpace(fn)
		}
		bri := 0
		if b, ok := st.Attributes["brightness"].(float64); ok && b > 0 {
			bri = int((b * 100.0 / 255.0) + 0.5)
			if bri > 100 {
				bri = 100
			}
		}
		out = append(out, HAEntity{
			EntityID:   st.EntityID,
			Domain:     dom,
			Name:       name,
			State:      st.State,
			Brightness: bri,
		})
	}
	domainOrder := map[string]int{
		"scene": 0, "script": 1, "light": 2, "switch": 3,
		"media_player": 4, "climate": 5, "vacuum": 6, "fan": 7, "cover": 8,
	}
	sort.Slice(out, func(i, j int) bool {
		oi, oj := domainOrder[out[i].Domain], domainOrder[out[j].Domain]
		if oi != oj {
			return oi < oj
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	if len(out) > 80 {
		out = out[:80]
	}
	return out, nil
}

// ControlEntity runs a safe action (toggle | turn_on | turn_off | activate) on any HA entity.
func (s *SmartHomeClient) ControlEntity(ctx context.Context, entityID, action string, brightnessPct int) (string, error) {
	entityID = strings.TrimSpace(entityID)
	dom, _, ok := strings.Cut(entityID, ".")
	if !ok || !controllableHADomains[dom] {
		return "", errors.New("неподдерживаемый тип устройства Home Assistant")
	}
	act := strings.ToLower(strings.TrimSpace(action))
	if act == "" {
		act = "toggle"
	}
	var service string
	switch dom {
	case "scene", "script":
		service = "turn_on"
	case "vacuum":
		switch act {
		case "turn_on", "activate", "start":
			service = "start"
		case "turn_off", "stop":
			service = "return_to_base"
		default:
			service = "start"
		}
	case "cover":
		switch act {
		case "turn_on", "open":
			service = "open_cover"
		case "turn_off", "close":
			service = "close_cover"
		default:
			service = "toggle"
		}
	default:
		switch act {
		case "turn_on", "on", "activate":
			service = "turn_on"
		case "turn_off", "off":
			service = "turn_off"
		case "toggle":
			service = "toggle"
		default:
			return "", errors.New("неизвестное действие (ожидается turn_on, turn_off или toggle)")
		}
	}
	var extra map[string]any
	if dom == "light" && service == "turn_on" && brightnessPct >= 1 && brightnessPct <= 100 {
		extra = map[string]any{"brightness_pct": brightnessPct}
	}
	return s.CallService(ctx, dom, service, entityID, extra)
}

// MatchCustomScene matches a normalized voice utterance against user-defined scenes.
// Returns (scene, turnOn, matched).
func MatchCustomScene(text string, scenes []CustomScene) (CustomScene, bool, bool) {
	if len(scenes) == 0 {
		return CustomScene{}, false, false
	}
	norm := stripWakePhrase(text)
	if norm == "" {
		return CustomScene{}, false, false
	}
	turnOn := true
	if strings.Contains(" "+norm+" ", " выключи ") || strings.Contains(" "+norm+" ", " выкл ") || strings.Contains(" "+norm+" ", " останови ") {
		turnOn = false
	}
	for _, sc := range scenes {
		vp := normalizeWakeText(sc.VoicePhrase)
		if vp == "" {
			continue
		}
		if norm == vp || strings.Contains(norm, vp) {
			return sc, turnOn, true
		}
		// Allow matching by scene name when prefixed with "включи/выключи/запусти"
		if nameNorm := normalizeWakeText(sc.Name); nameNorm != "" && strings.Contains(norm, nameNorm) {
			if strings.Contains(" "+norm+" ", " включи ") || strings.Contains(" "+norm+" ", " запусти ") || strings.Contains(" "+norm+" ", " выключи ") || strings.Contains(" "+norm+" ", " режим ") {
				return sc, turnOn, true
			}
		}
	}
	return CustomScene{}, false, false
}

// ExecuteCustomScene executes all configured actions for a user-defined scene.
func ExecuteCustomScene(ctx context.Context, sc CustomScene, on bool, ha *SmartHomeClient, radio *RadioPlayer, audio *AudioEngine) error {
	actions := sc.Actions
	if !on {
		if len(sc.OffActions) > 0 {
			actions = sc.OffActions
		} else {
			// Auto-invert turn_on -> turn_off for HA actions and stop media when turning off.
			inverted := make([]SceneAction, 0, len(sc.Actions))
			for _, a := range sc.Actions {
				switch a.Kind {
				case "ha_service":
					if a.Service == "turn_on" && a.Domain != "scene" && a.Domain != "script" {
						cp := a
						cp.Service = "turn_off"
						inverted = append(inverted, cp)
					}
				case "radio":
					inverted = append(inverted, SceneAction{Kind: "stop_media"})
				}
			}
			actions = inverted
		}
	}
	var firstErr error
	for _, act := range actions {
		switch act.Kind {
		case "ha_service":
			if ha == nil || strings.TrimSpace(act.EntityID) == "" {
				continue
			}
			svc := act.Service
			if svc == "" {
				svc = "turn_on"
			}
			if _, err := ha.ControlEntity(ctx, act.EntityID, svc, 0); err != nil && firstErr == nil {
				firstErr = err
			}
		case "radio":
			if radio != nil && strings.TrimSpace(act.Value) != "" {
				if _, err := radio.PlayStation(act.Value); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		case "stop_media":
			if radio != nil {
				radio.Stop()
			}
		case "volume":
			if audio != nil {
				if pct, err := strconv.Atoi(strings.TrimSpace(act.Value)); err == nil && pct >= 5 && pct <= 100 {
					audio.SetVolume(pct)
				}
			}
		}
	}
	return firstErr
}
