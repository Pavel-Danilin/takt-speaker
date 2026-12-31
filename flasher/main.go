package main

import (
	"compress/gzip"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type FoundSpeaker struct {
	IP     string `json:"ip"`
	Port   int    `json:"port"`
	Model  string `json:"model"` // "ru" or "global"
	Banner string `json:"banner"`
}

type FlashRequest struct {
	IP         string `json:"ip"`
	Port       int    `json:"port"`
	SSHKey     string `json:"ssh_key"`
	BinaryPath string `json:"binary_path"`
	Mode       string `json:"mode"` // standalone | bridge
	Volume     int    `json:"volume"`
}

type FlasherState struct {
	mu      sync.Mutex
	logs    []string
	running bool
	lastOK  bool
	lastURL string
}

func (s *FlasherState) logf(format string, args ...any) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	log.Println(line)
	s.mu.Lock()
	s.logs = append(s.logs, line)
	if len(s.logs) > 200 {
		s.logs = s.logs[len(s.logs)-200:]
	}
	s.mu.Unlock()
}

func (s *FlasherState) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]string, len(s.logs))
	copy(cp, s.logs)
	return map[string]any{
		"running":  s.running,
		"last_ok":  s.lastOK,
		"last_url": s.lastURL,
		"logs":     cp,
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
	}
}

func localSubnetPrefixes() []string {
	seen := map[string]bool{}
	var out []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLinkLocalUnicast() {
				continue
			}
			pref := fmt.Sprintf("%d.%d.%d.", ip4[0], ip4[1], ip4[2])
			if !seen[pref] {
				seen[pref] = true
				out = append(out, pref)
			}
		}
	}
	return out
}

func probeDropbearSSH(ip string, port int, timeout time.Duration) (string, bool) {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, fmt.Sprintf("%d", port)), timeout)
	if err != nil {
		return "", false
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 128)
	n, _ := conn.Read(buf)
	banner := strings.TrimSpace(string(buf[:n]))
	if strings.Contains(strings.ToLower(banner), "dropbear") || strings.HasPrefix(banner, "SSH-2.0-") {
		return banner, true
	}
	return "", false
}

// ScanSpeakers discovers Dropbear SSH endpoints across local /24 subnets on ports 22 (RU) and 2222 (Global).
func ScanSpeakers(prefixes []string, timeout time.Duration) []FoundSpeaker {
	var results []FoundSpeaker
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 64)

	for _, pref := range prefixes {
		for host := 1; host <= 254; host++ {
			ip := fmt.Sprintf("%s%d", pref, host)
			for _, port := range []int{22, 2222} {
				wg.Add(1)
				sem <- struct{}{}
				go func(target string, p int) {
					defer wg.Done()
					defer func() { <-sem }()
					if banner, ok := probeDropbearSSH(target, p, timeout); ok {
						model := "ru"
						if p == 2222 {
							model = "global"
						}
						mu.Lock()
						results = append(results, FoundSpeaker{IP: target, Port: p, Model: model, Banner: banner})
						mu.Unlock()
					}
				}(ip, port)
			}
		}
	}
	wg.Wait()
	// Prioritize Dropbear banners (AS09A/L09G default SSH server)
	sort.Slice(results, func(i, j int) bool {
		di := strings.Contains(strings.ToLower(results[i].Banner), "dropbear")
		dj := strings.Contains(strings.ToLower(results[j].Banner), "dropbear")
		if di != dj {
			return di
		}
		if results[i].IP != results[j].IP {
			return results[i].IP < results[j].IP
		}
		return results[i].Port < results[j].Port
	})
	return results
}

func fileMD5(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := md5.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func defaultSSHKey() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".ssh", "xiaomi_speaker")
}

func defaultBinaryPath() string {
	if _, err := os.Stat("ai-speaker-agent"); err == nil {
		p, _ := filepath.Abs("ai-speaker-agent")
		return p
	}
	exeDir := filepath.Dir(os.Args[0])
	cand := filepath.Join(exeDir, "ai-speaker-agent")
	if _, err := os.Stat(cand); err == nil {
		return cand
	}
	cand2 := filepath.Join("..", "agent", "ai-speaker-agent")
	if _, err := os.Stat(cand2); err == nil {
		p, _ := filepath.Abs(cand2)
		return p
	}
	return cand
}

func defaultSSHKeyForPort(port int) string {
	home, _ := os.UserHomeDir()
	if port == 2222 {
		return filepath.Join(home, ".ssh", "l09g_global_ecdsa")
	}
	return filepath.Join(home, ".ssh", "xiaomi_speaker")
}

func runSSH(keyPath, ip string, port int, remoteCmd string, stdin io.Reader) (string, error) {
	if port <= 0 {
		port = 22
	}
	args := []string{
		"-i", keyPath,
		"-p", fmt.Sprintf("%d", port),
		"-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=6",
		"-o", "StrictHostKeyChecking=no",
		"-o", "BatchMode=yes",
		"root@" + ip,
		remoteCmd,
	}
	cmd := exec.Command("ssh", args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (s *FlasherState) executeFlash(req FlashRequest) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.lastOK = false
	s.lastURL = ""
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	ip := strings.TrimSpace(req.IP)
	port := req.Port
	if port <= 0 {
		port = 22
	}
	isGlobal := port == 2222
	keyPath := strings.TrimSpace(req.SSHKey)
	if keyPath == "" {
		keyPath = defaultSSHKeyForPort(port)
	}
	binPath := strings.TrimSpace(req.BinaryPath)
	if binPath == "" {
		binPath = defaultBinaryPath()
	}
	mode := strings.TrimSpace(req.Mode)
	if mode != "bridge" {
		mode = "standalone"
	}
	vol := req.Volume
	if vol < 10 || vol > 90 {
		vol = 45
	}

	s.logf("Старт установки TAKT Speaker v0.2.4 → %s:%d (global=%v, mode=%s, vol=%d%%)", ip, port, isGlobal, mode, vol)
	localMD5, size, err := fileMD5(binPath)
	if err != nil {
		s.logf("ОШИБКА: не найден бинарник %s: %v", binPath, err)
		return
	}
	s.logf("Бинарник OK: %s (%.2f МБ, MD5 %s)", filepath.Base(binPath), float64(size)/1024/1024, localMD5)

	// Step 1: Safety check (/data free space + KWS presence + never touch /data/speakerlab*)
	preCheckCmd := "uname -m; df -m /data | tail -n 1; (test -d /data/speakerlab || test -d /data/speakerlab-system) && echo SPEAKERLAB_OK || echo NO_SPEAKERLAB; test -x /data/ai-speaker/kws/sherpa-onnx-online-websocket-server && test -f /data/ai-speaker/kws/model/encoder.int8.onnx && echo KWS_PRESENT || echo KWS_MISSING"
	if isGlobal {
		// Free 68.8 MB stock /data/ota.zip before measuring free space on Global L09G.
		preCheckCmd = "killall -9 mi_ota_service update_engine 2>/dev/null || true; mount --bind /system/bin/true /bin/mi_ota_service 2>/dev/null || true; rm -f /data/ota.zip 2>/dev/null || true; " + preCheckCmd
	}
	checkOut, err := runSSH(keyPath, ip, port, preCheckCmd, nil)
	if err != nil {
		s.logf("ОШИБКА SSH: %v (%s)", err, checkOut)
		return
	}
	s.logf("Плата ответила:\n%s", checkOut)
	freeMB := parseFreeDataMB(checkOut)
	kwsPresent := strings.Contains(checkOut, "KWS_PRESENT")

	// Step 2: Upload via raw SSH cat pipe (works without scp/sftp).
	// On Global L09G /tmp is noexec, so stage directly inside /data/ai-speaker/.
	stagePath := "/tmp/ai-speaker-agent.new"
	if isGlobal {
		stagePath = "/data/ai-speaker/ai-speaker-agent.new"
	}
	s.logf("Заливаю прошивку через SSH pipe → %s ...", stagePath)
	f, err := os.Open(binPath)
	if err != nil {
		s.logf("ОШИБКА открытия бинарника: %v", err)
		return
	}
	uploadOut, err := runSSH(keyPath, ip, port, "mkdir -p /data/ai-speaker && cat > "+stagePath, f)
	_ = f.Close()
	if err != nil {
		s.logf("ОШИБКА заливки: %v (%s)", err, uploadOut)
		return
	}

	// Step 3: MD5 readback verification (avoid awk since Global L09G BusyBox lacks it)
	md5Out, err := runSSH(keyPath, ip, port, "md5sum "+stagePath, nil)
	remoteMD5 := ""
	if fields := strings.Fields(md5Out); len(fields) > 0 {
		remoteMD5 = fields[0]
	}
	if err != nil || !strings.EqualFold(remoteMD5, localMD5) {
		s.logf("ОШИБКА MD5! локальный=%s, на плате=%s (%v)", localMD5, md5Out, err)
		return
	}
	s.logf("MD5 совпал байт-в-байт: %s", localMD5)

	// Step 3.5: Optional KWS voice package auto-install (/data/ai-speaker/kws)
	// Decompresses .tar.gz on the host via Go compress/gzip and streams plain USTAR tar
	// into `tar -xf -` so BusyBox builds without `tar -z` or `gzip` work out of the box
	// without writing a temporary archive onto /data.
	expectedKWSName := "takt-kws-ru-arm64.tar.gz"
	minKWSFreeMB := 45
	if isGlobal {
		expectedKWSName = "takt-kws-global-arm64.tar.gz"
		minKWSFreeMB = 50
	}
	if kwsPresent {
		s.logf("Голосовой пакет KWS уже установлен в /data/ai-speaker/kws — пропускаю распаковку.")
	} else if kwsArchive := defaultKWSArchivePath(isGlobal); kwsArchive != "" {
		if freeMB >= 0 && freeMB < minKWSFreeMB {
			s.logf("ВНИМАНИЕ: в /data свободно только %d МБ (нужно >= %d МБ для KWS) — пропускаю распаковку %s.", freeMB, minKWSFreeMB, filepath.Base(kwsArchive))
		} else {
			s.logf("Найден голосовой пакет %s — разжимаю на ПК и распаковываю в /data/ai-speaker/kws ...", filepath.Base(kwsArchive))
			kf, kerr := os.Open(kwsArchive)
			if kerr != nil {
				s.logf("ВНИМАНИЕ: не удалось открыть %s: %v", kwsArchive, kerr)
			} else {
				var tarStream io.Reader = kf
				var gz *gzip.Reader
				if strings.HasSuffix(strings.ToLower(kwsArchive), ".gz") {
					var gzErr error
					gz, gzErr = gzip.NewReader(kf)
					if gzErr != nil {
						_ = kf.Close()
						s.logf("ВНИМАНИЕ: повреждён gzip в %s: %v", filepath.Base(kwsArchive), gzErr)
						goto afterKWS
					}
					tarStream = gz
				}
				kwsCmd := "mkdir -p /data/ai-speaker && tar -xf - -C /data/ai-speaker && chmod 755 /data/ai-speaker/kws/sherpa-onnx-online-websocket-server 2>/dev/null; chmod 755 /data/ai-speaker/kws/sherpa-onnx-online-websocket-server.bin /data/ai-speaker/kws/glibc64/ld-linux-aarch64.so.1 2>/dev/null || true; test -x /data/ai-speaker/kws/sherpa-onnx-online-websocket-server && test -f /data/ai-speaker/kws/model/encoder.int8.onnx && echo KWS_OK || echo KWS_FAIL"
				kwsOut, krunErr := runSSH(keyPath, ip, port, kwsCmd, tarStream)
				if gz != nil {
					_ = gz.Close()
				}
				_ = kf.Close()
				if krunErr != nil || !strings.Contains(kwsOut, "KWS_OK") {
					s.logf("ВНИМАНИЕ: ошибка распаковки KWS: %v (%s) — очищаю неполную папку /data/ai-speaker/kws...", krunErr, kwsOut)
					_, _ = runSSH(keyPath, ip, port, "rm -rf /data/ai-speaker/kws /data/ai-speaker/takt-kws-*.tar* 2>/dev/null || true", nil)
				} else {
					s.logf("Голосовой пакет KWS установлен и проверен OK.")
					kwsPresent = true
				}
			}
		}
	} else {
		s.logf("ВНИМАНИЕ: %s не найден рядом с takt-flasher — фразы активации и голос в GigaChat/Ollama не заработают, пока не скачаешь архив KWS рядом с прошивальщиком и не повторишь установку (текстовый чат и Gemini Live будут работать).", expectedKWSName)
	}
afterKWS:

	// Step 4: Backup previous binary, stop stock assistant (incl. SpeakerLab 1.2.3 /opt/marusya-*/init.d),
	// install persistent autostart (survives power cycle without breaking dbus/pulseaudio/SSH), and launch v0.2.4.
	var startCmd string
	if isGlobal {
		startCmd = buildGlobalStartCommand(stagePath, mode, vol)
	} else {
		startCmd = buildRUStartCommand(stagePath, mode, vol)
	}
	startOut, err := runSSH(keyPath, ip, port, startCmd, nil)
	if err != nil {
		s.logf("ОШИБКА запуска: %v (%s)", err, startOut)
		return
	}
	s.logf("Процесс запущен:\n%s", startOut)

	if !isGlobal {
		autoOut, autoErr := runSSH(keyPath, ip, port, "sh -s", strings.NewReader(buildRUAutostartCommand(mode, vol)+"\n"))
		if autoErr != nil {
			s.logf("ВНИМАНИЕ: автозапуск после перезагрузки не установился (%v: %s)", autoErr, autoOut)
		} else if strings.Contains(autoOut, "AUTOSTART_OK:") {
			s.logf("Постоянный автозапуск установлен (переживает выключение из розетки): %s", autoOut)
		} else {
			s.logf("Автозапуск: %s (оригинальные скрипты не изменены)", autoOut)
		}
	}

	// Step 5: Verify HTTP health on :8080/api/status
	panelURL := fmt.Sprintf("http://%s:8080", ip)
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(panelURL + "/api/status")
	if err != nil {
		s.logf("ВНИМАНИЕ: панель %s ещё не ответила (%v) — проверь /tmp/ai-speaker.log", panelURL, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 {
		s.mu.Lock()
		s.lastOK = true
		s.lastURL = panelURL
		s.mu.Unlock()
		if kwsPresent {
			s.logf("ГОТОВО! Панель колонки жива (KWS OK): %s", panelURL)
		} else {
			s.logf("Панель колонки жива (но без KWS — см. предупреждение выше): %s", panelURL)
		}
	} else {
		s.logf("ВНИМАНИЕ: /api/status вернул HTTP %d", resp.StatusCode)
	}
}

func defaultKWSArchivePath(isGlobal bool) string {
	names := []string{"takt-kws-ru-arm64.tar.gz", "takt-kws-arm64.tar.gz"}
	if isGlobal {
		names = []string{"takt-kws-global-arm64.tar.gz", "takt-kws-arm64.tar.gz"}
	}
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	dirs = append(dirs, ".")
	for _, d := range dirs {
		for _, n := range names {
			p := filepath.Join(d, n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() > 1024*1024 {
				return p
			}
		}
	}
	return ""
}

// parseFreeDataMB extracts available megabytes from BusyBox `df -m /data` output (-1 if unknown).
func parseFreeDataMB(out string) int {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i, f := range fields {
			if strings.HasSuffix(f, "%") && i >= 1 {
				if v, err := strconv.Atoi(fields[i-1]); err == nil && v >= 0 {
					return v
				}
			}
		}
	}
	return -1
}

func buildGlobalStartCommand(stagePath, mode string, vol int) string {
	return fmt.Sprintf(
		"cp /data/ai-speaker/ai-speaker-agent /tmp/ai-speaker-agent.prev.bak 2>/dev/null || true; killall ai-speaker-agent 2>/dev/null || true; /bin/stop cast_receiver 2>/dev/null || true; /bin/stop iot_audio 2>/dev/null || true; /bin/stop panel_service 2>/dev/null || true; /bin/stop input_service 2>/dev/null || true; /bin/stop mute_service 2>/dev/null || true; /bin/stop ota_service 2>/dev/null || true; /bin/stop collectd 2>/dev/null || true; killall -9 process_manager cast_shell crash_uploader iot_audio_capture update_engine mi_ota_service 2>/dev/null || true; mount --bind /system/bin/true /bin/mi_ota_service 2>/dev/null || true; rm -f /data/ota.zip 2>/dev/null || true; sleep 1; amixer cset numid=4 on >/dev/null 2>&1 || true; mv %s /data/ai-speaker/ai-speaker-agent; chmod 755 /data/ai-speaker/ai-speaker-agent; cd /data/ai-speaker; HOME=/data/ai-speaker nohup /data/ai-speaker/ai-speaker-agent -mode %s -vol %d -web :8080 >/tmp/ai-speaker.log 2>&1 </dev/null & sleep 3; ps | grep ai-speaker-agent | grep -v grep",
		stagePath, mode, vol,
	)
}

// buildRUStartCommand stops stock Marusia services across both SpeakerLab 1.0 (/etc/init.d)
// and SpeakerLab 1.2.3 (/opt/marusya-*/init.d + vendor-service), waits until voice-agent releases /dev/watchdog,
// disarms watchdog safely with 'V' only if voice-agent was running, never touches /data/speakerlab* or S99sysmon.sh, and starts v0.2.4.
func buildRUStartCommand(stagePath, mode string, vol int) string {
	return fmt.Sprintf(
		"mkdir -p /data/ai-speaker /data/ai-speaker/backup_init; mv /data/ai-speaker/ai-speaker-agent.bak /tmp/ai-speaker-agent.prev.bak 2>/dev/null || true; cp /data/ai-speaker/ai-speaker-agent /tmp/ai-speaker-agent.prev.bak 2>/dev/null || true; killall ai-speaker-agent 2>/dev/null || true; VA_WAS_UP=0; pidof voice-agent >/dev/null 2>&1 && VA_WAS_UP=1; for d in /etc/init.d /opt/marusya-*/init.d /vendor/etc/init.d /data/vendor/etc/init.d; do for s in S97voice-agent.sh S95telemetry.sh S97okcall.sh; do if [ -x \"$d/$s\" ] || [ -f \"$d/$s\" ]; then [ ! -f \"/data/ai-speaker/backup_init/$s\" ] && cp \"$d/$s\" \"/data/ai-speaker/backup_init/$s\" 2>/dev/null || true; \"$d/$s\" stop >/dev/null 2>&1 || sh \"$d/$s\" stop >/dev/null 2>&1 || true; fi; done; done; killall telemetryd voice-agent okcall 2>/dev/null || true; if [ \"$VA_WAS_UP\" = \"1\" ]; then i=0; while [ \"$i\" -lt 6 ] && pidof voice-agent >/dev/null 2>&1; do killall -9 voice-agent 2>/dev/null || true; sleep 1; i=$((i+1)); done; printf 'V' > /dev/watchdog 2>/dev/null || true; fi; sleep 1; mv %s /data/ai-speaker/ai-speaker-agent; chmod 755 /data/ai-speaker/ai-speaker-agent; cd /data/ai-speaker; HOME=/data/ai-speaker nohup /data/ai-speaker/ai-speaker-agent -mode %s -vol %d -web :8080 >/tmp/ai-speaker.log 2>&1 </dev/null & sleep 3; ps | grep '[a]i-speaker-agent'",
		stagePath, mode, vol,
	)
}

// buildRUAutostartCommand installs a reversible persistent autostart hook on RU L09G
// (works on both SpeakerLab 1.2.x /opt/marusya-*/init.d/S97voice-agent.sh and SpeakerLab 1.0 /etc/init.d/S97voice-agent.sh).
// Preserves dbus/pulseaudio startup in SpeakerLab vendor-service (never creates vendor-disabled or removes bin/voice-agent),
// never touches boot-core, dropbear, /data/speakerlab*, or S99sysmon.sh, and never triggers /dev/watchdog on a clean reboot.
func buildRUAutostartCommand(mode string, vol int) string {
	return fmt.Sprintf(`VA=$(find / /data -xdev -name "S97voice-agent.sh" 2>/dev/null | grep -v '/data/ai-speaker/' | head -n 1)
if [ -z "$VA" ]; then
  echo "AUTOSTART_SKIP: S97voice-agent.sh not found"
  exit 0
fi
DIR=$(dirname "$VA")
mkdir -p /data/ai-speaker/backup_init
for s in S97voice-agent.sh S95telemetry.sh S97okcall.sh; do
  if [ -f "$DIR/$s" ] && [ ! -f "/data/ai-speaker/backup_init/$s" ]; then
    cp "$DIR/$s" "/data/ai-speaker/backup_init/$s"
  fi
done
chmod 644 "$DIR/S95telemetry.sh" "$DIR/S97okcall.sh" 2>/dev/null || true
cat > "$VA" << 'EOF'
#!/bin/sh
case "$1" in
  stop)
    killall ai-speaker-agent 2>/dev/null || true
    ;;
  *)
    (
      sleep 4
      if pidof voice-agent >/dev/null 2>&1; then
        killall telemetryd voice-agent okcall 2>/dev/null || true
        i=0
        while [ "$i" -lt 6 ] && pidof voice-agent >/dev/null 2>&1; do
          killall -9 voice-agent 2>/dev/null || true
          sleep 1
          i=$((i+1))
        done
        printf "V" > /dev/watchdog 2>/dev/null || true
      fi
      killall ai-speaker-agent 2>/dev/null || true
      cd /data/ai-speaker
      HOME=/data/ai-speaker nohup /data/ai-speaker/ai-speaker-agent -mode %s -vol %d -web :8080 >/tmp/ai-speaker.log 2>&1 </dev/null &
    ) &
    ;;
esac
EOF
chmod 755 "$VA"
echo "AUTOSTART_OK:$VA"`, mode, vol)
}

const uiHTML = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="UTF-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>TAKT Flasher · AS09A</title>
<style>
  body { margin:0; font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif; background:#0b0d12; color:#f4f3ef; padding:32px 16px; }
  .wrap { max-width:720px; margin:0 auto; }
  h1 { margin:0 0 6px; font-size:26px; letter-spacing:-0.02em; }
  p { margin:0 0 22px; color:#a4a7b2; font-size:14px; }
  .card { background:#14171f; border:1px solid rgba(255,255,255,0.09); border-radius:18px; padding:22px; margin-bottom:16px; }
  label { display:block; font-size:13px; color:#a4a7b2; margin-bottom:6px; }
  input, select { width:100%; box-sizing:border-box; padding:11px 13px; border-radius:10px; border:1px solid rgba(255,255,255,0.14); background:#0d1016; color:#f4f3ef; font-size:15px; margin-bottom:12px; }
  .row { display:flex; gap:10px; flex-wrap:wrap; align-items:center; }
  button { padding:11px 18px; border-radius:11px; border:0; font-size:14px; font-weight:600; cursor:pointer; background:#f08b5a; color:#111; }
  button.sec { background:#232836; color:#f4f3ef; border:1px solid rgba(255,255,255,0.12); }
  pre { background:#090b0f; border:1px solid rgba(255,255,255,0.08); border-radius:12px; padding:14px; font-size:12.5px; line-height:1.5; max-height:300px; overflow:auto; white-space:pre-wrap; margin:0; color:#d2d6e0; }
  .found { margin-top:10px; display:flex; gap:8px; flex-wrap:wrap; }
  a.open { display:inline-block; margin-top:12px; color:#34d399; font-weight:600; text-decoration:none; }
</style>
</head>
<body>
<div class="wrap">
  <h1>TAKT Flasher · v0.2.4</h1>
  <p>Однокнопочная установка автономной прошивки, голосового пакета KWS и постоянного автозапуска (переживает выключение из розетки на SpeakerLab 1.0 и 1.2.3). Положи рядом <code>takt-kws-ru-arm64.tar.gz</code> (или <code>takt-kws-global-arm64.tar.gz</code>) для автоустановки голоса.</p>
  <div class="card">
    <div class="row" style="margin-bottom:10px;">
      <button class="sec" onclick="scan()">1. Найти колонку в сети</button>
      <span id="scanInfo" style="font-size:13px;color:#a4a7b2;"></span>
    </div>
    <div class="found" id="found"></div>
    <div style="margin-top:14px;">
      <label>IP-адрес колонки</label>
      <input id="ip" value="" placeholder="Например: 192.168.1.50 (или нажми «Найти колонку»)" />
      <label>Версия / порт SSH</label>
      <select id="port">
        <option value="22">Xiaomi L09G RU (порт 22, Маруся)</option>
        <option value="2222">Xiaomi L09G Global (порт 2222, Google Cast)</option>
      </select>
      <label>Путь к SSH-ключу</label>
      <input id="sshKey" value="" placeholder="По умолчанию ~/.ssh/xiaomi_speaker (RU) или l09g_global_ecdsa (Global)" />
      <label>Режим работы</label>
      <select id="mode">
        <option value="standalone">Автономный (без ПК — Gemini / OpenRouter / Ollama / радио)</option>
        <option value="bridge">Bridge v0.1 (через Python-сервер на ПК)</option>
      </select>
      <button onclick="flash()">2. Установить TAKT Speaker v0.2.4</button>
      <div id="doneLink"></div>
    </div>
  </div>
  <div class="card">
    <pre id="logs">Готов к работе. Нажми «Найти колонку в сети» или введи IP вручную.</pre>
  </div>
</div>
<script>
async function scan(){
  document.getElementById('scanInfo').textContent='Сканирую подсеть...';
  const r = await fetch('/api/scan'); const d = await r.json();
  document.getElementById('scanInfo').textContent='Найдено: '+d.length;
  const f = document.getElementById('found'); f.innerHTML='';
  d.forEach(x=>{
    const b = document.createElement('button');
    const lbl = (x.model === 'global' ? 'Global' : 'RU') + ' · ' + x.ip + ':' + (x.port||22);
    b.className='sec'; b.textContent=lbl+' ('+x.banner.slice(0,18)+')';
    b.onclick=()=>{ document.getElementById('ip').value=x.ip; document.getElementById('port').value=String(x.port||22); };
    f.appendChild(b);
  });
}
async function flash(){
  const body = {ip:document.getElementById('ip').value, port:Number(document.getElementById('port').value)||22, ssh_key:document.getElementById('sshKey').value, mode:document.getElementById('mode').value, volume:45};
  await fetch('/api/flash',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
  poll();
}
async function poll(){
  const r = await fetch('/api/status'); const d = await r.json();
  if(d.logs.length) document.getElementById('logs').textContent=d.logs.join('\n');
  if(d.last_ok && d.last_url){
    document.getElementById('doneLink').innerHTML='<a class="open" target="_blank" href="'+d.last_url+'">Открыть панель колонки → '+d.last_url+'</a>';
  }
}
setInterval(poll, 1200);
</script>
</body>
</html>`

func main() {
	listen := flag.String("listen", "127.0.0.1:8790", "Local UI listen address")
	cliScan := flag.Bool("scan", false, "Scan LAN for Dropbear SSH speakers and exit")
	cliFlash := flag.String("flash", "", "CLI mode: speaker IP to flash immediately")
	cliPort := flag.Int("port", 22, "SSH port (22 for RU L09G, 2222 for Global L09G)")
	sshKey := flag.String("key", "", "Path to SSH private key (auto-selected by port if empty)")
	binPath := flag.String("bin", defaultBinaryPath(), "Path to ai-speaker-agent linux/arm64 binary")
	mode := flag.String("mode", "standalone", "Agent mode: standalone or bridge")
	flag.Parse()

	st := &FlasherState{}
	if *cliScan {
		found := ScanSpeakers(localSubnetPrefixes(), 350*time.Millisecond)
		b, _ := json.MarshalIndent(found, "", "  ")
		fmt.Println(string(b))
		return
	}
	if *cliFlash != "" {
		st.executeFlash(FlashRequest{IP: *cliFlash, Port: *cliPort, SSHKey: *sshKey, BinaryPath: *binPath, Mode: *mode, Volume: 45})
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(uiHTML))
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st.snapshot())
	})
	mux.HandleFunc("/api/scan", func(w http.ResponseWriter, r *http.Request) {
		found := ScanSpeakers(localSubnetPrefixes(), 300*time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(found)
	})
	mux.HandleFunc("/api/flash", func(w http.ResponseWriter, r *http.Request) {
		var req FlashRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		go st.executeFlash(req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	fmt.Printf("TAKT Flasher UI: http://%s\n", *listen)
	log.Fatal(http.ListenAndServe(*listen, mux))
}
