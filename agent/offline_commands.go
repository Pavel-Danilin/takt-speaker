package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OfflineCmd represents a local command executed entirely on the speaker (0 RUB, no LLM).
type OfflineCmd struct {
	Kind   string
	IntVal int
	StrVal string
}

// stripWakePhrase removes a matched wake phrase prefix (and anything before it) from recognized text.
func stripWakePhrase(text string) string {
	norm := normalizeWakeText(text)
	if norm == "" {
		return ""
	}
	padded := " " + norm + " "
	for _, rule := range wakeRules {
		for _, v := range rule.variants {
			needle := " " + v + " "
			if idx := strings.Index(padded, needle); idx >= 0 {
				rest := strings.TrimSpace(padded[idx+len(needle):])
				return rest
			}
		}
	}
	return norm
}

var ruWordNumbers = map[string]int{
	"ноль": 0, "нуль": 0,
	"один": 1, "одна": 1, "одну": 1, "раз": 1,
	"два": 2, "две": 2, "пару": 2,
	"три": 3, "четыре": 4, "пять": 5, "шесть": 6, "семь": 7, "восемь": 8, "девять": 9,
	"десять": 10, "одиннадцать": 11, "двенадцать": 12, "тринадцать": 13, "четырнадцать": 14,
	"пятнадцать": 15, "шестнадцать": 16, "семнадцать": 17, "восемнадцать": 18, "девятнадцать": 19,
	"двадцать": 20, "тридцать": 30, "сорок": 40, "пятьдесят": 50,
	"шестьдесят": 60, "семьдесят": 70, "восемьдесят": 80, "девяносто": 90, "сто": 100,
}

// parseRuNumber parses a non-negative integer from consecutive digit or Russian word tokens starting at start.
// Returns value, consumed token count, and ok.
func parseRuNumber(tokens []string, start int) (int, int, bool) {
	if start >= len(tokens) {
		return 0, 0, false
	}
	if n, err := strconv.Atoi(tokens[start]); err == nil && n >= 0 {
		return n, 1, true
	}
	total := 0
	consumed := 0
	for i := start; i < len(tokens) && i < start+3; i++ {
		val, ok := ruWordNumbers[tokens[i]]
		if !ok {
			break
		}
		if consumed == 0 {
			total = val
			consumed = 1
			// Only continue if we got a tens word (20..90) that can combine with units (1..9).
			if val < 20 || val == 100 {
				break
			}
		} else if val >= 1 && val <= 9 {
			total += val
			consumed++
			break
		} else {
			break
		}
	}
	if consumed == 0 {
		return 0, 0, false
	}
	return total, consumed, true
}

func containsAny(padded string, phrases ...string) bool {
	for _, p := range phrases {
		if strings.Contains(padded, " "+p+" ") {
			return true
		}
	}
	return false
}

// extractRadioQuery strips command filler words from a normalized radio command and returns the station query ("" for default).
func extractRadioQuery(norm string) string {
	skip := map[string]bool{
		"включи": true, "поставь": true, "запусти": true, "играй": true,
		"переключи": true, "пожалуйста": true, "станцию": true, "радиостанцию": true,
		"на": true, "волну": true,
	}
	var kept []string
	for _, tok := range strings.Fields(norm) {
		if len(kept) == 0 && skip[tok] {
			continue
		}
		if tok == "пожалуйста" || tok == "станцию" || tok == "радиостанцию" {
			continue
		}
		kept = append(kept, tok)
	}
	q := strings.TrimSpace(strings.Join(kept, " "))
	if q == "" || q == "радио" {
		return ""
	}
	if _, ok := ResolveRURadio(q); ok {
		return q
	}
	if strings.HasPrefix(q, "радио ") {
		return strings.TrimSpace(strings.TrimPrefix(q, "радио "))
	}
	return q
}

// parseOfflineCommand matches common Russian speaker commands for 0 RUB local execution.
func parseOfflineCommand(text string) (OfflineCmd, bool) {
	norm := stripWakePhrase(text)
	if norm == "" {
		return OfflineCmd{}, false
	}
	padded := " " + norm + " "
	tokens := strings.Fields(norm)

	// Timers: "таймер на <N> <секунд/минут/час>", "поставь таймер на полминуты"
	if strings.Contains(padded, " таймер ") {
		if strings.Contains(padded, " полминуты ") || strings.Contains(padded, " пол минуты ") {
			return OfflineCmd{Kind: "timer_set", IntVal: 30}, true
		}
		if strings.Contains(padded, " полчаса ") || strings.Contains(padded, " пол часа ") {
			return OfflineCmd{Kind: "timer_set", IntVal: 1800}, true
		}
		numIdx := -1
		for i, t := range tokens {
			if t == "на" && i+1 < len(tokens) {
				numIdx = i + 1
				break
			}
		}
		if numIdx == -1 {
			for i, t := range tokens {
				if t == "таймер" && i+1 < len(tokens) {
					numIdx = i + 1
					break
				}
			}
		}
		if numIdx >= 0 {
			n, consumed, ok := parseRuNumber(tokens, numIdx)
			if !ok {
				// e.g. "таймер на минуту" / "таймер на час"
				if numIdx < len(tokens) {
					u := tokens[numIdx]
					switch {
					case strings.HasPrefix(u, "секунд"):
						return OfflineCmd{Kind: "timer_set", IntVal: 1}, false // too short (<5s)
					case strings.HasPrefix(u, "минут"):
						return OfflineCmd{Kind: "timer_set", IntVal: 60}, true
					case strings.HasPrefix(u, "час"):
						return OfflineCmd{Kind: "timer_set", IntVal: 3600}, true
					}
				}
			} else {
				unitIdx := numIdx + consumed
				mult := 60 // default minutes
				if unitIdx < len(tokens) {
					u := tokens[unitIdx]
					switch {
					case strings.HasPrefix(u, "секунд") || u == "сек":
						mult = 1
					case strings.HasPrefix(u, "минут") || u == "мин":
						mult = 60
					case strings.HasPrefix(u, "час"):
						mult = 3600
					}
				}
				sec := n * mult
				if sec >= 5 && sec <= 86400 {
					return OfflineCmd{Kind: "timer_set", IntVal: sec}, true
				}
			}
		}
	}

	// Volume set: "громкость 40", "поставь громкость на пятьдесят", "громкость максимум"
	if strings.Contains(padded, " громкость ") {
		if strings.Contains(padded, " максимум ") || strings.Contains(padded, " на максимум ") {
			return OfflineCmd{Kind: "vol_set", IntVal: 95}, true
		}
		if strings.Contains(padded, " минимум ") || strings.Contains(padded, " на минимум ") {
			return OfflineCmd{Kind: "vol_set", IntVal: 10}, true
		}
		for i, t := range tokens {
			if t == "громкость" || t == "на" {
				if n, _, ok := parseRuNumber(tokens, i+1); ok {
					if n > 100 {
						n = 100
					}
					return OfflineCmd{Kind: "vol_set", IntVal: n}, true
				}
			}
		}
	}

	if containsAny(padded, "тише", "потише", "убавь громкость", "сделай тише", "уменьши громкость", "убавь звук") {
		return OfflineCmd{Kind: "vol_down", IntVal: -10}, true
	}
	if containsAny(padded, "громче", "погромче", "прибавь громкость", "сделай громче", "увеличь громкость", "прибавь звук") {
		return OfflineCmd{Kind: "vol_up", IntVal: 10}, true
	}

	// TV & Ambilight commands (0 RUB via local Home Assistant REST API).
	hasAnySub := func(subs ...string) bool {
		for _, sub := range subs {
			if strings.Contains(norm, sub) {
				return true
			}
		}
		return false
	}
	hasAmbilight := hasAnySub("подсветк", "эмбилай", "амбилай", "амбелай", "билайт", "ambilight")
	hasTV := hasAnySub("телевизор", "телек", "телик") || containsAny(padded, "тв", "tv")
	// Direct BLE garland & lamp commands (0 RUB, no Hue Bridge).
	detectColor := func() string {
		switch {
		case hasAnySub("красн"):
			return "red"
		case hasAnySub("син", "голуб"):
			return "blue"
		case hasAnySub("зелен", "зелён"):
			return "green"
		case hasAnySub("фиолет", "сирен"):
			return "purple"
		case hasAnySub("желт", "жёлт", "тепл", "тёпл", "оранж"):
			return "yellow"
		case hasAnySub("бел"):
			return "white"
		default:
			return ""
		}
	}
	if hasAnySub("гирлянд", "лент") {
		if col := detectColor(); col != "" {
			return OfflineCmd{Kind: "garland_color", StrVal: col}, true
		}
		if containsAny(padded, "выключи", "выключу", "выключай", "отключи", "погаси", "убери") {
			return OfflineCmd{Kind: "garland_off"}, true
		}
		if containsAny(padded, "включи", "зажги", "поставь", "запусти") {
			return OfflineCmd{Kind: "garland_on"}, true
		}
	}
	if hasAnySub("светильник", "ламп") {
		if col := detectColor(); col != "" {
			return OfflineCmd{Kind: "hue_color", StrVal: col}, true
		}
		if containsAny(padded, "выключи", "выключу", "выключай", "отключи", "погаси") {
			return OfflineCmd{Kind: "hue_off"}, true
		}
		if containsAny(padded, "включи", "зажги", "поставь", "запусти") {
			return OfflineCmd{Kind: "hue_on"}, true
		}
	}

	if hasAmbilight {
		if col := detectColor(); col != "" {
			return OfflineCmd{Kind: "tv_ambilight_color", StrVal: col}, true
		}
		if containsAny(padded, "выключи", "выключу", "выключим", "выключай", "отключи", "погаси", "убери") {
			return OfflineCmd{Kind: "tv_ambilight_off"}, true
		}
		if containsAny(padded, "включи", "включим", "зажги", "поставь", "запусти") {
			return OfflineCmd{Kind: "tv_ambilight_on"}, true
		}
	}
	if hasTV {
		if hasAnySub("пауз", "приостанови", "останови") {
			return OfflineCmd{Kind: "tv_pause"}, true
		}
		if hasAnySub("плей", "воспроизвед", "продолжи", "видео", "ютуб", "youtube") {
			return OfflineCmd{Kind: "tv_play"}, true
		}
		if containsAny(padded, "выключи", "выключу", "выключай", "отключи") {
			return OfflineCmd{Kind: "tv_off"}, true
		}
		if containsAny(padded, "включи", "запусти") {
			return OfflineCmd{Kind: "tv_on"}, true
		}
	}

	if containsAny(padded, "стоп", "выключи музыку", "выключу музыку", "выключай музыку", "убери музыку", "останови музыку", "выключи радио", "выключу радио", "останови радио", "выключи звук", "выключи песню", "пауза", "хватит", "тихо", "замолчи", "хватит играть", "стоп музыка") ||
		(containsAny(padded, "выключи", "выключу", "выключай", "убери", "останови", "отключи") && containsAny(padded, "музыку", "музыка", "радио", "песню", "трек", "звук")) {
		return OfflineCmd{Kind: "music_stop"}, true
	}

	if containsAny(padded, "включи мою волну", "мою волну", "моя волна", "включи музыку", "поставь музыку", "играй музыку") ||
		(containsAny(padded, "включи", "поставь", "запусти", "играй") && containsAny(padded, "музыку", "музыка", "волну", "волна")) {
		return OfflineCmd{Kind: "music_wave"}, true
	}
	hasPlayVerb := containsAny(padded, "включи", "поставь", "запусти", "играй", "переключи")
	if hasPlayVerb && containsAny(padded, "радио", "радиостанцию") || norm == "радио" || strings.HasPrefix(norm, "радио ") {
		return OfflineCmd{Kind: "music_radio", StrVal: extractRadioQuery(norm)}, true
	}
	if hasPlayVerb {
		q := extractRadioQuery(norm)
		if q != "" {
			if _, ok := ResolveRURadio(q); ok {
				return OfflineCmd{Kind: "music_radio", StrVal: q}, true
			}
		}
	}

	if containsAny(padded, "следующий трек", "следующий", "дальше", "переключи", "пропусти", "другой трек", "следующая песня") {
		return OfflineCmd{Kind: "track_next"}, true
	}
	if containsAny(padded, "предыдущий трек", "предыдущий", "назад", "верни трек", "прошлый трек", "предыдущая песня") {
		return OfflineCmd{Kind: "track_prev"}, true
	}
	if containsAny(padded,
		"выключи режим съёмки", "выключи режим съемки", "выключим режим съёмки", "выключим режим съемки",
		"конец съёмки", "конец съемки", "закончили съёмку", "закончили съемку", "стоп съёмка", "стоп съемка",
	) {
		return OfflineCmd{Kind: "studio_scene_off"}, true
	}
	if containsAny(padded,
		"включи режим съёмки", "включи режим съемки", "включим режим съёмки", "включим режим съемки",
		"режим съёмки", "режим съемки", "начинаем съёмку", "начинаем съемку",
		"запусти режим съёмки", "запусти режим съемки", "свет для съёмки", "свет для съемки",
	) {
		return OfflineCmd{Kind: "studio_scene_on"}, true
	}

	if containsAny(padded, "лайк", "лайкни", "нравится", "классный трек", "сохрани трек", "поставь лайк") {
		return OfflineCmd{Kind: "track_like"}, true
	}
	if containsAny(padded,
		"поделись треком", "поделись этим треком", "поделись песней",
		"отправь трек в телеграм", "скинь трек в телеграм", "пришли трек в телеграм",
		"отправь песню в телеграм", "скинь песню в телеграм", "пришли песню в телеграм",
		"поделись треком в телеграм", "поделись в телеграм",
	) {
		return OfflineCmd{Kind: "share_track"}, true
	}

	return OfflineCmd{}, false
}

// ExecuteOfflineCommand runs a matched local command with embedded voice confirmation (0 RUB, no internet LLM).
func ExecuteOfflineCommand(
	cmd OfflineCmd,
	audio *AudioEngine,
	led *LEDController,
	radio *RadioPlayer,
	ym *YandexMusicNative,
	timers *TimerManager,
	ha *SmartHomeClient,
	ble *BLELightController,
	bridge *BridgeClient,
	hasYMToken bool,
) {
	log.Printf("[offline] EXEC kind=%s int=%d str=%q (0 RUB)", cmd.Kind, cmd.IntVal, cmd.StrVal)
	switch cmd.Kind {
	case "vol_up":
		if audio == nil {
			return
		}
		prev := audio.Volume()
		next := audio.AdjustVolume(10)
		hit := next == prev
		if led != nil {
			led.FlashVolume("volup", next, hit, 700*time.Millisecond)
		}
		if hit {
			audio.PlayLimitTick()
		} else {
			audio.PlayTick(true)
		}
	case "vol_down":
		if audio == nil {
			return
		}
		prev := audio.Volume()
		next := audio.AdjustVolume(-10)
		hit := next == prev
		if led != nil {
			led.FlashVolume("voldown", next, hit, 700*time.Millisecond)
		}
		if hit {
			audio.PlayLimitTick()
		} else {
			audio.PlayTick(false)
		}
	case "vol_set":
		if audio == nil {
			return
		}
		next := audio.SetVolume(cmd.IntVal)
		if led != nil {
			led.FlashVolume("volup", next, next == 95 || next == 5, 700*time.Millisecond)
		}
		audio.PlayTick(true)
	case "music_wave":
		if hasYMToken && ym != nil {
			PlayPhrase(audio, "wave")
			go func() {
				if title, err := ym.PlayQuery(context.Background(), "мою волну"); err != nil {
					log.Printf("[offline] ym wave err: %v (fallback radio)", err)
					if radio != nil {
						if _, rerr := radio.PlayStation(""); rerr != nil {
							PlayPhrase(audio, "error")
						}
					}
				} else {
					log.Printf("[offline] ym wave started: %q", title)
				}
			}()
		} else if radio != nil {
			PlayPhrase(audio, "radio")
			go func() {
				if _, err := radio.PlayStation(""); err != nil {
					PlayPhrase(audio, "error")
				}
			}()
		}
	case "music_radio":
		if radio != nil {
			PlayPhrase(audio, "radio")
			query := cmd.StrVal
			go func() {
				if _, err := radio.PlayStation(query); err != nil {
					PlayPhrase(audio, "error")
				}
			}()
		}
	case "music_stop":
		if radio != nil {
			radio.Stop()
		}
		PlayPhrase(audio, "stopped")
	case "track_next":
		if led != nil {
			led.FlashArc("volup", 360*time.Millisecond)
		}
		if ym != nil && ym.IsActive() {
			go func() {
				if title, err := ym.NextTrack(context.Background()); err != nil {
					log.Printf("[offline] next track err: %v", err)
					PlayPhrase(audio, "error")
				} else {
					log.Printf("[offline] next track: %q", title)
				}
			}()
		} else if radio != nil {
			go func() {
				if _, err := radio.StepStation(1); err != nil {
					PlayPhrase(audio, "error")
				}
			}()
		}
	case "track_prev":
		if led != nil {
			led.FlashArc("voldown", 360*time.Millisecond)
		}
		if ym != nil && ym.IsActive() {
			go func() {
				if title, err := ym.PrevTrack(context.Background()); err != nil {
					log.Printf("[offline] prev track err: %v", err)
					PlayPhrase(audio, "error")
				} else {
					log.Printf("[offline] prev track: %q", title)
				}
			}()
		} else if radio != nil {
			go func() {
				if _, err := radio.StepStation(-1); err != nil {
					PlayPhrase(audio, "error")
				}
			}()
		}
	case "track_like":
		if ym != nil && ym.IsActive() {
			go func() {
				if msg, err := ym.LikeCurrentTrack(context.Background()); err != nil {
					log.Printf("[offline] like err: %v", err)
					PlayPhrase(audio, "error")
				} else {
					log.Printf("[offline] like ok: %s", msg)
					PlayPhrase(audio, "done")
				}
			}()
		} else {
			PlayPhrase(audio, "error")
		}
	case "timer_set":
		if timers == nil {
			PlayPhrase(audio, "error")
			return
		}
		label := fmt.Sprintf("Таймер %d с", cmd.IntVal)
		if cmd.IntVal%3600 == 0 {
			label = fmt.Sprintf("Таймер %d ч", cmd.IntVal/3600)
		} else if cmd.IntVal%60 == 0 {
			label = fmt.Sprintf("Таймер %d мин", cmd.IntVal/60)
		}
		if _, err := timers.Add(label, cmd.IntVal); err != nil {
			log.Printf("[offline] timer err: %v", err)
			PlayPhrase(audio, "error")
			return
		}
		PlayPhrase(audio, "timer")
	case "tv_ambilight_on", "tv_ambilight_off", "tv_ambilight_color", "tv_on", "tv_off", "tv_pause", "tv_play":
		if ha == nil {
			log.Printf("[offline] HA client is nil for %s", cmd.Kind)
			PlayPhrase(audio, "error")
			return
		}
		go func(kind, col string) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			dom, svc, needle := "media_player", "turn_off", ""
			var extra map[string]any
			switch kind {
			case "tv_ambilight_on":
				dom, svc, needle = "light", "turn_on", "ambilight"
			case "tv_ambilight_off":
				dom, svc, needle = "light", "turn_off", "ambilight"
			case "tv_ambilight_color":
				dom, svc, needle = "light", "turn_on", "ambilight"
				if r, g, bl, ok := namedRGB(col); ok {
					extra = map[string]any{"rgb_color": []int{int(r), int(g), int(bl)}}
				}
			case "tv_on":
				dom, svc = "media_player", "turn_on"
			case "tv_off":
				dom, svc = "media_player", "turn_off"
			case "tv_pause":
				dom, svc = "media_player", "media_pause"
			case "tv_play":
				dom, svc = "media_player", "media_play"
			}
			eid, err := ha.FindEntity(ctx, dom, needle)
			if err != nil {
				log.Printf("[offline] HA find %s/%s err: %v", dom, needle, err)
				PlayPhrase(audio, "error")
				return
			}
			out, err := ha.CallService(ctx, dom, svc, eid, extra)
			if err != nil {
				log.Printf("[offline] HA %s.%s %s err: %v", dom, svc, eid, err)
				PlayPhrase(audio, "error")
				return
			}
			log.Printf("[offline] HA %s.%s %s (%v) ok: %s", dom, svc, eid, extra, out)
			PlayPhrase(audio, "done")
		}(cmd.Kind, cmd.StrVal)
	case "garland_on", "garland_off", "garland_color", "hue_on", "hue_off", "hue_color":
		if ble == nil {
			PlayPhrase(audio, "error")
			return
		}
		go func(kind, col string) {
			var err error
			switch kind {
			case "garland_on":
				err = ble.GarlandPower(true)
			case "garland_off":
				err = ble.GarlandPower(false)
			case "garland_color":
				err = ble.GarlandColor(col)
			case "hue_on":
				err = ble.HuePower(true)
			case "hue_off":
				err = ble.HuePower(false)
			case "hue_color":
				err = ble.HueColor(col)
			}
			if err != nil {
				log.Printf("[offline] BLE %s (%s) err: %v", kind, col, err)
				PlayPhrase(audio, "error")
				return
			}
			log.Printf("[offline] BLE %s (%s) ok", kind, col)
			PlayPhrase(audio, "done")
		}(cmd.Kind, cmd.StrVal)
	case "studio_scene_on", "studio_scene_off":
		on := cmd.Kind == "studio_scene_on"
		PlayPhrase(audio, "done")
		go runStudioScene(on, ha, ble, bridge)
	case "share_track":
		if bridge == nil || ym == nil {
			PlayPhrase(audio, "error")
			return
		}
		tr, ok := ym.CurrentTrack()
		if !ok {
			log.Printf("[offline] share_track: no active YM track")
			PlayPhrase(audio, "error")
			return
		}
		go func(title, artist, trURL string) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			msg, err := bridge.ShareTrack(ctx, title, artist, trURL)
			if err != nil {
				log.Printf("[offline] share_track err: %v", err)
				PlayPhrase(audio, "error")
				return
			}
			log.Printf("[offline] share_track ok: %s", msg)
			PlayPhrase(audio, "done")
		}(tr.Title, tr.Artist, tr.TrackURL())
	}
}

var (
	studioAmbMu    sync.Mutex
	studioAmbColor = "blue"
	studioAmbPct   = 20
)

func setStudioAmbilightPrefs(color string, pct int) {
	studioAmbMu.Lock()
	if color != "" {
		studioAmbColor = color
	}
	if pct >= 1 && pct <= 100 {
		studioAmbPct = pct
	}
	studioAmbMu.Unlock()
}

func getStudioAmbilightPrefs() (string, int) {
	studioAmbMu.Lock()
	defer studioAmbMu.Unlock()
	return studioAmbColor, studioAmbPct
}

func ambilightHSForColor(color string) []int {
	switch strings.ToLower(strings.TrimSpace(color)) {
	case "orange":
		return []int{24, 100}
	case "red":
		return []int{0, 100}
	case "purple":
		return []int{275, 100}
	case "green":
		return []int{120, 100}
	case "white":
		return []int{35, 15}
	default: // "blue"
		return []int{225, 100}
	}
}

func setAmbilightExpert(ctx context.Context, ha *SmartHomeClient, on bool, color string, pct int) error {
	ambID, err := ha.FindEntity(ctx, "light", "ambilight")
	if err != nil {
		return err
	}
	if !on {
		_, err := ha.CallService(ctx, "light", "turn_off", ambID, nil)
		return err
	}
	if pct < 1 {
		pct = 1
	} else if pct > 100 {
		pct = 100
	}
	bri := pct * 255 / 100
	if bri < 3 {
		bri = 3
	}
	hs := ambilightHSForColor(color)
	// Use Expert FOLLOW_COLOR mode so Philips TV actually obeys brightness & hs_color (Auto presets ignore brightness).
	_, err = ha.CallService(ctx, "light", "turn_on", ambID, map[string]any{
		"effect":     "FOLLOW_COLOR: MANUAL_HUE: Expert",
		"hs_color":   hs,
		"brightness": bri,
	})
	return err
}

func setAmbilightOrange(ctx context.Context, ha *SmartHomeClient) {
	if ha == nil {
		return
	}
	color, pct := getStudioAmbilightPrefs()
	if err := setAmbilightExpert(ctx, ha, true, color, pct); err != nil {
		log.Printf("[scene] ambilight expert err: %v", err)
	}
}

var studioSceneEpoch atomic.Uint64

// runStudioScene coordinates Hue Bloom, SurpLife garland, Philips TV + Ambilight, and the Buran backdrop.
func runStudioScene(on bool, ha *SmartHomeClient, ble *BLELightController, bridge *BridgeClient) {
	epoch := studioSceneEpoch.Add(1)
	log.Printf("[scene] studio_scene on=%v epoch=%d", on, epoch)
	if ble != nil {
		go func() {
			if on {
				if err := ble.HueColor("blue"); err != nil {
					log.Printf("[scene] hue err: %v", err)
				}
			} else {
				if err := ble.HuePower(false); err != nil {
					log.Printf("[scene] hue off err: %v", err)
				}
			}
		}()
		go func() {
			if on {
				if err := ble.GarlandColor("yellow"); err != nil {
					log.Printf("[scene] garland err: %v", err)
				}
			} else {
				if err := ble.GarlandPower(false); err != nil {
					log.Printf("[scene] garland off err: %v", err)
				}
			}
		}()
	}
	if ha != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			if !on {
				// Stop active Chromecast session FIRST so Philips TV does not immediately wake back up to Buran.
				if bridge != nil {
					if err := bridge.StopBuran(ctx); err != nil {
						log.Printf("[scene] stop_buran err: %v", err)
					} else {
						log.Printf("[scene] stop_buran ok")
					}
					time.Sleep(350 * time.Millisecond)
				}
				ambID, err := ha.FindEntity(ctx, "light", "ambilight")
				if err == nil {
					_, _ = ha.CallService(ctx, "light", "turn_off", ambID, nil)
				}
			}
			tvID, err := ha.FindEntity(ctx, "media_player", "")
			if err != nil {
				log.Printf("[scene] tv find err: %v", err)
			} else {
				svc := "turn_off"
				if on {
					svc = "turn_on"
				}
				if _, err := ha.CallService(ctx, "media_player", svc, tvID, nil); err != nil {
					log.Printf("[scene] tv %s err: %v", svc, err)
				}
			}
			if on && studioSceneEpoch.Load() == epoch {
				setAmbilightOrange(ctx, ha)
			}
		}()
	}
	if on && bridge != nil {
		go func() {
			time.Sleep(2500 * time.Millisecond) // allow TV to wake if it was off
			if studioSceneEpoch.Load() != epoch {
				return
			}
			if err := bridge.ShowBuran(context.Background()); err != nil {
				log.Printf("[scene] show_buran err: %v", err)
				return
			}
			if studioSceneEpoch.Load() != epoch {
				_ = bridge.StopBuran(context.Background())
				return
			}
			log.Printf("[scene] show_buran ok")
			if ha != nil {
				time.Sleep(1500 * time.Millisecond)
				if studioSceneEpoch.Load() != epoch {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				setAmbilightOrange(ctx, ha)
			}
		}()
	}
}
