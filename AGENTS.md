# Контекст проекта Bunker

## Что это за проект
Сверхлёгкий клиент голосового общения, чата, трансляции экрана и совместного просмотра видео (аналог Discord на Go + Fyne v2 без Electron) и сопутствующий сервер Bunker.

## Окружение и сборка (Windows)
- Перед запуском `go` / `gofmt` добавлять в PATH:
  `$env:Path="C:\Program Files\Go\bin;C:\msys64\ucrt64\bin;C:\Program Files (x86)\mpv;$env:Path"`
- Сборка клиента:
  `go build -ldflags="-s -w -H=windowsgui" -o Bunker.exe .`
- Сборка сервера:
  `go build -ldflags="-s -w" -o bunker-server.exe ./cmd/fileserver`
- Для локального теста двух клиентов используется папка `test_user2\` (туда копируется свежий `Bunker.exe`).
- Важно: `third_party/gumble` подключён через `replace` в `go.mod` (поддерживается версия протокола Mumble 1.4.0).

## Архитектура файлов
- `main.go` — состояние `App`, запуск аудиодвижка, клиента Mumble, P2P-менеджера, фоновых циклов ленты файлов и Watch Party.
- `updater.go` — константа `AppVersion`, проверка обновлений клиента на GitHub (`Butek1/bunker`), выбор релиза с `Bunker.exe`, проверка SHA-256, замена через `.old` и перезапуск.
- `mumble_client.go` — подключение к Mumble (`gumble`), дерево каналов, комментарии статусов (`[STATUS:ONLINE/AFK/DND]`, `[STREAM]`) и текстовые сообщения чата (без служебных пакетов файлов/Watch Party).
- `audio.go` — захват и воспроизведение звука, VAD, микшер по комнатам, персональная громкость и мьют.
- `stream.go` — трансляция экрана через `ffmpeg.exe` (включая NVENC/AMF) на сервер MediaMTX и просмотр стримов.
- `wgc_capture_windows.go` — нативный захват выбранного окна через Windows Graphics Capture (WGC).
- `p2p_files.go` — гибридный P2P-клиент, локальный сидер чанков по 1 МБ, загрузка файлов с `channel`/`sender`, лента комнаты (`GET /api/files?channel=...`), миниатюры видео (`ffmpeg`) и изображений (чистый Go, 320px JPEG) (`POST/GET /api/thumb/{id}`) и HTTP-клиент Watch Party (`GET/POST /api/wp/{id}`).
- `deps_windows.go` — проверка наличия `ffmpeg.exe`/`ffplay.exe`/`mpv.exe`, их автоустановка через winget (при отсутствии winget — установка App Installer из GitHub), добавление найденных путей в пользовательский PATH и диалоги установки.
- `cmd/fileserver/main.go` — HTTPS-сервер файлов, WebSeed, трекер P2P-сидов, единое хранилище ленты файлов комнат, серверное состояние Watch Party (`/api/wp/{id}`), превью видео (`uploads/`), константа `ServerVersion` и команда `update` / `update force` для обновления из GitHub.
- `cmd/fileserver/updater.go` — поиск последнего релиза с `bunker-server.exe`, проверка SHA-256, остановка дочерних служб, замена через `.old` и перезапуск сервера.
- `watch_party.go` — синхронный совместный просмотр видео (Watch Party) через `mpv.exe` по Windows Named Pipe (`--input-ipc-server`), обмен действиями `create/join/leave/progress/play/pause/seek` через FileServer, опрос состояния и восстановление синхронизации после сетевых сбоев.
- `ui_chat.go` — лента чата, карточки файлов, фоновый опрос `/api/files` и вставка новых файлов в хронологическом порядке.
- `ui_layout.go`, `ui_servers.go`, `ui_actions.go`, `ui_settings.go`, `ui_widgets.go` — интерфейс Fyne в тёмной теме Discord; в `ui_actions.go` — автопереподключение к Mumble при неожиданном обрыве связи.

## Рабочие каталоги сервера
- `bunker-server.exe` ищет конфигурацию Mumble относительно своей рабочей папки (`-dir`) в порядке:
  `Mumble\server\mumble-server.ini`, `Mumble\server\murmur.ini`, `mumble-server.ini`, `murmur.ini`.
- Конфигурация MediaMTX ищется в порядке: `mediamtx_v1.22.0\mediamtx.yml`, `mediamtx.yml`.
- Команды консоли `setports`, `setmumblepass`, а также регистрация друзей (`syncMediaMTXUsers`) автоматически обновляют найденные файлы с резервными копиями `.bak`.

## Правила релиза
- При выпуске новой версии всегда синхронно обновлять `AppVersion` в `updater.go` и `ServerVersion` в `cmd/fileserver/main.go` (например, `"1.0.2"`).
- После изменения версии пересобрать `Bunker.exe` и `bunker-server.exe`, при необходимости скопировать `Bunker.exe` в `test_user2\Bunker.exe` и закоммитить изменения в Git.
- После этого пользователь запускает `release.bat`: скрипт читает `AppVersion`, собирает `Bunker_Server.zip`, делает `git push origin main` и публикует на GitHub (`Butek1/bunker`) релиз с тегом `v<AppVersion>` и ассетами `Bunker.exe`, `bunker-server.exe`, `Bunker_Server.zip`.
- Автообновление поддерживает теги вида `v1.0.2` и `1.0.2`: клиент ищет в релизах `Bunker.exe`, сервер — `bunker-server.exe`.

## Правила работы с кодом
- Всегда сохранять `.go` файлы строго в UTF-8 без BOM.
- Любые обновления UI из фоновых горутин оборачивать в `fyne.Do(func() { ... })`.
- После правок запускать `gofmt -w .` и проверять сборку `go build`.
