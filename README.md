# folder-radio

Демон для Linux, который собирает аудиопоток из музыкальных файлов в папке и стримит его на Rutube по RTMP через FFmpeg. На видео статичная картинка в бесконечном цикле, поверх которой выводится название текущего трека. Между треками может вставляться джингл. Если папка с музыкой или картинка не заданы (либо стали недоступны), сервис работает в режиме «заглушки»: настроечная сетка и тональный сигнал 1000 Гц.

Веб-интерфейса нет. Настройка идёт через YAML-конфиг, параметры командной строки и два HTTP-эндпоинта: `/healthz` и `/status`.

## Установка

Готовые статические сборки публикуются в релизах двух репозиториев:

- **GitHub:** [github.com/tatarinovms/foldercast/releases](https://github.com/tatarinovms/foldercast/releases)
- **GitVerse:** [gitverse.ru/tatarinovms/foldercast/releases](https://gitverse.ru/tatarinovms/foldercast/releases)

В каждом релизе лежат архивы `folder-radio_<версия>_linux_<архитектура>.tar.gz` для `amd64`, `arm64`, `armv7` и `armv6`, а также `checksums.txt` с суммами SHA-256. Внутри архива: бинарник `folder-radio`, `README.md`, `config.example.yaml`, `LICENSE`, файлы `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, `SECURITY.md` и лицензии встроенного шрифта.

Прямые ссылки на архив версии 0.1.0 для Linux amd64: [`folder-radio_0.1.0_linux_amd64.tar.gz` на GitHub](https://github.com/tatarinovms/foldercast/releases/download/v0.1.0/folder-radio_0.1.0_linux_amd64.tar.gz), [тот же файл на GitVerse](https://gitverse.ru/tatarinovms/foldercast/releases/download/v0.1.0/folder-radio_0.1.0_linux_amd64.tar.gz).

Установка из архива (пример для amd64, версию и архитектуру подставьте свои):

```bash
mkdir -p ~/folder-radio && cd ~/folder-radio
curl -LO https://github.com/tatarinovms/foldercast/releases/download/v0.1.0/folder-radio_0.1.0_linux_amd64.tar.gz
curl -LO https://github.com/tatarinovms/foldercast/releases/download/v0.1.0/checksums.txt
sha256sum -c checksums.txt --ignore-missing
tar -xzf folder-radio_0.1.0_linux_amd64.tar.gz
cp config.example.yaml config.yaml
chmod 600 config.yaml
```

В `config.yaml` заполните `rtmp.url` и `rtmp.key` (или `rtmp.full_url`), `audio.folder` с музыкой и `video.image` с картинкой для эфира. Ключ потока можно не хранить в файле, а передать через переменную окружения `RUTUBE_STREAM_KEY` или `RADIO_RTMP_KEY`.

Запуск:

```bash
./folder-radio -config config.yaml
```

Проверка в другом терминале:

```bash
curl http://127.0.0.1:8080/healthz
curl http://127.0.0.1:8080/status
```

Для автозапуска через systemd перейдите к разделу «Запуск как сервис в DietPi»: он подходит для Debian, Ubuntu и других систем с systemd. Сборка из исходников описана в разделе «Сборка из исходников».

## Возможности

- Единый долгоживущий процесс FFmpeg: H.264 High / yuv420p / CBR / GOP 1 с + AAC-LC 44.1 кГц стерео, вывод FLV на RTMP.
- Плейлист из папки (mp3, flac, ogg, wav, m4a и другие расширения по настройке), опционально рекурсивно и в случайном порядке.
- Периодическое пересканирование: новые файлы попадают в ротацию, удалённые исключаются; пустые и битые файлы отбрасываются.
- Джингл после каждых N треков.
- Название трека на видео из тегов (ID3, Vorbis, MP4) или из имени файла; шрифт DejaVu Sans вшит в бинарник.
- Режим заглушки: SMPTE-полосы с анимацией, надпись «NO SIGNAL» и тон 1000 Гц.
- Автоперезапуск FFmpeg с экспоненциальной задержкой, watchdog по прогрессу, корректная остановка по SIGINT/SIGTERM.
- Опциональная отправка статуса в Uptime Kuma (Push-монитор).
- Ключ потока маскируется во всех логах, включая вывод FFmpeg.

## Требования

- `ffmpeg` в `PATH` обязателен: без него сервис завершается с понятной ошибкой. Нужна сборка с фильтром `drawtext`, проверить можно командой `ffmpeg -filters | grep drawtext`.
- `ffprobe` в `PATH` опционален: используется для быстрой проверки аудиофайлов и картинки. Если его нет, выводится предупреждение, а битые файлы отсеиваются при декодировании.
- Go 1.22+ нужен только для сборки из исходников.

## Сборка из исходников

```bash
git clone https://github.com/tatarinovms/foldercast.git && cd foldercast
go build -o folder-radio ./cmd/radio
cp config.example.yaml config.yaml
./folder-radio -config config.yaml
```

Флаг `-config` задаёт путь к YAML-конфигу (по умолчанию `config.yaml` в текущем каталоге), флаг `-version` печатает версию сборки. Перед первым запуском заполните `config.yaml`, как описано в разделе «Установка».

Зеркало репозитория на GitVerse: `git clone https://gitverse.ru/tatarinovms/foldercast.git`.

## Конфигурация

Полный пример лежит в [`config.example.yaml`](config.example.yaml). Значения по умолчанию заданы для всех полей, кроме адреса RTMP.

```yaml
rtmp:
  url: "rtmp://<адрес-сервера-из-студии>/live_push"   # адрес сервера из Студии Rutube (копируется как есть); к нему добавится «/» + key
  key: "${RUTUBE_STREAM_KEY}"           # ключ потока; поддерживается подстановка из env
  # Альтернатива: rtmp.full_url — одна строка целиком (некоторые ключи содержат слэши).
  # Поддерживаются оба варианта: «url + key раздельно» и «полный url».
  # full_url: "rtmp://<адрес-сервера-из-студии>/live_push/<ключ>"

audio:
  folder: ""                # папка с mp3/flac/ogg/wav/m4a; пусто => режим заглушки
  jingle: ""                # путь к джинглу; пусто => без джингла
  jingle_every_n_tracks: 3  # вставлять джингл после каждых N треков (0 => выключено)
  rescan_interval: 60s      # период пересканирования папки
  extensions: [".mp3", ".flac", ".ogg", ".wav", ".m4a"]
  recursive: false          # false => только файлы в самой папке; true => рекурсивно по подпапкам
  shuffle: false            # перемешивать плейлист

video:
  image: ""                 # картинка для видео потока; пусто => режим заглушки
  width: 1280
  height: 720
  fps: 30
  show_now_playing: true              # выключить => ни файла, ни drawtext не создаются
  now_playing_file: "now_playing.txt" # путь, по которому ffmpeg читает текст
  np_format: "{artist} — {title}"     # плейсхолдеры: {artist}, {title}, {filename}
  np_position: "bottom-left"          # top-left | top-right | bottom-left | bottom-right
  np_margin: 40
  np_font_size: 32
  np_color: "white"
  font_path: ""             # пусто => вшитый шрифт; заполнено => внешний TTF (обязан существовать)

stream:
  video_bitrate: 4000k
  audio_bitrate: 128k
  audio_sample_rate: 44100
  preset: veryfast          # для слабых SBC можно ultrafast
  reconnect_delay: 5s       # стартовая пауза перед переподключением
  keyframe_interval: 1      # сек; GOP = fps × keyframe_interval

uptime_kuma:
  enabled: false
  push_url: ""        # полный push-URL из монитора Uptime Kuma
  interval: 60s       # период пуша
  timeout: 5s         # таймаут HTTP-запроса

http:
  listen: ":8080"     # служебный HTTP: /healthz, /status

# Необязательно: уровень логирования (debug | info | warn | error, по умолчанию info)
log:
  level: "info"
```

Нюансы:

- Если `audio.folder` или `video.image` пусты, сервис сразу работает в режиме заглушки. Если путь указан, но папка или картинка не существуют или не читаются, это не ошибка запуска: в лог пишется ошибка, сервис уходит в заглушку и продолжает периодически проверять доступность. Когда они появятся, вернётся обычный режим.
- `video.font_path`: когда пусто, используется вшитый шрифт; если указан несуществующий файл, это ошибка конфигурации при старте.
- `video.show_now_playing: false`: файл `now_playing_file` не создаётся и не трогается, фильтр `drawtext` не добавляется.
- `audio.jingle`: отсутствующий или пустой файл джингла не роняет стрим, вставка пропускается с предупреждением в лог.
- `audio.extensions`: регистр не важен; пустой список заменяется значениями по умолчанию.
- Относительные пути преобразуются в абсолютные при загрузке конфига.

### Подстановка `${ENV}`

В строковых значениях конфига работает синтаксис `${ИМЯ}`:

```yaml
rtmp:
  key: "${RUTUBE_STREAM_KEY}"
```

Если переменная не задана, сервис завершается с ошибкой, где указано её имя.

### Переменные окружения `RADIO_*`

Любое поле конфига можно переопределить переменной окружения (она применяется после чтения YAML):

| Переменная | Поле |
|---|---|
| `RADIO_RTMP_URL` | `rtmp.url` |
| `RADIO_RTMP_KEY` | `rtmp.key` |
| `RADIO_RTMP_FULL_URL` | `rtmp.full_url` |
| `RADIO_AUDIO_FOLDER` | `audio.folder` |
| `RADIO_AUDIO_JINGLE` | `audio.jingle` |
| `RADIO_AUDIO_JINGLE_EVERY_N_TRACKS` | `audio.jingle_every_n_tracks` |
| `RADIO_AUDIO_RESCAN_INTERVAL` | `audio.rescan_interval` |
| `RADIO_AUDIO_EXTENSIONS` | `audio.extensions` (через запятую) |
| `RADIO_AUDIO_RECURSIVE` | `audio.recursive` |
| `RADIO_AUDIO_SHUFFLE` | `audio.shuffle` |
| `RADIO_VIDEO_IMAGE` | `video.image` |
| `RADIO_VIDEO_WIDTH`, `RADIO_VIDEO_HEIGHT`, `RADIO_VIDEO_FPS` | `video.width`, `video.height`, `video.fps` |
| `RADIO_VIDEO_SHOW_NOW_PLAYING` | `video.show_now_playing` |
| `RADIO_VIDEO_NOW_PLAYING_FILE` | `video.now_playing_file` |
| `RADIO_VIDEO_NP_FORMAT`, `RADIO_VIDEO_NP_POSITION`, `RADIO_VIDEO_NP_MARGIN` | `video.np_format`, `video.np_position`, `video.np_margin` |
| `RADIO_VIDEO_NP_FONT_SIZE`, `RADIO_VIDEO_NP_COLOR` | `video.np_font_size`, `video.np_color` |
| `RADIO_VIDEO_FONT_PATH` | `video.font_path` |
| `RADIO_STREAM_VIDEO_BITRATE`, `RADIO_STREAM_AUDIO_BITRATE` | `stream.video_bitrate`, `stream.audio_bitrate` |
| `RADIO_STREAM_AUDIO_SAMPLE_RATE` | `stream.audio_sample_rate` |
| `RADIO_STREAM_PRESET` | `stream.preset` |
| `RADIO_STREAM_RECONNECT_DELAY` | `stream.reconnect_delay` |
| `RADIO_STREAM_KEYFRAME_INTERVAL` | `stream.keyframe_interval` |
| `RADIO_KUMA_ENABLED`, `RADIO_KUMA_PUSH_URL` | `uptime_kuma.enabled`, `uptime_kuma.push_url` |
| `RADIO_KUMA_INTERVAL`, `RADIO_KUMA_TIMEOUT` | `uptime_kuma.interval`, `uptime_kuma.timeout` |
| `RADIO_HTTP_LISTEN` | `http.listen` |
| `RADIO_LOG_LEVEL` | `log.level` |

Булевы значения: `true/false` или `1/0`, длительности как в YAML (`60s`, `5m`).

### RTMP-адрес и ключ в Студии Rutube

1. [studio.rutube.ru](https://studio.rutube.ru) → **Трансляции** → создать трансляцию.
2. Выбрать **постоянный ключ**.
3. Включить **«Автоматический запуск»**.
4. Скопировать адрес сервера и ключ потока из Студии. Адрес сервера указывается в `rtmp.url` как есть (он может отличаться от `upload.rutube.ru`, например `rtmp://<адрес-сервера>/live_push`), ключ потока записывается в `rtmp.key`. Итоговый URL, который получит FFmpeg: `rtmp://<адрес-сервера-из-студии>/live_push/<ключ>`. Если в Студии уже показан полный URL с ключом или ключ содержит слэши, укажите его целиком в `rtmp.full_url`.

Рекомендуемые параметры: H.264 High, `yuv420p`, 25–60 fps, ключевой кадр раз в секунду (GOP = `fps × keyframe_interval`), CBR 4–8 Мбит/с; AAC-LC, стерео, 44100 Гц. При отступлении от GOP в 1 секунду Rutube ограничивает качество 360p. Значения по умолчанию соответствуют этим требованиям.

## Как это работает

- **normal**: заданы картинка и непустой плейлист. Видео: `-loop 1` картинки, масштаб с сохранением пропорций и чёрными полями до `width×height`, `fps`, `yuv420p`, опционально `drawtext` с названием трека. Аудио: PCM из плейлиста → AAC-LC.
- **fallback**: нет папки/треков или нет картинки. Видео: `smptehdbars` с горизонтальной прокруткой (видимая анимация) + надписи «NO SIGNAL» и `folder-radio`. Аудио: `sine=frequency=1000:sample_rate=44100` с `volume=-12dB`.
- При смене режима процесс FFmpeg пересоздаётся; переключение треков и джингла происходит без перезапуска энкодера и разрыва RTMP.

### Аудио-пайплайн

Используется подход, при котором сервис управляет PCM-потоком:

```
[ffmpeg-декодер трека] → PCM s16le 44.1 кГц стерео → [Go: пейсер] → pipe:0 → [ffmpeg-энкодер: картинка+drawtext+H.264+AAC] → RTMP
```

- Каждый трек (и джингл) декодируется короткоживущим дочерним `ffmpeg` в сырой PCM; энкодер один и живёт непрерывно.
- Запись в stdin энкодера пейсируется по реальному времени, поэтому название трека, `/status` и звук совпадают по времени.
- Смену трека и джингл сервис обрабатывает как смену источника PCM: сессия FFmpeg и RTMP не перезапускаются.
- Удалённый во время воспроизведения файл на Linux дочитывается до конца (открытый inode); если декодер всё же упал, трек пропускается, стрим продолжается.

Почему не concat-демультиплексор (`-f concat`): список файлов фиксируется на старте процесса, поэтому любой рескан, джингл или обрыв требуют перезапуска FFmpeg и разрыва RTMP; позиция трека считается по таймеру и дрейфует относительно звука; удаление играющего файла ломает чтение. У PCM-подхода есть цена: немного больше кода (пейсер, управление декодерами) и отдельный процесс декодирования на трек, что по CPU незначительно по сравнению с кодированием видео.

### Название текущего трека (now playing)

- Текст берётся из тегов (`github.com/dhowden/tag`: ID3v1/v2, Vorbis comments, MP4) по формату `video.np_format` с плейсхолдерами `{artist}`, `{title}`, `{filename}`. Если тегов нет или они пустые, берётся имя файла без расширения; если заполнен только один из тегов, показывается он.
- Битые теги: имя файла, предупреждение пишется в лог один раз на файл.
- В режиме заглушки название трека не выводится; во время джингла `now_playing.txt` пуст, поэтому `drawtext` ничего не рисует.
- FFmpeg перечитывает файл на каждом кадре (`textfile=...:reload=1`), сервис атомарно обновляет его (временный файл в той же директории + `rename`). Перед запуском или рестартом FFmpeg текст текущего трека восстанавливается заранее.
- `expansion=none`: символы `%` в названиях не интерпретируются; пути в фильтре экранируются, поэтому кириллица и символы `&`, `:`, `%`, кавычки работают корректно.
- Подложка `box=1:boxcolor=black@0.4:boxborderw=12` обеспечивает читаемость на любой картинке.
- В `/status` отдаются поля `now_playing` и `now_playing_source` (`tags` | `filename`).

### Шрифт

DejaVu Sans вшит в бинарник через `go:embed` (`assets/fonts/DejaVuSans.ttf`). При старте он распаковывается в `$TMPDIR/folder-radio-dejavu.ttf` и удаляется при завершении. Устанавливать шрифты в систему не нужно, кириллица поддерживается. Для замены шрифта задайте `video.font_path`.

DejaVu Sans распространяется под свободной лицензией DejaVu Fonts (основана на Bitstream Vera Fonts): Fonts are © Bitstream, изменения DejaVu переведены в общественное достояние; часть глифов © Tavmjong Bah (Arev fonts). Встраивание и распространение разрешены. Тексты лицензии и авторов лежат рядом со шрифтом: [`assets/fonts/LICENSE-DejaVu.txt`](assets/fonts/LICENSE-DejaVu.txt), [`assets/fonts/AUTHORS-DejaVu.txt`](assets/fonts/AUTHORS-DejaVu.txt).

### Отказоустойчивость

- Падение FFmpeg или обрыв RTMP: задержка `reconnect_delay` с удвоением до 5 минут, сброс после стабильной сессии (≥60 с). Плейлист продолжается с текущего трека: прерванный трек играет заново с начала, текст now playing восстанавливается до старта FFmpeg.
- Watchdog: если FFmpeg дольше 15 секунд не сообщает прогресс (`-progress`), процесс убивается и перезапускается.
- SIGINT/SIGTERM: закрывается stdin, FFmpeg получает `SIGINT`, ожидание до 10 с, затем `SIGKILL`; HTTP-сервер останавливается, временный шрифт удаляется.

## HTTP API

Слушает `http.listen` (по умолчанию `:8080`).

- `GET /healthz`: `200 OK`, если сервис жив и FFmpeg активен; иначе `503`.
- `GET /status`: JSON:

```json
{
  "version": "1.0.0",
  "mode": "normal",
  "current_track": "01 - Песня.mp3",
  "jingle": false,
  "position_seconds": 12.345,
  "playlist_size": 42,
  "last_rescan": "2026-12-27T10:00:00Z",
  "ffmpeg_restarts": 0,
  "ffmpeg_active": true,
  "now_playing": "Кино — Группа крови",
  "now_playing_source": "tags"
}
```

`version` (версия сборки, `dev` для локальной сборки); `mode` (`normal` | `fallback`); `current_track` (относительный путь в папке, пусто для джингла и заглушки); `jingle` (true во время джингла); `position_seconds` (позиция в текущем элементе); `last_rescan` (RFC3339 UTC); `ffmpeg_restarts` (число рестартов после первого запуска); `now_playing`, `now_playing_source` (`tags` | `filename`, пусто для джингла и заглушки).

## Uptime Kuma (опционально)

Механика: Push-монитор Uptime Kuma.

1. В Uptime Kuma: **Add New Monitor** → тип **Push**.
2. Имя (например, `folder-radio`), **Heartbeat Interval**: 60 с, **Retry**: 2–3 попытки, «Heartbeat Retry Interval» побольше.
3. Скопировать push-URL вида `https://kuma.example/api/push/AbCdEf123?status=up&msg=OK&ping=` в `uptime_kuma.push_url`, включить `uptime_kuma.enabled: true`.

Сервис пингует URL сразу при старте и раз в `interval`, подставляя `status`, `msg`, `ping` (прочие параметры URL сохраняются):

- `up` / `streaming`: обычный режим, FFmpeg активен;
- `up` / `fallback`: режим заглушки;
- `down` / `ffmpeg_restart_failed`: FFmpeg не работает.

`ping`: длительность предыдущего запроса в мс. Недоступность Kuma даёт только предупреждение в лог. При `enabled: false` или пустом `push_url` пушер не запускается. Пушер работает внутри сервиса, поэтому при его остановке пуши прекращаются и Kuma переводит монитор в «down».

## Папка с музыкой

- Пересканирование раз в `rescan_interval`: сравнение по пути, размеру и mtime; при изменениях плейлист заменяется атомарно, в лог пишется diff (added/removed). Проверка `ffprobe` кэшируется по путь+размер+mtime.
- `recursive: false`: только файлы в корне папки (вложенные каталоги игнорируются, при старте пишется их число); `recursive: true`: обход в глубину, порядок по относительному пути или `shuffle`.
- Символические ссылки (на файлы и каталоги) не включаются и не обходятся.
- Скрытые каталоги (начинающиеся с точки) пропускаются.
- Каталог без прав на чтение не прерывает скан, пишется предупреждение в лог.
- Пустые и битые файлы исключаются из плейлиста; предупреждение пишется один раз, без повторов на каждом рескане.
- Если папка пропала или стала нечитаемой, плейлист очищается и включается заглушка. Когда папка возвращается, возвращается обычный режим.

## Запуск как сервис в DietPi

DietPi построен на Debian с systemd. Сервис запускается от пользователя `dietpi`, не от root.

### 1. ffmpeg

```bash
sudo dietpi-software install 118   # FFmpeg есть в dietpi-software
# либо:
sudo apt update && sudo apt install -y ffmpeg
```

Проверьте, что в сборке есть `drawtext`: `ffmpeg -filters | grep drawtext`. `ffprobe` ставится тем же пакетом.

### 2. Бинарник и каталог сервиса

Скачайте архив из релиза (раздел «Установка») и распакуйте в каталог сервиса:

```bash
mkdir -p ~/folder-radio && cd ~/folder-radio
tar -xzf folder-radio_<версия>_linux_<архитектура>.tar.gz
cp config.example.yaml config.yaml
chmod 600 config.yaml
```

Если собираете из исходников, соберите бинарник сразу в каталог сервиса:

```bash
git clone https://github.com/tatarinovms/foldercast.git && cd foldercast
go build -o ~/folder-radio/folder-radio ./cmd/radio
```

Положите картинку для эфира (например, `cover.jpg`) и укажите путь в `video.image`. Музыку можно подключить из любой папки или с отдельного диска через `audio.folder`.

> Unit-файл ниже ожидает бинарник по пути `/home/dietpi/folder-radio/folder-radio`. Если ставите его в `/usr/local/bin/`, поправьте `ExecStart`.

### 3. Unit-файл

`/etc/systemd/system/folder-radio.service`:

```ini
[Unit]
Description=Folder Radio — RTMP streamer to Rutube
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=dietpi
WorkingDirectory=/home/dietpi/folder-radio
ExecStart=/home/dietpi/folder-radio/folder-radio -config /home/dietpi/folder-radio/config.yaml
Environment=RUTUBE_STREAM_KEY=change-me
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

В `Environment=` подставьте реальный ключ потока (или задайте его в `config.yaml` / через `RADIO_RTMP_KEY`). Права: `sudo chmod 600 /etc/systemd/system/folder-radio.service`.

### 4. Запуск и логи

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now folder-radio
sudo systemctl status folder-radio   # проверить
journalctl -u folder-radio -f        # логи
```

Проверка:

```bash
curl http://127.0.0.1:8080/healthz
curl http://127.0.0.1:8080/status
```

### 5. dietpi-services

```bash
sudo dietpi-services start folder-radio
sudo dietpi-services status folder-radio
```

Утилита применяет свои профили nice/priority; классический `systemctl` при этом полностью работает.

### 6. Слабые SBC и SD-карта

- Для 720p и выше на слабых SBC подойдут `stream.preset: veryfast` (значение по умолчанию) или `ultrafast`.
- Чтобы журнал не изнашивал SD-карту, в `/etc/systemd/journald.conf` задайте `Storage=volatile` или `SystemMaxUse=50M`, затем `sudo systemctl restart systemd-journald`.

## Участие в проекте

- [CONTRIBUTING.md](CONTRIBUTING.md): как предложить изменение и оформить pull request.
- [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md): правила поведения в обсуждениях.
- [SECURITY.md](SECURITY.md): как приватно сообщить об уязвимости.

Вопросы и предложения можно оставить в issues: [GitHub](https://github.com/tatarinovms/foldercast/issues) или [GitVerse](https://gitverse.ru/tatarinovms/foldercast/issues).

## Лицензия

Код проекта распространяется по лицензии MIT, текст лежит в [`LICENSE`](LICENSE). Шрифт DejaVu Sans распространяется по собственной свободной лицензии (см. [`assets/fonts/LICENSE-DejaVu.txt`](assets/fonts/LICENSE-DejaVu.txt)).
