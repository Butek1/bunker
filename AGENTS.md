# Контекст проекта MiniDiscordGo

## Что это за проект
Сверхлёгкий клиент голосового общения, чата, трансляции экрана и совместного просмотра видео (аналог Discord на Go + Fyne v2 без Electron) и сопутствующий сервер файлов.

## Окружение и сборка (Windows)
- Перед запуском `go` / `gofmt` добавлять в PATH:
  `$env:Path="C:\Program Files\Go\bin;C:\msys64\ucrt64\bin;C:\Program Files (x86)\mpv;$env:Path"`
- Сборка клиента:
  `go build -ldflags="-s -w -H=windowsgui" -o MiniDiscord.exe .`
- Сборка сервера файлов:
  `go build -ldflags="-s -w" -o fileserver.exe ./cmd/fileserver`
- Для локального теста двух клиентов используется папка `test_user2\` (туда копируется свежий `MiniDiscord.exe`).
- Важно: `third_party/gumble` подключён через `replace` в `go.mod` (поддерживается версия протокола Mumble 1.4.0).

## Архитектура файлов
- `main.go` — состояние `App`, запуск аудиодвижка, клиента Mumble, P2P-менеджера и цикла UI.
- `mumble_client.go` — подключение к Mumble (`gumble`), дерево каналов, комментарии статусов (`[STATUS:ONLINE/AFK/DND]`, `[STREAM]`), текстовые сообщения чата, карточки файлов `[FILE:...]` и скрытые команды синхронизации `[WP:...]`.
- `audio.go` — захват и воспроизведение звука, VAD, микшер по комнатам, персональная громкость и мьют.
- `stream.go` — трансляция экрана через `ffmpeg.exe` (включая NVENC/AMF) на сервер MediaMTX и просмотр стримов.
- `p2p_files.go` — гибридный P2P-клиент и локальный сидер чанков по 1 МБ, загрузка файлов и миниатюр видео (`POST/GET /api/thumb/{id}`).
- `cmd/fileserver/main.go` — HTTPS-сервер файлов, WebSeed, трекер P2P-сидов и хранилище превью видео (`uploads/`).
- `watch_party.go` — синхронный совместный просмотр видео (Watch Party) через `mpv.exe` по Windows Named Pipe (`--input-ipc-server`), обмен событиями `create/join/leave/progress/play/pause/seek/sync_play/sync_pause`.
- `ui_layout.go`, `ui_servers.go`, `ui_actions.go`, `ui_chat.go`, `ui_settings.go`, `ui_widgets.go` — интерфейс Fyne в тёмной теме Discord.

## Правила работы с кодом
- Всегда сохранять `.go` файлы строго в UTF-8 без BOM.
- Любые обновления UI из фоновых горутин оборачивать в `fyne.Do(func() { ... })`.
- После правок запускать `gofmt -w .` и проверять сборку `go build`.