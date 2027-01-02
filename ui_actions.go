package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

// registerHTTPClient переиспользует одно TLS-соединение с FileServer
// вместо создания нового http.Transport на каждую регистрацию.
var registerHTTPClient = &http.Client{
	Timeout: 12 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     60 * time.Second,
	},
}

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
		mumblePass := strings.TrimSpace(srv.MumblePass)
		if strings.TrimSpace(srv.InviteCode) != "" && strings.TrimSpace(srv.FileServerToken) == "" {
			// Первый вход по инвайт-ссылке: сначала регистрируем сертификат на
			// файловом сервере и получаем токен, пароль MediaMTX и пароль Mumble.
			resp, err := a.registerWithFileServer(srv, nick)
			if err != nil {
				if a.closing.Load() {
					return
				}
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					a.cancelAutoReconnect()
					a.connectBackground = false
					a.connecting = false
					a.statusNote = err.Error()
					a.statusNoteErr = true
					a.updateConnectButton()
					a.updateStatus()
					a.updateSelfPanel()
					// Показываем ошибку даже при авто-входе/автопереподключении:
					// при занятом нике пользователь должен сразу увидеть, что нужно
					// сменить имя, а не ждать повторных попыток.
					dialog.ShowError(err, a.win)
				})
				// Без успешной регистрации не подключаемся к Mumble без пароля.
				return
			}
			mumblePass = strings.TrimSpace(resp.MumblePass)
			if validClientPort(resp.MumblePort) {
				addr = replaceHostPort(addr, resp.MumblePort)
			}

			srvID := srv.ID
			applied := make(chan bool, 1)
			fyne.Do(func() {
				if a.closing.Load() {
					applied <- false
					return
				}
				ok := a.applyRegisterResponse(srvID, resp)
				if ok {
					a.wakeRoomFeed()
					go a.pollRoomFeedOnce()
				}
				applied <- ok
			})
			if !<-applied {
				if a.closing.Load() {
					return
				}
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					a.cancelAutoReconnect()
					a.connectBackground = false
					a.connecting = false
					a.updateConnectButton()
					a.updateStatus()
					dialog.ShowError(errors.New("не удалось сохранить данные регистрации: сервер не найден"), a.win)
				})
				return
			}
		}
		// Результат (успех или ошибка) придёт через OnConnectionChange.
		_ = a.mumble.Connect(addr, nick, mumblePass)
	}()
}

// applyRegisterResponse сохраняет данные регистрации в config.json и обновляет
// состояние сервера и P2P-менеджера. Вызывать в UI-потоке.
func (a *App) applyRegisterResponse(srvID string, resp clientRegisterResponse) bool {
	idx := a.serverIndexByID(srvID)
	if idx < 0 {
		return false
	}
	srv := &a.cfg.Servers[idx]
	if token := strings.TrimSpace(resp.Token); token != "" {
		srv.FileServerToken = token
	}
	if auth := strings.TrimSpace(resp.MTXAuth); auth != "" {
		srv.MediaMTXAuth = auth
	}
	srv.MumblePass = strings.TrimSpace(resp.MumblePass)
	if validClientPort(resp.FilePort) {
		srv.FileServerPort = resp.FilePort
	}
	if validClientPort(resp.MTXPort) {
		srv.MediaMTXIP = replaceHostPort(srv.MediaMTXIP, resp.MTXPort)
	}
	if validClientPort(resp.MumblePort) {
		srv.MumbleAddr = replaceHostPort(srv.MumbleAddr, resp.MumblePort)
	}
	a.saveConfig()
	a.updateServerUI()
	a.syncP2PConfig()
	return true
}

// isMumbleAuthFailure сообщает, что ошибка подключения связана с неверным
// паролем или запретом доступа. В этом случае автоматическое переподключение
// опасно: частые попытки с неверным паролем могут привести к IP-бану (Global ban)
// на сервере Mumble.
func isMumbleAuthFailure(reason string) bool {
	r := strings.ToLower(reason)
	for _, needle := range []string{
		"invalid server password",
		"wrong password",
		"incorrect server password",
		"incorrect user credentials",
		"permissiondenied",
		"permission denied",
		"global ban",
		"globalban",
	} {
		if strings.Contains(r, needle) {
			return true
		}
	}
	return false
}

// mumbleAuthFailureStatus возвращает понятное пользователю пояснение для
// фатальной ошибки аутентификации/доступа без запуска автопереподключения.
func mumbleAuthFailureStatus(reason string) string {
	r := strings.ToLower(reason)
	switch {
	case strings.Contains(r, "global ban") || strings.Contains(r, "globalban"):
		return "Подключение остановлено: сервер выдал глобальный бан (Global ban). Автопереподключение отключено — проверьте ник и настройки сервера."
	case strings.Contains(r, "permissiondenied") || strings.Contains(r, "permission denied"):
		return "Сервер отклонил подключение (PermissionDenied). Автопереподключение отключено — проверьте ник и пароль сервера."
	default:
		return "Неверный пароль сервера Mumble. Автопереподключение отключено — проверьте пароль в настройках сервера."
	}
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
	a.connectedAtomic.Store(connected)
	a.statusNote = ""
	a.statusNoteErr = false
	a.pendingJoinNote = ""

	reconnect := a.pendingConnectAfterDisconnect
	a.pendingConnectAfterDisconnect = false

	if connected {
		a.cancelAutoReconnect()
		a.connectBackground = false
		a.connected = true
		// Будим фоновые циклы и сразу запрашиваем ленту файлов комнаты.
		a.wakeRoomFeed()
		go a.pollRoomFeedOnce()
		// После восстановления соединения продолжаем входящие загрузки и
		// исходящие отправки, ожидавшие сеть (ручная пауза сохраняется).
		if a.p2p != nil {
			a.p2p.ResumeActiveDownloads()
		}
		a.resumeWaitingUploads()
		// После подключения/авто-переподключения оставляем активным не более
		// одного Watch Party, чтобы в интерфейсе светилась одна кнопка 🍿.
		a.leaveOtherWatchParties(a.primaryWatchPartyFileID())
		// Авторегистрация по инвайт-ссылке: получаем персональный токен и пароль MediaMTX.
		a.autoRegisterWithFileServer(false)
		// Сразу после подключения отправляем актуальный пользовательский статус
		// и восстанавливаем флаги [STREAM]/[STREAM:AUDIO] в комментарии профиля.
		status := a.cfg.UserStatus
		streamingVideo := a.streaming
		streamingAudio := a.streamingAudio
		go func() {
			_ = a.mumble.SetUserStatus(status)
			_ = a.mumble.SetStreamingStates(streamingVideo, streamingAudio)
		}()
	} else {
		a.connected = false
		if a.p2p != nil {
			a.p2p.ClearActiveChannels()
		}
		// При обрыве/отключении Mumble завершаем свои трансляции и чужие
		// плееры: статус в комментарии уже не виден, а процессы не должны
		// оставаться в фоне до следующего подключения.
		if a.streaming {
			a.stopScreenStream()
		}
		if a.streamingAudio {
			a.stopAudioStream()
		}
		if a.streamer != nil {
			a.streamer.StopAllViewers()
			a.streamer.StopAllAudioViewers()
		}
		a.wakeRoomFeed()
		authFailure := !a.closing.Load() && isMumbleAuthFailure(reason)
		if authFailure {
			// Неверный пароль/запрет доступа: не повторяем подключение, чтобы
			// не спровоцировать автоматический IP-бан (Global ban) на Mumble.
			a.cancelAutoReconnect()
			reconnect = false
		}
		if reason != "" && !a.closing.Load() {
			if authFailure {
				a.statusNote = mumbleAuthFailureStatus(reason)
				a.statusNoteErr = true
				if !background && !wasConnected && !autoOnline && !a.reconnectActive {
					dialog.ShowError(errors.New(a.statusNote), a.win)
				}
			} else {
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
	a.syncAudioDevices()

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

// ---------- Авторегистрация на файловом сервере ----------

type clientRegisterRequest struct {
	Nick       string `json:"nick"`
	CertFP     string `json:"cert_fp"`
	InviteCode string `json:"invite_code"`
}

type clientRegisterResponse struct {
	Nick       string `json:"nick"`
	Token      string `json:"token"`
	MTXAuth    string `json:"mtx_auth"`
	PublicIP   string `json:"public_ip"`
	MumblePort int    `json:"mumble_port"`
	MTXPort    int    `json:"mtx_port"`
	FilePort   int    `json:"file_port"`
	MumblePass string `json:"mumble_pass"`
}

// nickTakenError возвращает понятную ошибку при занятом нике (HTTP 403).
type nickTakenError struct {
	nick string
}

func (e nickTakenError) Error() string {
	return fmt.Sprintf("ник «%s» уже занят другим пользователем — выберите другое имя", e.nick)
}

func isNickTakenError(err error) bool {
	var target nickTakenError
	return errors.As(err, &target)
}

func hostOnlyFromAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return strings.Trim(h, "[]")
	}
	return mediaHostOnly(addr)
}

func replaceHostPort(addr string, port int) string {
	host := hostOnlyFromAddr(addr)
	if host == "" {
		host = "127.0.0.1"
	}
	if !validClientPort(port) {
		port = InviteDefaultMTXPort
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func validClientPort(p int) bool {
	return p >= 1 && p <= 65535
}

func (a *App) registerWithFileServer(srv ServerEntry, nick string) (clientRegisterResponse, error) {
	var resp clientRegisterResponse
	nick = strings.TrimSpace(nick)
	invite := strings.TrimSpace(srv.InviteCode)
	if nick == "" {
		return resp, errors.New("не указан ник")
	}
	if invite == "" {
		return resp, errors.New("не указан инвайт-код")
	}
	host := hostOnlyFromAddr(srv.MediaMTXIP)
	if host == "" {
		host = hostOnlyFromAddr(a.cfg.MediaMTXIP)
	}
	if host == "" {
		host = hostOnlyFromAddr(srv.MumbleAddr)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	port := srv.FileServerPort
	if !validClientPort(port) {
		port = InviteDefaultFilePort
	}
	base := "https://" + net.JoinHostPort(host, strconv.Itoa(port))

	body, err := json.Marshal(clientRegisterRequest{
		Nick:       nick,
		CertFP:     ClientCertFingerprint(),
		InviteCode: invite,
	})
	if err != nil {
		return resp, err
	}
	req, err := http.NewRequest(http.MethodPost, base+"/api/register", bytes.NewReader(body))
	if err != nil {
		return resp, err
	}
	req.Header.Set("Content-Type", "application/json")
	httpResp, err := registerHTTPClient.Do(req)
	if err != nil {
		return resp, fmt.Errorf("сервер регистрации недоступен: %w", err)
	}
	defer httpResp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(httpResp.Body, 64*1024))
	if httpResp.StatusCode == http.StatusForbidden {
		return resp, nickTakenError{nick: nick}
	}
	if httpResp.StatusCode != http.StatusOK {
		return resp, fmt.Errorf("регистрация отклонена (%s): %s", httpResp.Status, strings.TrimSpace(string(data)))
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return resp, fmt.Errorf("некорректный ответ регистрации: %w", err)
	}
	if strings.TrimSpace(resp.Token) == "" {
		return resp, errors.New("сервер не выдал токен файлов")
	}
	return resp, nil
}

// registerServerInviteInBackground сразу после сохранения сервера по инвайту
// пробует зарегистрировать ник на файловом сервере. При занятом нике (403)
// показывает пользователю понятное сообщение, чтобы он сразу сменил имя.
func (a *App) registerServerInviteInBackground(srv ServerEntry, nick string) {
	if a.closing.Load() {
		return
	}
	if !a.registering.CompareAndSwap(false, true) {
		return
	}
	a.lastRegisterAttempt = time.Now()
	go func() {
		defer a.registering.Store(false)
		resp, err := a.registerWithFileServer(srv, nick)
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			if err != nil {
				msg := err.Error()
				if isNickTakenError(err) {
					msg = "Этот ник уже занят другим участником — выберите другое имя"
				}
				a.setStatusNote(msg, true)
				dialog.ShowError(errors.New(msg), a.uiParent())
				return
			}
			if a.applyRegisterResponse(srv.ID, resp) {
				go a.pollRoomFeedOnce()
			}
		})
	}()
}

// autoRegisterWithFileServer регистрирует ник по инвайт-коду и сохраняет
// персональные FileServerToken/MediaMTXAuth в config.json. При force=true
// выполняется повторная регистрация (например, после ответа 401).
func (a *App) autoRegisterWithFileServer(force bool) {
	if a.cfg == nil {
		return
	}
	if !force && time.Since(a.lastRegisterAttempt) < 3*time.Second {
		return
	}
	if force && time.Since(a.lastRegisterAttempt) < 5*time.Second {
		return
	}
	srv := a.activeServer()
	if strings.TrimSpace(srv.InviteCode) == "" {
		return
	}
	if !force && strings.TrimSpace(srv.FileServerToken) != "" {
		return
	}
	if !a.registering.CompareAndSwap(false, true) {
		return
	}
	a.lastRegisterAttempt = time.Now()
	srvID := srv.ID
	nick := strings.TrimSpace(a.cfg.Nickname)
	go func() {
		defer a.registering.Store(false)
		resp, err := a.registerWithFileServer(srv, nick)
		if err != nil || a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			if a.applyRegisterResponse(srvID, resp) {
				a.wakeRoomFeed()
				go a.pollRoomFeedOnce()
			}
		})
	}()
}

func (a *App) toggleStream() {
	if a.streaming {
		a.stopScreenStream()
		return
	}
	a.startScreenStream()
}

// streamNick возвращает ник, под которым текущая сессия Mumble реально
// присутствует на сервере. Пока клиент подключён, это фактический ник из
// ростера Mumble, а не cfg.Nickname (который после правки применяется только
// при следующем подключении). Вне подключения используется сохранённый ник.
func (a *App) streamNick() string {
	if a.connected && a.mumble != nil {
		if nick, _, _, _ := a.mumble.SelfInfo(); strings.TrimSpace(nick) != "" {
			return strings.TrimSpace(nick)
		}
		if a.roster != nil {
			if u, ok := a.roster.Users[a.roster.SelfSession]; ok {
				if nick := strings.TrimSpace(u.Name); nick != "" {
					return nick
				}
			}
		}
	}
	return strings.TrimSpace(a.cfg.Nickname)
}

func (a *App) startScreenStream() {
	nick := a.streamNick()
	if nick == "" {
		dialog.ShowInformation("Стрим экрана", "Укажите ник — он используется в адресе трансляции.", a.win)
		return
	}
	if !a.ensureDependencies(true, false, "Трансляция экрана", func() { a.startScreenStream() }) {
		return
	}
	ip := a.currentMediaIP()

	settings := StreamSettings{
		FPS:                a.cfg.StreamFPS,
		Bitrate:            a.cfg.StreamBitrate,
		Encoder:            a.cfg.StreamEncoder,
		Resolution:         normalizeStreamResolution(a.cfg.StreamResolution),
		Source:             a.cfg.StreamSource,
		AudioDevice:        a.cfg.StreamAudioDevice,
		CaptureWindowAudio: a.cfg.StreamCaptureWindowAudio,
		MediaIP:            ip,
		MediaAuth:          a.currentMediaAuth(),
		Nick:               nick,
	}
	target, err := a.streamer.StartStream(settings)
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}

	a.streaming = true
	a.streamURL = target
	a.updateStreamUI()
	a.syncStreamingStatusAsync()
}

func (a *App) stopScreenStream() {
	if !a.streaming {
		return
	}
	a.streamer.StopStream()
	a.streaming = false
	a.streamURL = ""
	a.updateStreamUI()
	a.syncStreamingStatusAsync()
}

// handleStreamExit вызывается в UI-потоке, если ffmpeg завершился неожиданно.
func (a *App) handleStreamExit(err error, logTail string) {
	if !a.streaming {
		return
	}
	a.streaming = false
	a.streamURL = ""
	a.updateStreamUI()
	a.syncStreamingStatusAsync()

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

// ---------- Аудиотрансляция ----------

func (a *App) toggleAudioStream() {
	if a.streamingAudio {
		a.stopAudioStream()
		return
	}
	a.startAudioStream()
}

func (a *App) startAudioStream() {
	nick := a.streamNick()
	if nick == "" {
		dialog.ShowInformation("Аудиотрансляция", "Укажите ник — он используется в адресе трансляции.", a.win)
		return
	}
	if !a.ensureDependencies(true, false, "Аудиотрансляция", func() { a.startAudioStream() }) {
		return
	}
	device := strings.TrimSpace(a.cfg.AudioStreamDevice)
	if device == "" {
		a.chooseAudioStreamDeviceAndStart()
		return
	}
	settings := AudioStreamSettings{
		Device:    device,
		MediaIP:   a.currentMediaIP(),
		MediaAuth: a.currentMediaAuth(),
		Nick:      nick,
	}
	target, err := a.streamer.StartAudioStream(settings)
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}
	a.streamingAudio = true
	a.audioStreamURL = target
	a.updateStreamUI()
	a.syncStreamingStatusAsync()
}

func (a *App) stopAudioStream() {
	if !a.streamingAudio {
		return
	}
	a.streamer.StopAudioStream()
	a.streamingAudio = false
	a.audioStreamURL = ""
	a.updateStreamUI()
	a.syncStreamingStatusAsync()
}

// handleAudioStreamExit вызывается в UI-потоке, если аудио-ffmpeg завершился
// не по команде пользователя.
func (a *App) handleAudioStreamExit(err error, logTail string) {
	if !a.streamingAudio {
		return
	}
	a.streamingAudio = false
	a.audioStreamURL = ""
	a.updateStreamUI()
	a.syncStreamingStatusAsync()

	msg := "Аудиотрансляция была остановлена."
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
	dialog.ShowInformation("Аудиотрансляция", msg, a.win)
}

// syncStreamingStatusAsync отправляет в Mumble актуальные флаги видео- и
// аудиотрансляции, не блокируя UI-поток.
func (a *App) syncStreamingStatusAsync() {
	if a.mumble == nil || !a.connected {
		return
	}
	video, audio := a.streaming, a.streamingAudio
	go func() {
		_ = a.mumble.SetStreamingStates(video, audio)
	}()
}

// chooseAudioStreamDeviceAndStart загружает список dshow-устройств по запросу
// пользователя (не при старте приложения) и показывает выбор источника звука.
func (a *App) chooseAudioStreamDeviceAndStart() {
	if a.audioDeviceDialogOpen || a.closing.Load() {
		return
	}
	a.audioDeviceDialogOpen = true
	go func() {
		devices := listStreamAudioDevices()
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			a.audioDeviceDialogOpen = false
			if a.closing.Load() {
				return
			}
			if len(devices) == 0 {
				dialog.ShowInformation("Аудиотрансляция",
					"Не найдено устройств захвата звука. Включите «Стерео микшер» (Stereo Mix) в параметрах звука Windows или установите виртуальный аудиокабель и повторите попытку.",
					a.win)
				return
			}
			a.showAudioStreamDeviceDialog(devices)
		})
	}()
}

func (a *App) showAudioStreamDeviceDialog(devices []string) {
	sel := widget.NewSelect(devices, nil)
	cur := strings.TrimSpace(a.cfg.AudioStreamDevice)
	selected := ""
	for _, dev := range devices {
		if dev == cur {
			selected = dev
			break
		}
	}
	if selected == "" {
		selected = devices[0]
	}
	sel.SetSelected(selected)
	content := container.NewVBox(
		widget.NewLabel("Выберите устройство захвата звука:"),
		sel,
		widget.NewLabel("Для музыки из AIMP/Winamp включите Stereo Mix или направьте плеер на виртуальный аудиокабель."),
	)
	dialog.NewCustomConfirm("Аудиотрансляция", "Запустить", "Отмена", content, func(ok bool) {
		if !ok || a.closing.Load() {
			return
		}
		dev := strings.TrimSpace(sel.Selected)
		if dev == "" {
			return
		}
		a.cfg.AudioStreamDevice = dev
		a.saveConfig()
		a.startAudioStream()
	}, a.win).Show()
}

// copyStreamLink копирует прямую ссылку на поток в системный буфер обмена.
func (a *App) copyStreamLink(rawURL string) {
	if a.fyneApp == nil || strings.TrimSpace(rawURL) == "" {
		return
	}
	a.fyneApp.Clipboard().SetContent(rawURL)
	a.setStatusNote("Ссылка на поток скопирована", false)
}

// ---------- Обновление клиента ----------

// setUpdateStatus обновляет строку состояния на странице «Обновления».
func (a *App) setUpdateStatus(text string, isError bool) {
	if a.updateStatusLabel == nil {
		return
	}
	a.updateStatusLabel.SetText(text)
	if isError {
		a.updateStatusLabel.Importance = widget.DangerImportance
	} else {
		a.updateStatusLabel.Importance = widget.MediumImportance
	}
	a.updateStatusLabel.Refresh()
}

// setUpdateBusyUI блокирует кнопку проверки/установки на время сетевых операций.
func (a *App) setUpdateBusyUI(busy bool) {
	if a.updateCheckBtn == nil {
		return
	}
	if busy {
		a.updateCheckBtn.SetText("Обновление...")
		a.updateCheckBtn.Disable()
	} else {
		a.updateCheckBtn.SetText("Проверить обновления")
		a.updateCheckBtn.Enable()
	}
}

// startAutomaticUpdateCheck проверяет обновления при запуске и предлагает
// установить новую версию. Ошибки проверки при старте не показываются.
func (a *App) startAutomaticUpdateCheck() {
	time.Sleep(2 * time.Second)
	if a.closing.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	info, err := checkClientUpdate(ctx, defaultUpdateRepo, AppVersion)
	if err != nil || a.closing.Load() || !info.Available {
		return
	}
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		a.setUpdateStatus(fmt.Sprintf("Доступна новая версия Bunker %s (установлена %s).",
			displayVersion(info.Version), displayVersion(AppVersion)), false)
		a.promptClientUpdate(info)
	})
}

// checkForUpdatesManual запускает ручную проверку обновлений из настроек.
func (a *App) checkForUpdatesManual() {
	if a.closing.Load() {
		return
	}
	if !a.updateBusy.CompareAndSwap(false, true) {
		return
	}
	a.setUpdateBusyUI(true)
	a.setUpdateStatus("Проверка обновлений на GitHub...", false)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		info, err := checkClientUpdate(ctx, defaultUpdateRepo, AppVersion)
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.updateBusy.Store(false)
			a.setUpdateBusyUI(false)
			if err != nil {
				msg := fmt.Sprintf("Не удалось проверить обновления: %v", err)
				a.setUpdateStatus(msg, true)
				dialog.ShowError(errors.New(msg), a.uiParent())
				return
			}
			if !info.Available {
				msg := fmt.Sprintf("У вас установлена последняя версия Bunker %s.", displayVersion(AppVersion))
				a.setUpdateStatus(msg, false)
				dialog.ShowInformation("Обновления", msg, a.uiParent())
				return
			}
			a.setUpdateStatus(fmt.Sprintf("Доступна новая версия Bunker %s (установлена %s).",
				displayVersion(info.Version), displayVersion(AppVersion)), false)
			a.promptClientUpdate(info)
		})
	}()
}

// promptClientUpdate предлагает пользователю установить найденное обновление.
func (a *App) promptClientUpdate(info clientUpdateInfo) {
	if !info.Available || a.closing.Load() {
		return
	}
	msg := fmt.Sprintf(
		"Доступна новая версия Bunker %s.\nУстановлена версия %s.\n\nОбновить сейчас? Bunker будет перезапущен.",
		displayVersion(info.Version), displayVersion(AppVersion))
	if url := strings.TrimSpace(info.Release.HTMLURL); url != "" {
		msg += "\n\n" + url
	}
	dialog.ShowConfirm("Доступно обновление Bunker", msg, func(ok bool) {
		if !ok || a.closing.Load() {
			return
		}
		a.installClientUpdate(info)
	}, a.uiParent())
}

// installClientUpdate скачивает и устанавливает обновление, затем перезапускает клиент.
func (a *App) installClientUpdate(info clientUpdateInfo) {
	if a.closing.Load() {
		return
	}
	if !a.updateBusy.CompareAndSwap(false, true) {
		return
	}
	a.setUpdateBusyUI(true)
	a.setUpdateStatus(fmt.Sprintf("Загрузка Bunker %s...", displayVersion(info.Version)), false)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		err := installClientUpdateRelease(ctx, info, nil)
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			if err != nil {
				a.updateBusy.Store(false)
				a.setUpdateBusyUI(false)
				msg := fmt.Sprintf("Не удалось обновить Bunker: %v", err)
				a.setUpdateStatus(msg, true)
				dialog.ShowError(errors.New(msg), a.uiParent())
				return
			}
			a.setUpdateStatus("Обновление установлено. Перезапуск Bunker...", false)
			if err := a.restartClientAfterUpdate(); err != nil {
				a.updateBusy.Store(false)
				a.setUpdateBusyUI(false)
				msg := fmt.Sprintf("Обновление установлено, но не удалось перезапустить Bunker: %v", err)
				a.setUpdateStatus(msg, true)
				dialog.ShowError(errors.New(msg), a.uiParent())
			}
		})
	}()
}

// restartClientAfterUpdate запускает новую версию Bunker.exe и завершает текущую.
func (a *App) restartClientAfterUpdate() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	a.saveWindowState()
	if err := startDetachedClientProcess(exe, os.Args[1:]); err != nil {
		return err
	}
	a.shutdown()
	a.fyneApp.Quit()
	return nil
}
