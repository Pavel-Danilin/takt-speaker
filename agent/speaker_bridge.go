package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// BridgeClient talks to the optional local PC speaker bridge (strictly Bearer-auth read-only director brief,
// Telegram track sharing, and modern-Bluetooth Hue control) or directly to Telegram Bot API for standalone users.
type BridgeClient struct {
	getCfg func() SpeakerConfig
}

func NewBridgeClient(getCfg func() SpeakerConfig) *BridgeClient {
	return &BridgeClient{getCfg: getCfg}
}

func (b *BridgeClient) doBridgeJSON(ctx context.Context, method, path string, payload any) ([]byte, error) {
	return b.doBridgeJSONTimeout(ctx, method, path, payload, 10*time.Second)
}

func (b *BridgeClient) doBridgeJSONTimeout(ctx context.Context, method, path string, payload any, timeout time.Duration) ([]byte, error) {
	cfg := b.getCfg()
	base := strings.TrimRight(strings.TrimSpace(cfg.BridgeURL), "/")
	if base == "" {
		return nil, errors.New("bridge_url не задан")
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	tok := strings.TrimSpace(cfg.BridgeToken)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, errors.New(sanitizeErrText(err, tok))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, errors.New(sanitizeErrText(err, tok))
	}
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		if tok != "" {
			msg = strings.ReplaceAll(msg, tok, "***")
		}
		if len(msg) > 160 {
			msg = msg[:160]
		}
		return nil, fmt.Errorf("bridge HTTP %d: %s", resp.StatusCode, msg)
	}
	return data, nil
}

// ShareTrack sends a track card to Telegram directly (if tg_bot_token + tg_chat_id are configured)
// or via the local PC speaker bridge.
func (b *BridgeClient) ShareTrack(ctx context.Context, title, artist, trackURL string) (string, error) {
	title = strings.TrimSpace(title)
	artist = strings.TrimSpace(artist)
	trackURL = strings.TrimSpace(trackURL)
	if title == "" && artist == "" {
		return "", errors.New("сейчас ничего не играет")
	}

	cfg := b.getCfg()
	tgTok := strings.TrimSpace(cfg.TGBotToken)
	tgCID := strings.TrimSpace(cfg.TGChatID)
	if tgTok != "" && tgCID != "" {
		var text string
		if artist != "" && title != "" {
			text = fmt.Sprintf("🎵 %s — %s", artist, title)
		} else if title != "" {
			text = "🎵 " + title
		} else {
			text = "🎵 " + artist
		}
		if strings.HasPrefix(trackURL, "http://") || strings.HasPrefix(trackURL, "https://") {
			text += "\n" + trackURL
		}
		endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", url.PathEscape(tgTok))
		body, _ := json.Marshal(map[string]any{
			"chat_id": tgCID,
			"text":    text,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return "", errors.New(sanitizeErrText(err, tgTok))
		}
		req.Header.Set("Content-Type", "application/json")
		client := NewSplitHTTPClient(cfg.ProxyURL, 10*time.Second)
		resp, err := client.Do(req)
		if err != nil {
			return "", errors.New(sanitizeErrText(err, tgTok))
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		if resp.StatusCode >= 300 {
			return "", fmt.Errorf("telegram HTTP %d", resp.StatusCode)
		}
		var out struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || !out.OK {
			return "", errors.New("telegram вернул ошибку")
		}
		return "Отправила трек в Telegram", nil
	}

	if strings.TrimSpace(cfg.BridgeURL) == "" {
		return "", errors.New("ни tg_bot_token, ни bridge_url не настроены")
	}
	ctxReq, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := b.doBridgeJSON(ctxReq, http.MethodPost, "/api/tg/share_track", map[string]string{
		"title":  title,
		"artist": artist,
		"url":    trackURL,
	})
	if err != nil {
		return "", err
	}
	return "Отправила трек в Telegram", nil
}

// DirectorSummary reads a concise read-only status brief from the local PC bridge.
func (b *BridgeClient) DirectorSummary(ctx context.Context) (string, error) {
	ctxReq, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	data, err := b.doBridgeJSON(ctxReq, http.MethodGet, "/api/director/summary", nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	s := strings.TrimSpace(out.Summary)
	if s == "" {
		return "Сводка от директора пока пустая.", nil
	}
	return s, nil
}

// ShowBuran asks the local PC bridge to display the Buran flame backdrop on the studio TV.
func (b *BridgeClient) ShowBuran(ctx context.Context) error {
	ctxReq, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	_, err := b.doBridgeJSONTimeout(ctxReq, http.MethodPost, "/api/tv/show_buran", map[string]any{}, 25*time.Second)
	return err
}

// StopBuran stops the active Chromecast Buran session so the TV does not auto-wake after turning off.
func (b *BridgeClient) StopBuran(ctx context.Context) error {
	ctxReq, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	_, err := b.doBridgeJSONTimeout(ctxReq, http.MethodPost, "/api/tv/stop_buran", map[string]any{}, 6*time.Second)
	return err
}
