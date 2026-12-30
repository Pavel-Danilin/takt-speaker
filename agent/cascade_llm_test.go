package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestYandexAIProviderMock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Api-Key test-ya-key") {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("x-folder-id") != "b1g-test-folder" {
			t.Errorf("unexpected folder header: %q", r.Header.Get("x-folder-id"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "gpt://b1g-test-folder/yandexgpt-lite/latest" {
			t.Errorf("unexpected model: %v", body["model"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "Привет от Яндекса!"}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	defer srv.Close()

	cfg := SpeakerConfig{
		Provider: "yandex_ai",
		APIKey:   "test-ya-key",
		FolderID: "b1g-test-folder",
		BaseURL:  srv.URL,
	}
	c := NewCascadeLLM(func() SpeakerConfig { return cfg }, nil)
	res, err := c.AskWithHistory(context.Background(), []ChatTurn{{Role: "user", Text: "кто ты"}}, "привет")
	if err != nil {
		t.Fatalf("askYandexAI failed: %v", err)
	}
	if res.Reply != "Привет от Яндекса!" || res.Provider != "yandex_ai" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestGigaChatProviderMock(t *testing.T) {
	oauthHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth" {
			oauthHits++
			if r.Header.Get("Authorization") != "Basic b64-key" {
				t.Errorf("unexpected oauth auth: %q", r.Header.Get("Authorization"))
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-123"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			t.Errorf("unexpected chat auth: %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "Привет от GigaChat!"}}},
			"usage":   map[string]int{"prompt_tokens": 12, "completion_tokens": 4},
		})
	}))
	defer srv.Close()

	cfg := SpeakerConfig{
		Provider: "gigachat",
		APIKey:   "b64-key",
		BaseURL:  srv.URL,
	}
	c := NewCascadeLLM(func() SpeakerConfig { return cfg }, nil)
	res1, err := c.Ask(context.Background(), "первый")
	if err != nil {
		t.Fatalf("askGigaChat #1 failed: %v", err)
	}
	res2, err := c.Ask(context.Background(), "второй")
	if err != nil {
		t.Fatalf("askGigaChat #2 failed: %v", err)
	}
	if res1.Reply != "Привет от GigaChat!" || res2.Provider != "gigachat" {
		t.Fatalf("unexpected results: %+v / %+v", res1, res2)
	}
	if oauthHits != 1 {
		t.Fatalf("expected OAuth token cached (1 hit), got %d", oauthHits)
	}
}

func TestGigaHTTPClientStrictTLS(t *testing.T) {
	cl := gigaHTTPClient()
	tr, ok := cl.Transport.(*http.Transport)
	if !ok || tr == nil || tr.TLSClientConfig == nil {
		t.Fatalf("expected *http.Transport with non-nil TLSClientConfig")
	}
	tc := tr.TLSClientConfig
	if tc.InsecureSkipVerify {
		t.Fatalf("InsecureSkipVerify must be false for GigaChat client")
	}
	if tc.RootCAs == nil {
		t.Fatalf("RootCAs must not be nil")
	}
	if tc.MinVersion < tls.VersionTLS12 {
		t.Fatalf("MinVersion must be >= TLS 1.2, got %#x", tc.MinVersion)
	}
	parsed := 0
	rest := russianTrustedCAPEM
	for len(rest) > 0 {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(blk.Bytes); err != nil {
			t.Fatalf("invalid embedded cert #%d: %v", parsed+1, err)
		}
		parsed++
	}
	if parsed < 2 {
		t.Fatalf("expected at least 2 valid MinTsifry CA certs (root + intermediate), got %d", parsed)
	}
}
