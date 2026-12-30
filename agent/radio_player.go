package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hajimehoshi/go-mp3"
)

type RadioStation struct {
	Title   string
	URL     string
	Aliases []string
}

var builtinRURadio = []RadioStation{
	{"Европа Плюс", "https://ep256.hostingradio.ru:8052/europaplus256.mp3", []string{"европа плюс", "европа", "europa plus", "europa"}},
	{"Ретро FM", "https://retroserver.streamr.ru:8043/retro256.mp3", []string{"ретро фм", "ретро fm", "ретро", "retro fm"}},
	{"Наше Радио", "https://nashe1.hostingradio.ru/nashe-256", []string{"наше радио", "наше", "nashe"}},
	{"Радио Джаз", "https://nashe1.hostingradio.ru/jazz-256", []string{"радио джаз", "джаз", "jazz"}},
	{"Бизнес FM", "https://bfm.hostingradio.ru:9075/fm", []string{"бизнес фм", "бизнес fm", "бизнес", "business fm"}},
	{"Радио Маяк", "https://icecast-vgtrk.cdnvideo.ru/mayakfm_mp3_192kbps", []string{"радио маяк", "маяк", "mayak"}},
	{"Вести FM", "https://icecast-vgtrk.cdnvideo.ru/vestifm_mp3_192kbps", []string{"вести фм", "вести fm", "вести", "vesti"}},
	{"Серебряный Дождь", "https://silverrain.hostingradio.ru/silver128.mp3", []string{"серебряный дождь", "дождь", "silver rain"}},
	{"Релакс FM", "https://pub0201.101.ru/stream/trust/mp3/128/24", []string{"релакс фм", "релакс fm", "релакс", "relax fm"}},
}

// BuiltinRadioTitles returns the ordered list of built-in Russian radio station titles.
func BuiltinRadioTitles() []string {
	out := make([]string, len(builtinRURadio))
	for i, st := range builtinRURadio {
		out[i] = st.Title
	}
	return out
}

func ResolveRURadio(query string) (RadioStation, bool) {
	norm := strings.ToLower(strings.TrimSpace(query))
	norm = strings.ReplaceAll(norm, "ё", "е")
	norm = strings.ReplaceAll(norm, "-", " ")
	if norm == "" {
		return builtinRURadio[0], true
	}
	for _, st := range builtinRURadio {
		for _, a := range st.Aliases {
			an := strings.ReplaceAll(a, "-", " ")
			if strings.Contains(norm, an) || strings.Contains(an, norm) {
				return st, true
			}
		}
	}
	return RadioStation{}, false
}

// RadioPlayer streams MP3 directly inside the AS09A binary without ffmpeg or PC.
type RadioPlayer struct {
	audio    *AudioEngine
	proxyFn  func() string
	customFn func() []CustomRadioStation
	mu       sync.Mutex
	cancel   context.CancelFunc
	playing  bool
	station  string
	bytesOut int64
}

func NewRadioPlayer(audio *AudioEngine, proxyFn func() string) *RadioPlayer {
	return &RadioPlayer{audio: audio, proxyFn: proxyFn}
}

func (r *RadioPlayer) SetCustomStationsProvider(fn func() []CustomRadioStation) {
	r.mu.Lock()
	r.customFn = fn
	r.mu.Unlock()
}

func (r *RadioPlayer) allStations() []RadioStation {
	r.mu.Lock()
	fn := r.customFn
	r.mu.Unlock()
	var custom []CustomRadioStation
	if fn != nil {
		custom = fn()
	}
	out := make([]RadioStation, 0, len(custom)+len(builtinRURadio))
	seen := map[string]bool{}
	for _, c := range custom {
		t := strings.TrimSpace(c.Title)
		u := strings.TrimSpace(c.URL)
		if t == "" || u == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, RadioStation{Title: t, URL: u, Aliases: []string{strings.ToLower(t)}})
	}
	for _, st := range builtinRURadio {
		if seen[strings.ToLower(st.Title)] {
			continue
		}
		out = append(out, st)
	}
	return out
}

// AllTitles returns user custom stations followed by built-in Russian radio titles.
func (r *RadioPlayer) AllTitles() []string {
	sts := r.allStations()
	out := make([]string, len(sts))
	for i, st := range sts {
		out[i] = st.Title
	}
	return out
}

func (r *RadioPlayer) Status() (playing bool, station string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.playing, r.station
}

func (r *RadioPlayer) Stop() {
	r.mu.Lock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	r.playing = false
	r.station = ""
	r.mu.Unlock()
	if r.audio != nil {
		r.audio.ClearMusic()
	}
}

// StepStation switches to the next (+1) or previous (-1) radio station (including custom stations).
func (r *RadioPlayer) StepStation(delta int) (string, error) {
	all := r.allStations()
	if len(all) == 0 {
		return "", errors.New("нет доступных радиостанций")
	}
	r.mu.Lock()
	cur := r.station
	r.mu.Unlock()
	idx := 0
	for i, st := range all {
		if st.Title == cur {
			idx = i
			break
		}
	}
	n := len(all)
	next := ((idx+delta)%n + n) % n
	return all[next].Title, r.PlayURL(all[next].Title, all[next].URL)
}

func (r *RadioPlayer) PlayStation(query string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(query))
	norm = strings.ReplaceAll(norm, "ё", "е")
	if norm != "" {
		for _, st := range r.allStations() {
			tNorm := strings.ReplaceAll(strings.ToLower(st.Title), "ё", "е")
			if tNorm == norm || strings.Contains(norm, tNorm) {
				return st.Title, r.PlayURL(st.Title, st.URL)
			}
		}
	}
	st, ok := ResolveRURadio(query)
	if !ok {
		found, err := r.searchRadioBrowserMP3(query)
		if err != nil {
			return "", err
		}
		st = found
	}
	return st.Title, r.PlayURL(st.Title, st.URL)
}

func (r *RadioPlayer) PlayURL(title, streamURL string) error {
	if !strings.HasPrefix(streamURL, "http://") && !strings.HasPrefix(streamURL, "https://") {
		return errors.New("некорректный URL потока")
	}
	r.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.cancel = cancel
	r.playing = true
	r.station = title
	r.bytesOut = 0
	r.mu.Unlock()

	go r.streamLoop(ctx, title, streamURL)
	return nil
}

func (r *RadioPlayer) searchRadioBrowserMP3(query string) (RadioStation, error) {
	proxyURL := ""
	if r.proxyFn != nil {
		proxyURL = r.proxyFn()
	}
	client := NewSplitHTTPClient(proxyURL, 6*time.Second)
	u := "https://de1.api.radio-browser.info/json/stations/search?countrycode=RU&codec=MP3&hidebroken=true&order=clickcount&reverse=true&limit=3&name=" + url.QueryEscape(strings.TrimSpace(query))
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return RadioStation{}, err
	}
	req.Header.Set("User-Agent", "takt-speaker/0.2")
	resp, err := client.Do(req)
	if err != nil {
		return RadioStation{}, err
	}
	defer resp.Body.Close()
	var items []struct {
		Name        string `json:"name"`
		URLResolved string `json:"url_resolved"`
		URL         string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return RadioStation{}, err
	}
	for _, it := range items {
		su := strings.TrimSpace(it.URLResolved)
		if su == "" {
			su = strings.TrimSpace(it.URL)
		}
		if strings.HasPrefix(su, "http://") || strings.HasPrefix(su, "https://") {
			return RadioStation{Title: it.Name, URL: su}, nil
		}
	}
	return RadioStation{}, fmt.Errorf("станция «%s» не найдена", query)
}

func (r *RadioPlayer) streamLoop(ctx context.Context, title, streamURL string) {
	defer func() {
		r.mu.Lock()
		if r.station == title {
			r.playing = false
			r.station = ""
		}
		r.mu.Unlock()
	}()

	proxyURL := ""
	if r.proxyFn != nil {
		proxyURL = r.proxyFn()
	}
	client := NewSplitHTTPClient(proxyURL, 0)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		log.Printf("[radio] req err: %v", err)
		return
	}
	req.Header.Set("User-Agent", "takt-speaker/0.2")
	req.Header.Set("Icy-MetaData", "0")

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[radio] connect err (%s): %v", title, err)
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Printf("[radio] HTTP %d for %s", resp.StatusCode, title)
		return
	}
	dec, err := mp3.NewDecoder(bufio.NewReaderSize(resp.Body, 128*1024))
	if err != nil {
		log.Printf("[radio] mp3 init err (%s): %v", title, err)
		return
	}
	srcRate := dec.SampleRate()
	if srcRate <= 0 {
		srcRate = 44100
	}
	log.Printf("[radio] playing %q (%d Hz stereo via go-mp3)", title, srcRate)

	// Read stereo s16le chunks (~100ms) and resample to 48000 Hz stereo s16le
	inBuf := make([]byte, 16384)
	var rem []byte
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		n, err := dec.Read(inBuf)
		if n > 0 {
			data := append(rem, inBuf[:n]...)
			aligned := (len(data) / 4) * 4
			rem = append([]byte(nil), data[aligned:]...)
			if aligned > 0 {
				pcm48 := resampleStereoTo48k(data[:aligned], srcRate)
				if r.audio != nil {
					if !r.audio.PushMusicBlocking(ctx, pcm48) {
						return
					}
				}
				r.mu.Lock()
				r.bytesOut += int64(len(pcm48))
				r.mu.Unlock()
			}
		}
		if err != nil {
			if err != io.EOF && ctx.Err() == nil {
				log.Printf("[radio] stream ended (%s): %v", title, err)
			}
			return
		}
	}
}

// resampleStereoTo48k linearly resamples stereo s16le PCM to 48000 Hz stereo s16le.
func resampleStereoTo48k(in []byte, srcRate int) []byte {
	if srcRate == 48000 || srcRate <= 0 {
		out := make([]byte, len(in))
		copy(out, in)
		return out
	}
	inFrames := len(in) / 4
	if inFrames == 0 {
		return nil
	}
	outFrames := int(float64(inFrames) * 48000.0 / float64(srcRate))
	if outFrames <= 0 {
		return nil
	}
	out := make([]byte, outFrames*4)
	ratio := float64(srcRate) / 48000.0
	for i := 0; i < outFrames; i++ {
		pos := float64(i) * ratio
		idx := int(pos)
		if idx >= inFrames-1 {
			copy(out[i*4:i*4+4], in[(inFrames-1)*4:(inFrames-1)*4+4])
			continue
		}
		frac := pos - float64(idx)
		l0 := float64(int16(binary.LittleEndian.Uint16(in[idx*4 : idx*4+2])))
		r0 := float64(int16(binary.LittleEndian.Uint16(in[idx*4+2 : idx*4+4])))
		l1 := float64(int16(binary.LittleEndian.Uint16(in[(idx+1)*4 : (idx+1)*4+2])))
		r1 := float64(int16(binary.LittleEndian.Uint16(in[(idx+1)*4+2 : (idx+1)*4+4])))
		l := int16(l0 + (l1-l0)*frac)
		rr := int16(r0 + (r1-r0)*frac)
		binary.LittleEndian.PutUint16(out[i*4:i*4+2], uint16(l))
		binary.LittleEndian.PutUint16(out[i*4+2:i*4+4], uint16(rr))
	}
	return out
}
