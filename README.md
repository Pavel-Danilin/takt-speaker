# TAKT Speaker (`v0.1`) — Xiaomi Mi Smart Speaker (AS09A / L09G) × Gemini 4 Live

> **Open-source firmware & full-duplex AI assistant for Xiaomi Mi Smart Speaker (`AS09A` / `L09G`) powered by Gemini 4 Live, WebRTC AEC3, offline `0 ₽` Vosk commands, Yandex Music, Russian radio, and local timers.**  
> *Built by [TAKT Studio](https://taktlab.ru).*

Превращаем бюджетную колонку **Xiaomi Mi Smart Speaker (L09G / плата AS09A)** за `1 000 – 2 500 ₽` со вторички в полноценного full-duplex ИИ-ассистента с перебиванием на полуслове, локальными командами за `0 ₽`, музыкой, радио, будильниками и приватными бизнес-интеграциями.

---

## Возможности `v0.1`

- **Full-duplex диалог на `gemini-4-live`:** живая речь с перебиванием (`barge-in`), `Google Search Grounding`, точным временем и сохранением контекста (`SessionResumption` + `ContextWindowCompression`).
- **Аппаратное эхоподавление WebRTC AEC3 (`ERLE ~34–48 dB`):** захват 3-канального потока `mics_loopback` (микрофоны + референс динамика) — колонка не перебивает сама себя даже поверх громкой музыки.
- **Офлайн-роутер базовых команд за `0 ₽` (Vosk):** `тише`, `громче`, `громкость N%`, `пауза`, `продолжи`, `следующий трек`, `лайк`, `выключи музыку`, `включи музыку` выполняются локально без запросов в облако.
- **Яндекс Музыка + 15 российских радиостанций:** плавный ducking (`0.04`) во время речи, мгновенная остановка (`~140–156 мс`), физическая кнопка `play/pause`, fallback через Radio Browser API.
- **Локальные таймеры и будильники (`0 ₽` в ожидании):** сохранение на диск (`timers.json`), дедупликация по `HH:MM`, опциональное пробуждение музыкой или радио.
- **Приватность по умолчанию:** в режиме ожидания фоновая речь комнаты не логируется (`DEBUG` only) и не уходит в облако; телефоны клиентов исключены из промпта и не озвучиваются вслух.
- **Бизнес-webhook (`POST /webhook/takt-lead`):** приём входящих заявок с сайта/бота с отдельной LED-индикацией и двухуровневой озвучкой (сначала 1 короткая фраза, детали — по запросу).

---

## Архитектура `v0.1`

1. **`agent/` (Go, `GOOS=linux GOARCH=arm64`, статический бинарник ~6 МБ):**
   - Запускается на самой колонке в `/data/ai-speaker/ai-speaker-agent`.
   - Захватывает 3-канальный PCM `mics_loopback` (`16 kHz`), читает кнопки (`/dev/input/event0`), управляет 72-диодным кольцом (`/dev/aw20072`) и воспроизводит голос (`24 kHz`) + музыку (`48 kHz`).
2. **`server/` (Python 3.12+, `aiohttp` + `google-genai` + `livekit` WebRTC APM + `vosk` + `yandex-music`):**
   - Принимает WebSocket-поток от колонки, чистит эхо через WebRTC AEC3, ловит wake-word («Окей Гугл» / «Привет Гугл»), маршрутизирует 0₽-команды локально и держит сессию `gemini-4-live`.

---

## Аппаратная подготовка (SpeakerLab)

1. Получение root и постоянного Dropbear SSH на Xiaomi Mi Smart Speaker (`AS09A`) выполняется по методике **SpeakerLab 1.0** (подробный гайд на Хабре: [Как я получил root и постоянный SSH на Xiaomi Mi Smart Speaker с Марусей](https://habr.com/ru/articles/1107780/)).
2. Подпаивается 4-жильный USB дата-кабель к тест-пойнтам на обратной стороне платы (`TP39 = D+`, `TP40 = D-`, `TP88 = GND`, красный `+5V` **не подключается** — питание только от родного БП 12 В):

| Пайка к плате `AS09A` | Распиновка USB-A |
|---|---|
| ![Пайка USB к тест-пойнтам платы AS09A](docs/images/01_pcb_usb_soldering.png) | ![Распиновка USB-A дата-кабеля](docs/images/02_usb_a_pinout.png) |

### Критичные правила безопасности на колонке

- **НЕ трогать и НЕ перезаписывать** `/data/speakerlab/` и `/etc/init.d/S99sysmon.sh` (иначе потеряете SSH и блокировку OTA).
- Все свои файлы и бинарники хранить строго в **`/data/ai-speaker/`**.
- Штатный `S97voice-agent.sh` держит `/dev/watchdog` — сразу после его остановки обязательно отправьте magic close `'V'`, иначе колонка перезагрузится через ~10 секунд:

```sh
/etc/init.d/S97voice-agent.sh stop && printf 'V' > /dev/watchdog
/etc/init.d/S95telemetry.sh stop
/etc/init.d/S97okcall.sh stop
```

---

## Быстрый старт

### 1. Сборка Go-агента под колонку (`linux/arm64`)

```powershell
cd agent
$env:GOOS="linux"; $env:GOARCH="arm64"; $env:CGO_ENABLED="0"
go build -o ai-speaker-agent .
```

Скопируйте бинарник на колонку в `/data/ai-speaker/ai-speaker-agent` и дайте права `chmod +x /data/ai-speaker/ai-speaker-agent`.

### 2. Настройка Python-сервера

```powershell
cd server
python -m venv .venv
.\.venv\Scripts\Activate.ps1
pip install -r requirements.txt
```

Скачайте русскую офлайн-модель Vosk [`vosk-model-small-ru-0.22`](https://alphacephei.com/vosk/models) и распакуйте её в `server/models/vosk-model-small-ru-0.22/`.

Для воспроизведения Яндекс Музыки и радио установите `ffmpeg` в `PATH` (например, `winget install Gyan.FFmpeg` на Windows или `sudo apt install ffmpeg` на Linux).

Скопируйте `server/.env.example` в `server/.env` и укажите свой `GEMINI_API_KEY` (при необходимости также `YANDEX_MUSIC_TOKEN` и `TAKT_WEBHOOK_SECRET`).

### 3. Запуск

На ПК / сервере:
```powershell
python server/server.py
```

На колонке (по SSH после остановки штатного агента и разоружения watchdog):
```sh
nohup /data/ai-speaker/ai-speaker-agent -server ws://<IP_ВАШЕГО_ПК>:8765/ws -vol 45 -capture mics_loopback >/tmp/ai-speaker.log 2>&1 </dev/null &
```

Проверка состояния: `GET http://127.0.0.1:8765/health`.

Тест входящего webhook:
```powershell
Invoke-RestMethod -Method Post -Uri http://127.0.0.1:8765/webhook/takt-lead -ContentType "application/json" -Body '{"source":"website","task":"Консультация по разработке бота","contact":"@demo"}'
```

---

## Приватность и реальная экономика (честные замеры)

- **В режиме ожидания (IDLE) и на базовых командах:** **`0 ₽`** (Vosk крутится локально).
- **Короткая серия из 3 живых диалогов:** **`1.39 ₽`** (`~0.22–1.51 ₽` за диалог).
- **Полная 16-минутная демо-сессия из 8 многоходовых диалогов:** `76 903` токенов = **`$0.1131` ≈ `10.75 ₽`**.
  - *Почему вышло 10.75 ₽ и как мы снижаем это до `≤ 0.50 ₽` в Этапе 2:* около половины входных токенов составил накопленный текстовый контекст (`SessionResumption` переносил историю между диалогами) + длинный промпт/схемы инструментов + удержание Live-сессии на 15-секундном таймере. В Этапе 2 ужимаем окно контекста (`4k → 2k`), сбрасываем сессию после простоя, закрываем Live сразу после `set_timer` и добавляем режим «Эконом / Live».

---

## Дорожная карта и лицензия

- Полный план Этапов 1–4 (автономная прошивка внутри `AS09A` без ПК, PWA-приложение для своих ключей и коннекторов, OTA с rollback, Multi-room): **[ROADMAP.md](ROADMAP.md)**.
- Лицензия: **[MIT](LICENSE)**.
- Разработка и интеграции: **[Студия ТАКТ](https://taktlab.ru)**.
