package main

import "testing"

func TestStripWakePhrase(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Окей гугл, включи мою волну", "включи мою волну"},
		{"Шеф, приём! Сделай тише", "сделай тише"},
		{"Маруся подвинься стоп", "стоп"},
		{"просто громче", "просто громче"},
	}
	for _, tc := range cases {
		if got := stripWakePhrase(tc.in); got != tc.want {
			t.Errorf("stripWakePhrase(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseOfflineCommand(t *testing.T) {
	cases := []struct {
		in      string
		wantK   string
		wantInt int
		wantOK  bool
	}{
		{"Окей гугл тише", "vol_down", -10, true},
		{"сделай громче", "vol_up", 10, true},
		{"громкость 40", "vol_set", 40, true},
		{"поставь громкость на пятьдесят пять", "vol_set", 55, true},
		{"громкость максимум", "vol_set", 95, true},
		{"включи мою волну", "music_wave", 0, true},
		{"поставь радио", "music_radio", 0, true},
		{"стоп", "music_stop", 0, true},
		{"выключи музыку", "music_stop", 0, true},
		{"выключу музыку", "music_stop", 0, true},
		{"останови музыку", "music_stop", 0, true},
		{"выключи радио", "music_stop", 0, true},
		{"понял спасибо выключи пожалуйста музыку", "music_stop", 0, true},
		{"включи пожалуйста музыку", "music_wave", 0, true},
		{"музыку пожалуйста", "", 0, false},
		{"следующий трек", "track_next", 0, true},
		{"назад", "track_prev", 0, true},
		{"лайкни", "track_like", 0, true},
		{"поставь таймер на 5 минут", "timer_set", 300, true},
		{"таймер на десять секунд", "timer_set", 10, true},
		{"таймер на два часа", "timer_set", 7200, true},
		{"таймер на полминуты", "timer_set", 30, true},
		{"таймер на минуту", "timer_set", 60, true},
		{"включи подсветку на телевизоре", "tv_ambilight_on", 0, true},
		{"выключи эмбилайт", "tv_ambilight_off", 0, true},
		{"выключим билайт", "tv_ambilight_off", 0, true},
		{"сделай подсветку на телевизоре синей", "tv_ambilight_color", 0, true},
		{"выключи телек", "tv_off", 0, true},
		{"поставь телевизор на паузу", "tv_pause", 0, true},
		{"включи видео на телевизоре", "tv_play", 0, true},
		{"включи гирлянду", "garland_on", 0, true},
		{"выключи гирлянду", "garland_off", 0, true},
		{"сделай гирлянду синей", "garland_color", 0, true},
		{"выключи светильник", "hue_off", 0, true},
		{"выключи лампу", "hue_off", 0, true},
		{"включи лампу", "hue_on", 0, true},
		{"сделай лампу синей", "hue_color", 0, true},
		{"поделись треком в телеграм", "share_track", 0, true},
		{"скинь песню в телеграм", "share_track", 0, true},
		{"включи режим съёмки", "studio_scene_on", 0, true},
		{"выключи режим съемки", "studio_scene_off", 0, true},
		{"какая погода будет послезавтра", "", 0, false},
		{"расскажи шутку про программистов", "", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseOfflineCommand(tc.in)
		if ok != tc.wantOK || got.Kind != tc.wantK || got.IntVal != tc.wantInt {
			t.Errorf("parseOfflineCommand(%q) = (%+v, %v), want (kind=%s int=%d, %v)", tc.in, got, ok, tc.wantK, tc.wantInt, tc.wantOK)
		}
	}
}

func TestParseOfflineRadioStationQuery(t *testing.T) {
	cases := []struct {
		in      string
		wantOK  bool
		wantStr string
	}{
		{"поставь радио", true, ""},
		{"включи радио", true, ""},
		{"включи наше радио", true, "наше радио"},
		{"включи пожалуйста радио джаз", true, "радио джаз"},
		{"поставь радио маяк", true, "радио маяк"},
		{"включи радио рекорд", true, "рекорд"},
		{"поставь ретро фм", true, "ретро фм"},
		{"кто изобрел радио", false, ""},
		{"расскажи историю про радио", false, ""},
	}
	for _, tc := range cases {
		got, ok := parseOfflineCommand(tc.in)
		if ok != tc.wantOK {
			t.Errorf("parseOfflineCommand(%q) ok=%v, want %v (got=%+v)", tc.in, ok, tc.wantOK, got)
			continue
		}
		if ok && (got.Kind != "music_radio" || got.StrVal != tc.wantStr) {
			t.Errorf("parseOfflineCommand(%q) = (%s, %q), want (music_radio, %q)", tc.in, got.Kind, got.StrVal, tc.wantStr)
		}
	}
}
