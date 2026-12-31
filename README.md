<p align="center">
  <a href="https://github.com/Pavel-Danilin/takt-speaker/releases/latest">
    <img src="docs/readme/hero.png" alt="TAKT Speaker v0.2 — автономная ИИ-прошивка для Xiaomi Mi Smart Speaker L09G / AS09A" width="100%">
  </a>
</p>

<p align="center">
  <a href="https://github.com/Pavel-Danilin/takt-speaker/releases/latest"><img src="docs/readme/btn-download.png" height="44" alt="Скачать v0.2 + takt-flasher"></a>&nbsp;&nbsp;
  <a href="https://taktlab.ru/l09g/"><img src="docs/readme/btn-site.png" height="44" alt="Сайт проекта taktlab.ru/l09g"></a>&nbsp;&nbsp;
  <a href="https://www.youtube.com/@pavel_taktlab"><img src="docs/readme/btn-yt.png" height="44" alt="YouTube Студии ТАКТ"></a>&nbsp;&nbsp;
  <a href="https://t.me/taktlab"><img src="docs/readme/btn-tg.png" height="44" alt="Telegram @taktlab"></a>&nbsp;&nbsp;
  <a href="https://taktlab.ru/support/"><img src="docs/readme/btn-support.png" height="44" alt="Поддержать проект"></a>
</p>

<br>

<p align="center">
  <a href="https://github.com/Pavel-Danilin/takt-speaker/releases/latest">
    <img src="docs/readme/whats-new.png" alt="Что нового в TAKT Speaker v0.2: честные замеры скорости 1,3 с / 3,5 с / 3,9 с, GigaChat-2, Ollama, эхоподавление 25-30 дБ и блок mi_ota_service" width="100%">
  </a>
</p>

<p align="center">
  <a href="https://github.com/Pavel-Danilin/takt-speaker/releases/latest">
    <img src="docs/readme/showcase.png" alt="Реальный интерфейс веб-пульта TAKT Speaker v0.2 и утилиты установки takt-flasher" width="100%">
  </a>
</p>

<br>

<p align="center">
  <a href="#быстрая-установка-v023">
    <img src="docs/readme/install.png" alt="Установка TAKT Speaker v0.2.3 за 3 шага: проверь L09G, запусти takt-flasher, открой веб-пульт" width="100%">
  </a>
</p>

---

## Быстрая установка `v0.2.3`

> ✨ **Что нового в `v0.2.3` (хотфикс распаковки KWS на BusyBox):**
> - **`takt-flasher v0.2.3` сам разжимает `.tar.gz` на ПК** (через встроенный Go `compress/gzip`) и передаёт чистый несжатый поток в `tar -xf -` на колонку — полностью решает ошибку `tar: invalid option -- 'z'` на `BusyBox v1.33.1`, не создаёт временных архивов на `/data` и автоматически подчищает остатки при сбое.
> - **Облегчённые чистые `USTAR` KWS-архивы** (без PAX-заголовков и без лишних `4,8 МБ` неиспользуемых библиотек): RU `L09G` теперь занимает всего `41,9 МБ` распакованным (`takt-kws-ru-arm64.tar.gz` `27,4 МБ`), Global `L09G` — `46,1 МБ` (`takt-kws-global-arm64.tar.gz` `29,1 МБ`).
> - Плюс все улучшения `v0.2.2` / `v0.2.1`: поддержка **SpeakerLab 1.2.3**, баннер KWS в веб-пульте, фикс офлайн-радио, универсальный Home Assistant с экрана, ★ избранные плитки, конструктор своих сценариев (`0 ₽`), характер и 7 голосов ИИ, ползунок микрофона, фразы активации, Яндекс Музыка и своё радио.

> 📖 **Прошиваешь впервые? Начни с подробных гайдов:**
> - **[Подробная пошаговая инструкция для новичков](docs/GUIDE_BEGINNER.md)** — полный разбор со скриншотами `takt-flasher`, KWS, GigaChat-2, домашней Ollama, Gemini Live, Home Assistant и сценариев;
> - **[Веб-версия инструкции в блоге ТАКТ](https://taktlab.ru/blog/l09g-v02-setup-guide/)** — удобно открыть на телефоне или планшете рядом с колонкой;
> - **[3D-гайд по пайке и железу RU / Global `L09G`](https://taktlab.ru/blog/l09g-ru-vs-global-uart/)** — отличия моделей, точки USB (`TP39/TP40/TP88`) и UART (`J5`, 3,3 В), получение SSH;
> - **[Видео-демонстрация v0.2 на YouTube](https://youtu.be/Okd72xpQkPQ)** — GigaChat-2 без VPN, домашняя Ollama, [что работает без ПК (4:22)](https://youtu.be/Okd72xpQkPQ?t=262) и [замеры скорости (6:02)](https://youtu.be/Okd72xpQkPQ?t=362).

> **Важно:** прошивка предназначена для устройства **Xiaomi Mi Smart Speaker `L09G`** (маркировка платы **`AS09A`**, версии RU с Марусей · **SpeakerLab `1.0` и `1.2.3`**, и Global с Google) с уже открытым SSH (`:22` или `:2222`). Колонка **Маруся Neo** для этой прошивки не подходит — перед стартом проверьте маркировку снизу колонки. Проприетарные образы Xiaomi в репозиторий и релизы **не включены**.

### Шаг 1. Скачайте релиз `v0.2.3`
Перейдите в **[Releases (Latest `v0.2.3`)](https://github.com/Pavel-Danilin/takt-speaker/releases/latest)** и скачайте **в одну папку** три файла:
- **`ai-speaker-agent-linux-arm64`** — автономная прошивка для колонки (можно переименовать в `ai-speaker-agent` рядом с прошивальщиком);
- **Голосовой пакет KWS** под вашу версию колонки (для фраз активации и голоса в GigaChat / Ollama, 100% open-source Apache-2.0 / MIT, чистый `USTAR`):
  - RU `L09G` (Маруся): [`takt-kws-ru-arm64.tar.gz`](https://github.com/Pavel-Danilin/takt-speaker/releases/download/v0.2.3/takt-kws-ru-arm64.tar.gz)
  - Global `L09G` (`AS09A`): [`takt-kws-global-arm64.tar.gz`](https://github.com/Pavel-Danilin/takt-speaker/releases/download/v0.2.3/takt-kws-global-arm64.tar.gz)
- **`takt-flasher`** под вашу ОС:
  - Windows (64-bit): [`takt-flasher-windows-amd64.exe`](https://github.com/Pavel-Danilin/takt-speaker/releases/download/v0.2.3/takt-flasher-windows-amd64.exe)
  - macOS Apple Silicon (M1–M4): [`takt-flasher-darwin-arm64`](https://github.com/Pavel-Danilin/takt-speaker/releases/download/v0.2.3/takt-flasher-darwin-arm64)
  - macOS Intel: [`takt-flasher-darwin-amd64`](https://github.com/Pavel-Danilin/takt-speaker/releases/download/v0.2.3/takt-flasher-darwin-amd64)
- Контрольные суммы всех 6 файлов: [`SHA256SUMS.txt`](https://github.com/Pavel-Danilin/takt-speaker/releases/download/v0.2.3/SHA256SUMS.txt).

### Шаг 2. Прошейте колонку через `takt-flasher`
1. Запустите `takt-flasher` — откроется локальное окно `http://127.0.0.1:8790`.
2. Нажмите **«1. Найти колонку в сети»** (или введите IP вручную и выберите порт `22` для RU / `2222` для Global).
3. Нажмите **«2. Установить TAKT Speaker v0.2.3»** — утилита проверит свободное место (`/data >= 45 МБ` для RU, `>= 50 МБ` для Global), зальёт бинарник с проверкой MD5 байт-в-байт, **разжмёт KWS-архив на ПК и распакует на колонке без `-z` и временных файлов**, корректно остановит штатные службы (включая **SpeakerLab 1.2.3** `vendor init.d` и `/dev/watchdog`) и откроет панель колонки.

<details>
<summary><b>Запуск из терминала (CLI) и ручная сборка из исходников</b></summary>

```bash
# Поиск колонок в локальной сети
./takt-flasher -scan

# Установка на Global L09G (SSH порт 2222)
./takt-flasher -flash 192.168.1.50 -port 2222 -bin ./ai-speaker-agent-linux-arm64 -mode standalone
```

**Сборка Go-агента под колонку (`linux/arm64`):**
```powershell
cd agent
$env:GOOS="linux"; $env:GOARCH="arm64"; $env:CGO_ENABLED="0"
go build -trimpath -ldflags "-s -w" -o ai-speaker-agent-linux-arm64 .
```

**Сборка `takt-flasher`:**
```powershell
cd flasher
go build -trimpath -ldflags "-s -w" -o takt-flasher .
```

</details>

### Шаг 3. Откройте веб-пульт и выберите ИИ
Откройте на телефоне, планшете или ПК **`http://<IP_КОЛОНКИ>:8080`**:
- **Gemini Live (`gemini-live-1`):** потоковый голос за **`1,3 с`** (ключ Google AI Studio; из РФ требуется прокси).
- **GigaChat-2 (Сбер):** работает **напрямую из РФ без прокси** со встроенными сертификатами Минцифры (`agent/certs/russian_trusted_ca.pem`, строгий TLS 1.2+).
- **Домашняя Ollama (`qwen2.5:7b` и др.):** локальная модель на вашем ПК в домашней сети (`0 ₽` за LLM, без облачных ключей на «мозг»).
- **Умный дом Home Assistant:** локальный REST API (`/api/states`, `/api/services/...`) — свет, розетки, телевизоры, Philips Ambilight, сцены и скрипты.

---

## Честные замеры скорости ответа (`v0.2`, 5 прогонов)

Метрика — строго **от конца последнего слова вопроса до первого слышимого слова из динамика** (включая детектор конца фразы и `200 мс` аудиобуфера на Global `L09G`):

| Режим | Медиана до первого слова | Разброс (5 замеров) | Время ответа самой нейросети | Примечание |
|---|---:|---:|---:|---|
| **Gemini Live** (`gemini-live-1`) | **`1,3 с`** | `1,28 – 1,37 с` | Потоковое аудио (`1,13 с`) | Единая голосовая модель без склейки STT + TTS |
| **Домашняя Ollama** (`qwen2.5:7b`) | **`3,5 с`** | `3,23 – 6,54 с` | **`0,26 с`** (мин. `119 мс`) | «Мозг» локально на ПК (`0 ₽`), озвучка облачная |
| **GigaChat-2** (Сбер, РФ) | **`3,9 с`** | `3,31 – 4,63 с` | **`0,33 с`** (`171–600 мс`) | Без прокси, корневые сертификаты Минцифры |

---

## Аппаратная подготовка и безопасность

<details>
<summary><b>Пайка USB (RU L09G), UART (Global AS09A) и критичные правила безопасности</b></summary>

- **RU `L09G` (Маруся):** получение root и постоянного Dropbear SSH по методике **SpeakerLab 1.0** ([гайд на Хабре](https://habr.com/ru/articles/1107780/)). Подпаиваются `TP39 = D+`, `TP40 = D-`, `TP88 = GND` (`+5V` **не подключать** — питание только от родного БП 12 В):

| Пайка к плате `AS09A` | Распиновка USB-A |
|---|---|
| ![Пайка USB к тест-пойнтам платы AS09A](docs/images/01_pcb_usb_soldering.png) | ![Распиновка USB-A дата-кабеля](docs/images/02_usb_a_pinout.png) |

- **Global `L09G` (`AS09A` / Google):** доступ к загрузчику и установка Dropbear SSH (`:2222`) выполняются через UART 3.3 В (`TX`/`RX`/`GND`) — подробные схемы и отличия плат см. в **[3D-гайде по пайке RU / Global `L09G`](https://taktlab.ru/blog/l09g-ru-vs-global-uart/)**.
- **Не трогать на RU `L09G`:** `/data/speakerlab/` и `/etc/init.d/S99sysmon.sh`. После остановки штатного `S97voice-agent.sh` сразу разоружите watchdog (`printf 'V' > /dev/watchdog`).
- **Блокировка скрытого OTA на Global `L09G`:** `/bin/mi_ota_service` в фоне выкачивает `68,8 МБ` `/data/ota.zip` и забивает `/data` на 100%:
  ```sh
  killall -9 mi_ota_service process_manager cast_shell update_engine 2>/dev/null || true
  mount --bind /system/bin/true /bin/mi_ota_service
  rm -f /data/ota.zip
  ```
- **Перед продажей / передачей колонки:** обязательно удалите `/data/ai-speaker/config.json`, `config.json.sessions.json` и данные вашего Wi-Fi.
- **Режим `v0.1` Bridge:** папка [`server/`](server/) сохранена для обратной совместимости (запуск агента с `-mode bridge -server ws://<IP_ПК>:8765/ws`).

</details>

---

## Видео, каналы и поддержка проекта

- **Эпизод 1 (как всё начиналось — взлом и первый запуск):** [Смотреть на YouTube](https://youtu.be/-u4hleg2tM4)
- **Наш второй канал — 3D-научпоп «Изнутри»:** [@iznutritech](https://www.youtube.com/@iznutritech) · **Большой 3D-фильм «Буран»:** [Смотреть на YouTube](https://youtu.be/h0QbgbeIeFQ)
- **Канал студии и живые обновления:** [YouTube @pavel_taktlab](https://www.youtube.com/@pavel_taktlab) · [Telegram @taktlab](https://t.me/taktlab)
- **Сайт проекта (прошивка и помощь):** [taktlab.ru/l09g/](https://taktlab.ru/l09g/)
- **Поддержать открытый проект:** [taktlab.ru/support/](https://taktlab.ru/support/)

> Дорожная карта: **[ROADMAP.md](ROADMAP.md)** · Лицензия: **[MIT](LICENSE)** · Разработка: **[Студия ТАКТ](https://taktlab.ru)**
