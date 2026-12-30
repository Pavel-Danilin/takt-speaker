package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type ChatTurn struct {
	Role string `json:"role"` // "user" | "assistant"
	Text string `json:"text"`
}

type AskResult struct {
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	Reply     string  `json:"reply"`
	InTokens  int     `json:"in_tokens"`
	OutTokens int     `json:"out_tokens"`
	RUB       float64 `json:"rub"`
	LatencyMS int64   `json:"latency_ms"`
}

// CascadeLLM executes text prompts via Gemini Free, OpenRouter, DeepSeek, Ollama, Yandex AI (RU), GigaChat (RU), or experimental ChatGPT OAuth.
type CascadeLLM struct {
	getCfg func() SpeakerConfig
	costs  *CostTracker

	mu           sync.Mutex
	gigaToken    string
	gigaTokenExp time.Time
}

func NewCascadeLLM(getCfg func() SpeakerConfig, costs *CostTracker) *CascadeLLM {
	return &CascadeLLM{getCfg: getCfg, costs: costs}
}

func (c *CascadeLLM) Ask(ctx context.Context, userText string) (AskResult, error) {
	return c.AskWithHistory(ctx, nil, userText)
}

func (c *CascadeLLM) AskWithHistory(ctx context.Context, history []ChatTurn, userText string) (AskResult, error) {
	cfg := c.getCfg()
	start := time.Now()
	text := strings.TrimSpace(userText)
	if text == "" {
		return AskResult{}, errors.New("пустой запрос")
	}

	var res AskResult
	var err error
	switch cfg.Provider {
	case "gemini_free":
		model := cfg.Model
		if model == "" || model == "gemini-4-live" || model == "gemini-live-1" || model == "gemini-4-flash" {
			model = "gemini-3.5-flash-lite"
		}
		res, err = c.askGeminiFree(ctx, cfg, model, history, text)
	case "chatgpt_experimental":
		res, err = c.askChatGPTSubscription(ctx, cfg, text)
	case "openrouter":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			base = "https://openrouter.ai/api"
		}
		model := cfg.Model
		if model == "" || model == "gemini-4-live" {
			model = "deepseek/deepseek-chat-v3:free"
		}
		res, err = c.askOpenAICompat(ctx, cfg, base+"/v1/chat/completions", model, cfg.KeyForProvider("openrouter"), history, text)
	case "deepseek":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			base = "https://api.deepseek.com"
		}
		model := cfg.Model
		if model == "" || model == "gemini-4-live" {
			model = "deepseek-chat"
		}
		res, err = c.askOpenAICompat(ctx, cfg, base+"/v1/chat/completions", model, cfg.KeyForProvider("deepseek"), history, text)
	case "yandex_ai":
		res, err = c.askYandexAI(ctx, cfg, history, text)
	case "gigachat":
		res, err = c.askGigaChat(ctx, cfg, history, text)
	case "ollama":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" {
			return AskResult{}, errors.New("укажи адрес Ollama (например, http://192.168.1.100:11434)")
		}
		model := cfg.Model
		if model == "" || model == "gemini-4-live" {
			model = "llama3.2:3b"
		}
		res, err = c.askOpenAICompat(ctx, cfg, base+"/v1/chat/completions", model, "", history, text)
	default:
		return AskResult{}, fmt.Errorf("текстовый запрос /api/ask не поддерживается для провайдера %q (переключись на gemini_free, yandex_ai, gigachat, openrouter, deepseek, ollama или chatgpt_experimental)", cfg.Provider)
	}
	if err != nil {
		return AskResult{}, err
	}
	res.LatencyMS = time.Since(start).Milliseconds()
	if c.costs != nil {
		entry := c.costs.Record(CostEntry{
			Provider:     res.Provider,
			Model:        res.Model,
			InTextTok:    res.InTokens,
			OutTextTok:   res.OutTokens,
			LatencyMS:    res.LatencyMS,
			Note:         "api_ask",
		})
		res.RUB = entry.RUB
	}
	return res, nil
}

func (c *CascadeLLM) askOpenAICompat(ctx context.Context, cfg SpeakerConfig, endpoint, model, apiKey string, history []ChatTurn, userText string) (AskResult, error) {
	msgs := make([]map[string]string, 0, len(history)+2)
	msgs = append(msgs, map[string]string{"role": "system", "content": cfg.EffectiveSystemPrompt()})
	for _, h := range history {
		role := "user"
		if h.Role == "assistant" || h.Role == "model" {
			role = "assistant"
		}
		if t := strings.TrimSpace(h.Text); t != "" {
			msgs = append(msgs, map[string]string{"role": role, "content": t})
		}
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": userText})
	payload := map[string]any{
		"model":       model,
		"messages":    msgs,
		"max_tokens":  260,
		"temperature": 0.5,
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return AskResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}
	if cfg.Provider == "openrouter" {
		req.Header.Set("HTTP-Referer", "https://taktlab.ru")
		req.Header.Set("X-Title", "TAKT Speaker AS09A")
	}
	client := NewSplitHTTPClient(cfg.ProxyURL, 25*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return AskResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return AskResult{}, err
	}
	if resp.StatusCode >= 300 {
		return AskResult{}, fmt.Errorf("%s HTTP %d: %s", cfg.Provider, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return AskResult{}, err
	}
	reply := ""
	if len(out.Choices) > 0 {
		reply = strings.TrimSpace(out.Choices[0].Message.Content)
	}
	return AskResult{
		Provider:  cfg.Provider,
		Model:     model,
		Reply:     reply,
		InTokens:  out.Usage.PromptTokens,
		OutTokens: out.Usage.CompletionTokens,
	}, nil
}

// askChatGPTSubscription uses an experimental OAuth Bearer token against chatgpt.com/backend-api/codex/responses.
// Note: personal subscription routing is experimental (rolling token expiry, non-commercial use, ToS caveats).
func (c *CascadeLLM) askChatGPTSubscription(ctx context.Context, cfg SpeakerConfig, userText string) (AskResult, error) {
	tok := strings.TrimSpace(cfg.ChatGPTToken)
	if tok == "" {
		return AskResult{}, errors.New("укажи OAuth Bearer token ChatGPT (эксперимент) в настройках")
	}
	endpoint := strings.TrimSpace(cfg.BaseURL)
	if endpoint == "" {
		endpoint = "https://chatgpt.com/backend-api/codex/responses"
	}
	model := cfg.Model
	if model == "" || model == "gemini-4-live" {
		model = "gpt-5"
	}
	payload := map[string]any{
		"model":        model,
		"instructions": cfg.EffectiveSystemPrompt(),
		"input": []map[string]any{
			{
				"role": "user",
				"content": []map[string]string{
					{"type": "input_text", "text": userText},
				},
			},
		},
		"store":  false,
		"stream": true,
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return AskResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("Authorization", "Bearer "+tok)

	client := NewSplitHTTPClient(cfg.ProxyURL, 30*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return AskResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 600))
		return AskResult{}, fmt.Errorf("ChatGPT OAuth HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var reply strings.Builder
	var inTok, outTok int
	if strings.Contains(ct, "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 512*1024)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if raw == "" || raw == "[DONE]" {
				continue
			}
			var ev map[string]any
			if json.Unmarshal([]byte(raw), &ev) != nil {
				continue
			}
			if ev["type"] == "response.output_text.delta" {
				if d, ok := ev["delta"].(string); ok {
					reply.WriteString(d)
				}
			}
			if u, ok := ev["usage"].(map[string]any); ok {
				if v, ok := u["input_tokens"].(float64); ok {
					inTok = int(v)
				}
				if v, ok := u["output_tokens"].(float64); ok {
					outTok = int(v)
				}
			}
		}
	} else {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var obj struct {
			OutputText string `json:"output_text"`
			Output     []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
		}
		if json.Unmarshal(raw, &obj) == nil {
			if obj.OutputText != "" {
				reply.WriteString(obj.OutputText)
			} else {
				for _, o := range obj.Output {
					for _, c := range o.Content {
						reply.WriteString(c.Text)
					}
				}
			}
		}
	}
	return AskResult{
		Provider:  "chatgpt_experimental",
		Model:     model,
		Reply:     strings.TrimSpace(reply.String()),
		InTokens:  inTok,
		OutTokens: outTok,
	}, nil
}

// askGeminiFree calls the Gemini Free Tier REST endpoint (0 RUB within daily quota)
// with live Moscow date, rolling dialog history, and Google Search grounding.
func (c *CascadeLLM) askGeminiFree(ctx context.Context, cfg SpeakerConfig, model string, history []ChatTurn, userText string) (AskResult, error) {
	res, status, err := c.doGeminiFree(ctx, cfg, model, history, userText, true)
	if err != nil && status == http.StatusBadRequest {
		// Safety fallback if search tool is rejected on a specific model/region.
		res, _, err = c.doGeminiFree(ctx, cfg, model, history, userText, false)
	}
	return res, err
}

func (c *CascadeLLM) doGeminiFree(ctx context.Context, cfg SpeakerConfig, model string, history []ChatTurn, userText string, withSearch bool) (AskResult, int, error) {
	key := cfg.KeyForProvider("gemini_free")
	if key == "" {
		return AskResult{}, 0, errors.New("укажи Gemini API key в настройках")
	}
	msk := time.FixedZone("MSK", 3*3600)
	sysText := fmt.Sprintf("%s Сегодня %s (Москва).", cfg.EffectiveSystemPrompt(), time.Now().In(msk).Format("02.01.2006 15:04"))
	contents := make([]map[string]any, 0, len(history)+1)
	for _, h := range history {
		role := "user"
		if h.Role == "assistant" || h.Role == "model" {
			role = "model"
		}
		if t := strings.TrimSpace(h.Text); t != "" {
			contents = append(contents, map[string]any{
				"role":  role,
				"parts": []map[string]string{{"text": t}},
			})
		}
	}
	contents = append(contents, map[string]any{
		"role":  "user",
		"parts": []map[string]string{{"text": userText}},
	})
	endpoint := "https://generativelanguage.googleapis.com/v1beta/models/" + model + ":generateContent?key=" + key
	payload := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": sysText}},
		},
		"contents": contents,
		"generationConfig": map[string]any{
			"maxOutputTokens": 220,
			"temperature":     0.5,
		},
	}
	if withSearch {
		payload["tools"] = []map[string]any{{"googleSearch": map[string]any{}}}
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return AskResult{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := NewSplitHTTPClient(cfg.ProxyURL, 25*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return AskResult{}, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return AskResult{}, resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		return AskResult{}, resp.StatusCode, fmt.Errorf("gemini_free HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount     int `json:"promptTokenCount"`
			CandidatesTokenCount int `json:"candidatesTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return AskResult{}, resp.StatusCode, err
	}
	var reply strings.Builder
	if len(out.Candidates) > 0 {
		for _, p := range out.Candidates[0].Content.Parts {
			reply.WriteString(p.Text)
		}
	}
	return AskResult{
		Provider:  "gemini_free",
		Model:     model,
		Reply:     strings.TrimSpace(reply.String()),
		InTokens:  out.UsageMetadata.PromptTokenCount,
		OutTokens: out.UsageMetadata.CandidatesTokenCount,
	}, resp.StatusCode, nil
}

func randomUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// askYandexAI calls Yandex Cloud OpenAI-compatible API directly from RU (no proxy required).
func (c *CascadeLLM) askYandexAI(ctx context.Context, cfg SpeakerConfig, history []ChatTurn, userText string) (AskResult, error) {
	key := cfg.KeyForProvider("yandex_ai")
	folder := strings.TrimSpace(cfg.FolderID)
	if key == "" {
		return AskResult{}, errors.New("укажи API-ключ Yandex Cloud в настройках")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if endpoint == "" || !strings.Contains(endpoint, "yandex") && !strings.Contains(endpoint, "127.0.0.1") {
		endpoint = "https://llm.api.cloud.yandex.net/v1/chat/completions"
	} else if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/v1/chat/completions"
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" || strings.HasPrefix(model, "gemini") || strings.Contains(model, ":free") {
		if folder == "" {
			return AskResult{}, errors.New("укажи Folder ID Yandex Cloud (или полный URI модели gpt://<folder>/yandexgpt-lite/latest)")
		}
		model = "gpt://" + folder + "/yandexgpt-lite/latest"
	}
	msgs := make([]map[string]string, 0, len(history)+2)
	msgs = append(msgs, map[string]string{"role": "system", "content": cfg.EffectiveSystemPrompt()})
	for _, h := range history {
		role := "user"
		if h.Role == "assistant" || h.Role == "model" {
			role = "assistant"
		}
		if t := strings.TrimSpace(h.Text); t != "" {
			msgs = append(msgs, map[string]string{"role": role, "content": t})
		}
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": userText})
	payload := map[string]any{
		"model":       model,
		"messages":    msgs,
		"max_tokens":  260,
		"temperature": 0.5,
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return AskResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Api-Key "+key)
	if folder != "" {
		req.Header.Set("x-folder-id", folder)
	}
	client := NewSplitHTTPClient(cfg.ProxyURL, 25*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return AskResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return AskResult{}, err
	}
	if resp.StatusCode >= 300 {
		return AskResult{}, fmt.Errorf("yandex_ai HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return AskResult{}, err
	}
	reply := ""
	if len(out.Choices) > 0 {
		reply = strings.TrimSpace(out.Choices[0].Message.Content)
	}
	return AskResult{
		Provider:  "yandex_ai",
		Model:     model,
		Reply:     reply,
		InTokens:  out.Usage.PromptTokens,
		OutTokens: out.Usage.CompletionTokens,
	}, nil
}

//go:embed certs/russian_trusted_ca.pem
var russianTrustedCAPEM []byte

var (
	gigaClientOnce sync.Once
	gigaClientInst *http.Client
)

// gigaHTTPClient builds a scoped HTTPS client for Sber GigaChat trusting the system pool plus Russian MinTsifry root/intermediate CAs.
func gigaHTTPClient() *http.Client {
	gigaClientOnce.Do(func() {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM(russianTrustedCAPEM)
		gigaClientInst = &http.Client{
			Timeout: 25 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					RootCAs:            pool,
					MinVersion:         tls.VersionTLS12,
					InsecureSkipVerify: false,
				},
			},
		}
	})
	return gigaClientInst
}

func (c *CascadeLLM) getGigaChatToken(ctx context.Context, authKey, oauthURL string) (string, error) {
	c.mu.Lock()
	if c.gigaToken != "" && time.Now().Before(c.gigaTokenExp) {
		tok := c.gigaToken
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()

	if oauthURL == "" {
		oauthURL = "https://ngw.devices.sberbank.ru:9443/api/v2/oauth"
	}
	form := url.Values{"scope": {"GIGACHAT_API_PERS"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthURL, strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("RqUID", randomUUIDv4())
	req.Header.Set("Authorization", "Basic "+authKey)

	resp, err := gigaHTTPClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("gigachat oauth HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tokResp); err != nil || tokResp.AccessToken == "" {
		return "", fmt.Errorf("gigachat oauth invalid token response")
	}
	c.mu.Lock()
	c.gigaToken = tokResp.AccessToken
	c.gigaTokenExp = time.Now().Add(25 * time.Minute)
	c.mu.Unlock()
	return tokResp.AccessToken, nil
}

// askGigaChat calls Sber GigaChat REST API directly from RU (no proxy required).
func (c *CascadeLLM) askGigaChat(ctx context.Context, cfg SpeakerConfig, history []ChatTurn, userText string) (AskResult, error) {
	authKey := cfg.KeyForProvider("gigachat")
	if authKey == "" {
		return AskResult{}, errors.New("укажи Authorization Key GigaChat (Base64) в настройках")
	}
	chatURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	oauthURL := ""
	if chatURL == "" || (!strings.Contains(chatURL, "giga.chat") && !strings.Contains(chatURL, "sberbank") && !strings.Contains(chatURL, "127.0.0.1")) {
		chatURL = "https://api.giga.chat/v1/chat/completions"
	} else if !strings.HasSuffix(chatURL, "/chat/completions") {
		oauthURL = chatURL + "/oauth"
		chatURL = chatURL + "/v1/chat/completions"
	}
	tok, err := c.getGigaChatToken(ctx, authKey, oauthURL)
	if err != nil {
		return AskResult{}, err
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" || model == "GigaChat" || strings.HasPrefix(model, "gemini") || strings.Contains(model, ":free") {
		model = "GigaChat-2"
	}
	msgs := make([]map[string]string, 0, len(history)+2)
	msgs = append(msgs, map[string]string{"role": "system", "content": cfg.EffectiveSystemPrompt()})
	for _, h := range history {
		role := "user"
		if h.Role == "assistant" || h.Role == "model" {
			role = "assistant"
		}
		if t := strings.TrimSpace(h.Text); t != "" {
			msgs = append(msgs, map[string]string{"role": role, "content": t})
		}
	}
	msgs = append(msgs, map[string]string{"role": "user", "content": userText})
	payload := map[string]any{
		"model":       model,
		"messages":    msgs,
		"max_tokens":  260,
		"temperature": 0.5,
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(b))
	if err != nil {
		return AskResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := gigaHTTPClient().Do(req)
	if err != nil {
		return AskResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return AskResult{}, err
	}
	if resp.StatusCode >= 300 {
		return AskResult{}, fmt.Errorf("gigachat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return AskResult{}, err
	}
	reply := ""
	if len(out.Choices) > 0 {
		reply = strings.TrimSpace(out.Choices[0].Message.Content)
	}
	return AskResult{
		Provider:  "gigachat",
		Model:     model,
		Reply:     reply,
		InTokens:  out.Usage.PromptTokens,
		OutTokens: out.Usage.CompletionTokens,
	}, nil
}
