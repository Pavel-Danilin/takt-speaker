package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	ymSignSalt       = "XGRlBW9FXlekgbPrRHuSiA"
	defaultYMAPIBase = "https://api.music.yandex.net"
)

type ymTrack struct {
	ID     string
	Title  string
	Artist string
}

// TrackURL returns a shareable link to the track on Yandex Music.
func (t ymTrack) TrackURL() string {
	if t.ID == "" {
		return ""
	}
	return "https://music.yandex.ru/track/" + t.ID
}

// YandexMusicNative plays tracks directly from api.music.yandex.net inside AS09A.
type YandexMusicNative struct {
	getCfg  func() SpeakerConfig
	radio   *RadioPlayer
	apiBase string

	mu    sync.Mutex
	uid   string
	queue []ymTrack
	idx   int
	wave  bool
}

func NewYandexMusicNative(getCfg func() SpeakerConfig, radio *RadioPlayer) *YandexMusicNative {
	return &YandexMusicNative{
		getCfg:  getCfg,
		radio:   radio,
		apiBase: defaultYMAPIBase,
	}
}

func (y *YandexMusicNative) baseURL() string {
	if y.apiBase != "" {
		return strings.TrimRight(y.apiBase, "/")
	}
	return defaultYMAPIBase
}

func (y *YandexMusicNative) apiDo(ctx context.Context, method, path string, form url.Values) ([]byte, error) {
	cfg := y.getCfg()
	tok := strings.Split(strings.TrimSpace(cfg.YandexMusicToken), "&")[0]
	if tok == "" {
		return nil, errors.New("Yandex Music token не задан в панели")
	}
	var bodyReader io.Reader
	if form != nil {
		bodyReader = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, y.baseURL()+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "OAuth "+tok)
	req.Header.Set("X-Yandex-Music-Client", "YandexMusicAndroid/24023621")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	client := NewSplitHTTPClient(cfg.ProxyURL, 10*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
		return nil, fmt.Errorf("YM HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return io.ReadAll(resp.Body)
}

func (y *YandexMusicNative) apiGet(ctx context.Context, path string) ([]byte, error) {
	return y.apiDo(ctx, http.MethodGet, path, nil)
}

func (y *YandexMusicNative) apiPost(ctx context.Context, path string, form url.Values) ([]byte, error) {
	if form == nil {
		form = url.Values{}
	}
	return y.apiDo(ctx, http.MethodPost, path, form)
}

func (y *YandexMusicNative) ensureUID(ctx context.Context) (string, error) {
	y.mu.Lock()
	if y.uid != "" {
		u := y.uid
		y.mu.Unlock()
		return u, nil
	}
	y.mu.Unlock()

	b, err := y.apiGet(ctx, "/account/status")
	if err != nil {
		return "", err
	}
	var st struct {
		Result struct {
			Account struct {
				UID json.Number `json:"uid"`
			} `json:"account"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return "", err
	}
	uid := strings.TrimSpace(st.Result.Account.UID.String())
	if uid == "" || uid == "0" {
		return "", errors.New("не удалось определить аккаунт Яндекс Музыки")
	}
	y.mu.Lock()
	y.uid = uid
	y.mu.Unlock()
	return uid, nil
}

func (y *YandexMusicNative) resolveDirectMP3(ctx context.Context, trackID string) (string, error) {
	b, err := y.apiGet(ctx, fmt.Sprintf("/tracks/%s/download-info", url.PathEscape(trackID)))
	if err != nil {
		return "", err
	}
	var di struct {
		Result []struct {
			Codec           string `json:"codec"`
			BitrateInKbps   int    `json:"bitrateInKbps"`
			DownloadInfoURL string `json:"downloadInfoUrl"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b, &di); err != nil {
		return "", err
	}
	bestURL := ""
	bestBitrate := 0
	for _, item := range di.Result {
		if item.Codec == "mp3" && item.DownloadInfoURL != "" && item.BitrateInKbps >= bestBitrate {
			bestBitrate = item.BitrateInKbps
			bestURL = item.DownloadInfoURL
		}
	}
	if bestURL == "" {
		return "", errors.New("не найдена MP3-ссылка трека")
	}
	client := NewSplitHTTPClient(y.getCfg().ProxyURL, 8*time.Second)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, bestURL, nil)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var x struct {
		Host string `xml:"host"`
		Path string `xml:"path"`
		TS   string `xml:"ts"`
		S    string `xml:"s"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&x); err != nil {
		return "", err
	}
	sum := md5.Sum([]byte(ymSignSalt + strings.TrimPrefix(x.Path, "/") + x.S))
	sign := hex.EncodeToString(sum[:])
	return fmt.Sprintf("https://%s/get-mp3/%s/%s%s", x.Host, sign, x.TS, x.Path), nil
}

func firstArtistName(artists []struct {
	Name string `json:"name"`
}) string {
	if len(artists) == 0 {
		return ""
	}
	return strings.TrimSpace(artists[0].Name)
}

func (y *YandexMusicNative) fetchWaveTracks(ctx context.Context) ([]ymTrack, error) {
	b, err := y.apiGet(ctx, "/rotor/station/user:onyourwave/tracks")
	if err != nil {
		return nil, err
	}
	var wr struct {
		Result struct {
			Sequence []struct {
				Track struct {
					ID      json.Number `json:"id"`
					Title   string      `json:"title"`
					Artists []struct {
						Name string `json:"name"`
					} `json:"artists"`
				} `json:"track"`
			} `json:"sequence"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b, &wr); err != nil || len(wr.Result.Sequence) == 0 {
		return nil, errors.New("Моя волна вернула пустой список")
	}
	out := make([]ymTrack, 0, len(wr.Result.Sequence))
	for _, s := range wr.Result.Sequence {
		id := strings.TrimSpace(s.Track.ID.String())
		if id == "" {
			continue
		}
		out = append(out, ymTrack{
			ID:     id,
			Title:  strings.TrimSpace(s.Track.Title),
			Artist: firstArtistName(s.Track.Artists),
		})
		if len(out) >= 20 {
			break
		}
	}
	if len(out) == 0 {
		return nil, errors.New("Моя волна вернула пустой список")
	}
	return out, nil
}

func (y *YandexMusicNative) playIndex(ctx context.Context, idx int) (string, error) {
	y.mu.Lock()
	if idx < 0 || idx >= len(y.queue) {
		y.mu.Unlock()
		return "", errors.New("очередь треков пуста")
	}
	tr := y.queue[idx]
	y.idx = idx
	y.mu.Unlock()

	mp3URL, err := y.resolveDirectMP3(ctx, tr.ID)
	if err != nil {
		return "", err
	}
	label := "Яндекс: " + tr.Title
	if tr.Artist != "" {
		label = "Яндекс: " + tr.Artist + " — " + tr.Title
	}
	if err := y.radio.PlayURL(label, mp3URL); err != nil {
		return "", err
	}
	return tr.Title, nil
}

func (y *YandexMusicNative) PlayQuery(ctx context.Context, query string) (string, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	wantWave := q == "" || strings.Contains(q, "волн") || strings.Contains(q, "поток") || strings.Contains(q, "что-нибудь")
	var tracks []ymTrack
	var err error
	if wantWave {
		tracks, err = y.fetchWaveTracks(ctx)
		if err != nil {
			return "", err
		}
	} else {
		b, err := y.apiGet(ctx, "/search?type=track&page=0&text="+url.QueryEscape(query))
		if err != nil {
			return "", err
		}
		var sr struct {
			Result struct {
				Tracks struct {
					Results []struct {
						ID      json.Number `json:"id"`
						Title   string      `json:"title"`
						Artists []struct {
							Name string `json:"name"`
						} `json:"artists"`
					} `json:"results"`
				} `json:"tracks"`
			} `json:"result"`
		}
		if err := json.Unmarshal(b, &sr); err != nil || len(sr.Result.Tracks.Results) == 0 {
			return "", fmt.Errorf("трек «%s» не найден", query)
		}
		for _, r := range sr.Result.Tracks.Results {
			id := strings.TrimSpace(r.ID.String())
			if id == "" {
				continue
			}
			tracks = append(tracks, ymTrack{
				ID:     id,
				Title:  strings.TrimSpace(r.Title),
				Artist: firstArtistName(r.Artists),
			})
			if len(tracks) >= 20 {
				break
			}
		}
	}
	y.mu.Lock()
	y.queue = tracks
	y.idx = 0
	y.wave = wantWave
	y.mu.Unlock()
	return y.playIndex(ctx, 0)
}

func (y *YandexMusicNative) IsActive() bool {
	if y.radio == nil {
		return false
	}
	playing, st := y.radio.Status()
	return playing && strings.HasPrefix(st, "Яндекс:")
}

func (y *YandexMusicNative) CurrentTrack() (ymTrack, bool) {
	y.mu.Lock()
	defer y.mu.Unlock()
	if y.idx < 0 || y.idx >= len(y.queue) {
		return ymTrack{}, false
	}
	return y.queue[y.idx], true
}

func (y *YandexMusicNative) NextTrack(ctx context.Context) (string, error) {
	y.mu.Lock()
	nextIdx := y.idx + 1
	qLen := len(y.queue)
	isWave := y.wave
	y.mu.Unlock()

	if qLen == 0 {
		return y.PlayQuery(ctx, "мою волну")
	}
	if nextIdx >= qLen {
		if isWave {
			more, err := y.fetchWaveTracks(ctx)
			if err != nil {
				return "", err
			}
			y.mu.Lock()
			y.queue = more
			y.idx = 0
			y.mu.Unlock()
			return y.playIndex(ctx, 0)
		}
		nextIdx = 0
	}
	return y.playIndex(ctx, nextIdx)
}

func (y *YandexMusicNative) PrevTrack(ctx context.Context) (string, error) {
	y.mu.Lock()
	prevIdx := y.idx - 1
	qLen := len(y.queue)
	y.mu.Unlock()

	if qLen == 0 {
		return "", errors.New("очередь треков пуста")
	}
	if prevIdx < 0 {
		prevIdx = qLen - 1
	}
	return y.playIndex(ctx, prevIdx)
}

func (y *YandexMusicNative) LikeCurrentTrack(ctx context.Context) (string, error) {
	tr, ok := y.CurrentTrack()
	if !ok {
		return "", errors.New("сейчас ничего не играет в Яндекс Музыке")
	}
	uid, err := y.ensureUID(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{"track-ids": {tr.ID}}
	if _, err := y.apiPost(ctx, fmt.Sprintf("/users/%s/likes/tracks/add-multiple", url.PathEscape(uid)), form); err != nil {
		return "", err
	}
	return tr.Title, nil
}

func normalizePlaylistName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.ReplaceAll(s, "ё", "е")
}

func (y *YandexMusicNative) AddCurrentToPlaylist(ctx context.Context, playlistName string) (string, error) {
	tr, ok := y.CurrentTrack()
	if !ok {
		return "", errors.New("сейчас ничего не играет в Яндекс Музыке")
	}
	target := strings.TrimSpace(playlistName)
	if target == "" {
		return "", errors.New("пустое название плейлиста")
	}
	uid, err := y.ensureUID(ctx)
	if err != nil {
		return "", err
	}
	b, err := y.apiGet(ctx, fmt.Sprintf("/users/%s/playlists/list", url.PathEscape(uid)))
	if err != nil {
		return "", err
	}
	var plResp struct {
		Result []struct {
			Kind     int    `json:"kind"`
			Title    string `json:"title"`
			Revision int    `json:"revision"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b, &plResp); err != nil {
		return "", err
	}
	normTarget := normalizePlaylistName(target)
	kind := 0
	rev := 1
	foundTitle := ""
	for _, p := range plResp.Result {
		np := normalizePlaylistName(p.Title)
		if np == normTarget {
			kind, rev, foundTitle = p.Kind, p.Revision, p.Title
			break
		}
		if kind == 0 && (strings.Contains(np, normTarget) || strings.Contains(normTarget, np)) {
			kind, rev, foundTitle = p.Kind, p.Revision, p.Title
		}
	}
	created := false
	if kind == 0 {
		cb, err := y.apiPost(ctx, fmt.Sprintf("/users/%s/playlists/create", url.PathEscape(uid)), url.Values{
			"title":      {target},
			"visibility": {"private"},
		})
		if err != nil {
			return "", err
		}
		var cr struct {
			Result struct {
				Kind     int    `json:"kind"`
				Title    string `json:"title"`
				Revision int    `json:"revision"`
			} `json:"result"`
		}
		if err := json.Unmarshal(cb, &cr); err != nil || cr.Result.Kind == 0 {
			return "", errors.New("не удалось создать плейлист")
		}
		kind, rev, foundTitle = cr.Result.Kind, cr.Result.Revision, cr.Result.Title
		if foundTitle == "" {
			foundTitle = target
		}
		created = true
	}
	diffJSON := fmt.Sprintf(`[{"op":"insert","at":0,"tracks":[{"id":%q}]}]`, tr.ID)
	if _, err := y.apiPost(ctx, fmt.Sprintf("/users/%s/playlists/%d/change-relative", url.PathEscape(uid), kind), url.Values{
		"diff":     {diffJSON},
		"revision": {fmt.Sprintf("%d", rev)},
	}); err != nil {
		return "", err
	}
	if created {
		return fmt.Sprintf("Создала плейлист «%s» и добавила «%s»", foundTitle, tr.Title), nil
	}
	return fmt.Sprintf("Добавила «%s» в плейлист «%s»", tr.Title, foundTitle), nil
}
