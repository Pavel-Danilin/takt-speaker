package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const (
	frameMic    byte = 0x01
	frameVoice  byte = 0x02
	frameMusic  byte = 0x03
	frameMicRef byte = 0x04
	wsReadTimeout    = 35 * time.Second
)

type ctrlMsg struct {
	Type   string       `json:"type"`
	State  string       `json:"state,omitempty"`
	Target float64      `json:"target,omitempty"`
	Delta  int          `json:"delta,omitempty"`
	Set    int          `json:"set,omitempty"`
	Button *ButtonEvent `json:"button,omitempty"`
	Device string       `json:"device,omitempty"`
	Muted  bool         `json:"muted,omitempty"`
}

// decidePlayPauseAction returns "voice_stop", "radio_stop", "voice_start", or "music_start".
// Short press in silence starts music ("Моя волна" / radio); short press while playing stops music;
// long press (>=600ms) starts a voice dialog even over ducked music so you can like/add tracks.
func decidePlayPauseAction(held time.Duration, radioPlaying, voiceActive bool) string {
	if voiceActive {
		return "voice_stop"
	}
	if held >= 600*time.Millisecond {
		return "voice_start"
	}
	if radioPlaying {
		return "radio_stop"
	}
	return "music_start"
}

// shouldSendMic enforces hardware and software mute switches (ported from PR #1 by boudyai).
func shouldSendMic(hwMuted, micMuted bool) bool {
	return !hwMuted && !micMuted
}

// resolveLEDState clamps non-alert LED updates to "muted" while mic is muted (ported from PR #1 by boudyai).
func resolveLEDState(requested string, hwMuted, micMuted bool) string {
	if (hwMuted || micMuted) && requested != "error" && requested != "takt_lead" {
		return "muted"
	}
	return requested
}

type wsClient struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *wsClient) setConn(c *websocket.Conn) {
	w.mu.Lock()
	w.conn = c
	w.mu.Unlock()
}

func (w *wsClient) sendBinary(tag byte, payload []byte) error {
	w.mu.Lock()
	c := w.conn
	if c == nil {
		w.mu.Unlock()
		return nil
	}
	pkt := make([]byte, 1+len(payload))
	pkt[0] = tag
	copy(pkt[1:], payload)
	_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	err := c.WriteMessage(websocket.BinaryMessage, pkt)
	if err != nil {
		w.conn = nil
	}
	w.mu.Unlock()
	if err != nil {
		_ = c.Close()
	}
	return err
}

func (w *wsClient) sendJSON(v any) error {
	w.mu.Lock()
	c := w.conn
	if c == nil {
		w.mu.Unlock()
		return nil
	}
	_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	err := c.WriteJSON(v)
	if err != nil {
		w.conn = nil
	}
	w.mu.Unlock()
	if err != nil {
		_ = c.Close()
	}
	return err
}

func runLEDTest(led *LEDController) {
	states := []string{"listening", "thinking", "speaking", "takt_lead", "muted", "idle"}
	for _, s := range states {
		log.Printf("[led-test] state=%s", s)
		led.SetState(s)
		time.Sleep(1500 * time.Millisecond)
	}
}

func startWatchdogFeeder() chan struct{} {
	done := make(chan struct{})
	f, err := os.OpenFile("/dev/watchdog", os.O_WRONLY, 0)
	if err != nil {
		log.Printf("[watchdog] open /dev/watchdog warning: %v", err)
		return done
	}
	_, _ = f.Write([]byte{'1'})
	log.Printf("[watchdog] feeding /dev/watchdog every 5s")
	go func() {
		defer f.Close()
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if _, err := f.Write([]byte{'1'}); err != nil {
					log.Printf("[watchdog] write error: %v", err)
					return
				}
			}
		}
	}()
	return done
}

func main() {
	mode := flag.String("mode", "standalone", "Agent mode: standalone (on-board brain, no PC) or bridge (v0.1 WS to Python)")
	serverURL := flag.String("server", "ws://192.168.1.100:8765/ws", "WebSocket URL of Python brain server (bridge mode)")
	initVol := flag.Int("vol", 45, "Initial master volume percentage")
	captureDev := flag.String("capture", "", "PulseAudio capture source (default: speex for standalone, mics_loopback for bridge)")
	ledTest := flag.Bool("led-test", false, "Cycle LED animations locally and exit")
	webAddr := flag.String("web", ":8080", "Embedded HTTP web control panel address (empty to disable)")
	cfgPath := flag.String("config", "/data/ai-speaker/config.json", "Path to versioned v0.2 JSON config")
	timersPath := flag.String("timers", "/data/ai-speaker/timers.json", "Path to local Go timers JSON")
	costLog := flag.String("cost-log", "/tmp/takt_costs.jsonl", "RAM log path for per-dialog cost tracking")
	feedWatchdog := flag.Bool("watchdog", false, "Feed /dev/watchdog every 5s when hardware watchdog is active")
	flag.Parse()

	profile := DetectDeviceProfile()
	log.Printf("[device] profile=%s (%s, %d mics, %dW, vad=%.0f, wake=%.0f/%.0f, input=%s, watchdog=%v)",
		profile.ID, profile.Name, profile.MicsCount, profile.PowerWatts,
		profile.VADThresholdRMS, profile.WakeMinSilenceRMS, profile.WakeMinMusicRMS,
		profile.InputMode, *feedWatchdog || profile.NeedsWatchdog)

	if *feedWatchdog || profile.NeedsWatchdog {
		wdDone := startWatchdogFeeder()
		defer close(wdDone)
	}

	led := NewLEDController()
	defer led.Close()

	if *ledTest {
		runLEDTest(led)
		return
	}

	audio := NewAudioEngineWithBackend(*initVol, profile.AudioBackend)
	defer audio.Close()

	var micMuted atomic.Bool
	var hwMuted atomic.Bool
	var wsConnected atomic.Bool
	hwMuted.Store(IsMicHardwareMutedForProfile(profile))

	cfgStore, err := NewConfigStore(*cfgPath)
	if err != nil {
		log.Printf("[config] load %s warning: %v (using defaults)", *cfgPath, err)
	}
	led.SetIdleLED(cfgStore.Snapshot().IdleLEDEnabled())

	var webSrv *WebServer
	applyLED := func(req string) {
		eff := resolveLEDState(req, hwMuted.Load(), micMuted.Load())
		led.SetState(eff)
		if webSrv != nil {
			webSrv.SetLEDState(eff)
		}
	}
	if hwMuted.Load() {
		log.Printf("[input] hardware mic switch is MUTED (SW_MICROPHONE_INSERT=0)")
		applyLED("muted")
	}

	costs := NewCostTracker(*costLog, defaultUSDRUBRate)
	radio := NewRadioPlayer(audio, func() string { return cfgStore.Snapshot().ProxyURL })
	radio.SetCustomStationsProvider(func() []CustomRadioStation { return cfgStore.Snapshot().CustomStations })
	defer radio.Stop()
	ym := NewYandexMusicNative(func() SpeakerConfig { return cfgStore.Snapshot() }, radio)
	ha := NewSmartHomeClient(func() SpeakerConfig { return cfgStore.Snapshot() })
	bleLights := NewBLELightController(func() SpeakerConfig { return cfgStore.Snapshot() })
	bridge := NewBridgeClient(func() SpeakerConfig { return cfgStore.Snapshot() })
	cascade := NewCascadeLLM(func() SpeakerConfig { return cfgStore.Snapshot() }, costs)

	chimePCM := buildTimerChimePCM()
	timerMgr := NewTimerManager(*timersPath, func(t LocalTimer) {
		log.Printf("[timer] FIRED id=%s kind=%s label=%q music=%q", t.ID, t.Kind, t.Label, t.MusicQuery)
		applyLED("takt_lead")
		if t.MusicQuery != "" {
			if _, err := radio.PlayStation(t.MusicQuery); err != nil {
				_, _ = ym.PlayQuery(context.Background(), t.MusicQuery)
			}
		} else {
			audio.PushVoice(chimePCM)
		}
		go func() {
			time.Sleep(4 * time.Second)
			applyLED("idle")
		}()
	})
	timerMgr.Start()
	defer timerMgr.Close()

	var gemini *GeminiLiveClient
	var wake *LocalWakeWord
	var voiceCascade *VoiceCascade
	if *mode == "standalone" {
		gemini = NewGeminiLiveClient(
			func() SpeakerConfig { return cfgStore.Snapshot() },
			audio, led, timerMgr, radio, ym, ha, costs, applyLED,
		)
		gemini.ble = bleLights
		gemini.bridge = bridge
		gemini.SetVADThreshold(profile.VADThresholdRMS)
		gemini.SetSensitivity(cfgStore.Snapshot().EffectiveMicSensitivity())
	}

	isAnyVoiceActive := func() bool {
		return (gemini != nil && gemini.IsActive()) || (voiceCascade != nil && voiceCascade.IsActive())
	}

	startVoiceAsync := func() {
		if !shouldSendMic(hwMuted.Load(), micMuted.Load()) {
			log.Printf("[voice] mic is muted")
			return
		}
		cfg := cfgStore.Snapshot()
		if cfg.Provider == "gemini_live" {
			if gemini == nil {
				return
			}
			go func() {
				if err := gemini.Start(); err != nil {
					log.Printf("[gemini] button start err: %v", err)
					PlayPhrase(audio, "error")
					applyLED("error")
					time.Sleep(2 * time.Second)
					applyLED("idle")
				}
			}()
			return
		}
		if voiceCascade != nil {
			go voiceCascade.Start("")
		}
	}

	if *mode == "standalone" {
		wake = NewLocalWakeWord(
			defaultKWSDir,
			wakeDefaultWSAddr,
			func() bool { return !shouldSendMic(hwMuted.Load(), micMuted.Load()) },
			func() bool {
				return (gemini != nil && gemini.IsActive()) ||
					(voiceCascade != nil && voiceCascade.IsActive() && !voiceCascade.IsSpeaking())
			},
			func() bool {
				p, _ := radio.Status()
				return p || (voiceCascade != nil && voiceCascade.IsSpeaking())
			},
			func(phrase, tail string) {
				if voiceCascade != nil && voiceCascade.IsSpeaking() {
					audio.PlayTick(true)
					voiceCascade.Interrupt(tail)
					return
				}
				if tail != "" {
					snapNow := cfgStore.Snapshot()
					if sc, turnOn, ok := MatchCustomScene(tail, snapNow.CustomScenes); ok {
						PlayPhrase(audio, "done")
						go func() {
							ctxSc, cancelSc := context.WithTimeout(context.Background(), 10*time.Second)
							defer cancelSc()
							if err := ExecuteCustomScene(ctxSc, sc, turnOn, ha, radio, audio); err != nil {
								log.Printf("[scene] %q err: %v", sc.Name, err)
							}
						}()
						return
					}
					if cmd, ok := parseOfflineCommand(tail); ok {
						hasYM := strings.TrimSpace(snapNow.YandexMusicToken) != ""
						ExecuteOfflineCommand(cmd, audio, led, radio, ym, timerMgr, ha, bleLights, bridge, hasYM)
						return
					}
				}
				cfg := cfgStore.Snapshot()
				if cfg.Provider == "gemini_live" {
					log.Printf("[wake] triggering gemini_live for %q tail_len=%d", phrase, len([]rune(tail)))
					audio.PlayTick(true)
					if !shouldSendMic(hwMuted.Load(), micMuted.Load()) {
						log.Printf("[voice] mic is muted")
						return
					}
					if gemini != nil {
						go func(t string) {
							if err := gemini.StartWithText(t); err != nil {
								log.Printf("[gemini] wake start err: %v", err)
								PlayPhrase(audio, "error")
								applyLED("error")
								time.Sleep(2 * time.Second)
								applyLED("idle")
							}
						}(tail)
					}
					return
				}
				log.Printf("[wake] triggering free voice cascade for %q tail_len=%d", phrase, len([]rune(tail)))
				audio.PlayTick(true)
				if voiceCascade != nil {
					go voiceCascade.Start(tail)
				}
			},
		)
		voiceCascade = NewVoiceCascade(
			func() SpeakerConfig { return cfgStore.Snapshot() },
			wake, cascade, audio, led, radio, ym, timerMgr, applyLED,
		)
		voiceCascade.ha = ha
		voiceCascade.ble = bleLights
		voiceCascade.bridge = bridge
		wake.ApplyProfile(profile)
		snapInit := cfgStore.Snapshot()
		wake.SetSensitivity(snapInit.EffectiveMicSensitivity())
		wake.SetEnabledPhrases(snapInit.WakePhrases)
		wake.Start()
		defer wake.Stop()
	}

	webSrv = NewWebServer(
		cfgStore,
		timerMgr,
		audio,
		led,
		func() bool { return wsConnected.Load() },
		func() bool { return hwMuted.Load() },
		func() bool { return micMuted.Load() },
		func(m bool) {
			micMuted.Store(m)
			if m {
				if gemini != nil {
					gemini.Stop()
				}
				if voiceCascade != nil {
					voiceCascade.Stop()
				}
				if wake != nil {
					wake.Abort()
				}
			}
		},
	)
	webSrv.radio = radio
	webSrv.ym = ym
	webSrv.gemini = gemini
	webSrv.voiceCascade = voiceCascade
	webSrv.wake = wake
	webSrv.cascade = cascade
	webSrv.costs = costs
	webSrv.ha = ha
	webSrv.ble = bleLights
	webSrv.bridge = bridge
	webSrv.profile = profile
	webSrv.runMode = *mode
	if hwMuted.Load() {
		webSrv.SetLEDState("muted")
	}
	webSrv.Start(*webAddr)

	ws := &wsClient{}
	dev := *captureDev
	if dev == "" {
		if profile.AudioBackend == "alsa" {
			dev = "hw:AMLAUGESOUND,5"
		} else if *mode == "standalone" {
			dev = "speex"
		} else {
			dev = "mics_loopback"
		}
	}
	capChannels := 1
	capTag := frameMic
	if dev == "mics_loopback" || dev == "hw:AMLAUGESOUND,5" {
		capChannels = 3
		capTag = frameMicRef
	}
	var aec *EchoCanceller
	var lastAECLog time.Time
	alsaLB5AEC := dev == "hw:AMLAUGESOUND,5"
	if *mode == "standalone" && capChannels == 3 {
		if alsaLB5AEC {
			// Measured Global L09G hardware loopback lag = 50 samples (3.12ms); delay=32 + 512 taps (32ms) gives ~15.5 dB ERLE.
			aec = NewEchoCanceller(32, 512)
			log.Printf("[aec] on-board NLMS echo canceller enabled (Global L09G hw-loopback delay=2ms taps=512 universal)")
		} else {
			// 640 samples = 40ms measured AS09A acoustic delay; 256 taps = 16ms adaptive tail.
			aec = NewEchoCanceller(640, 256)
			log.Printf("[aec] on-board NLMS echo canceller enabled (delay=40ms taps=256 universal)")
		}
	}
	audio.StartCapture(dev, capChannels, func(pcm []byte) {
		if !shouldSendMic(hwMuted.Load(), micMuted.Load()) {
			return
		}
		if *mode == "standalone" {
			if aec != nil {
				clean, st := aec.Process3Ch(pcm)
				if (st.RefRMS >= 150 || st.DoubleTalk) && time.Since(lastAECLog) >= 1*time.Second {
					lastAECLog = time.Now()
					log.Printf("[aec] mic=%.0f ref=%.0f out=%.0f erle=%.1fdB dt=%v", st.MicRMS, st.RefRMS, st.OutRMS, st.ERLEdB, st.DoubleTalk)
				}
				gain := 16.0
				wakeRMS := st.OutRMS
				if alsaLB5AEC {
					// micShift=15 + NLMS ERLE 20-30dB: boost clean speech 7x for Gemini/STT while keeping wake gate stable.
					gain = 7.0
					wakeRMS = st.OutRMS * 4.5
				} else if st.RefRMS >= 150 {
					gain = 12.0
				}
				boosted := AmplifyPCM16(clean, gain)
				if gemini != nil && gemini.IsActive() {
					gemini.SendMicPCM16kWithAEC(boosted, st)
				} else if voiceCascade != nil && voiceCascade.IsSpeaking() {
					voiceCascade.FeedMicPCM16k(boosted, false, true, st)
				} else if wake != nil {
					wake.FeedPCM16kWithRMS(boosted, wakeRMS)
				}
				return
			}
			if gemini != nil && gemini.IsActive() {
				if dev == "speex" {
					gemini.SendMicPCM16kSpeex(pcm)
				} else {
					gemini.SendMicPCM16k(pcm)
				}
			} else if wake != nil {
				wake.FeedPCM16k(pcm)
			}
			return
		}
		if err := ws.sendBinary(capTag, pcm); err != nil {
			log.Printf("[ws] sendBinary err (closing): %v", err)
		}
	})

	const holdThreshold = 600 * time.Millisecond
	var btnMu sync.Mutex
	var playHoldTimer, volUpHoldTimer, volDownHoldTimer *time.Timer
	var playPressed, playHoldFired bool
	var volUpDown, volUpHoldFired bool
	var volDownDown, volDownHoldFired bool

	switchTrackOrStation := func(delta int) {
		if ym.IsActive() {
			var title string
			var err error
			if delta > 0 {
				title, err = ym.NextTrack(context.Background())
			} else {
				title, err = ym.PrevTrack(context.Background())
			}
			if err != nil {
				log.Printf("[ym] step err: %v", err)
				PlayPhrase(audio, "error")
			} else {
				log.Printf("[ym] switched to %q", title)
			}
			return
		}
		if title, err := radio.StepStation(delta); err != nil {
			log.Printf("[radio] step err: %v", err)
			PlayPhrase(audio, "error")
		} else {
			log.Printf("[radio] switched to %q", title)
		}
	}

	togglePlayOrWave := func() {
		playing, _ := radio.Status()
		voiceActive := isAnyVoiceActive()
		switch decidePlayPauseAction(0, playing, voiceActive) {
		case "music_start":
			if strings.TrimSpace(cfgStore.Snapshot().YandexMusicToken) != "" {
				PlayPhrase(audio, "wave")
				go func() {
					if title, err := ym.PlayQuery(context.Background(), "мою волну"); err != nil {
						log.Printf("[ym] button wave err: %v (fallback radio)", err)
						if _, rerr := radio.PlayStation(""); rerr != nil {
							log.Printf("[radio] fallback err: %v", rerr)
							PlayPhrase(audio, "error")
						}
					} else {
						log.Printf("[ym] button started wave: %q", title)
					}
				}()
			} else {
				PlayPhrase(audio, "radio")
				go func() {
					if _, err := radio.PlayStation(""); err != nil {
						log.Printf("[radio] button start err: %v", err)
						PlayPhrase(audio, "error")
					}
				}()
			}
		case "radio_stop":
			radio.Stop()
			PlayPhrase(audio, "stopped")
		case "voice_stop":
			if gemini != nil {
				gemini.Stop()
			}
			if voiceCascade != nil {
				voiceCascade.Stop()
			}
		case "voice_start":
			startVoiceAsync()
		}
	}

	applyHwMute := func(muted bool) {
		hwMuted.Store(muted)
		if muted {
			if gemini != nil {
				gemini.Stop()
			}
			if voiceCascade != nil {
				voiceCascade.Stop()
			}
			if wake != nil {
				wake.Abort()
			}
			applyLED("muted")
		} else {
			applyLED("idle")
		}
	}

	{
		btnDev := profile.InputDev
		if btnDev == "" {
			btnDev = inputEventDev
		}
		if profile.MicSwitchDev != "" && profile.MicSwitchDev != btnDev {
			StartMicSwitchListener(profile.MicSwitchDev, profile.MicSwitchActiveLo, applyHwMute)
		}
		StartInputListenerForDevice(btnDev, func(ev ButtonEvent) {
			log.Printf("[input] button=%s state=%s code=%d", ev.Name, ev.State, ev.Code)
			if ev.Name == "playpause" {
				if ev.State == "down" {
					btnMu.Lock()
					if playHoldTimer != nil {
						playHoldTimer.Stop()
						playHoldTimer = nil
					}
					playPressed = true
					playHoldFired = false
					playing, _ := radio.Status()
					_ = playing
					voiceActive := isAnyVoiceActive()
					if *mode == "standalone" && !voiceActive {
						playHoldTimer = time.AfterFunc(holdThreshold, func() {
							btnMu.Lock()
							if !playPressed || playHoldFired {
								btnMu.Unlock()
								return
							}
							playHoldFired = true
							btnMu.Unlock()
							log.Printf("[input] playpause hold 0.6s -> beep + start voice")
							audio.PushVoice(buildListenBeepPCM())
							startVoiceAsync()
						})
					}
					btnMu.Unlock()
				} else if ev.State == "up" {
					btnMu.Lock()
					if playHoldTimer != nil {
						playHoldTimer.Stop()
						playHoldTimer = nil
					}
					wasPressed := playPressed
					alreadyFired := playHoldFired
					playPressed = false
					playHoldFired = false
					btnMu.Unlock()
					if wasPressed && !alreadyFired && *mode == "standalone" {
						togglePlayOrWave()
					}
				}
			} else if ev.Name == "volup" || ev.Name == "voldown" {
				isUp := ev.Name == "volup"
				if ev.State == "down" {
					btnMu.Lock()
					if isUp {
						if volUpHoldTimer != nil {
							volUpHoldTimer.Stop()
							volUpHoldTimer = nil
						}
						volUpDown = true
						volUpHoldFired = false
					} else {
						if volDownHoldTimer != nil {
							volDownHoldTimer.Stop()
							volDownHoldTimer = nil
						}
						volDownDown = true
						volDownHoldFired = false
					}
					playing, _ := radio.Status()
					if *mode == "standalone" && playing {
						t := time.AfterFunc(holdThreshold, func() {
							btnMu.Lock()
							if isUp {
								if !volUpDown || volUpHoldFired {
									btnMu.Unlock()
									return
								}
								volUpHoldFired = true
							} else {
								if !volDownDown || volDownHoldFired {
									btnMu.Unlock()
									return
								}
								volDownHoldFired = true
							}
							btnMu.Unlock()
							delta := -1
							if isUp {
								delta = 1
							}
							log.Printf("[input] %s hold 0.6s -> beep + switch track/station", ev.Name)
							audio.PlayTick(isUp)
							led.FlashArc(ev.Name, 360*time.Millisecond)
							go switchTrackOrStation(delta)
						})
						if isUp {
							volUpHoldTimer = t
						} else {
							volDownHoldTimer = t
						}
					}
					btnMu.Unlock()
				} else if ev.State == "up" {
					btnMu.Lock()
					var wasPressed, alreadyFired bool
					if isUp {
						if volUpHoldTimer != nil {
							volUpHoldTimer.Stop()
							volUpHoldTimer = nil
						}
						wasPressed = volUpDown
						alreadyFired = volUpHoldFired
						volUpDown = false
						volUpHoldFired = false
					} else {
						if volDownHoldTimer != nil {
							volDownHoldTimer.Stop()
							volDownHoldTimer = nil
						}
						wasPressed = volDownDown
						alreadyFired = volDownHoldFired
						volDownDown = false
						volDownHoldFired = false
					}
					btnMu.Unlock()
					if wasPressed && !alreadyFired {
						prevVol := audio.Volume()
						delta := -5
						if isUp {
							delta = 5
						}
						newVol := audio.AdjustVolume(delta)
						hitLimit := newVol == prevVol
						led.FlashVolume(ev.Name, newVol, hitLimit, 700*time.Millisecond)
						if gemini == nil || !gemini.IsActive() {
							if hitLimit {
								audio.PlayLimitTick()
							} else {
								audio.PlayTick(isUp)
							}
						}
					}
				}
			} else if ev.State == "down" {
				switch ev.Name {
				case "action":
					if *mode == "standalone" && shouldSendMic(hwMuted.Load(), micMuted.Load()) {
						if isAnyVoiceActive() {
							if gemini != nil {
								gemini.Stop()
							}
							if voiceCascade != nil {
								voiceCascade.Stop()
							}
						} else {
							startVoiceAsync()
						}
					}
				}
			} else if ev.Name == "mic_switch" {
				if ev.State == "off" {
					applyHwMute(true)
				} else if ev.State == "on" {
					applyHwMute(false)
				}
			}
			if *mode == "bridge" {
				_ = ws.sendJSON(ctrlMsg{Type: "button", Button: &ev})
			}
		})
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		log.Printf("[main] shutting down...")
		if wake != nil {
			wake.Stop()
		}
		if gemini != nil {
			gemini.Stop()
		}
		radio.Stop()
		led.Close()
		audio.Close()
		os.Exit(0)
	}()

	if *mode == "standalone" {
		log.Printf("[main] running STANDALONE v0.2 (no PC required, capture=%s ch=%d, web=%s)", dev, capChannels, *webAddr)
		select {}
	}

	// Bridge mode (v0.1 backwards compatibility)
	for {
		log.Printf("[ws] connecting to %s ...", *serverURL)
		applyLED("thinking")
		conn, _, err := websocket.DefaultDialer.Dial(*serverURL, nil)
		if err != nil {
			log.Printf("[ws] dial error: %v (retry in 2s)", err)
			applyLED("error")
			time.Sleep(2 * time.Second)
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		conn.SetPingHandler(func(appData string) error {
			_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
			return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(2*time.Second))
		})
		ws.setConn(conn)
		wsConnected.Store(true)
		applyLED("idle")
		_ = ws.sendJSON(ctrlMsg{Type: "hello", Device: "xiaomi-as09a", Muted: hwMuted.Load() || micMuted.Load()})
		log.Printf("[ws] connected (capture=%s ch=%d)", dev, capChannels)

		for {
			_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
			mtype, data, err := conn.ReadMessage()
			if err != nil {
				log.Printf("[ws] read error: %v", err)
				break
			}
			if mtype == websocket.BinaryMessage && len(data) > 1 {
				switch data[0] {
				case frameVoice:
					audio.PushVoice(data[1:])
				case frameMusic:
					audio.PushMusic(data[1:])
				}
				continue
			}
			if mtype == websocket.TextMessage {
				var msg ctrlMsg
				if err := json.Unmarshal(data, &msg); err != nil {
					continue
				}
				switch msg.Type {
				case "led":
					applyLED(msg.State)
				case "clear_voice":
					audio.ClearVoice()
				case "clear_music":
					audio.ClearMusic()
				case "duck":
					audio.SetDuck(msg.Target)
				case "mute_mic":
					micMuted.Store(msg.Muted)
					if msg.Muted {
						applyLED("muted")
					} else {
						applyLED("idle")
					}
				case "volume":
					if msg.Set > 0 {
						audio.SetVolume(msg.Set)
					} else if msg.Delta != 0 {
						audio.AdjustVolume(msg.Delta)
					}
				}
			}
		}

		wsConnected.Store(false)
		ws.setConn(nil)
		_ = conn.Close()
		audio.ClearVoice()
		audio.ClearMusic()
		time.Sleep(1500 * time.Millisecond)
	}
}
