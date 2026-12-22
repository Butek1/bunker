# Задача: Перевод Watch Party на HTTP-сервер (`fileserver.exe`) + автопереподключение при обрыве связи

Прочитай `AGENTS.md`, `cmd/fileserver/main.go`, `watch_party.go`, `mumble_client.go` и `ui_actions.go`.

## 1. Единое состояние Watch Party на `fileserver.exe` (`cmd/fileserver/main.go`)
- Добавь в `fileServer` потокобезопасное хранилище `watchParties map[string]*wpState` (с очисткой пустых или неактивных > 3 часов сеансов в `cleanupLoop`).
- Добавь роут `/api/wp/{id}` (с проверкой `X-Auth-Token`):
  - `GET /api/wp/{id}`: возвращает JSON `{active, host, playing, position, seq, members}`. Если `playing == true`, сервер сам возвращает `position + time.Since(updatedAt).Seconds()`, чтобы любой вошедший или переподключившийся клиент сразу получал точную текущую секунду.
  - `POST /api/wp/{id}`: принимает JSON `{nick, action, progress, position}` (`create`, `join`, `leave`, `progress`, `play`, `pause`, `seek`), обновляет состояние, увеличивает `seq` и возвращает обновлённый JSON-снимок.

## 2. Клиентский Watch Party через HTTP (`watch_party.go` и `mumble_client.go`)
- Удали отправку и разбор `[WP:...]` из `mumble_client.go`.
- Переведи `onWatchPartyCreate`, `onWatchPartyJoin`, `onWatchPartyLeave`, `onLocalMPVAction` и `reportWatchPartyProgress` на запросы к `POST /api/wp/{id}` через HTTP-клиент и токен из `P2PManager`.
- Запусти фоновый опрос `GET /api/wp/{id}` (раз в 400–500 мс для активных просмотров и раз в 2–3 сек для видеокарточек в открытом чате).

## 3. Устойчивость к обрыву интернета и авторесинхронизация
- При сетевой ошибке `GET/POST /api/wp/{id}` **не закрывай** локальный `mpv.exe` и не сбрасывай `st.Joined` — пусть видео продолжает играть локально.
- Как только связь с `fileserver.exe` восстановилась после ошибки:
  - Автоматически отправь `join` с текущим `nick` и `progress`, чтобы вернуть себя в список зрителей.
  - Сверь `Playing` и `Position` сервера с локальным `mpv`: если `Playing` изменился или `math.Abs(serverPos - localPos) > 1.5`, выполни `ApplyRemoteCommand` для выравнивания; если разница <= 1.5 сек и состояние совпадает — не дёргай плеер.
- В `ui_actions.go` при неожиданном обрыве соединения Mumble (`!connected && reason != ""`, когда пользователь не нажимал «Выйти из сети») добавь автоматическое переподключение с паузой 3–5 секунд (пока `a.connected` не восстановится или пользователь не отменит).

## Проверка
Выполни `gofmt -w .`, собери `fileserver.exe` и `MiniDiscord.exe` (скопируй `MiniDiscord.exe` в `test_user2\`) и зафиксируй изменения в Git.