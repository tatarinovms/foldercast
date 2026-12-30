# HTTP и REST API Foldercast

Служебный HTTP слушает `http.listen` (по умолчанию `127.0.0.1:8080`). Не публикуйте его без сетевых ограничений: `/status` раскрывает названия треков. Панель выключена по умолчанию. Отдельный MP3-слушатель не обслуживает этот API.

## Совместимые эндпоинты

`GET` и `HEAD` на двух путях ниже работают без аутентификации, проверок Host и Origin, даже когда включена панель. `HEAD` возвращает статус и заголовки без тела. Другой метод на известном пути — `405` с `Allow: GET, HEAD`; неизвестный путь — `404`. Эти ошибки не используют JSON-схему панели.

### `GET /healthz`

`200`, `text/plain; charset=utf-8`, тело `ok\n`, если у текущей сессии FFmpeg есть положительное и недавно продвигавшееся значение `out_time_us` (окно 15 секунд). Здоровая заглушка тоже даёт `200`. Если RTMP включён, проверяется его энкодер независимо от MP3. В режиме «только MP3» дополнительно проверяется, что HTTP-слушатель запущен. Без свежего прогресса или требуемого слушателя — `503`, тело `unhealthy: ffmpeg is not running\n` (исторический текст). Ответ `200` не подтверждает воспроизведение у зрителя или доступность порта с другого устройства.

### `GET /status`

`200`, `application/json; charset=utf-8`, даже если `/healthz` отвечает `503`:

```json
{
  "version": "dev",
  "mode": "normal",
  "current_track": "day/01.wav",
  "jingle": false,
  "position_seconds": 12.345,
  "playlist_size": 42,
  "last_rescan": "2026-01-11T10:00:00Z",
  "ffmpeg_restarts": 0,
  "ffmpeg_active": true,
  "now_playing": "Исполнитель — Трек",
  "now_playing_source": "tags",
  "stream_state": "streaming",
  "last_progress_at": "2026-01-11T10:01:04.123Z",
  "last_error": ""
}
```

- `version` — версия сборки (`dev` для локальной сборки); `mode` — `normal` или `fallback`, независимо от здоровья энкодера.
- `current_track` — относительное имя (для именованной папки с её префиксом), пустая строка на джингле или заглушке. `jingle` отмечает джингл; `position_seconds` — позиция элемента по поданным кадрам PCM, с точностью вывода до миллисекунд, не позиция у зрителя. `now_playing` — текст, `now_playing_source` — `tags`, `filename` или `""`; в заглушке поля текущего элемента очищены.
- `playlist_size` — целое число треков в библиотеке; `last_rescan` — последнее время сканирования (UTC RFC3339, `""` до первого); `ffmpeg_restarts` — целый счётчик повторных попыток, без первого запуска. `ffmpeg_active` означает, что текущий процесс ещё не завершился, а не здоровье выхода.
- `stream_state`: `streaming` — здоровый нормальный эфир; `fallback` — здоровая заглушка; `reconnecting` — запуск или ожидание новой попытки; `error` — сбой или отсутствие требуемого слушателя. `last_progress_at` — UTC RFC3339 с возможной дробью, `""` до первого прогресса или между сессиями. `last_error` — `""`, `ffmpeg_start_failed`, `ffmpeg_exited`, `ffmpeg_stalled` или `http_audio_listener_unavailable` (в режиме «только MP3»). Сырые ошибки FFmpeg и адреса выходов не выдаются.

```bash
curl -i http://127.0.0.1:8080/healthz
curl -fsS http://127.0.0.1:8080/status
```

## Панель и admin API

Включите `http.admin_enabled` (или `RADIO_HTTP_ADMIN_ENABLED`), задайте числовой loopback в `http.listen` (`127.0.0.1:8080` или `[::1]:8080`), непустой `audio.state_file` и `RADIO_HTTP_ADMIN_TOKEN` (32–128 символов `[A-Za-z0-9_-]`, только окружение). Имя Basic Auth — `operator`. Очереди нужна доступная запись контрольной точки. При выключенной панели маршруты ниже дают обычный `404`, без Basic challenge.

Порядок проверок для `/admin`, `/admin/*`, `/api/admin` и `/api/admin/*` (включая неизвестные пути):

1. `Host` должен точно совпадать с фактическим authority loopback-слушателя (без `:80` на стандартном порту, с `[]` для IPv6) или authority явно настроенного `http.admin_https_origin` (`RADIO_HTTP_ADMIN_HTTPS_ORIGIN`). Последний принимает канонический `https://` с нижнерегистровым DNS-именем или каноническим IPv4 и необязательным нестандартным портом без ведущих нулей; без пути, завершающего `/`, query, fragment и userinfo. Это не включает TLS: нужен отдельный [частный HTTPS-прокси](../README.md#частный-доступ-с-компьютера-и-смартфона) с оригинальным `Host`. `Forwarded` и `X-Forwarded-*` не учитываются. Несовпадение — `403 invalid_host`.
2. Ровно один корректный заголовок `Authorization: Basic …`; иначе `401 authentication_required` с `WWW-Authenticate: Basic realm="Foldercast operator", charset="UTF-8"`. Не передавайте пароль в URL или журналируемых аргументах.
3. Для всех методов кроме `GET` и `HEAD` нужен ровно один `Origin`: `http://` + loopback authority либо настроенный `https://…` для соответствующего Host. Отсутствие, `null`, дублирование или несовпадение — `403 invalid_origin`. CORS и preflight не предоставляются.
4. Неизвестный маршрут — `404 not_found`; неподдерживаемый метод известного маршрута — `405 method_not_allowed` с `Allow`.

У admin-ответов есть `Cache-Control: no-store`, CSP, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` и `Cross-Origin-Resource-Policy: same-origin`. Ошибки имеют `Content-Type: application/json; charset=utf-8` и вид `{"error":"код"}` без сырых ошибок, входного тела или конфигурации. `HEAD` не передаёт тело по HTTP.

| Путь | Методы | Успех |
|---|---|---|
| `/admin`, `/admin/` | GET, HEAD | `200` HTML |
| `/admin/console.css`, `/admin/console.js` | GET, HEAD | `200` CSS, JavaScript соответственно |
| `/api/admin/on-air`, `/api/admin/library`, `/api/admin/schedule`, `/api/admin/history` | GET, HEAD | `200` JSON |
| `/api/admin/queue` | GET, HEAD, PUT | `200` JSON при чтении, `204` без тела при сохранении |
| `/api/admin/settings` | GET, HEAD, PATCH | `200` JSON при чтении и сохранении |
| `/api/admin/skip`, `/api/admin/rescan` | POST | `202` без тела |

Если встроенный статический ресурс не удалось прочитать — `500 asset_unavailable`. Для PUT и PATCH нужен `Content-Type: application/json` (параметры, например `charset=utf-8`, допустимы) и один JSON-документ. Неверный Content-Type — `415 json_required`; превышение лимита при декодировании первого значения (8192 байта для тела) — `413 body_too_large`; неразбираемый JSON, неизвестные поля очереди или лишние данные после первого документа — `400 invalid_json`. Ошибки значений Settings имеют отдельный код ниже.

### On Air

`GET /api/admin/on-air` возвращает все поля `/status` (у `last_rescan` возможна дробная часть) и следующие поля:

```json
{
  "on_air": true,
  "uptime_seconds": 75,
  "next_kind": "rotation",
  "next_track": "day/02.wav",
  "can_skip": true,
  "rescan_pending": false,
  "scan_error": ""
}
```

`on_air` — `true` при `streaming` или `fallback`; `uptime_seconds` — целые секунды от создания приложения. `next_kind` — `resume` (продолжение), `operator` (ручная очередь), `jingle`, `rotation`, `at_boundary` (случайный/взвешенный выбор ещё не сделан), `unavailable`; `next_track` — относительное имя, если оно известно и это не джингл, иначе `""`. Это снимок, не обещание следующего выбора. `can_skip` — есть активная попытка воспроизведения; `rescan_pending` — ручной рескан запрошен или выполняется. `scan_error` — `library_scan_failed` либо `""`.

### Библиотека и очередь

`GET /api/admin/library?offset=0&q=day`: `offset` — неотрицательное целое (по умолчанию `0`, выше конца даёт пустой результат); `q` — необязательная строка длиной до 200 байт после URL-декодирования. Поиск — подстрока имени или папки без учёта регистра, с обрезкой внешних пробелов. Неподходящий `offset` или слишком длинный `q` — `400 invalid_query`. Записи отсортированы по имени; `total` — число совпадений, `page_size` всегда `50`, `tracks` — массив до 50 записей. `name` — относительное имя, `folder` — имя папки (`legacy` для исходной `audio.folder`); `id` — непрозрачный идентификатор каталога, не путь.

```json
{
  "tracks": [{"id":"<id>","name":"day/01.wav","folder":"day"}],
  "total": 1,
  "offset": 0,
  "page_size": 50
}
```

`GET /api/admin/queue` возвращает `{"entries":[{"id":"<id>","name":"day/01.wav"}],"limit":100}`; если идентификатор больше не индексируется, `name` пусто. `PUT /api/admin/queue` принимает `{"ids":["<id из library>"]}`. `{"ids":[]}` очищает очередь; повторы допустимы. Меняются будущие позиции, не текущий трек. На ближайшей границе очередь идёт после восстановления прерванного элемента, но перед ротацией и джинглами. Недоступные записи пропускаются. `400 invalid_queue` — нет массива `ids`, `ids: null`, больше 100 элементов или недействительный/отсутствующий в библиотеке ID; при недоступном сохранении контрольной точки — `503 queue_save_failed`, живую очередь при этом запрос не заменяет.

### Skip, Rescan, Schedule, History

- `POST /api/admin/skip` — переключить текущую попытку декодирования; `409 no_active_item`, если переключать нечего.
- `POST /api/admin/rescan` — запросить сканирование; `409 rescan_pending`, если уже запрошено или идёт. `202` означает принятие, а не завершение. Состояние видно в On Air. Отправляйте оба POST **без тела** (ненулевая или неизвестная `Content-Length` запроса — `400 unexpected_body`). Исправный энкодер этими операциями не перезапускается.
- `GET /api/admin/schedule` — `timezone` (IANA), `active_rotation` (`""`, `sequential`, `random`, `weighted`), `active_folders` (пустой список — нет явного ограничения), `week` (массив блоков). У блока `days` — сокращения дней `mon` … `sun`, `start`/`end` — `HH:MM` (`24:00` допускается для конца), `priority` — целое, `folders` — массив имён, `rotation` — переопределение или `""`. Например:

```json
{
  "timezone":"UTC","active_rotation":"sequential","active_folders":["day"],
  "week":[{"days":["mon"],"start":"08:00","end":"18:00","priority":2,"folders":["day"],"rotation":"sequential"}]
}
```

- `GET /api/admin/history` — массив до 100 треков, начавших подачу PCM, от новых к старым; джинглы и заглушка исключены. `at` — время начала в RFC3339 (возможна дробная часть), `name` — относительное имя либо `""`, если трек удалён из каталога. Например `[ {"name":"day/01.wav","at":"2026-01-11T10:00:00Z"} ]`.

```bash
curl --user operator 'http://127.0.0.1:8080/api/admin/library?offset=0&q=day'
curl -i --user operator -X PUT -H 'Origin: http://127.0.0.1:8080' \
  -H 'Content-Type: application/json' --data '{"ids":[]}' \
  http://127.0.0.1:8080/api/admin/queue
curl -i --user operator -X POST -H 'Origin: http://127.0.0.1:8080' \
  http://127.0.0.1:8080/api/admin/rescan
```

### Settings

`GET /api/admin/settings` и успешный `PATCH` возвращают один и тот же объект:

- `editable` (`boolean`) — доступно хотя бы одно поле; `locked` — объект с `true` только для заблокированных ключей; отсутствующий ключ не заблокирован.
- `values` — все ключи из таблицы ниже, с эффективными значениями последней сохранённой конфигурации (до первого сохранения — запущенной); длительности нормализованы как строки Go, например `1m0s`. `apply` всегда `"restart_required"`, `pending_restart` — `true`, если эти значения отличаются от действующих. Это не детектор произвольных внешних правок YAML.
- `audio`, `video`, `encoder`, `monitoring` — сводки **запущенной** конфигурации. Пример ответа после сохранения (содержимое `values` сокращено):

```json
{
  "editable":true,"apply":"restart_required","pending_restart":true,
  "values":{"audio.shuffle":true,"video.fps":24},"locked":{"video.fps":true},
  "audio":{"extensions":[".wav"],"recursive":false,"shuffle":false,"rescan_interval":"1m0s","rotation":"","track_repeat_gap":0,"artist_repeat_gap":0,"normalize_lufs":0,"limiter_dbfs":0,"fade_duration":"0s","checkpoint_enabled":true},
  "video":{"width":1280,"height":720,"fps":24,"show_now_playing":true,"artwork_configured":true,"fallback_artwork_configured":false},
  "encoder":{"audio_bitrate":"128k","video_bitrate":"4000k","audio_sample_rate":44100,"preset":"veryfast","reconnect_delay":"5s"},
  "monitoring":{"kuma_enabled":false,"admin_enabled":true}
}
```

`PATCH` принимает непустой плоский JSON-объект. Ключи регистрозависимы; вложенные объекты, повторы ключей и `null` не допускаются. Разрешены только эти поля (диапазоны включительны):

| Ключ | Тип и ограничения | Блокирующее переопределение |
|---|---|---|
| `rtmp.disabled` | boolean | `RADIO_RTMP_DISABLED` |
| `audio.shuffle` | boolean | `RADIO_AUDIO_SHUFFLE` |
| `audio.rescan_interval` | длительность `5s`–`24h` | `RADIO_AUDIO_RESCAN_INTERVAL` |
| `audio.jingle_every_n_tracks` | целое `0`–`1000` | `RADIO_AUDIO_JINGLE_EVERY_N_TRACKS` |
| `audio.processing.normalize_lufs` | целое `-30`–`-5` или `0` | `RADIO_AUDIO_NORMALIZE_LUFS` |
| `audio.processing.limiter_dbfs` | целое `-12`–`-1` или `0` | `RADIO_AUDIO_LIMITER_DBFS` |
| `audio.processing.fade_duration` | длительность `1ms`–`100ms` или `0s` | `RADIO_AUDIO_FADE_DURATION` |
| `video.width` | чётное целое `160`–`1920` | `RADIO_VIDEO_WIDTH` |
| `video.height` | чётное целое `120`–`1080` | `RADIO_VIDEO_HEIGHT` |
| `video.fps` | целое `1`–`60` | `RADIO_VIDEO_FPS` |
| `uptime_kuma.enabled` | boolean | `RADIO_KUMA_ENABLED` |
| `uptime_kuma.interval` | длительность `10s`–`24h` | `RADIO_KUMA_INTERVAL` |
| `uptime_kuma.timeout` | длительность `1s`–`30s` | `RADIO_KUMA_TIMEOUT` |
| `uptime_kuma.fallback_alert_delay` | длительность `1s`–`24h` или `0s` | `RADIO_KUMA_FALLBACK_ALERT_DELAY` |

Длительности — строки, не число секунд. Ключи, адреса RTMP/Kuma, пароль оператора, пути файлов и параметры слушателей не входят в контракт Settings. Выключение RTMP требует `http_audio.enabled`; при сохранении конфигурации с запросом включить RTMP/Kuma нужен уже заданный адрес с подходящей схемой (`rtmp`/`rtmps` либо `http`/`https`) и хостом. Проверка не подключается к адресам. Патч не меняет текущий процесс или окружение; чтобы применить изменения, перезапустите сервис вручную. API перезапуска нет.

- `400 invalid_settings`: объект/ключи/значения не подходят или получившийся YAML не проходит валидацию.
- `409 settings_locked`: поле переопределено переменной окружения, использует `${ENV}` или его нельзя безопасно редактировать (например, YAML aliases/anchors/merge вместо прямых отображений и скаляра). Ошибка любого поля отклоняет весь патч.
- `503 settings_storage_unavailable`: запись выключена или хранилище недоступно/небезопасно, включая обнаруженную внешнюю замену или правку YAML. Перезапустите сервис, чтобы перечитать ручные правки. Не редактируйте файл параллельно с панелью.

Запись включается отдельно: `http.admin_settings_write: true` или `RADIO_HTTP_ADMIN_SETTINGS_WRITE=true`. Нужны Linux с `/proc`, один экземпляр сервиса, локальная ФС с атомарным `rename`, однодокументный YAML размером до 1 МиБ. Файл должен быть обычным, с одной жёсткой ссылкой, владельцем UID сервиса, с правами чтения/записи владельца и без записи для группы/остальных, без специальных битов и xattr (включая ACL); рекомендуется `0600`. Каталог с YAML принадлежит сервису и доступен ему для чтения, записи и прохода (`0700` рекомендуется), без записи для группы/остальных; путь без символьных ссылок, каталоги-предки принадлежат root или UID сервиса и не доступны посторонним для записи (если доступна запись группе/остальным, требуется sticky bit). Нужны права на создание временного файла и замену в родительском каталоге, не только запись в YAML. Сохраняются прочие узлы, ссылки на окружение и комментарии; форматирование может измениться. См. [настройку systemd](../README.md#опционально-разрешить-запись-settings).

```bash
curl -i --user operator -X PATCH -H 'Origin: http://127.0.0.1:8080' \
  -H 'Content-Type: application/json' --data '{"audio.shuffle":true,"video.width":1280}' \
  http://127.0.0.1:8080/api/admin/settings
```

## Отдельный MP3-слушатель

Если включён `http_audio.enabled`, точный `http_audio.path` (по умолчанию `/radio.mp3`) доступен на `http_audio.listen` (по умолчанию `127.0.0.1:8090`). Допустим числовой loopback IP или явный частный IP с `http_audio.allow_lan: true`. Здесь нет TLS, Basic Auth и проверок Host/Origin. Не публикуйте порт в Интернет.

`GET` даёт поток с `200`, `Content-Type: audio/mpeg`, `Cache-Control: no-store` и `X-Content-Type-Options: nosniff`; `HEAD` проверяет доступность без тела. Если поток ещё не готов или исчерпан лимит подписок — `503` с `Retry-After: 2` и текстом `audio unavailable; retry shortly\n` для GET. Другие пути (включая служебные) — `404`, другой метод на пути потока — `405` с `Allow: GET, HEAD`. При перезапуске MP3-энкодера или отключении медленного клиента откройте поток заново.

```bash
curl -I http://127.0.0.1:8090/radio.mp3
```
