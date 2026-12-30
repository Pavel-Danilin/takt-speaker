package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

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
