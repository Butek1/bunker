package main

import (
	"errors"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/dialog"
)

// ---------- Подключение ----------

func (a *App) onConnectClick() {
	if a.connecting || a.disconnecting {
		return
	}
	if a.connected {
		a.cancelAutoReconnect()
		a.connectBackground = false
		a.pendingConnectAfterDisconnect = false
		a.disconnecting = true
		a.updateConnectButton()
		a.updateStatus()
		if !a.mumble.Disconnect() {
			// Клиента уже нет — сразу возвращаем UI в исходное состояние.
			a.handleConnectionChange(false, "")
		}
		return
	}
	a.cancelAutoReconnect()
	a.connectBackground = false
	a.startConnect()
}

// cancelAutoReconnect отменяет запланированное автоматическое переподключение.
func (a *App) cancelAutoReconnect() {
	a.reconnectGen++
	a.reconnectPending = false
	a.reconnectActive = false
}

// scheduleAutoReconnect планирует повторное подключение через 4 секунды.
func (a *App) scheduleAutoReconnect() {
	if a.closing.Load() {
		return
	}
	a.reconnectGen++
	gen := a.reconnectGen
	a.reconnectPending = true
	a.reconnectActive = true
	delay := 4 * time.Second
	time.AfterFunc(delay, func() {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() || gen != a.reconnectGen || !a.reconnectPending {
				return
			}
			a.reconnectPending = false
			if a.connected || a.connecting || a.disconnecting {
				return
			}
			a.startAutoConnect()
		})
	})
}

// startAutoConnect запускает фоновое подключение (авто-вход или
// автопереподключение). При неудаче показывается статус вместо диалога.
func (a *App) startAutoConnect() {
	a.connectBackground = true
	a.startConnect()
}

// startConnect запускает подключение к активному серверу (вызывается в UI-потоке).
func (a *App) startConnect() {
	if a.connected || a.connecting || a.disconnecting {
		return
	}
	srv := a.activeServer()
	addr := strings.TrimSpace(srv.MumbleAddr)
	nick := strings.TrimSpace(a.cfg.Nickname)
	if addr == "" {
		dialog.ShowInformation("Подключение", "Укажите адрес сервера Mumble (IP:Port) в настройках сервера.", a.win)
		return
	}
	if nick == "" {
		dialog.ShowInformation("Подключение", "Укажите ник (правый клик по панели профиля внизу слева).", a.win)
		return
	}
	a.cfg.Nickname = nick
	a.saveConfig()

	a.statusNote = ""
	a.statusNoteErr = false
	a.pendingJoinNote = ""
	a.connecting = true
	a.updateConnectButton()
	a.updateStatus()

	go func() {
		// Результат (успех или ошибка) придёт через OnConnectionChange.
		_ = a.mumble.Connect(addr, nick)
	}()
}

// setStatusNote задаёт/сбрасывает дополнительное сообщение в строке статуса.
func (a *App) setStatusNote(text string, isError bool) {
	a.statusNote = text
	a.statusNoteErr = isError
	if isError || text == "" {
		a.pendingJoinNote = ""
	}
	a.updateStatus()
}

// handleConnectionChange вызывается в UI-потоке (через fyne.Do).
func (a *App) handleConnectionChange(connected bool, reason string) {
	wasConnected := a.connected
	background := a.connectBackground || a.reconnectActive
	autoOnline := a.cfg != nil && a.cfg.AutoOnline

	a.connecting = false
	a.disconnecting = false
	a.statusNote = ""
	a.statusNoteErr = false
	a.pendingJoinNote = ""

	reconnect := a.pendingConnectAfterDisconnect
	a.pendingConnectAfterDisconnect = false

	if connected {
		a.cancelAutoReconnect()
		a.connectBackground = false
		a.connected = true
		// После подключения/авто-переподключения оставляем активным не более
		// одного Watch Party, чтобы в интерфейсе светилась одна кнопка 🍿.
		a.leaveOtherWatchParties(a.primaryWatchPartyFileID())
		// Сразу после подключения отправляем актуальный пользовательский статус
		// и восстанавливаем/сбрасываем флаг стрима [STREAM] в комментарии профиля.
		status := a.cfg.UserStatus
		streaming := a.streaming
		go func() {
			_ = a.mumble.SetUserStatus(status)
			_ = a.mumble.SetStreamingStatus(streaming)
		}()
	} else {
		a.connected = false
		if reason != "" && !a.closing.Load() {
			// Фоновая попытка подключения, авто-вход, автопереподключение или
			// неожиданный обрыв: не показываем модальное окно, а пишем статус
			// и повторяем подключение в фоне.
			shouldRetry := background || wasConnected || autoOnline
			if shouldRetry {
				if !reconnect {
					a.scheduleAutoReconnect()
				}
				a.statusNote = "Не удалось подключиться к Mumble: сервер недоступен"
				a.statusNoteErr = true
			} else if !a.reconnectActive {
				dialog.ShowError(errors.New(reason), a.win)
			}
		}
		a.connectBackground = false
	}

	a.updateConnectButton()
	a.updateSelfPanel()
	a.refreshSelection()
	a.updateStatus()
	a.updateStreamUI()
	a.updateRoomButtons()
	a.updateChatInputState()

	if !connected && reconnect && !a.closing.Load() {
		a.cancelAutoReconnect()
		a.startAutoConnect()
	}
}

// ---------- Трансляция экрана ----------

// currentMediaIP возвращает MediaMTX IP активного сервера.
func (a *App) currentMediaIP() string {
	ip := strings.TrimSpace(a.activeServer().MediaMTXIP)
	if ip == "" {
		ip = strings.TrimSpace(a.cfg.MediaMTXIP)
	}
	if ip == "" {
		ip = "127.0.0.1"
	}
	return ip
}

// currentMediaAuth возвращает "user:pass" MediaMTX активного сервера.
func (a *App) currentMediaAuth() string {
	return strings.TrimSpace(a.activeServer().MediaMTXAuth)
}

func (a *App) toggleStream() {
	if a.streaming {
		a.stopScreenStream()
		return
	}
	a.startScreenStream()
}

func (a *App) startScreenStream() {
	nick := strings.TrimSpace(a.cfg.Nickname)
	if nick == "" {
		dialog.ShowInformation("Стрим экрана", "Укажите ник — он используется в адресе трансляции.", a.win)
		return
	}
	ip := a.currentMediaIP()

	settings := StreamSettings{
		FPS:        a.cfg.StreamFPS,
		Bitrate:    a.cfg.StreamBitrate,
		Encoder:    a.cfg.StreamEncoder,
		Resolution: normalizeStreamResolution(a.cfg.StreamResolution),
		MediaIP:    ip,
		MediaAuth:  a.currentMediaAuth(),
		Nick:       nick,
	}
	target, err := a.streamer.StartStream(settings)
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}

	a.streaming = true
	a.streamURL = target
	a.updateStreamUI()

	if a.connected {
		go func() { _ = a.mumble.SetStreamingStatus(true) }()
	}
}

func (a *App) stopScreenStream() {
	if !a.streaming {
		return
	}
	a.streamer.StopStream()
	a.streaming = false
	a.streamURL = ""
	a.updateStreamUI()
	if a.connected {
		go func() { _ = a.mumble.SetStreamingStatus(false) }()
	}
}

// handleStreamExit вызывается в UI-потоке, если ffmpeg завершился неожиданно.
func (a *App) handleStreamExit(err error, logTail string) {
	if !a.streaming {
		return
	}
	a.streaming = false
	a.streamURL = ""
	a.updateStreamUI()

	if a.connected {
		go func() { _ = a.mumble.SetStreamingStatus(false) }()
	}

	msg := "Трансляция экрана была остановлена."
	if err != nil {
		msg += "\n\n" + err.Error()
	}
	if logTail != "" {
		const maxTail = 1500
		if len(logTail) > maxTail {
			logTail = logTail[len(logTail)-maxTail:]
		}
		msg += "\n\nЖурнал ffmpeg:\n" + strings.TrimSpace(logTail)
	}
	dialog.ShowInformation("Стрим экрана", msg, a.win)
}
